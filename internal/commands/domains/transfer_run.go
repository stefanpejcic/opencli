// ##############################################################################
// Script Name: internal/commands/domains/transfer_run.go
// Description: Moves a domain to another user, everything goes back when a step fails.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 27.12.2026
// Last Modified: 27.12.2026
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

package domains

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"opencli/internal/backups"
	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/phplisten"
	"opencli/internal/podman"
	"opencli/internal/redis"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
)

// swapped in tests
var (
	xferLogDir     = "/var/log/openpanel/admin/domain-transfers"
	xferWebReload  = podman.ReloadWebserver
	xferCaddy      = podman.CaddyReload
	xferOLS        = podman.RegisterOLSVhosts
	xferForgetOLS  = ForgetOLS
	xferOpencli    = func(args ...string) *sh.Cmd { return sh.Opencli(args...) }
	xferMountMove  = xferMoveMount
	xferSetOwner   = xferChangeOwner
	xferDropCache  = func(a *xferAccount) { redis.DropUserCache(a.id, a.name) }
	xferCheckTries = 30
	xferDrain      = 3 * time.Second
)

type xferRun struct {
	p       *xferPlan
	ids     xferIDs
	logFile *os.File
	undos   []func()
	stopped atomic.Bool
	holder  *xferHolder
	failed  int // things after the switch that need a look
}

func (r *xferRun) log(f string, a ...any) {
	line := fmt.Sprintf(f, a...)
	fmt.Println(line)
	if r.logFile != nil {
		fmt.Fprintln(r.logFile, time.Now().Format("2006-01-02 15:04:05")+" "+line)
	}
}

// warn is for steps after the switch, the website works already and going back would lose what visitors did since
func (r *xferRun) warn(f string, a ...any) {
	r.failed++
	r.log("WARNING: "+f, a...)
}

func (r *xferRun) undo(fn func()) { r.undos = append(r.undos, fn) }

func (r *xferRun) stop() error {
	if r.stopped.Load() {
		return errors.New("stopped")
	}
	return nil
}

func (r *xferRun) composeUp(a *xferAccount, services ...string) bool {
	return xferCompose(a.ctx, append([]string{"up", "-d", "--no-deps"}, services...)...).Quiet().Timeout(10 * time.Minute).OK()
}

// xferEdit changes a file in a user's folder, a link is refused
func xferEdit(root, file string, fn func(string) string) error {
	return tenantfs.Edit(root, file, func(b []byte) ([]byte, error) { return []byte(fn(string(b))), nil })
}

// editHome changes one of the account's own files in place, containers mount some of them
func (a *xferAccount) editHome(rel string, fn func(string) string) error {
	old := a.read(rel)
	s := fn(old)
	if s == old {
		return nil
	}
	if _, err := os.Lstat(a.home() + "/" + rel); !errors.Is(err, os.ErrNotExist) {
		return conf.WriteInPlaceOwned(a.home()+"/"+rel, s)
	}
	uid, gid, err := xferOwner(a.home())
	if err != nil {
		return err
	}
	d, err := tenantfs.OpenDir(a.home(), a.home())
	if err != nil {
		return err
	}
	defer d.Close()
	f, err := d.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(s)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = d.Lchown(rel, uid, gid)
	}
	return err
}

func xferStateFile(domain string) string {
	return xferEtc + "/openpanel/domain-transfers/" + domain + ".json"
}

func xferRunning(domain string) string { return xferStateFile(domain) + ".running" }

// xferState is what --undo and --delete-source work from
type xferState struct {
	Domain    string            `json:"domain"`
	From      string            `json:"from"`
	FromCtx   string            `json:"from_context"`
	To        string            `json:"to"`
	Date      string            `json:"date"`
	Domains   []string          `json:"domains"`
	Dirs      []string          `json:"dirs"`
	Databases map[string]string `json:"databases"` // name and user at the old account
	Caddy     map[string]string `json:"caddy,omitempty"`
	Crons     string            `json:"crons,omitempty"`
	Apps      []string          `json:"apps,omitempty"`
}

func (s xferState) save(file string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return conf.WriteTmp(file, append(b, '\n'), 0o600)
}

func xferReadState(file string) (s xferState, ok bool) {
	b, err := os.ReadFile(file)
	return s, err == nil && json.Unmarshal(b, &s) == nil
}

func xferCaddyFile(domain string) string { return xferEtc + "/caddy/domains/" + domain + ".conf" }

func (r *xferRun) state() xferState {
	s := xferState{Domain: r.p.domain, From: r.p.from.name, FromCtx: r.p.from.ctx, To: r.p.to.name, Date: time.Now().Format("2006-01-02 15:04:05"), Dirs: r.p.dirs, Databases: map[string]string{}}
	for _, d := range r.p.domains {
		s.Domains = append(s.Domains, d.name)
	}
	for _, d := range r.p.dbs {
		s.Databases[d.name] = d.user
	}
	return s
}

func xferConfirm(question string) bool {
	st, err := os.Stdin.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	fmt.Print(question + " [y/N]: ")
	l, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(l))
	return a == "y" || a == "yes"
}

