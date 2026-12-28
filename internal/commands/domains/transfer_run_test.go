// ##############################################################################
// Script Name: internal/commands/domains/transfer_run_test.go
// Description: Tests for domains-transfer, with real MariaDB servers when there is one here.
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
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"opencli/internal/sh"
)

// xferLab is two accounts whose podman, webservers and proxy are replaced, their databases are real servers
type xferLab struct {
	t        *testing.T
	dir      string
	ana, bob *xferAccount
	front    string // the server's Caddy
	mu       sync.Mutex
	up       map[string]bool // ctx/container
	owner    map[string]string
	ran      []string
	broken   map[string]int // account -> status its webserver answers with
}

func (l *xferLab) sql(a *xferAccount, q string) string {
	l.t.Helper()
	out, err := xferSQL(a, q)
	if err != nil {
		l.t.Fatal(err)
	}
	return out
}

func xferFreePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
}

func newXferLab(t *testing.T) *xferLab {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	for _, c := range []string{"mariadbd", "mariadb-install-db", "mariadb-dump"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skip("needs " + c)
		}
	}
	ana, bob, dir := xferFixture(t)
	ana.id, bob.id = "1", "2"
	l := &xferLab{t: t, dir: dir, ana: ana, bob: bob, up: map[string]bool{}, owner: map[string]string{"1": "1", "2": "1", "3": "1"}, broken: map[string]int{}}
	restart, varnish := xferWebRestart, xferVarnish
	saved := []any{xferPodman, xferCompose, xferWebReload, xferCaddy, xferOLS, xferForgetOLS, xferOpencli, xferMountMove, xferSetOwner, xferDropCache, xferCheckTries, xferDrain, xferLogDir, xferIDDir, xferFTPRun, xferFTPHome}
	t.Cleanup(func() {
		xferPodman, xferCompose = saved[0].(func(string, ...string) *sh.Cmd), saved[1].(func(string, ...string) *sh.Cmd)
		xferWebReload, xferCaddy = saved[2].(func(string, string, ...string) bool), saved[3].(func() bool)
		xferOLS, xferForgetOLS = saved[4].(func(string) bool), saved[5].(func(string, string) error)
		xferOpencli, xferMountMove = saved[6].(func(...string) *sh.Cmd), saved[7].(func(*xferAccount, *xferAccount, string, string))
		xferWebRestart, xferVarnish = restart, varnish
		xferSetOwner, xferDropCache = saved[8].(func([]xferDomain, *xferAccount, *xferAccount) error), saved[9].(func(*xferAccount))
		xferCheckTries, xferDrain, xferLogDir, xferIDDir = saved[10].(int), saved[11].(time.Duration), saved[12].(string), saved[13].(string)
		xferFTPRun, xferFTPHome = saved[14].(func(...string) *sh.Cmd), saved[15].(func(string))
	})
	xferCheckTries, xferDrain, xferLogDir, xferIDDir = 2, 50*time.Millisecond, dir+"/log", dir+"/etc"
	xferWrite(t, map[string]string{dir + "/etc/subuid": "ana:100000:65536\nbob:200000:65536\n", dir + "/etc/subgid": "ana:100000:65536\nbob:200000:65536\n",
		dir + "/etc/nginx/vhosts/1.1/docker_apache_domain.conf": "ServerName <DOMAIN_NAME>\nDocumentRoot <DOCUMENT_ROOT>\nproxy:fcgi://php-fpm-<PHP>:9000\n"})

	fails := func(name string) bool {
		_, err := os.Stat(dir + "/fail." + name)
		return err == nil
	}
	for i, a := range []*xferAccount{ana, bob} {
		h, hs, sqlPort := xferFreePort(t), xferFreePort(t), xferFreePort(t)
		data := a.volume("mysql_data")
		os.RemoveAll(data)
		os.MkdirAll(data, 0o755)
		for _, v := range []string{"html_data", "webserver_data", "mail_data"} {
			os.MkdirAll(a.volume(v), 0o755)
		}
		if out, err := exec.Command("mariadb-install-db", "--no-defaults", "--user=root", "--datadir="+data, "--skip-test-db", "--auth-root-authentication-method=normal").CombinedOutput(); err != nil {
			t.Skipf("mariadb-install-db: %v %s", err, out)
		}
		sock := fmt.Sprintf("/tmp/xfer-%d-%d.sock", os.Getpid(), i)
		srv := exec.Command("mariadbd", "--no-defaults", "--user=root", "--datadir="+data, "--socket="+sock, "--port="+sqlPort, "--bind-address=127.0.0.1", "--pid-file="+dir+"/"+a.ctx+".pid", "--innodb-buffer-pool-size=16M", "--innodb-use-native-aio=0")
		var msg strings.Builder
		srv.Stderr = &msg
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if t.Failed() && strings.Contains(msg.String(), "[ERROR]") {
				t.Log(msg.String())
			}
		})
		t.Cleanup(func() { srv.Process.Signal(syscall.SIGTERM); srv.Wait(); os.Remove(sock) })
		xferWrite(t, map[string]string{
			dir + "/my/" + a.ctx + "/.my.cnf": "[client]\nsocket=" + sock + "\nport=" + sqlPort + "\nuser=root\n",
			a.home() + "/.env":                "WEB_SERVER=\"apache\"\nMYSQL_TYPE=mariadb\nHTTP_PORT=\"127.0.0.1:" + h + ":80\"\nHTTPS_PORT=\"127.0.0.1:" + hs + ":443\"\nPHP_FPM_LISTEN=" + []string{"port", "socket"}[i] + "\n",
		})
		// the account's webserver, a website with a database answers only when it can log in with its own settings
		ln, err := net.Listen("tcp", "127.0.0.1:"+h)
		if err != nil {
			t.Fatal(err)
		}
		web := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			l.mu.Lock()
			code := l.broken[a.ctx]
			l.mu.Unlock()
			if code != 0 {
				w.WriteHeader(code)
				return
			}
			vhost, err := os.ReadFile(a.volume("webserver_data") + "/" + r.Host + ".conf")
			if err != nil {
				w.WriteHeader(421)
				return
			}
			if m := regexp.MustCompile(`http://(node_app):`).FindStringSubmatch(string(vhost)); m != nil {
				if !l.isUp(a.ctx, m[1]) {
					w.WriteHeader(502)
				}
				fmt.Fprint(w, a.name+" app")
				return
			}
			d, _ := a.findDatabase(xferWebRoot + "/" + r.Host)
			if d == nil {
				w.WriteHeader(500)
				return
			}
			c := exec.Command("mariadb", "--default-character-set=utf8mb4", "-u"+d.user, "-N", "-B", "-e", "SELECT v FROM t WHERE id = 1", d.name)
			c.Env = append(os.Environ(), "HOME="+dir+"/my/"+a.ctx, "MYSQL_PWD="+d.pass)
			out, err := c.Output()
			if err != nil {
				w.WriteHeader(500)
			}
			fmt.Fprint(w, a.name+" "+strings.TrimSpace(string(out)))
		})}
		go web.Serve(ln)
		t.Cleanup(func() { web.Close() })
	}
	for i := 0; i < 200; i++ {
		if exec.Command("env", "HOME="+dir+"/my/ana", "mariadb-admin", "ping").Run() == nil && exec.Command("env", "HOME="+dir+"/my/bob", "mariadb-admin", "ping").Run() == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	xferPodman = func(ctx string, args ...string) *sh.Cmd {
		l.note("podman " + ctx + " " + strings.Join(args[:min(len(args), 4)], " "))
		switch args[0] {
		case "exec":
			args = args[1:]
			if args[0] == "-i" {
				args = args[1:]
			}
			if strings.Contains(args[3], "mariadb-dump") && fails("dump") {
				// a dump that is cut off
				return sh.C("sh", "-c", "echo 'CREATE TABLE half (id int);'")
			}
			return sh.C(args[1], args[2:]...).Env("HOME=" + dir + "/my/" + ctx)
		case "inspect":
			return sh.C("echo", fmt.Sprint(l.isUp(ctx, args[len(args)-1])))
		case "start", "restart":
			for _, c := range args[1:] {
				l.set(ctx, c, true)
			}
		case "stop":
			for _, c := range args[3:] {
				l.set(ctx, c, false)
			}
		case "rm":
			l.set(ctx, args[2], false)
		}
		return sh.C("true")
	}
	xferCompose = func(ctx string, args ...string) *sh.Cmd {
		l.note("compose " + ctx + " " + strings.Join(args, " "))
		if args[0] == "up" {
			for _, c := range args[3:] {
				if fails("up." + c) {
					return sh.C("false")
				}
				l.set(ctx, c, true)
			}
		}
		return sh.C("true")
	}
	xferWebReload = func(ctx, ws string, _ ...string) bool { return !(ctx == "bob" && fails("web")) }
	xferOLS, xferForgetOLS = func(string) bool { return !fails("ols") }, func(string, string) error { return nil }
	xferVarnish = func(ctx string) { l.note("varnish " + ctx) }
	xferWebRestart = func(ctx, ws string) bool { l.note("restart " + ctx + " " + ws); return !fails("ols") }
	xferCaddy = func() bool {
		b, _ := os.ReadFile(xferCaddyFile("example.com"))
		h, _ := bob.ports()
		return !(fails("caddy") && strings.Contains(string(b), "127.0.0.1:"+h))
	}
	xferOpencli = func(args ...string) *sh.Cmd { l.note("opencli " + strings.Join(args, " ")); return sh.C("true") }
	xferMountMove = func(a, b *xferAccount, src, dest string) { l.note("mount " + a.name + " " + b.name + " " + dest) }
	xferFTPRun = func(args ...string) *sh.Cmd { l.note("ftp " + strings.Join(args, " ")); return sh.C("true") }
	xferFTPHome = func(string) {}
	xferDropCache = func(*xferAccount) {}
	xferSetOwner = func(ds []xferDomain, a, b *xferAccount) error {
		if fails("owner") && b == bob {
			return errors.New("database is gone")
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, d := range ds {
			l.owner[d.id] = b.id
		}
		return nil
	}
	for _, c := range []string{"apache", "php-fpm-8.4", "mariadb"} {
		l.set("ana", c, true)
		l.set("bob", c, c == "mariadb")
	}
	l.set("ana", "node_app", true)
	l.set("ana", "cron", true)

	h, hs := ana.ports()
	for _, d := range []string{"example.com", "app.example.com", "other.com"} {
		xferWrite(t, map[string]string{xferCaddyFile(d): "http://" + d + " {\n    # ip-blocker\n    import " + ana.denyFile() + "\n  reverse_proxy http://127.0.0.1:" + h + " {\n  }\n}\nhttps://" + d + " {\n  redir /old /new\n  SecRuleEngine On\n  SecRuleRemoveById 42\n  reverse_proxy https://127.0.0.1:" + hs + "\n}\n"})
	}
	// Caddy: a request goes where the file says right then
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := os.ReadFile(xferCaddyFile(r.Host))
		m := regexp.MustCompile(`reverse_proxy http://127\.0\.0\.1:([0-9]+)`).FindSubmatch(b)
		if m == nil {
			w.WriteHeader(599)
			return
		}
		req, _ := http.NewRequest("GET", "http://127.0.0.1:"+string(m[1])+"/", nil)
		req.Host = r.Host
		res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer res.Body.Close()
		w.WriteHeader(res.StatusCode)
		io.Copy(w, res.Body)
	}))
	t.Cleanup(front.Close)
	l.front = front.URL

	l.sql(ana, "CREATE DATABASE ana_wp CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci; CREATE DATABASE ana_other; CREATE USER 'ana_u'@'%' IDENTIFIED BY 'it\\'s \"p$1\" \\\\ x'; GRANT ALL ON `ana_wp`.* TO 'ana_u'@'%';"+
		"CREATE USER 'ana_o'@'%' IDENTIFIED BY 'o'; GRANT ALL ON ana_other.* TO 'ana_o'@'%';"+
		"CREATE TABLE ana_other.t (id int primary key, v varchar(50)); INSERT INTO ana_other.t VALUES (1, 'stays');"+
		"CREATE TABLE ana_wp.t (id int primary key auto_increment, v varchar(50), b blob); INSERT INTO ana_wp.t VALUES (1, 'čačak 😀', x'00ff27'); CREATE TABLE ana_wp.gone (id int);"+
		"USE ana_wp; CREATE DEFINER='ana_u'@'%' VIEW w AS SELECT v FROM t; CREATE TRIGGER tr BEFORE INSERT ON t FOR EACH ROW SET NEW.v = TRIM(NEW.v)")
	os.MkdirAll(dir+"/etc/openpanel", 0o755)
	html := ana.volume("html_data")
	os.Chown(ana.home(), 1001, 1001)
	os.Chown(bob.home(), 1002, 1002)
	os.Chown(html+"/example.com", 1001, 1001)
	os.Chown(html+"/example.com/wp-config.php", 1001, 1001)
	xferWrite(t, map[string]string{html + "/example.com/up/a.jpg": "jpg", html + "/example.com/up/deep/b": "b", dir + "/outside/secret": "s"})
	os.Chown(html+"/example.com/up/a.jpg", 100032, 100032)
	os.Chmod(html+"/example.com/up", 0o2775|os.ModeSetgid)
	os.Symlink(dir+"/outside", html+"/example.com/link")
	syscall.Mkfifo(html+"/example.com/pipe", 0o600)
	return l
}

