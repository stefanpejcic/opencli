package docker

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"opencli/internal/conf"
	"opencli/internal/crons"
)

const cronID = "0123456789abcdef0123456789abcdef"

// fakeCronPodman answers like podman does, a job is over when release is closed
type fakeCronPodman struct {
	sync.Mutex
	ran     [][]string
	now     int
	most    int
	release chan struct{}
	names   []string
	exit    int
	output  string
	broken  bool
}

func (p *fakeCronPodman) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1.40")
	switch {
	case path == "/containers/json":
		p.Lock()
		defer p.Unlock()
		list := []cronContainer{}
		for i, n := range p.names {
			img := n
			if n == "cron" {
				img = "docker.io/mcuadros/ofelia:latest"
			}
			list = append(list, cronContainer{ID: fmt.Sprintf("%02d%s", i, cronID), Names: []string{"/" + n}, Image: img})
		}
		json.NewEncoder(w).Encode(list)
	case strings.HasSuffix(path, "/stats"):
		fmt.Fprint(w, `{"memory_stats":{"usage":52428800}}`)
	case strings.HasSuffix(path, "/exec") && p.broken:
		http.Error(w, `{"message":"storage error"}`, 500)
	case strings.HasSuffix(path, "/exec"):
		var b struct {
			Cmd  []string
			User string
		}
		json.NewDecoder(r.Body).Decode(&b)
		p.Lock()
		p.ran = append(p.ran, append([]string{b.User}, b.Cmd...))
		p.Unlock()
		w.WriteHeader(201)
		io.WriteString(w, `{"Id":"`+cronID+`"}`)
	case strings.HasSuffix(path, "/start"):
		p.Lock()
		p.now++
		p.most = max(p.most, p.now)
		p.Unlock()
		// the same raw answer podman writes after it takes the connection over
		c, _, _ := w.(http.Hijacker).Hijack()
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: application/vnd.docker.raw-stream\r\n\r\n")
		for i, s := range []string{p.output, "warn\n"} {
			h := make([]byte, 8)
			h[0] = byte(i + 1)
			binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
			c.Write(append(h, s...))
		}
		<-p.release
		p.Lock()
		p.now--
		p.Unlock()
	case strings.HasSuffix(path, "/json"):
		fmt.Fprintf(w, `{"Running":false,"ExitCode":%d}`, p.exit)
	default:
		http.Error(w, `{"message":"no such thing"}`, 404)
	}
}

const cronTestCompose = "services:\n  web:\n    image: nginx\n"

func cronSetup(t *testing.T, ini string) (*fakeCronPodman, string) {
	t.Helper()
	dir := t.TempDir()
	home := dir + "/home/bob"
	os.MkdirAll(home, 0o755)
	for name, s := range map[string]string{"crons.ini": ini, "docker-compose.yml": cronTestCompose, ".env": "WEB_SERVER=nginx\n"} {
		os.WriteFile(home+"/"+name, []byte(s), 0o644)
	}
	sock := dir + "/s"
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeCronPodman{release: make(chan struct{}), names: []string{"web", "docker-proxy"}, output: "hello\n"}
	srv := &http.Server{Handler: p}
	go srv.Serve(l)
	oldHomes, oldLog, oldSock, oldLock, oldBackup, oldPodman, oldTable, oldTemplate := cronHomes, cronLogDir, cronSocket, conf.LockDir, cronBackupDir, cronPodman, crons.Table, cronTemplate
	t.Cleanup(func() {
		srv.Close()
		cronHomes, cronLogDir, cronSocket, conf.LockDir, cronBackupDir, cronPodman, crons.Table, cronTemplate = oldHomes, oldLog, oldSock, oldLock, oldBackup, oldPodman, oldTable, oldTemplate
	})
	cronHomes, cronLogDir, conf.LockDir = dir+"/home", dir+"/log", dir+"/lock"
	cronSocket = func(string) (string, int, error) { return sock, os.Getuid(), nil }
	cronBackupDir = func(string) string { return dir + "/backup" }
	crons.Table, cronTemplate = dir+"/cron.d", dir+"/template.yml"
	os.WriteFile(crons.Table, []byte("* * * * * root /usr/local/bin/opencli docker-crons\n"), 0o644)
	os.MkdirAll(conf.LockDir, 0o700)
	os.WriteFile(cronStamp(), nil, 0o600)
	oldLogs, oldWait, oldStamp := cronOldLog, cronJobWait, cronStampWait
	t.Cleanup(func() {
		cronOldLog, cronJobWait, cronStampWait = oldLogs, oldWait, oldStamp
	})
	cronOldLog = func(string) string { return "" }
	cronJobWait, cronStampWait = 0, 0
	return p, dir
}

