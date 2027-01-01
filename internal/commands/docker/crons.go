// ##############################################################################
// Script Name: internal/commands/docker/crons.go
// Description: Runs the cron jobs of all accounts that are due this minute, started every minute from /etc/cron.d/openpanel.
// Usage: opencli docker-crons   |   opencli docker-crons migrate <username|--all>
// Author: Stefan Pejcic
// Created: 01.01.2027
// Last Modified: 01.01.2027
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/crons"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "docker-crons",
		Desc:  "Runs the cron jobs of all accounts that are due this minute, or moves accounts from their own cron container to it.",
		Usage: "opencli docker-crons   |   opencli docker-crons migrate <username|--all>",
		Docs:  "https://openpanel.com/docs/opencli/docker/",
		Run:   dockerCrons,
	})
}

const (
	cronPerAccount = 10               // more at once wait for a free place
	cronMaxWait    = 10 * time.Minute // and give up after this
	cronMaxOutput  = 16 << 10         // of stdout and of stderr kept in the log
	cronMaxLog     = 5 << 20
)

var (
	cronHomes = "/home"
	// at midnight hundreds of jobs are due at once, they start in turns but don't wait for each other to end
	cronStarting = make(chan struct{}, 2*runtime.NumCPU())
	cronLogDir   = crons.LogDir
	// replaced in tests
	cronSocket = func(ctx string) (sock string, uid int, err error) {
		u, err := user.Lookup(ctx)
		if err != nil {
			return "", 0, err
		}
		uid, err = strconv.Atoi(u.Uid)
		if err == nil && uid == 0 {
			err = errors.New("root is not an account")
		}
		return "/run/user/" + u.Uid + "/podman/podman.sock", uid, err
	}
)

func dockerCrons(args []string) int {
	switch {
	case len(args) == 0:
		// a second start in the same minute would run every job twice
		now := time.Now()
		unlock, ok := conf.TryLock("docker-crons-start")
		if !ok {
			return 0
		}
		stamp, minute := cronStamp(), strconv.FormatInt(now.Unix()/60, 10)
		if conf.Read(stamp) == minute {
			unlock()
			fmt.Println("The jobs of this minute were already started.")
			return 0
		}
		err := os.WriteFile(stamp, []byte(minute), 0o600)
		unlock()
		if err != nil {
			fmt.Fprintln(os.Stderr, "WARNING: "+err.Error())
		}
		runCrons(now)
		return 0
	case len(args) == 2 && args[0] == "migrate":
		return migrateCrons(args[1])
	}
	fmt.Println("Usage: opencli docker-crons   |   opencli docker-crons migrate <username|--all>")
	return 1
}

// cronStamp has the last minute docker-crons was started in
func cronStamp() string { return conf.LockDir + "/docker-crons.minute" }

// runCrons starts what is due at now in every account and waits for all of it, the next minute is another process
func runCrons(now time.Time) {
	files, _ := filepath.Glob(cronHomes + "/*/crons.ini")
	var wg sync.WaitGroup
	asking := make(chan struct{}, 16)
	for _, f := range files {
		ctx := filepath.Base(filepath.Dir(f))
		due := dueCrons(ctx, now)
		if len(due) == 0 {
			continue
		}
		wg.Go(func() {
			asking <- struct{}{}
			a, err := openCronAccount(ctx)
			var list []cronContainer
			if err == nil {
				list, err = a.running()
			}
			<-asking
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", ctx, err)
				return
			}
			// nothing runs in a suspended account. A cron container that's still up runs the jobs itself
			if len(list) == 0 || slices.ContainsFunc(list, func(c cronContainer) bool { return c.named("cron") && strings.Contains(c.Image, "ofelia") }) {
				return
			}
			var jobs sync.WaitGroup
			for _, j := range due {
				jobs.Go(func() { a.run(j, list) })
			}
			jobs.Wait()
		})
	}
	wg.Wait()
}

func dueCrons(ctx string, now time.Time) []crons.Job {
	home := cronHomes + "/" + ctx
	content, err := crons.ReadHome(home + "/crons.ini")
	if err != nil {
		return nil
	}
	jobs := crons.Parse(content)
	if len(jobs) == 0 {
		return nil
	}
	compose, err := crons.ReadHome(home + "/docker-compose.yml")
	// an account with its own cron service isn't moved yet
	if err != nil || crons.HasService(compose) {
		return nil
	}
	env, _ := crons.ReadHome(home + "/.env")
	loc, err := time.LoadLocation(crons.Zone(compose, env))
	if err != nil {
		loc = time.UTC
	}
	return slices.DeleteFunc(jobs, func(j crons.Job) bool {
		ok, err := crons.Due(j.Schedule, now.In(loc), ctx+"/"+j.Name)
		return err != nil || !ok || j.Container == "" || j.Command == ""
	})
}