func (l *xferLab) note(s string) { l.mu.Lock(); l.ran = append(l.ran, s); l.mu.Unlock() }
func (l *xferLab) isUp(ctx, c string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.up[ctx+"/"+c]
}
func (l *xferLab) set(ctx, c string, on bool) { l.mu.Lock(); l.up[ctx+"/"+c] = on; l.mu.Unlock() }

func (l *xferLab) did(want string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Contains(strings.Join(l.ran, "\n")+"\n", want+"\n")
}

func (l *xferLab) get(host string) string {
	req, _ := http.NewRequest("GET", l.front, nil)
	req.Host = host
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err.Error()
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return fmt.Sprintf("%d %s", res.StatusCode, b)
}

// snapshot is every file but the database servers' own, with owner and mode
func (l *xferLab) snapshot() string {
	var out []string
	filepath.WalkDir(l.dir, func(p string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(l.dir, p)
		if err != nil || strings.HasSuffix(rel, "mysql_data/_data") || rel == "log" || rel == "my" {
			return fs.SkipDir
		}
		if strings.HasPrefix(rel, "fail.") || strings.HasSuffix(rel, ".pid") || strings.HasSuffix(rel, "domain-transfers") {
			return nil
		}
		st, _ := os.Lstat(p)
		s := st.Sys().(*syscall.Stat_t)
		line := fmt.Sprintf("%s %v %d:%d", rel, st.Mode(), s.Uid, s.Gid)
		if st.Mode().IsRegular() {
			b, _ := os.ReadFile(p)
			line += fmt.Sprintf(" %x", sha256.Sum256(b))
		}
		out = append(out, line)
		return nil
	})
	l.mu.Lock()
	for k, v := range l.up {
		if v && (strings.HasPrefix(k, "ana/") || strings.HasSuffix(k, "node_app")) {
			out = append(out, fmt.Sprint("up ", k, " ", v))
		}
	}
	out = append(out, fmt.Sprint(l.owner))
	l.mu.Unlock()
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func (l *xferLab) dbs(a *xferAccount) string {
	return l.sql(a, "SELECT schema_name FROM information_schema.schemata ORDER BY 1; SELECT user, host FROM mysql.user ORDER BY 1, 2")
}

func xferDiff(a, b string) string {
	in := func(s, l string) bool { return strings.Contains("\n"+s+"\n", "\n"+l+"\n") }
	var out []string
	for _, l := range strings.Split(a, "\n") {
		if !in(b, l) {
			out = append(out, "- "+l)
		}
	}
	for _, l := range strings.Split(b, "\n") {
		if !in(a, l) {
			out = append(out, "+ "+l)
		}
	}
	return strings.Join(out, "\n")
}

func TestTransferMovesEverything(t *testing.T) {
	l := newXferLab(t)
	if got := l.get("example.com"); got != "200 ana čačak 😀" {
		t.Fatalf("the lab doesn't work: %s", got)
	}
	xferWrite(t, map[string]string{l.bob.home() + "/.env": l.bob.read(".env") + "PROXY_HTTP_PORT=\"127.0.0.1:1:80\"\n",
		l.bob.home() + "/docker-compose.yml": strings.Replace(l.bob.read("docker-compose.yml"), "services:\n", "services:\n  varnish:\n    image: v\n", 1)})
	p := planTransfer("example.com", l.ana, l.bob, false)
	if len(p.blockers) > 0 {
		t.Fatalf("%q", p.blockers)
	}
	// visitors all the time, none of them may get an error
	var stop atomic.Bool
	var wg sync.WaitGroup
	seen := map[string]int{}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				for _, h := range []string{"example.com", "app.example.com", "other.com"} {
					s := l.get(h)
					l.mu.Lock()
					seen[h+" "+s]++
					l.mu.Unlock()
				}
			}
		}()
	}
	// written while the first copy is done already
	realSleep := xferWebReload
	html := l.ana.volume("html_data") + "/example.com"
	compose := xferCompose
	var once sync.Once
	xferCompose = func(ctx string, args ...string) *sh.Cmd {
		if args[0] == "pull" {
			once.Do(func() {
				l.sql(l.ana, "INSERT INTO ana_wp.t (v) VALUES (' late '); DROP TABLE ana_wp.gone")
				os.WriteFile(html+"/up/late.txt", []byte("late"), 0o644)
				os.Remove(html + "/up/deep/b")
				os.WriteFile(html+"/up/a.jpg", []byte("new"), 0o644)
			})
		}
		return compose(ctx, args...)
	}
	r := &xferRun{p: p}
	code := r.transfer()
	xferWebReload = realSleep
	time.Sleep(200 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if !l.isUp("bob", "varnish") || !l.did("varnish bob") {
		t.Error("varnish was not started")
	}
	for s, n := range seen {
		if !strings.Contains(s, " 200 ") {
			t.Errorf("%d visitors of %s", n, s)
		}
	}
	if l.get("example.com") != "200 bob čačak 😀" || l.get("app.example.com") != "200 bob app" || l.get("other.com") != "200 ana stays" {
		t.Errorf("%q %q %q", l.get("example.com"), l.get("app.example.com"), l.get("other.com"))
	}
	if fmt.Sprint(l.owner) != "map[1:2 2:2 3:1]" {
		t.Errorf("owners %v", l.owner)
	}

	// files
	bh := l.bob.volume("html_data") + "/example.com"
	owner := func(p string) string {
		var st syscall.Stat_t
		if err := syscall.Lstat(p, &st); err != nil {
			return err.Error()
		}
		return fmt.Sprintf("%d:%d", st.Uid, st.Gid)
	}
	for f, want := range map[string]string{"": "1002:1002", "/wp-config.php": "1002:1002", "/up/a.jpg": "200032:200032", "/up/late.txt": "1002:1002", "/link": "1002:1002"} {
		if got := owner(bh + f); got != want {
			t.Errorf("owner of %q: %s want %s", f, got, want)
		}
	}
	if b, _ := os.ReadFile(bh + "/up/a.jpg"); string(b) != "new" {
		t.Errorf("a.jpg %q", b)
	}
	if st, _ := os.Stat(bh + "/up"); st.Mode()&os.ModeSetgid == 0 || st.Mode().Perm() != 0o775 {
		t.Errorf("mode of up: %v", st.Mode())
	}
	if _, err := os.Lstat(bh + "/up/deep/b"); err == nil {
		t.Error("a file deleted during the transfer is back")
	}
	if to, _ := os.Readlink(bh + "/link"); to != l.dir+"/outside" || owner(l.dir+"/outside/secret") != "0:0" {
		t.Errorf("link %q, secret %s", to, owner(l.dir+"/outside/secret"))
	}

	// database
	if got := l.sql(l.bob, "SELECT v, HEX(b) FROM ana_wp.t ORDER BY id; SELECT v FROM ana_wp.w LIMIT 1; SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'ana_wp' AND table_name = 'gone'; SELECT default_collation_name FROM information_schema.schemata WHERE schema_name = 'ana_wp'"); got != "čačak 😀\t00FF27\nlate\tNULL\nčačak 😀\n0\nutf8mb4_unicode_ci" {
		t.Errorf("database: %q", got)
	}
	if got := l.dbs(l.bob); strings.Contains(got, "other") || strings.Contains(got, "ana_o\t") {
		t.Errorf("too much was copied: %s", got)
	}

	// files of the account and the server
	has := func(name, s, want string, yes bool) {
		t.Helper()
		if strings.Contains(s, want) != yes {
			t.Errorf("%s: %q there should be %v in:\n%s", name, want, yes, s)
		}
	}
	has("bob compose", l.bob.read("docker-compose.yml"), "  node_app:\n    image: n\n", true)
	has("ana compose", l.ana.read("docker-compose.yml"), "node_app", false)
	has("ana compose", l.ana.read("docker-compose.yml"), "networks:\n  www:\n", true)
	bc, ac := l.bob.read("crons.ini"), l.ana.read("crons.ini")
	has("bob crons", bc, "command = php /var/www/html/example.com/wp-cron.php\n", true)
	has("bob crons", bc, "#[job-exec \"node\"]", true)
	has("bob crons", bc, "similar", false)
	has("ana crons", ac, "similar", true)
	has("ana crons", ac, "\"wp\"", false)
	has("ana crons", ac, "node_app", false)
	has("bob vhost", l.bob.vhost("example.com"), "php-fpm-8.4", true)
	if l.ana.vhost("example.com") != "" || l.ana.vhost("other.com") == "" {
		t.Error("vhosts of ana")
	}
	c, _ := os.ReadFile(xferCaddyFile("example.com"))
	h, hs := l.bob.ports()
	for _, w := range []string{"http://127.0.0.1:" + h, "https://127.0.0.1:" + hs, "redir /old /new", "SecRuleRemoveById 42"} {
		has("caddy", string(c), w, true)
	}
	has("caddy", string(c), "ip-blocker", false)
	has("caddy", string(c), "deny/ana", false)
	ftp := func(ctx string) string {
		b, _ := os.ReadFile(l.dir + "/etc/ftp/users/" + ctx + "/users.list")
		return string(b)
	}
	if ftp("bob") != "dev@example.com|h|/var/www/html/example.com|1|1002|\n" || ftp("ana") != "me@other.com|h|/var/www/html/other.com|1|1|\n" {
		t.Errorf("ftp bob %q ana %q", ftp("bob"), ftp("ana"))
	}
	for _, want := range []string{"ftp usermod -d " + bh + " -g 1002 dev@example.com", "mount ana bob /backup/dns/example.com.zone", "podman ana rm -f node_app", "opencli email-usage bob"} {
		if !l.did(want) {
			t.Errorf("didn't run %q in\n%s", want, strings.Join(l.ran, "\n"))
		}
	}
	if _, err := os.Stat(xferRunning("example.com")); err == nil {
		t.Error("still marked as running")
	}

	// the old copy
	st, ok := xferReadState(xferStateFile("example.com"))
	if !ok || st.Databases["ana_wp"] != "ana_u" || len(st.Dirs) != 2 {
		t.Fatalf("%v %+v", ok, st)
	}
	l.ana.domains = l.ana.domains[2:]
	if code := xferDeleteSource(st, l.ana); code != 0 {
		t.Fatalf("delete-source: %d", code)
	}
	if _, err := os.Stat(html); err == nil {
		t.Error("the old files are still there")
	}
	if got := l.dbs(l.ana); strings.Contains(got, "ana_wp") || strings.Contains(got, "ana_u") || !strings.Contains(got, "ana_other") || !strings.Contains(got, "ana_o\t") {
		t.Errorf("databases of ana: %s", got)
	}
	if l.get("example.com") != "200 bob čačak 😀" || l.get("other.com") != "200 ana stays" {
		t.Error("a website stopped working after delete-source")
	}
	if _, err := os.Stat(l.dir + "/outside/secret"); err != nil {
		t.Error("a link was followed")
	}
}