func (p *xferPlan) run(yes bool) int {
	p.print()
	fmt.Println()
	if len(p.blockers) > 0 {
		fmt.Println("Nothing was changed.")
		return 1
	}
	if conf.IsFile(xferRunning(p.domain)) {
		fmt.Printf("Error: an earlier transfer of %s was killed, put the websites back first: opencli domains-transfer %s --undo\n", p.domain, p.domain)
		return 1
	}
	if s, ok := xferReadState(xferStateFile(p.domain)); ok {
		fmt.Printf("Error: files of the last transfer are still at %s, delete them first: opencli domains-transfer %s --delete-source\n", s.From, p.domain)
		return 1
	}
	if !yes && len(p.warnings) > 0 && !xferConfirm("Transfer the domain anyway?") {
		fmt.Println("Nothing was changed. Use -y to transfer it with these warnings.")
		return 1
	}
	r := &xferRun{p: p}
	os.MkdirAll(xferLogDir, 0o755)
	if f, err := os.OpenFile(xferLogDir+"/"+p.domain+"_"+time.Now().Format("2006-01-02_15-04-05")+".log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		r.logFile = f
		defer f.Close()
	}
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sig)
	go func() {
		for range sig {
			if !r.stopped.Swap(true) {
				fmt.Println("Stopping, the domain goes back to " + p.from.name + " ...")
			}
		}
	}()
	return r.transfer()
}

func (r *xferRun) transfer() int {
	start := time.Now()
	var err error
	if r.ids, err = newXferIDs(r.p.from, r.p.to); err == nil {
		for _, s := range []struct {
			title string
			fn    func() error
		}{
			{"Copying files", r.copyFiles},
			{"Copying databases", r.prepareDatabases},
			{"Preparing containers of " + r.p.to.name, r.prepareContainers},
			{"Pausing the websites, visitors wait from here", r.pause},
			{"Copying the last changes", r.finalCopy},
			{"Starting the websites at " + r.p.to.name, r.startTarget},
			{"Checking that they answer", r.checkTarget},
			{"Switching the domain to " + r.p.to.name, r.switchOver},
		} {
			if err = r.stop(); err != nil {
				break
			}
			r.log("%s ...", s.title)
			if err = s.fn(); err != nil {
				break
			}
		}
	}
	if err != nil {
		r.log("ERROR: %v", err)
		r.log("Putting everything back ...")
		r.rollback()
		r.log("%s stays with %s, nothing was changed.", r.p.domain, r.p.from.name)
		return 1
	}
	r.finish()
	r.log("%s belongs to %s now, moved in %s.", r.p.domain, r.p.to.name, time.Since(start).Round(time.Second))
	if len(r.p.dirs)+len(r.p.dbs) > 0 {
		r.log("The old files and databases are still at %s. When everything works delete them with: opencli domains-transfer %s --delete-source", r.p.from.name, r.p.domain)
	}
	if r.failed > 0 {
		r.log("%d things need a look, see the warnings above.", r.failed)
		return 2
	}
	return 0
}

func (r *xferRun) rollback() {
	for i := len(r.undos) - 1; i >= 0; i-- {
		r.undos[i]()
	}
	r.undos = nil
}

func (r *xferRun) eachDir(fn func(src, dst *os.Root, dir string) error) error {
	a, b := r.p.from.volume("html_data"), r.p.to.volume("html_data")
	for _, dir := range r.p.dirs {
		rel := strings.TrimPrefix(dir, xferWebRoot)
		src, err := tenantfs.OpenDir(a, a+rel)
		if errors.Is(err, os.ErrNotExist) {
			// a domain that never got any files
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %v", dir, err)
		}
		dst, err := tenantfs.OpenDir(b, b+rel)
		if err != nil {
			src.Close()
			return fmt.Errorf("%s: %v", dir, err)
		}
		err = fn(src, dst, dir)
		src.Close()
		dst.Close()
		if err != nil {
			return fmt.Errorf("%s: %v", dir, err)
		}
	}
	return nil
}

func (r *xferRun) copyFiles() error {
	vol := r.p.to.volume("html_data")
	for _, dir := range r.p.dirs {
		root, err := tenantfs.OpenDir(vol, vol)
		if err != nil {
			return fmt.Errorf("the website folder of %s: %v", r.p.to.name, err)
		}
		rel := strings.TrimPrefix(dir, xferWebRoot+"/")
		made, err := xferMkdirs(root, rel, r.ids.toUID, r.ids.toGID)
		r.undo(func() {
			defer root.Close()
			if made != "" {
				root.RemoveAll(made)
				return
			}
			// the empty folder was there before
			if d, err := root.OpenRoot(rel); err == nil {
				if f, err := d.Open("."); err == nil {
					names, _ := f.Readdirnames(-1)
					f.Close()
					for _, n := range names {
						d.RemoveAll(n)
					}
				}
				d.Close()
			}
		})
		if err != nil {
			return err
		}
	}
	return r.eachDir(func(src, dst *os.Root, dir string) error {
		r.log("  %s", dir)
		return xferCopy(src, dst, r.ids, r.stop)
	})
}