type cronAccount struct {
	ctx  string
	http *http.Client
}

type cronContainer struct {
	ID    string `json:"Id"`
	Names []string
	Image string
}

func (c cronContainer) named(n string) bool {
	return slices.ContainsFunc(c.Names, func(s string) bool { return strings.TrimPrefix(s, "/") == n })
}

// openCronAccount talks to the account's podman. The socket is in a folder the account owns, so who listens on it is
// checked on the open connection: a link to root's socket would run the job as root
func openCronAccount(ctx string) (*cronAccount, error) {
	sock, uid, err := cronSocket(ctx)
	if err != nil {
		return nil, err
	}
	dial := func(c context.Context, _, _ string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: 20 * time.Second}).DialContext(c, "unix", sock)
		if err != nil {
			return nil, err
		}
		raw, err := conn.(*net.UnixConn).SyscallConn()
		if err == nil {
			var cred *syscall.Ucred
			var credErr error
			err = raw.Control(func(fd uintptr) {
				cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
			})
			if err == nil {
				err = credErr
			}
			if err == nil && int(cred.Uid) != uid {
				err = errors.New("the podman socket belongs to another user")
			}
		}
		if err != nil {
			conn.Close()
			return nil, err
		}
		return conn, nil
	}
	return &cronAccount{ctx: ctx, http: &http.Client{Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}}, nil
}

// call sends one request, limit is for everything but the output of a job that can take as long as it wants
func (a *cronAccount) call(method, path string, body, out any, limit time.Duration) error {
	c, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	resp, err := a.send(c, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
}

func (a *cronAccount) send(c context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(c, method, "http://d/v1.40"+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		var e struct{ Message string }
		json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e)
		if e.Message == "" {
			e.Message = resp.Status
		}
		return nil, errors.New(e.Message)
	}
	return resp, nil
}

func (a *cronAccount) running() (list []cronContainer, err error) {
	return list, a.call("GET", "/containers/json", nil, &list, 30*time.Second)
}

func (a *cronAccount) lock(name string) (func(), bool) {
	return conf.TryLock("docker-crons/" + a.ctx + "/" + name)
}

// place waits until fewer than cronPerAccount jobs of the account run, counted over all minutes
func (a *cronAccount) place() (func(), bool) {
	for end := time.Now().Add(cronMaxWait); ; time.Sleep(time.Second) {
		for i := range cronPerAccount {
			if free, ok := a.lock("place-" + strconv.Itoa(i)); ok {
				return free, true
			}
		}
		if time.Now().After(end) {
			return nil, false
		}
	}
}

func (a *cronAccount) run(j crons.Job, list []cronContainer) {
	id := make([]byte, 6)
	rand.Read(id)
	l := &cronLog{ctx: a.ctx, job: fmt.Sprintf(`[Job "%s" (%s)]`, oneLine(j.Name), hex.EncodeToString(id))}
	if j.NoOverlap {
		sum := sha256.Sum256([]byte(j.Name))
		free, ok := a.lock("job-" + hex.EncodeToString(sum[:8]))
		if !ok {
			l.finished(0, false, true, "the previous run is still going")
			return
		}
		defer free()
	}
	free, ok := a.place()
	if !ok {
		l.finished(0, false, true, fmt.Sprintf("%d jobs of the account are already running", cronPerAccount))
		return
	}
	defer free()

	start := time.Now()
	l.write("NOTICE", "Started - "+oneLine(j.Command))
	stdout, stderr, err := a.exec(j, list)
	l.output("StdOut", stdout)
	l.output("StdErr", stderr)
	msg := "none"
	if err != nil {
		msg = oneLine(err.Error())
	}
	l.finished(time.Since(start), err != nil, false, msg)
}

// cronExit is a command that ran and ended with an error, everything else means it never started
type cronExit int

func (e cronExit) Error() string { return fmt.Sprintf("error non-zero exit code: %d", int(e)) }