func TestTransferNewNamesWhenTaken(t *testing.T) {
	l := newXferLab(t)
	l.sql(l.bob, "CREATE DATABASE ana_wp; CREATE TABLE ana_wp.mine (id int); CREATE USER 'ana_u'@'%' IDENTIFIED BY 'bobs'")
	xferWrite(t, map[string]string{l.bob.home() + "/crons.ini": "[job-exec \"wp\"]\ncontainer = apache\ncommand = date\n"})
	before := l.sql(l.bob, "SELECT authentication_string FROM mysql.user WHERE user = 'ana_u'")
	if code := (&xferRun{p: planTransfer("example.com", l.ana, l.bob, false)}).transfer(); code != 0 {
		t.Fatal(code)
	}
	b, _ := os.ReadFile(l.bob.volume("html_data") + "/example.com/wp-config.php")
	for _, w := range []string{"define( 'DB_NAME', 'ana_wp_2' );", `define('DB_USER', "ana_u_2");`, "// define('DB_NAME', 'old');"} {
		if !strings.Contains(string(b), w) {
			t.Errorf("no %q in %s", w, b)
		}
	}
	if a, _ := os.ReadFile(l.ana.volume("html_data") + "/example.com/wp-config.php"); !strings.Contains(string(a), "'ana_wp' )") {
		t.Error("the old config was changed")
	}
	if l.sql(l.bob, "SHOW TABLES FROM ana_wp") != "mine" || l.sql(l.bob, "SELECT authentication_string FROM mysql.user WHERE user = 'ana_u'") != before {
		t.Error("bob's own database or user was touched")
	}
	if got := l.get("example.com"); got != "200 bob čačak 😀" {
		t.Error(got)
	}
	if got := l.sql(l.bob, "SELECT v FROM ana_wp_2.w; INSERT INTO ana_wp_2.t (v) VALUES (' x '); SELECT COUNT(*) FROM ana_wp_2.t WHERE v = 'x'; SELECT definer FROM information_schema.triggers; SELECT definer FROM information_schema.views WHERE table_schema = 'ana_wp_2'"); got != "čačak 😀\n1\nroot@localhost\nana_u_2@%" {
		t.Errorf("views and triggers: %q", got)
	}
	if c := l.bob.read("crons.ini"); !strings.Contains(c, `"wp-2"`) || strings.Count(c, `"wp"`) != 1 {
		t.Errorf("crons: %s", c)
	}
}