// prepareContainers does the slow part, like pulling images, while the websites still run
func (r *xferRun) prepareContainers() error {
	from, to := r.p.from, r.p.to
	compose, env := from.read("docker-compose.yml"), from.read(".env")
	services := []string{}
	for _, a := range r.p.apps {
		block := xferService(compose, a.name)
		lines := xferEnvLines(block, env, to.read(".env"))
		r.undo(func() {
			to.editHome("docker-compose.yml", func(s string) string { return xferDropService(s, a.name) })
			to.editHome(".env", func(s string) string { return xferDropLines(s, lines) })
		})
		if err := to.editHome(".env", func(s string) string { return xferAppendLines(s, lines) }); err != nil {
			return err
		}
		added := false
		if err := to.editHome("docker-compose.yml", func(s string) string {
			s, added = xferAddService(s, block)
			return s
		}); err != nil || !added {
			return fmt.Errorf("the container %s was not added to docker-compose.yml of %s", a.name, to.name)
		}
		services = append(services, a.name)
	}
	if len(services) > 0 {
		// up reports it if the image is really missing
		xferCompose(to.ctx, append([]string{"pull"}, services...)...).Quiet().Timeout(15 * time.Minute).Run()
	}
	ws := to.env("WEB_SERVER")
	up := []string{ws}
	if !strings.Contains(ws, "litespeed") {
		for _, v := range r.p.phps {
			up = append(up, "php-fpm-"+v)
		}
	}
	have := to.services()
	for _, s := range up {
		if !slices.Contains(have, s) {
			return fmt.Errorf("%s has no service %s", to.name, s)
		}
	}
	// up can recreate a running container, that would interrupt the other websites of the account
	up = slices.DeleteFunc(up, func(s string) bool { return xferUp(to.ctx, s) })
	if len(up) > 0 && !r.composeUp(to, up...) {
		return fmt.Errorf("%s of %s did not start", strings.Join(up, ", "), to.name)
	}
	return nil
}

func xferUp(ctx, name string) bool {
	return xferPodman(ctx, "inspect", "-f", "{{.State.Running}}", name).NoErr().Str() == "true"
}

// ports are the account's webserver on 127.0.0.1, .env has them as 127.0.0.1:32768:80
func (a *xferAccount) ports() (http, https string) {
	port := func(key string) string {
		v := a.env(key)
		if f := strings.Split(v, ":"); len(f) > 1 {
			return f[1]
		}
		return v
	}
	return port("HTTP_PORT"), port("HTTPS_PORT")
}

func xferPorts(s string, ports map[string]string) string {
	return regexp.MustCompile(`127\.0\.0\.1:([0-9]+)`).ReplaceAllStringFunc(s, func(m string) string {
		if to := ports[strings.TrimPrefix(m, "127.0.0.1:")]; to != "" {
			return "127.0.0.1:" + to
		}
		return m
	})
}

// writeCaddy changes the Caddy files of all moved domains and reloads once
func (r *xferRun) writeCaddy(change func(old string) string) error {
	for _, d := range r.p.domains {
		f := xferCaddyFile(d.name)
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if err := conf.WriteFileKeep(f, change(string(b)), true); err != nil {
			return err
		}
	}
	if !xferCaddy() {
		return errors.New("Caddy did not take the new configuration")
	}
	return nil
}

func (r *xferRun) pause() error {
	from := r.p.from
	h, hs := from.ports()
	if h == "" || hs == "" {
		return fmt.Errorf("no ports in .env of %s", from.name)
	}
	r.p.before = map[string]int{}
	for _, d := range r.p.domains {
		r.p.before[d.name] = xferAnswer(h, d.name)
	}
	crons := from.read("crons.ini")
	st := r.state()
	st.Caddy, st.Crons = map[string]string{}, ""
	for _, d := range r.p.domains {
		b, err := os.ReadFile(xferCaddyFile(d.name))
		if err != nil {
			return err
		}
		st.Caddy[d.name] = string(b)
	}
	if len(r.p.crons) > 0 {
		st.Crons = crons
	}
	var apps []string
	for _, a := range r.p.apps {
		if !a.shared && xferUp(from.ctx, a.name) {
			apps = append(apps, a.name)
		}
	}
	st.Apps = apps
	if err := st.save(xferRunning(r.p.domain)); err != nil {
		return err
	}
	r.undo(func() { os.Remove(xferRunning(r.p.domain)) })

	var err error
	if r.holder, err = newXferHolder(); err != nil {
		return err
	}
	r.undo(func() {
		if !xferPutBack(st) {
			r.log("WARNING: not everything could be put back, try again with: opencli domains-transfer %s --undo", r.p.domain)
			st.save(xferRunning(r.p.domain) + ".failed")
		}
		// what waited goes to the old account again
		r.holder.release(h, hs)
		r.holder.close()
	})
	if err := r.writeCaddy(func(s string) string {
		return xferPorts(s, map[string]string{h: r.holder.port(0), hs: r.holder.port(1)})
	}); err != nil {
		return err
	}
	// requests that are in the middle of something finish at the old account
	time.Sleep(xferDrain)
	if err := r.dropCrons(); err != nil {
		return err
	}
	if len(apps) > 0 && !xferPodman(from.ctx, append([]string{"stop", "-t", "10"}, apps...)...).Quiet().Timeout(2*time.Minute).OK() {
		return errors.New("the containers " + strings.Join(apps, ", ") + " could not be stopped")
	}
	return nil
}