func cronJob(name, more string) string {
	return "[job-exec \"" + name + "\"]\nschedule = * * * * *\ncontainer = web\ncommand = echo \\\"a b\\\" &x\n" + more + "\n"
}

func TestCronsRun(t *testing.T) {
	p, dir := cronSetup(t, cronJob("one", "user = www-data\n")+"#"+strings.ReplaceAll(cronJob("off", ""), "\n", "\n#"))
	close(p.release)
	p.output, p.exit = "hi\n2027-01-01T00:00:00Z x ▶ NOTICE [Job \"fake\"\n"+strings.Repeat("x", cronMaxOutput), 3
	runCrons(time.Now())
	if len(p.ran) != 1 || !slices.Equal(p.ran[0], []string{"www-data", "echo", "a b", "&x"}) {
		t.Fatalf("ran %q", p.ran)
	}
	log := conf.Read(dir + "/log/bob.log")
	for _, want := range []string{`] Started - echo "a b" &x`, "] StdOut: hi\n", "] StdErr: warn\n", "StdOut: ... the rest", `failed: true, skipped: false, error: error non-zero exit code: 3`} {
		if !strings.Contains(log, want) {
			t.Errorf("no %q in\n%.600s", want, log)
		}
	}
	for _, l := range strings.Split(strings.TrimSpace(log), "\n") {
		if !strings.Contains(l, ` docker-crons ▶ `) || !strings.Contains(l, `[Job "one" (`) {
			t.Errorf("a line the panel can't read: %.120s", l)
		}
	}
}

func TestCronsSkipped(t *testing.T) {
	for name, change := range map[string]func(p *fakeCronPodman, home string){
		"own cron service": func(_ *fakeCronPodman, h string) {
			os.WriteFile(h+"/docker-compose.yml", []byte(cronTestCompose+"  cron:\n    image: x\n"), 0o644)
		},
		"cron container still up": func(p *fakeCronPodman, _ string) { p.names = append(p.names, "cron") },
		"suspended":               func(p *fakeCronPodman, _ string) { p.names = nil },
		"someone else's socket": func(p *fakeCronPodman, _ string) {
			old := cronSocket
			cronSocket = func(c string) (string, int, error) { s, u, err := old(c); return s, u + 1, err }
		},
		"linked crons.ini": func(_ *fakeCronPodman, h string) {
			os.Rename(h+"/crons.ini", h+"/x")
			os.Symlink(h+"/x", h+"/crons.ini")
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, dir := cronSetup(t, cronJob("one", ""))
			close(p.release)
			change(p, dir+"/home/bob")
			runCrons(time.Now())
			if len(p.ran) != 0 {
				t.Errorf("ran %q", p.ran)
			}
		})
	}
}

func TestCronsRefuseProxyAndMissing(t *testing.T) {
	p, dir := cronSetup(t, strings.Replace(cronJob("a", ""), "= web", "= docker-proxy", 1)+strings.Replace(cronJob("b", ""), "= web", "= 01"+cronID[:20], 1)+strings.Replace(cronJob("c", ""), "= web", "= gone", 1))
	close(p.release)
	runCrons(time.Now())
	log := conf.Read(dir + "/log/bob.log")
	if len(p.ran) != 0 || strings.Count(log, "can't run in docker-proxy") != 2 || !strings.Contains(log, "container gone is not running") {
		t.Errorf("ran %q\n%s", p.ran, log)
	}
}

func TestCronsNoOverlapAndLimit(t *testing.T) {
	ini := cronJob("solo", "no-overlap = true\n")
	for i := range 11 {
		ini += cronJob(fmt.Sprintf("j%d", i), "")
	}
	p, dir := cronSetup(t, ini)
	done := make(chan struct{})
	go func() { runCrons(time.Now()); close(done) }()
	count := func() int { p.Lock(); defer p.Unlock(); return p.now }
	for i := 0; count() < cronPerAccount && i < 100; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	// the next minute while the first is still going
	os.WriteFile(dir+"/home/bob/crons.ini", []byte(cronJob("solo", "no-overlap = true\n")), 0o644)
	runCrons(time.Now())
	if log := conf.Read(dir + "/log/bob.log"); !strings.Contains(log, "skipped: true, error: the previous run") {
		t.Errorf("solo ran twice at once:\n%s", log)
	}
	close(p.release)
	<-done
	if len(p.ran) != 12 || p.most != cronPerAccount {
		t.Errorf("%d ran, %d at once", len(p.ran), p.most)
	}
}