// whatever fails, both accounts have to be exactly as they were
func TestTransferRollsBack(t *testing.T) {
	l := newXferLab(t)
	env := l.bob.read(".env")
	for _, name := range []string{"dump", "up.node_app", "up.apache", "web", "caddy", "owner", "404", "500", "ols"} {
		t.Run(name, func(t *testing.T) {
			before, dbs := l.snapshot(), l.dbs(l.bob)
			l.set("bob", "apache", false)
			if code, _ := strconv.Atoi(name); code != 0 {
				l.mu.Lock()
				l.broken["bob"] = code
				l.mu.Unlock()
			}
			if name == "ols" {
				xferWrite(t, map[string]string{l.bob.home() + "/.env": strings.Replace(env, "apache", "openlitespeed", 1), l.dir + "/etc/nginx/vhosts/1.1/docker_openlitespeed_domain.conf": "docRoot <DOCUMENT_ROOT>\n"})
				before = l.snapshot()
				defer xferWrite(t, map[string]string{l.bob.home() + "/.env": env})
			}
			os.WriteFile(l.dir+"/fail."+name, nil, 0o644)
			code := (&xferRun{p: planTransfer("example.com", l.ana, l.bob, false)}).transfer()
			os.Remove(l.dir + "/fail." + name)
			l.mu.Lock()
			delete(l.broken, "bob")
			l.mu.Unlock()
			if code != 1 {
				t.Fatalf("exit code %d", code)
			}
			if d := xferDiff(before, l.snapshot()); d != "" {
				t.Errorf("not put back:\n%s", d)
			}
			if d := xferDiff(dbs, l.dbs(l.bob)); d != "" {
				t.Errorf("databases:\n%s", d)
			}
			if l.get("example.com") != "200 ana čačak 😀" || l.get("app.example.com") != "200 ana app" {
				t.Errorf("%s %s", l.get("example.com"), l.get("app.example.com"))
			}
			if _, err := os.Stat(xferRunning("example.com")); err == nil {
				t.Error("still marked as running")
			}
		})
	}
	// Ctrl-C at the first check in every step
	t.Run("stopped", func(t *testing.T) {
		before, dbs := l.snapshot(), l.dbs(l.bob)
		r := &xferRun{p: planTransfer("example.com", l.ana, l.bob, false)}
		reload := xferWebReload
		xferWebReload = func(ctx, ws string, w ...string) bool { r.stopped.Store(true); return reload(ctx, ws, w...) }
		code := r.transfer()
		xferWebReload = reload
		if d := xferDiff(before, l.snapshot()) + xferDiff(dbs, l.dbs(l.bob)); code != 1 || d != "" {
			t.Errorf("%d %s", code, d)
		}
	})
}