func (r *xferRun) dropCrons() error {
	if len(r.p.crons) == 0 {
		return nil
	}
	if err := r.p.from.editHome("crons.ini", func(s string) string {
		for _, c := range r.p.crons {
			s = strings.Replace(s, c.text, "", 1)
		}
		return s
	}); err != nil {
		return err
	}
	xferCronReload(r.p.from)
	return nil
}

// xferCronReload makes cron read its file again, without jobs it stays off
func xferCronReload(a *xferAccount) {
	if !slices.ContainsFunc(strings.Split(a.read("crons.ini"), "\n"), func(l string) bool { return strings.HasPrefix(l, "[job-") }) {
		xferPodman(a.ctx, "stop", "-t", "5", "cron").Quiet().Run()
		return
	}
	if xferUp(a.ctx, "cron") {
		xferPodman(a.ctx, "restart", "cron").Quiet().Run()
		return
	}
	xferCompose(a.ctx, "up", "-d", "--no-deps", "cron").Quiet().Timeout(3 * time.Minute).Run()
}

// xferPutBack makes the old account serve the domain again, used by a rollback and by --undo
func xferPutBack(st xferState) bool {
	from := &xferAccount{name: st.From, ctx: st.FromCtx}
	ok := true
	if len(st.Apps) > 0 && !xferPodman(from.ctx, append([]string{"start"}, st.Apps...)...).Quiet().Timeout(2*time.Minute).OK() {
		ok = false
	}
	if st.Crons != "" && from.read("crons.ini") != st.Crons {
		if from.editHome("crons.ini", func(string) string { return st.Crons }) != nil {
			ok = false
		}
		xferCronReload(from)
	}
	for d, s := range st.Caddy {
		if conf.WriteFileKeep(xferCaddyFile(d), s, true) != nil {
			ok = false
		}
	}
	return xferCaddy() && ok
}

func (r *xferRun) finalCopy() error {
	if err := r.eachDir(func(src, dst *os.Root, _ string) error { return xferCopy(src, dst, r.ids, r.stop) }); err != nil {
		return err
	}
	for _, d := range r.p.dbs {
		if err := r.stop(); err != nil {
			return err
		}
		if err := r.copyDatabase(d); err != nil {
			return err
		}
	}
	return r.configure()
}

// newVhost is the domain's own file when both accounts have the same webserver, otherwise one from the template
func (r *xferRun) newVhost(d xferDomain) (string, error) {
	ws := r.p.to.env("WEB_SERVER")
	s := ""
	if ws == r.p.from.env("WEB_SERVER") {
		s = r.p.from.vhost(d.name)
	}
	if s == "" {
		b, err := os.ReadFile(xferEtc + "/nginx/vhosts/1.1/docker_" + ws + "_domain.conf")
		if err != nil {
			return "", err
		}
		s = strings.NewReplacer("<DOMAIN_NAME>", d.name, "<USER>", r.p.to.name, "<PHP>", d.php, "<DOCUMENT_ROOT>", d.docroot).Replace(string(b))
	}
	mode := "port"
	if r.p.to.env("PHP_FPM_LISTEN") == "socket" {
		mode = "socket"
	}
	return phplisten.VhostTransport(mode, s), nil
}

func (r *xferRun) reloadWeb(a *xferAccount, wait ...string) bool {
	ws := a.env("WEB_SERVER")
	if ws == "openlitespeed" && xferOLS(a.ctx) {
		return true
	}
	return xferWebReload(a.ctx, ws, wait...)
}

func (a *xferAccount) dropVhost(domain string) error {
	root := a.volume("webserver_data")
	d, err := tenantfs.OpenDir(root, root)
	if err != nil {
		return err
	}
	defer d.Close()
	for _, n := range []string{domain + ".conf", domain + ".conf" + vhostOff} {
		if err := d.Remove(n); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if strings.Contains(a.env("WEB_SERVER"), "litespeed") {
		return xferForgetOLS(a.ctx, domain)
	}
	return nil
}

func (r *xferRun) startTarget() error {
	to := r.p.to
	for _, a := range r.p.apps {
		r.undo(func() { xferPodman(to.ctx, "rm", "-f", a.name).Quiet().Run() })
		if !r.composeUp(to, a.name) || !xferUp(to.ctx, a.name) {
			return fmt.Errorf("the container %s did not start at %s", a.name, to.name)
		}
	}
	root := to.volume("webserver_data")
	r.undo(func() {
		for _, d := range r.p.domains {
			to.dropVhost(d.name)
		}
		r.reloadWeb(to)
	})
	for _, d := range r.p.domains {
		s, err := r.newVhost(d)
		if err != nil {
			return err
		}
		if err := tenantfs.Write(root, root+"/"+d.name+".conf", 0o644, []byte(s)); err != nil {
			return err
		}
	}
	var wait []string
	if !strings.Contains(to.env("WEB_SERVER"), "litespeed") {
		for _, v := range r.p.phps {
			wait = append(wait, "php-fpm-"+v)
		}
	}
	if !r.reloadWeb(to, wait...) {
		return fmt.Errorf("%s of %s did not take the VirtualHost files", to.env("WEB_SERVER"), to.name)
	}
	return nil
}

// xferAnswer is the status a webserver gives for a domain, 0 when it doesn't answer
func xferAnswer(port, domain string) int {
	req, err := http.NewRequest("GET", "http://127.0.0.1:"+port+"/", nil)
	if err != nil {
		return 0
	}
	req.Host = domain
	req.Header.Set("User-Agent", "OpenPanel")
	c := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		return 0
	}
	res.Body.Close()
	return res.StatusCode
}