func (a *cronAccount) exec(j crons.Job, list []cronContainer) (stdout, stderr *cronOutput, err error) {
	stdout, stderr = &cronOutput{}, &cronOutput{}
	i := slices.IndexFunc(list, func(c cronContainer) bool {
		return c.ID != "" && (c.named(j.Container) || len(j.Container) >= 12 && strings.HasPrefix(c.ID, j.Container))
	})
	if i < 0 {
		return stdout, stderr, errors.New("container " + j.Container + " is not running")
	}
	// it holds the account's podman socket, the proxy refuses this too
	if list[i].named("docker-proxy") {
		return stdout, stderr, errors.New("jobs can't run in docker-proxy")
	}
	argv := crons.Args(j.Command)
	if len(argv) == 0 {
		return stdout, stderr, errors.New("the command is empty")
	}
	var made struct{ ID string }
	cronStarting <- struct{}{}
	started := sync.OnceFunc(func() { <-cronStarting })
	defer started()
	err = a.call("POST", "/containers/"+list[i].ID+"/exec", map[string]any{"AttachStdout": true, "AttachStderr": true, "Cmd": argv, "User": j.User}, &made, time.Minute)
	if err != nil {
		return
	}
	if !cronExecID(made.ID) {
		return stdout, stderr, errors.New("podman gave no exec id")
	}
	resp, err := a.send(context.Background(), "POST", "/exec/"+made.ID+"/start", map[string]any{"Detach": false, "Tty": false})
	started()
	if err != nil {
		return
	}
	err = demux(resp.Body, stdout, stderr)
	resp.Body.Close()
	if err != nil {
		return
	}
	// podman can show it as running for a moment after the output ended
	for try := 0; ; try++ {
		var st struct {
			Running  bool
			ExitCode int
		}
		if err = a.call("GET", "/exec/"+made.ID+"/json", nil, &st, 30*time.Second); err != nil {
			return
		}
		if !st.Running {
			if st.ExitCode != 0 {
				err = cronExit(st.ExitCode)
			}
			return
		}
		if try == 20 {
			return stdout, stderr, errors.New("the output ended but the command still runs")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func cronExecID(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil && len(s) >= 12
}

// demux splits podman's stream, every part has an 8 byte header with the stream and the size
func demux(r io.Reader, stdout, stderr io.Writer) error {
	var h [8]byte
	for {
		if _, err := io.ReadFull(r, h[:]); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		w := stdout
		if h[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(h[4:]))); err != nil {
			return err
		}
	}
}

// cronOutput keeps the start of what a job printed, the rest is read and dropped
type cronOutput struct {
	buf bytes.Buffer
	cut bool
}

func (o *cronOutput) Write(p []byte) (int, error) {
	keep := p[:min(len(p), cronMaxOutput-o.buf.Len())]
	o.buf.Write(keep)
	o.cut = o.cut || len(keep) < len(p)
	return len(p), nil
}

// oneLine keeps a job from writing log lines that look like another job's
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}

// cronLog writes the same lines the cron container did, the panel and the daily summary read them
type cronLog struct{ ctx, job string }

func (l *cronLog) line(level, msg string) string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") + " docker-crons ▶ " + level + " " + l.job + " " + msg + "\n"
}

func (l *cronLog) write(level, msg string) { l.add(l.line(level, msg)) }

func (l *cronLog) output(stream string, o *cronOutput) {
	var b strings.Builder
	for _, s := range strings.FieldsFunc(o.buf.String(), func(r rune) bool { return r == '\n' || r == '\r' }) {
		b.WriteString(l.line("NOTICE", stream+": "+oneLine(s)))
	}
	if o.cut {
		b.WriteString(l.line("NOTICE", stream+": ... the rest is not in the log"))
	}
	if b.Len() > 0 {
		l.add(b.String())
	}
}

func (l *cronLog) finished(took time.Duration, failed, skipped bool, msg string) {
	level := "NOTICE"
	if failed {
		level = "ERROR"
	}
	l.write(level, fmt.Sprintf(`Finished in "%s", failed: %t, skipped: %t, error: %s`, took.Round(time.Millisecond), failed, skipped, msg))
}

func (l *cronLog) add(text string) {
	logs, err := crons.OpenLogs(cronLogDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	defer logs.Close()
	name := l.ctx + ".log"
	defer conf.Lock(cronLogDir + "/" + name)()
	if st, err := logs.Lstat(name); err == nil && st.Size() > cronMaxLog {
		logs.Rename(name, name+".1")
	}
	f, err := logs.OpenFile(name, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NONBLOCK, 0o640)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	f.WriteString(text)
	f.Close()
	if st, err := logs.Stat("."); err == nil {
		crons.ForPanel(logs, name, int(st.Sys().(*syscall.Stat_t).Gid))
	}
}