// a transfer killed with SIGKILL leaves Caddy pointing at nothing, --undo has to be enough
func TestTransferUndoAfterKill(t *testing.T) {
	l := newXferLab(t)
	for _, step := range []string{"copied", "paused", "switched"} {
		t.Run(step, func(t *testing.T) {
			l.set("bob", "apache", false)
			before, dbs := l.snapshot(), l.dbs(l.bob)
			r := &xferRun{p: planTransfer("example.com", l.ana, l.bob, false)}
			if len(r.p.blockers) > 0 {
				t.Fatalf("%q", r.p.blockers)
			}
			r.st = r.state()
			r.st.Phase = xferCopying
			var err error
			if r.ids, err = newXferIDs(l.ana, l.bob); err != nil {
				t.Fatal(err)
			}
			caddy, crons := l.sum(xferCaddyFile("example.com")), l.ana.read("crons.ini")
			steps := []func() error{r.copyFiles, r.prepareDatabases, r.prepareContainers, r.pause, r.finalCopy, r.startTarget}
			switch step {
			case "copied":
				steps = steps[:3]
			case "paused":
				steps = steps[:4]
			}
			for _, fn := range steps {
				if err := fn(); err != nil {
					t.Fatal(err)
				}
			}
			bob := *l.bob
			if step == "switched" {
				xferSetOwner(r.p.domains, l.ana, l.bob)
				bob.domains = r.p.domains
			}
			// the process is gone, and its listeners with it
			if r.holder != nil {
				for _, ln := range r.holder.l {
					ln.Close()
				}
				if got := l.get("example.com"); !strings.HasPrefix(got, "502") {
					t.Fatalf("should be down: %s", got)
				}
			}
			st, ok := xferReadState(xferRunning("example.com"))
			if !ok || xferUndo(st, l.ana, &bob) != 0 {
				t.Fatal("undo failed")
			}
			if l.get("example.com") != "200 ana čačak 😀" || l.get("app.example.com") != "200 ana app" || l.sum(xferCaddyFile("example.com")) != caddy || l.ana.read("crons.ini") != crons {
				t.Errorf("%s %s", l.get("example.com"), l.get("app.example.com"))
			}
			if fmt.Sprint(l.owner) != "map[1:1 2:1 3:1]" {
				t.Errorf("owners %v", l.owner)
			}
			if d := xferDiff(before, l.snapshot()) + xferDiff(dbs, l.dbs(l.bob)); d != "" {
				t.Errorf("left behind:\n%s", d)
			}
			if _, err := os.Stat(xferRunning("example.com")); err == nil {
				t.Error("still marked as running")
			}
		})
	}
}