// checkTarget wants no website to be worse than it was
func (r *xferRun) checkTarget() error {
	h, _ := r.p.to.ports()
	for _, d := range r.p.domains {
		before, now := r.p.before[d.name], 0
		for i := 0; i < xferCheckTries; i++ {
			if err := r.stop(); err != nil {
				return err
			}
			if now = xferAnswer(h, d.name); now != 0 && (now < 500 || before >= 500 || before == 0) {
				break
			}
			time.Sleep(time.Second)
		}
		if now == 0 {
			return fmt.Errorf("%s does not answer at %s", d.name, r.p.to.name)
		}
		if now >= 500 && before != 0 && before < 500 {
			return fmt.Errorf("%s answers with %d at %s, at %s it was %d", d.name, now, r.p.to.name, r.p.from.name, before)
		}
		r.log("  %s: %d", d.name, now)
	}
	return nil
}

// xferChangeOwner moves the rows and makes sure all of them did, websites follow by domain_id
func xferChangeOwner(domains []xferDomain, from, to *xferAccount) error {
	var ids []string
	for _, d := range domains {
		if _, err := strconv.Atoi(d.id); err != nil {
			return fmt.Errorf("%s has no id in the database", d.name)
		}
		ids = append(ids, d.id)
	}
	list := strings.Join(ids, ",")
	if err := db.Exec("UPDATE domains SET user_id = " + to.id + " WHERE domain_id IN (" + list + ") AND user_id = " + from.id); err != nil {
		return err
	}
	if n := db.Value("SELECT COUNT(*) FROM domains WHERE domain_id IN (" + list + ") AND user_id = " + to.id); n != strconv.Itoa(len(ids)) {
		return errors.New("the database still has the old owner")
	}
	return nil
}

func (a *xferAccount) denyFile() string { return "/etc/openpanel/caddy/deny/" + a.ctx + ".ips" }