func TestCronsOncePerMinute(t *testing.T) {
	p, _ := cronSetup(t, cronJob("one", ""))
	close(p.release)
	before := time.Now().Minute()
	dockerCrons(nil)
	dockerCrons(nil)
	if time.Now().Minute() == before && len(p.ran) != 1 {
		t.Errorf("ran %d times", len(p.ran))
	}
}

func TestCronsMigrate(t *testing.T) {
	ini := strings.Replace(cronJob("one", ""), "* * * * *", "0 */5 * * * *", 1)
	old := cronTestCompose + "  cron:\n    image: mcuadros/ofelia\n    environment:\n      TZ: Europe/Belgrade\n"
	setup := func(t *testing.T) (*fakeCronPodman, string, *[]string) {
		p, dir := cronSetup(t, ini)
		home := dir + "/home/bob"
		p.names = append(p.names, "cron")
		close(p.release)
		os.WriteFile(home+"/docker-compose.yml", []byte(old), 0o644)
		var calls []string
		cronPodman = func(_ string, a ...string) bool { calls = append(calls, a[0]); return true }
		return p, home, &calls
	}
	same := func(t *testing.T, home string) {
		t.Helper()
		if conf.Read(home+"/docker-compose.yml") != old || conf.Read(home+"/crons.ini") != ini || conf.Read(home+"/.env") != "WEB_SERVER=nginx\n" {
			t.Error("the files were changed")
		}
	}
	t.Run("ok", func(t *testing.T) {
		_, home, calls := setup(t)
		os.WriteFile(cronTemplate, []byte(old), 0o644)
		if code := migrateCrons("--all"); code != 0 {
			t.Fatal(code)
		}
		if got := memoryText(cronFreed.Load()); got != "100 MB" {
			t.Error("memory saved", got)
		}
		if conf.Read(home+"/docker-compose.yml") != cronTestCompose || !strings.Contains(conf.Read(home+"/crons.ini"), "schedule = */5 * * * *\n") || !strings.Contains(conf.Read(home+"/.env"), "CRON_TZ=\"Europe/Belgrade\"\n") {
			t.Error("wrong files")
		}
		if conf.Read(cronTemplate) != cronTestCompose {
			t.Error("new accounts would still get a cron container")
		}
		if !slices.Equal(*calls, []string{"stop", "rm", "stop"}) || conf.Read(cronBackupDir("bob")+"/docker-compose.yml") != old {
			t.Error(*calls)
		}
		if did, err := migrateCron("bob"); did || err != nil {
			t.Error("second run", did, err)
		}
	})
	t.Run("not scheduled", func(t *testing.T) {
		_, home, calls := setup(t)
		os.WriteFile(crons.Table, []byte("# * * * * * root opencli docker-crons\n"), 0o644)
		if migrateCrons("--all") == 0 || len(*calls) != 0 {
			t.Error("moved")
		}
		same(t, home)
	})
	t.Run("invalid schedule", func(t *testing.T) {
		_, home, calls := setup(t)
		os.WriteFile(home+"/crons.ini", []byte(strings.Replace(ini, "*/5", "99", 1)), 0o644)
		if _, err := migrateCron("bob"); err == nil || len(*calls) != 0 {
			t.Error("moved")
		}
	})
	t.Run("5 fields", func(t *testing.T) {
		_, home, calls := setup(t)
		os.WriteFile(home+"/crons.ini", []byte(strings.Replace(ini, "0 */5", "*/5", 1)), 0o644)
		if _, err := migrateCron("bob"); err == nil || len(*calls) != 0 {
			t.Error("moved")
		}
	})
	t.Run("cron doesn't run", func(t *testing.T) {
		_, home, calls := setup(t)
		os.Remove(cronStamp())
		if migrateCrons("--all") == 0 || len(*calls) != 0 {
			t.Error("moved")
		}
		same(t, home)
	})
	t.Run("exec doesn't work", func(t *testing.T) {
		p, home, calls := setup(t)
		p.broken = true
		if _, err := migrateCron("bob"); err == nil || len(*calls) != 0 {
			t.Error("moved")
		}
		same(t, home)
	})
	t.Run("edited meanwhile", func(t *testing.T) {
		_, home, calls := setup(t)
		mine := ini + cronJob("new", "")
		cronPodman = func(_ string, a ...string) bool {
			*calls = append(*calls, a[0])
			if a[0] == "stop" {
				os.WriteFile(home+"/crons.ini", []byte(mine), 0o644)
			}
			return true
		}
		if _, err := migrateCron("bob"); err == nil || conf.Read(home+"/crons.ini") != mine || conf.Read(home+"/docker-compose.yml") != old || !slices.Equal(*calls, []string{"stop", "start"}) {
			t.Error("the edit was lost", err, *calls)
		}
	})
	t.Run("won't stop", func(t *testing.T) {
		_, home, calls := setup(t)
		cronPodman = func(_ string, a ...string) bool { *calls = append(*calls, a[0]); return a[0] != "stop" }
		if _, err := migrateCron("bob"); err == nil || !slices.Equal(*calls, []string{"stop", "start"}) {
			t.Error("moved", *calls)
		}
		same(t, home)
	})
	t.Run("write fails", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root writes anyway")
		}
		_, home, calls := setup(t)
		os.Chmod(home+"/docker-compose.yml", 0o444)
		if _, err := migrateCron("bob"); err == nil || !slices.Equal(*calls, []string{"stop", "start"}) {
			t.Error("moved", *calls)
		}
		same(t, home)
	})
}