// killed when the websites already work at the new account: the rest can be moved, more than once, and nothing goes back
func TestTransferFinishAfterKill(t *testing.T) {
	l := newXferLab(t)
	r := &xferRun{p: planTransfer("example.com", l.ana, l.bob, false)}
	r.st = r.state()
	var err error
	if r.ids, err = newXferIDs(l.ana, l.bob); err != nil {
		t.Fatal(err)
	}
	for _, fn := range []func() error{r.copyFiles, r.prepareDatabases, r.prepareContainers, r.pause, r.finalCopy, r.startTarget, r.switchOver} {
		if err := fn(); err != nil {
			t.Fatal(err)
		}
	}
	st, ok := xferReadState(xferRunning("example.com"))
	if !ok || st.fix() != "--finish" || xferUndo(st, l.ana, l.bob) != 1 {
		t.Fatalf("%v %+v", ok, st)
	}
	if l.ana.read("crons.ini") == "" || strings.Contains(l.ana.read("crons.ini"), `"wp"`) || strings.Contains(l.bob.read("crons.ini"), `"wp"`) {
		t.Fatal("the cron jobs should be at nobody now")
	}
	for range 2 {
		if code := xferFinish(st, l.ana, l.bob); code != 0 {
			t.Fatal(code)
		}
		if c := l.bob.read("crons.ini"); strings.Count(c, "wp-cron.php") != 1 || strings.Count(c, "node_app") != 1 {
			t.Errorf("crons: %s", c)
		}
		if b, _ := os.ReadFile(l.dir + "/etc/ftp/users/bob/users.list"); string(b) != "dev@example.com|h|/var/www/html/example.com|1|1002|\n" {
			t.Errorf("ftp %q", b)
		}
	}
	if l.get("example.com") != "200 bob čačak 😀" || l.ana.vhost("example.com") != "" {
		t.Error("not moved")
	}
	if _, err := os.Stat(xferRunning("example.com")); err == nil {
		t.Error("still marked as running")
	}
	if st, ok := xferReadState(xferStateFile("example.com")); !ok || st.Phase != "" || st.Databases["ana_wp"] == "" {
		t.Errorf("%v %+v", ok, st)
	}
}