// newCaddy points a domain's file at the new account. The IP blocker is per account, so the old one's list goes
func (r *xferRun) newCaddy(s string) string {
	h, hs := r.p.to.ports()
	s = xferPorts(s, map[string]string{r.holder.port(0): h, r.holder.port(1): hs})
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) == "import "+r.p.from.denyFile() {
			if n := len(out); n > 0 && strings.TrimSpace(out[n-1]) == "# ip-blocker" {
				out = out[:n-1]
			}
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

func (r *xferRun) switchOver() error {
	r.undo(func() {
		if err := xferSetOwner(r.p.domains, r.p.to, r.p.from); err != nil {
			r.log("WARNING: the database was not put back: %v", err)
		}
	})
	if err := xferSetOwner(r.p.domains, r.p.from, r.p.to); err != nil {
		return err
	}
	if err := r.writeCaddy(r.newCaddy); err != nil {
		return err
	}
	// from here on it only goes forward
	r.undos = nil
	r.holder.release(r.p.to.ports())
	r.holder.close()
	os.Remove(xferRunning(r.p.domain))
	return nil
}

// finish moves what doesn't stop the websites from working, a problem here is reported and the rest goes on
func (r *xferRun) finish() {
	r.log("Moving the rest ...")
	if err := r.state().save(xferStateFile(r.p.domain)); err != nil {
		r.warn("the transfer was not saved, --delete-source won't work: %v", err)
	}
	from, to := r.p.from, r.p.to
	r.finishCrons()
	for _, d := range r.p.domains {
		if err := from.dropVhost(d.name); err != nil {
			r.warn("the VirtualHost file of %s is still at %s: %v", d.name, from.name, err)
		}
	}
	for _, a := range r.p.apps {
		if a.shared {
			continue
		}
		xferPodman(from.ctx, "rm", "-f", a.name).Quiet().Run()
		if err := from.editHome("docker-compose.yml", func(s string) string { return xferDropService(s, a.name) }); err != nil {
			r.warn("the container %s is still in docker-compose.yml of %s: %v", a.name, from.name, err)
		}
	}
	if !r.reloadWeb(from) {
		r.warn("the webserver of %s was not reloaded", from.name)
	}
	r.finishFTP()
	r.finishMail()
	for _, d := range r.p.domains {
		if conf.IsFile(xferZones + "/" + d.name + ".zone") {
			xferMountMove(from, to, xferZones+"/"+d.name+".zone", "/backup/dns/"+d.name+".zone")
		}
		stats := "/var/log/caddy/stats/"
		if f := stats + from.name + "/" + d.name + ".html"; conf.IsFile(f) {
			os.MkdirAll(stats+to.name, 0o755)
			os.Rename(f, stats+to.name+"/"+d.name+".html")
		}
	}
	if f := xferEtc + "/clamav/domains.list"; conf.IsFile(f) {
		s := conf.Read(f)
		for _, d := range r.p.domains {
			s = regexp.MustCompile(`(?m)^/home/`+regexp.QuoteMeta(from.name)+`/`+regexp.QuoteMeta(d.name)+`$`).ReplaceAllString(s, "/home/"+to.name+"/"+d.name)
		}
		conf.WriteFileKeep(f, s, true)
	}
	if a, b := from.dedicatedIP(), to.dedicatedIP(); a != b {
		for _, d := range r.p.domains {
			if !xferOpencli("user-ip-domain", d.name, xferOr(a, "shared"), xferOr(b, "shared")).Quiet().OK() {
				r.warn("the IP address of %s was not changed in DNS and Caddy", d.name)
			}
		}
	}
	if ips := xferDenied(conf.Read(to.denyFile())); len(ips) > 0 {
		if !xferOpencli("user-block_ip", to.name, "--list="+strings.Join(ips, " ")).Quiet().OK() {
			r.warn("the IP addresses %s blocks are not blocked for %s", to.name, r.p.domain)
		}
	}
	xferDropCache(from)
	xferDropCache(to)
	xferOpencli("sentinel", "--action=domains_transfer", "--title=Domain transferred", "--message=Domain name: '"+r.p.domain+"' has been moved from OpenPanel user: '"+from.name+"' to '"+to.name+"'.").Quiet().Background()
}

var xferDenyRe = regexp.MustCompile(`(?:remote|client)_ip\s+([0-9A-Fa-f./: ]+)`)

func xferDenied(rules string) []string {
	var out []string
	for _, m := range xferDenyRe.FindAllStringSubmatch(rules, -1) {
		for _, ip := range strings.Fields(m[1]) {
			if !slices.Contains(out, ip) {
				out = append(out, ip)
			}
		}
	}
	return out
}

// finishCrons adds the jobs to the new account, a job name can be there only once
func (r *xferRun) finishCrons() {
	if len(r.p.crons) == 0 {
		return
	}
	a, b := xferMySQL(r.p.from), xferMySQL(r.p.to)
	wsA, wsB := r.p.from.env("WEB_SERVER"), r.p.to.env("WEB_SERVER")
	if err := r.p.to.editHome("crons.ini", func(s string) string {
		names := map[string]bool{}
		for _, c := range xferCrons(s) {
			names[c.name] = true
		}
		for _, c := range r.p.crons {
			name := c.name
			for i := 2; names[name]; i++ {
				name = c.name + "-" + strconv.Itoa(i)
			}
			names[name] = true
			t := strings.Replace(c.text, c.name, name, 1)
			for old, now := range map[string]string{a: b, wsA: wsB} {
				if c.container == old && old != now {
					t = regexp.MustCompile(`(?m)^([# \t]*container[ \t]*=[ \t]*)`+regexp.QuoteMeta(old)+`[ \t]*$`).ReplaceAllString(t, "${1}"+now)
				}
			}
			if s != "" && !strings.HasSuffix(s, "\n\n") {
				s = strings.TrimRight(s, "\n") + "\n\n"
			}
			s += t
		}
		return s
	}); err != nil {
		r.warn("the cron jobs were not added to %s: %v", r.p.to.name, err)
		// they're gone from the old account, the log is where they can be copied from
		for _, c := range r.p.crons {
			r.log("%s", c.text)
		}
		return
	}
	xferCronReload(r.p.to)
}

func xferFTP(args ...string) *sh.Cmd {
	return sh.C("podman", append([]string{"exec", "openadmin_ftp"}, args...)...)
}

// finishFTP gives the logins the new folder and group, passwords stay
func (r *xferRun) finishFTP() {
	list := func(a *xferAccount) string { return xferEtc + "/ftp/users/" + a.ctx + "/users.list" }
	src := list(r.p.from)
	defer conf.Lock(src)()
	var keep, move []string
	for _, l := range conf.Lines(src) {
		_, d, _ := strings.Cut(strings.ToLower(strings.SplitN(l, "|", 2)[0]), "@")
		if f := strings.Split(l, "|"); len(f) >= 5 && r.p.moves(d) {
			if !slices.ContainsFunc(r.p.dirs, func(o string) bool { return xferUnder(f[2], o) }) {
				f[2] = r.docroot(d)
			}
			f[4] = strconv.Itoa(r.ids.toUID)
			move = append(move, strings.Join(f, "|"))
			continue
		}
		keep = append(keep, l)
	}
	if len(move) == 0 {
		return
	}
	gid := strconv.Itoa(r.ids.toUID)
	if !xferFTPRun("getent", "group", gid).Quiet().OK() {
		xferFTPRun("addgroup", "-g", gid, r.p.to.ctx).Quiet().Run()
	}
	for _, l := range move {
		f := strings.Split(l, "|")
		if !xferFTPRun("usermod", "-d", r.p.to.volume("html_data")+strings.TrimPrefix(f[2], xferWebRoot), "-g", gid, f[0]).Quiet().OK() {
			r.warn("the FTP account %s still opens the old folder, change its path in OpenPanel", f[0])
		}
	}
	dst := list(r.p.to)
	os.MkdirAll(filepath.Dir(dst), 0o755)
	if err := conf.WriteTmp(dst, []byte(xferAppendLines(conf.Read(dst), move)), 0o644); err != nil {
		r.warn("the FTP accounts were not added to %s: %v", r.p.to.name, err)
		return
	}
	conf.WriteFileKeep(src, xferAppendLines("", keep), true)
	xferFTPHome(r.p.to.ctx)
	xferOpencli("ftp-users").Quiet().Run()
}

var (
	xferFTPRun  = xferFTP
	xferFTPHome = func(ctx string) { tenantfs.HomeForFTP(ctx) }
)

func (r *xferRun) docroot(domain string) string {
	for _, d := range r.p.domains {
		if d.name == domain {
			return strings.TrimRight(d.docroot, "/")
		}
	}
	return ""
}

// finishMail keeps the messages where they are, only their owner and the panel's lists change
func (r *xferRun) finishMail() {
	from, to := r.p.from, r.p.to
	store := strings.TrimRight(xferStore(), "/")
	if !strings.HasPrefix(store, "/") {
		return
	}
	var moved []string
	for _, d := range r.p.domains {
		if a, err := tenantfs.OpenDir(from.home(), from.volume("mail_data")); err == nil {
			a.Remove(d.name)
			a.Close()
		}
		if conf.IsDir(store + "/" + d.name) {
			if b, err := tenantfs.OpenDir(to.home(), to.volume("mail_data")); err == nil {
				b.Symlink(store+"/"+d.name, d.name)
				b.Lchown(d.name, r.ids.toUID, r.ids.toGID)
				b.Close()
			}
			xferMountMove(from, to, store+"/"+d.name, "/backup/emails/"+d.name)
			moved = append(moved, d.name)
		}
	}
	if len(moved) > 0 && !xferOpencli(append([]string{"email-quotas"}, moved...)...).Quiet().OK() {
		r.warn("not all mailboxes got the new owner, see the log or run: opencli email-quotas %s", strings.Join(moved, " "))
	}
	if len(r.p.mail) > 0 {
		for _, d := range moved {
			if !xferOpencli("email-ratelimit", "--domain="+d).Quiet().OK() {
				r.warn("the hourly email limit of %s is still from the old plan", d)
			}
		}
	}
	// the panel reads aliases from its own copy
	aliases := func(a *xferAccount) string { return xferEtc + "/openpanel/core/users/" + a.name + "/aliases.yml" }
	var keep, move []string
	for _, l := range conf.Lines(aliases(from)) {
		f := strings.Fields(l)
		if len(f) > 1 {
			if _, d, ok := strings.Cut(strings.ToLower(f[1]), "@"); ok && r.p.moves(d) {
				move = append(move, l)
				continue
			}
		}
		keep = append(keep, l)
	}
	if len(move) > 0 {
		conf.WriteFileKeep(aliases(from), xferAppendLines("", keep), true)
		conf.WriteTmp(aliases(to), []byte(xferAppendLines(conf.Read(aliases(to)), move)), 0o644)
	}
	for _, a := range []*xferAccount{from, to} {
		xferOpencli("email-usage", a.name).Quiet().Run()
	}
}

func xferMoveMount(from, to *xferAccount, src, dest string) {
	if backups.MountRemove(from.ctx, dest) {
		backups.ServiceReload(from.name, from.ctx)
	}
	if backups.MountAdd(to.ctx, src, dest) {
		backups.ServiceReload(to.name, to.ctx)
	}
}

// transferUndo is for a transfer that was killed while the websites were paused
func transferUndo(domain string) int {
	file := xferRunning(domain)
	if !conf.IsFile(file) {
		file += ".failed"
	}
	st, ok := xferReadState(file)
	if !ok {
		fmt.Printf("Nothing to undo for %s.\n", domain)
		return 1
	}
	unlock, msg := cli.LockAccounts("domains-transfer", []string{st.From, st.To}, false)
	if msg != "" {
		fmt.Println("Error: " + msg)
		return 1
	}
	defer unlock()
	a, b := xferLoad(db.StoredName(st.From)), xferLoad(db.StoredName(st.To))
	if a == nil || b == nil {
		fmt.Println("Error: one of the accounts doesn't exist anymore.")
		return 1
	}
	return xferUndo(st, a, b, file)
}

func xferUndo(st xferState, a, b *xferAccount, file string) int {
	var moved []xferDomain
	for _, d := range b.domains {
		if slices.Contains(st.Domains, d.name) {
			moved = append(moved, d)
		}
	}
	if len(moved) > 0 {
		if err := xferSetOwner(moved, b, a); err != nil {
			fmt.Println("Error: the domain was not given back: " + err.Error())
			return 1
		}
	}
	for _, d := range st.Domains {
		b.dropVhost(d)
	}
	(&xferRun{}).reloadWeb(b)
	if !xferPutBack(st) {
		fmt.Println("Error: not everything could be put back, check Caddy and the containers of " + st.From + ".")
		return 1
	}
	os.Remove(file)
	fmt.Printf("%s is served by %s again. A copy of its files and databases can be left at %s: %s\n", st.Domain, st.From, st.To, strings.Join(st.Dirs, ", "))
	return 0
}

func transferDeleteSource(domain string, yes bool) int {
	st, ok := xferReadState(xferStateFile(domain))
	if !ok {
		fmt.Printf("Nothing is left from a transfer of %s.\n", domain)
		return 1
	}
	unlock, msg := cli.LockAccounts("domains-transfer", []string{st.From}, false)
	if msg != "" {
		fmt.Println("Error: " + msg)
		return 1
	}
	defer unlock()
	from := xferLoad(db.StoredName(st.From))
	if from == nil || from.ctx != st.FromCtx {
		os.Remove(xferStateFile(domain))
		fmt.Printf("The account %s doesn't exist anymore, nothing to delete.\n", st.From)
		return 0
	}
	if !yes && !xferConfirm("Permanently delete the old copy of "+domain+" at "+st.From+"?") {
		fmt.Println("Nothing was deleted. Use -y to delete without asking.")
		return 1
	}
	return xferDeleteSource(st, from)
}

// xferDeleteSource keeps everything a website of the old account uses by now
func xferDeleteSource(st xferState, from *xferAccount) int {
	failed := false
	for _, d := range from.domains {
		if slices.Contains(st.Domains, d.name) {
			fmt.Printf("Error: %s belongs to %s again, nothing was deleted.\n", d.name, from.name)
			return 1
		}
	}
	vol := from.volume("html_data")
	for _, dir := range st.Dirs {
		if i := slices.IndexFunc(from.domains, func(d xferDomain) bool { return xferUnder(d.docroot, dir) || xferUnder(dir, d.docroot) }); i >= 0 {
			fmt.Printf("Kept %s, %s uses it.\n", dir, from.domains[i].name)
			continue
		}
		rel := strings.TrimPrefix(dir, xferWebRoot+"/")
		root, err := tenantfs.OpenDir(vol, vol)
		if err == nil {
			err = root.RemoveAll(rel)
			root.Close()
		}
		if err != nil {
			fmt.Printf("Error: %s was not deleted: %v\n", dir, err)
			failed = true
			continue
		}
		fmt.Println("Deleted " + dir)
	}
	used := map[string]bool{}
	for _, dir := range from.siteDirs(from.domains) {
		if d, _ := from.findDatabase(dir); d != nil {
			used[d.name] = true
		}
	}
	for name, user := range st.Databases {
		if used[name] {
			fmt.Printf("Kept the database %s, another website uses it.\n", name)
			continue
		}
		if !xferDBNameRe.MatchString(name) || !xferDBNameRe.MatchString(user) {
			continue
		}
		grant := strings.NewReplacer("_", `\_`, "%", `\%`).Replace(name)
		_, err := xferSQL(from, "DROP DATABASE IF EXISTS `"+name+"`")
		if err != nil {
			fmt.Printf("Error: the database %s was not deleted: %v\n", name, err)
			failed = true
			continue
		}
		fmt.Println("Deleted the database " + name)
		// a user of another database stays, and so does one with rights on the whole server
		out, err := xferSQL(from, "SELECT (SELECT COUNT(*) FROM mysql.db WHERE user = "+xferQuote(user)+" AND db NOT IN ("+xferQuote(name)+", "+xferQuote(grant)+")) + (SELECT COUNT(*) FROM information_schema.user_privileges WHERE grantee LIKE "+xferQuote("'"+user+"'@%")+" AND privilege_type <> 'USAGE')")
		if err == nil && out == "0" {
			if hosts, err := xferSQL(from, "SELECT host FROM mysql.user WHERE user = "+xferQuote(user)); err == nil {
				for _, h := range strings.Fields(hosts) {
					xferSQL(from, "DROP USER IF EXISTS "+xferQuote(user)+"@"+xferQuote(h))
				}
			}
		}
	}
	if failed {
		return 1
	}
	os.Remove(xferStateFile(st.Domain))
	return 0
}

// xferHolder accepts the domain's connections while it moves and lets them go on at the new account, so visitors wait instead of getting an error
type xferHolder struct {
	l     [2]net.Listener // http and https
	to    [2]string
	ready chan struct{}
	once  sync.Once
	conns sync.WaitGroup
}

func newXferHolder() (*xferHolder, error) {
	h := &xferHolder{ready: make(chan struct{})}
	for i := range h.l {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			h.close()
			return nil, err
		}
		h.l[i] = l
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				h.conns.Add(1)
				go func() {
					defer h.conns.Done()
					h.serve(c, i)
				}()
			}
		}()
	}
	return h, nil
}

func (h *xferHolder) port(i int) string { return strconv.Itoa(h.l[i].Addr().(*net.TCPAddr).Port) }

func (h *xferHolder) serve(c net.Conn, i int) {
	defer c.Close()
	<-h.ready
	up, err := net.DialTimeout("tcp", "127.0.0.1:"+h.to[i], 15*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	pipe := func(a, b net.Conn) {
		io.Copy(a, b)
		if t, ok := a.(*net.TCPConn); ok {
			t.CloseWrite()
		}
		done <- struct{}{}
	}
	go pipe(up, c)
	go pipe(c, up)
	<-done
	<-done
}

func (h *xferHolder) release(http, https string) {
	h.once.Do(func() {
		h.to = [2]string{http, https}
		close(h.ready)
	})
}

// close takes no new connections and gives the ones it has a while to finish
func (h *xferHolder) close() {
	for _, l := range h.l {
		if l != nil {
			l.Close()
		}
	}
	done := make(chan struct{})
	go func() { h.conns.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Minute):
	}
}