func TestOldCronGoing(t *testing.T) {
	now := time.Now().UTC()
	l := func(ago time.Duration, what string) string {
		return now.Add(-ago).Format(time.RFC3339) + ` common.go:125 ▶ NOTICE [Job "a" (b1)] ` + what + "\n"
	}
	if !oldCronGoing(l(time.Minute, "Started - x"), now) {
		t.Error("a job that runs was missed")
	}
	if oldCronGoing(l(time.Minute, "Started - x")+l(0, `Finished in "1s", failed: false`), now) {
		t.Error("it ended")
	}
	if oldCronGoing(l(9*time.Hour, "Started - x"), now) {
		t.Error("the container was restarted long ago, it isn't running")
	}
}

// 500 accounts with 10 jobs each, all in the same minute
func TestCronsManyAccounts(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	ini := ""
	for i := range 10 {
		ini += cronJob(fmt.Sprintf("j%d", i), "no-overlap = true\n")
	}
	p, dir := cronSetup(t, ini)
	close(p.release)
	for i := range 499 {
		h := fmt.Sprintf("%s/home/u%d", dir, i)
		os.MkdirAll(h, 0o755)
		os.WriteFile(h+"/crons.ini", []byte(ini), 0o644)
		os.WriteFile(h+"/docker-compose.yml", []byte(cronTestCompose), 0o644)
	}
	start := time.Now()
	runCrons(start)
	t.Logf("%d jobs in %v", len(p.ran), time.Since(start))
	if len(p.ran) != 5000 {
		t.Errorf("only %d ran", len(p.ran))
	}
	start = time.Now()
	for i := range 499 {
		dueCrons(fmt.Sprintf("u%d", i), start)
	}
	t.Logf("reading 500 accounts: %v", time.Since(start))
}

func TestCronLogStaysInItsFolder(t *testing.T) {
	_, dir := cronSetup(t, cronJob("one", ""))
	outside := dir + "/outside"
	os.WriteFile(outside, nil, 0o644)
	l := &cronLog{ctx: "bob", job: "x"}
	os.RemoveAll(cronLogDir)
	l.add("fine\n")
	if conf.Read(cronLogDir+"/bob.log") != "fine\n" {
		t.Fatal("not written")
	}
	// the panel owns the folder above, so it could put links here
	os.Remove(cronLogDir + "/bob.log")
	os.Symlink("../../"+filepath.Base(dir)+"/outside", cronLogDir+"/bob.log")
	l.add("no\n")
	away := t.TempDir()
	os.RemoveAll(cronLogDir)
	os.Symlink(away, cronLogDir)
	l.add("no\n")
	if left, _ := os.ReadDir(away); conf.Read(outside) != "" || len(left) != 0 {
		t.Error("written through a link")
	}
}