func (l *xferLab) sum(f string) string { b, _ := os.ReadFile(f); return string(b) }

func TestXferService(t *testing.T) {
	const c = "# top\nservices:\n  web:\n    image: w\n\n  # comment of app\n  app:\n    image: a\n    volumes:\n      - html_data:/var/www/html/\n\n    networks:\n      - www\n\n  db:\n    image: d\n\nnetworks:\n  app:\n    driver: x\n"
	app := xferService(c, "app")
	if app != "  app:\n    image: a\n    volumes:\n      - html_data:/var/www/html/\n\n    networks:\n      - www\n" {
		t.Fatalf("%q", app)
	}
	without := xferDropService(c, "app")
	if strings.Contains(without, "image: a\n") || !strings.Contains(without, "networks:\n  app:\n    driver: x\n") || !strings.Contains(without, "  db:\n    image: d\n") {
		t.Errorf("%s", without)
	}
	added, ok := xferAddService(without, app)
	if !ok || xferService(added, "app") != app || xferService(added, "web") != xferService(c, "web") {
		t.Errorf("%v %s", ok, added)
	}
	if _, ok := xferAddService("version: '3'\n", app); ok {
		t.Error("no services section")
	}
	if xferServiceProblem(app) != "" {
		t.Error(xferServiceProblem(app))
	}
	for s, want := range map[string]string{
		"    privileged: true":                                "privileged",
		"    env_file: /etc/shadow":                           "env_file",
		"    volumes:\n      - /etc:/x":                       "stores data in /etc",
		"    volumes:\n      - \"./sockets:/x\"":              "./sockets",
		"    volumes: [\"/:/host\"]":                          "not a plain list",
		"    volumes:\n      - type: bind\n        source: /": "stores data in type",
		"    networks:\n      - mine":                         "network mine",
		"    security_opt:\n      - seccomp=unconfined":       "security_opt",
		"    depends_on:\n      - other":                      "depends on other",
		"    depends_on:\n      other:\n        condition: x": "depends on other",
	} {
		if got := xferServiceProblem("  app:\n    image: a\n" + s + "\n"); !strings.Contains(got, want) {
			t.Errorf("%q: got %q want %q", s, got, want)
		}
	}
	env := xferEnvLines("  A:\n    cpus: ${A_CPU:-1}\n    image: x:${TAG}\n", "A_CPU=\"2\"\nTAG=1\nSECRET=x\n#A_CPU=3\n", "TAG=9\n")
	if strings.Join(env, "|") != `A_CPU="2"` {
		t.Errorf("env %q", env)
	}
}

func TestDeleteSourceKeepsWhatIsUsed(t *testing.T) {
	l := newXferLab(t)
	if code := (&xferRun{p: planTransfer("example.com", l.ana, l.bob, false)}).transfer(); code != 0 {
		t.Fatal(code)
	}
	st, _ := xferReadState(xferStateFile("example.com"))
	all := l.ana.domains
	l.ana.domains = all[2:]
	html := l.ana.volume("html_data")
	xferWrite(t, map[string]string{html + "/other.com/lib/db.php": "<?php return new PDO('mysql:host=mysql;dbname=ana_wp', 'ana_u', 'x');"})
	conf := l.dir + "/etc/ftp/users/ana/users.list"
	old := l.sum(conf)
	xferWrite(t, map[string]string{conf: old + "x@other.com|h|/var/www/html/example.com/up|1|1|\n"})
	if code := xferDeleteSource(st, l.ana); code != 0 {
		t.Fatal(code)
	}
	if _, err := os.Stat(html + "/example.com/up/a.jpg"); err != nil {
		t.Error("a folder of an FTP account was deleted")
	}
	if !strings.Contains(l.dbs(l.ana), "ana_wp") {
		t.Error("a database in use was deleted")
	}
	// nothing mentions it anymore but something writes to it
	os.Remove(html + "/other.com/lib/db.php")
	st.Date = time.Now().Add(-2 * time.Second).Format("2006-01-02 15:04:05")
	l.sql(l.ana, "INSERT INTO ana_wp.t (v) VALUES ('new')")
	xferDeleteSource(st, l.ana)
	if !strings.Contains(l.dbs(l.ana), "ana_wp") {
		t.Error("a database something writes to was deleted")
	}
	st.Date = time.Now().Add(time.Hour).Format("2006-01-02 15:04:05")
	xferWrite(t, map[string]string{conf: old})
	if code := xferDeleteSource(st, l.ana); code != 0 || strings.Contains(l.dbs(l.ana), "ana_wp") {
		t.Errorf("%d, not deleted: %s", code, l.dbs(l.ana))
	}
	if _, err := os.Stat(html + "/example.com"); err == nil {
		t.Error("the folder is still there")
	}
}

func TestXferCronsWithoutTheLastNewline(t *testing.T) {
	s := "[job-exec \"exec\"]\ncommand = a\n\n[job-exec \"stay\"]\ncommand = b\n\n#[job-exec \"last\"]\n#command = c"
	all := xferCrons(s)
	if got := xferDropCrons(s, []xferCron{all[0], all[2]}); got != "[job-exec \"stay\"]\ncommand = b\n" {
		t.Errorf("%q", got)
	}
	if got := xferDropCrons(s, all); got != "" {
		t.Errorf("%q", got)
	}
	if got := xferRenameCron(all[0].text, "exec", "exec-2"); got != "[job-exec \"exec-2\"]\ncommand = a\n" {
		t.Errorf("%q", got)
	}
}

func TestXferRewrite(t *testing.T) {
	in := "/*!50013 DEFINER=`u`@`%` SQL SECURITY DEFINER */\nCREATE DEFINER=`u`@`%` PROCEDURE p()\nINSERT INTO t VALUES ('CREATE DEFINER=`u`@`%`');\nC\n/\n(1,'DEFINER=`u`@')\nCREATE DEFINER=`uu`@`%` x\nALTER DATABASE `a` CHARACTER SET utf8mb4 COLLATE utf8mb4_uca1400_ai_ci ;\n  `c` text COLLATE utf8mb4_uca1400_nopad_as_cs,\n) COLLATE=utf8mb4_uca1400_croatian_ai_ci;\n(2,'utf8mb4_uca1400_ai_ci')\nSET collation_connection  = utf8mb4_uca1400_ai_ci;\nSET sql_mode              = 'STRICT_TRANS_TABLES,NO_AUTO_CREATE_USER,NO_ENGINE_SUBSTITUTION';\n"
	want := "/*!50013 DEFINER=`v`@`%` SQL SECURITY DEFINER */\nCREATE DEFINER=`v`@`%` PROCEDURE p()\nINSERT INTO t VALUES ('CREATE DEFINER=`u`@`%`');\nC\n/\n(1,'DEFINER=`u`@')\nCREATE DEFINER=`uu`@`%` x\nALTER DATABASE `b` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci ;\n  `c` text COLLATE utf8mb4_0900_as_cs,\n) COLLATE=utf8mb4_0900_ai_ci;\n(2,'utf8mb4_uca1400_ai_ci')\nSET collation_connection  = utf8mb4_0900_ai_ci;\nSET sql_mode              = 'STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION';\n"
	for size := 1; size < len(in); size += 3 {
		var out strings.Builder
		d := newXferRewrite(&out, &xferDB{name: "a", newName: "b", user: "u", newUser: "v"}, true)
		for i := 0; i < len(in); i += size {
			d.Write([]byte(in[i:min(len(in), i+size)]))
		}
		if d.flush(); out.String() != want {
			t.Fatalf("size %d:\n%s", size, out.String())
		}
	}
}

func TestXferSetKeepsTheRest(t *testing.T) {
	c := xferConfigs[0]
	s := "define('DB_NAME', 'a.b');\ndefine( \"DB_NAME\" , \"axb\" );\n"
	if got := xferSet(c.name, s, "a.b", "new"); got != "define('DB_NAME', 'new');\ndefine( \"DB_NAME\" , \"axb\" );\n" {
		t.Error(got)
	}
	e := xferConfigs[len(xferConfigs)-1]
	if got := xferSet(e.host, "DB_HOST=mysql\nDB_HOST=\"mysql\"\n", "mysql", "mariadb"); got != "DB_HOST=mariadb\nDB_HOST=\"mariadb\"\n" {
		t.Error(got)
	}
}
