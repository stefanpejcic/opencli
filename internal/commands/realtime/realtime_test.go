package realtime

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

const vol = "/home/stefan/docker-data/volumes/stefan_html_data/_data"

func TestVolume(t *testing.T) {
	root, ctx, rel, ok := volume(vol + "/example.com/wp-content/x.php")
	if !ok || root != vol || ctx != "stefan" || rel != "example.com/wp-content/x.php" {
		t.Fatalf("got %q %q %q %v", root, ctx, rel, ok)
	}
	if _, _, rel, ok := volume(vol); !ok || rel != "" {
		t.Fatalf("volume root should match with an empty rel, got %q %v", rel, ok)
	}
	for _, p := range []string{"/home/stefan/docker-data/volumes/stefan_mysql_data/_data/x.php", "/var/log/x.php", "/home/stefan/x.php"} {
		if watched(p) {
			t.Errorf("%s should not be watched", p)
		}
	}
	for _, p := range []string{vol + "/.quarantine/a.php", vol + "/site/node_modules/a/b.js"} {
		if watched(p) {
			t.Errorf("%s should be skipped", p)
		}
	}
	if !watched(vol + "/site/vendor/a.php") {
		t.Error("vendor is scanned, malware hides there too")
	}
}

func TestExtensions(t *testing.T) {
	e := parseExtensions(defaultExtensions)
	for name, want := range map[string]bool{"shell.php": true, "SHELL.PHP": true, ".htaccess": true, "a.phtml": true, "photo.jpg": false, "README": false, "x.php.jpg": false} {
		if e.want(name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
	if !parseExtensions("*").want("photo.jpg") {
		t.Error("* should match every file")
	}
	if !parseExtensions(".PHP, js").want("a.js") {
		t.Error("spaces, dots and case in the list should not matter")
	}
}

func TestPendingWaitsForQuiet(t *testing.T) {
	p := newPending(2 * time.Second)
	t0 := time.Unix(1000, 0)
	p.add("/a", false, t0)
	p.add("/a", false, t0.Add(1500*time.Millisecond))
	if got := p.due(t0.Add(2 * time.Second)); len(got) != 0 {
		t.Fatalf("still being written, got %v", got)
	}
	if got := p.due(t0.Add(3600 * time.Millisecond)); len(got) != 1 || got[0].path != "/a" {
		t.Fatalf("quiet for 2s should be due, got %v", got)
	}
	if p.size() != 0 {
		t.Fatal("due should remove what it returns")
	}
	// a file that never goes quiet still gets scanned after maxAge
	p.add("/b", false, t0)
	for i := 1; i <= 10; i++ {
		p.add("/b", false, t0.Add(time.Duration(i)*time.Second))
	}
	if got := p.due(t0.Add(10 * time.Second)); len(got) != 1 {
		t.Fatalf("maxAge should force it out, got %v", got)
	}
}

func TestPendingCollapses(t *testing.T) {
	p := newPending(time.Second)
	now := time.Unix(1000, 0)
	for i := 0; i <= pendingLimit; i++ {
		p.add(fmt.Sprintf("%s/example.com/d%d/f%d.php", vol, i%50, i), false, now)
	}
	if n := p.size(); n > 2 {
		t.Fatalf("a flood should collapse to the site folder, %d left", n)
	}
}

func TestGroup(t *testing.T) {
	var in []target
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		in = append(in, target{vol + "/example.com/wp-includes/" + n + ".php", false})
	}
	in = append(in, target{vol + "/example.com/index.php", false}, target{vol + "/example.com/index.php", false})
	got := group(in)
	want := []target{{vol + "/example.com/index.php", false}, {vol + "/example.com/wp-includes", true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	// many folders on two sites end up as two scans
	in = nil
	for i := 0; i < 30; i++ {
		site := "one.com"
		if i%2 == 1 {
			site = "two.com"
		}
		in = append(in, target{fmt.Sprintf("%s/%s/dir%d/x.php", vol, site, i), false})
	}
	got = group(in)
	want = []target{{vol + "/one.com", true}, {vol + "/two.com", true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestDedupeDropsChildren(t *testing.T) {
	got := dedupe([]target{{"/x/a/b.php", false}, {"/x/a", true}, {"/x/ab.php", false}})
	want := []target{{"/x/a", true}, {"/x/ab.php", false}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestExpandKeepsExistingFiles(t *testing.T) {
	f := filepath.Join(t.TempDir(), "one.php")
	os.WriteFile(f, []byte("x"), 0o644)
	got := expand([]target{{f, false}, {f + ".gone", false}}, parseExtensions("php"))
	if !reflect.DeepEqual(got, []string{f}) {
		t.Fatalf("got %v", got)
	}
}

func TestParseClam(t *testing.T) {
	out := "/home/a/x.php: Php.Webshell.Generic-1 FOUND\n/home/a/odd: name.php: Win.Test.EICAR_HDB-1 FOUND\n/home/a/y.php: OK\n"
	want := []hit{{"/home/a/x.php", "Php.Webshell.Generic-1"}, {"/home/a/odd: name.php", "Win.Test.EICAR_HDB-1"}}
	if got := parseClam(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestParseMaldet(t *testing.T) {
	text := "HOST:      server\nSCAN ID:   251130-1200.12345\nPATH:      list\nFILE HIT LIST:\n{HEX}php.cmdshell.unclassed.365 : /home/a/x.php\n{MD5}EICAR.TEST.3.62 : /home/a/e.com => /usr/local/maldetect/quarantine/e.com.1234\n===\n"
	want := []hit{{"/home/a/x.php", "{HEX}php.cmdshell.unclassed.365"}, {"/home/a/e.com", "{MD5}EICAR.TEST.3.62"}}
	if got := parseMaldet(text); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestImunifyCleans(t *testing.T) {
	for lic, want := range map[string]bool{"imunifyAV": false, "": false, "imunifyAVPlus": true, "imunify360": true} {
		if imunifyCleans(lic) != want {
			t.Errorf("%q: want %v", lic, want)
		}
	}
}

func TestQueued(t *testing.T) {
	runDir = t.TempDir()
	queuedFile = runDir + "/imunify_queued"
	recordQueued([]string{"/home/a/x.php", "/home/a/dir"})
	if !Queued("/home/a/x.php") || !Queued("/home/a/dir") {
		t.Fatal("recorded paths should be found")
	}
	if Queued("/home/a/other.php") || Queued("") {
		t.Fatal("unknown paths are not ours")
	}
	old := time.Now().Add(-queuedFor - time.Hour).Unix()
	os.WriteFile(queuedFile, []byte(fmt.Sprintf("%d\t/home/a/old.php\n", old)), 0o600)
	if Queued("/home/a/old.php") {
		t.Fatal("an entry older than queuedFor has expired")
	}
}

// fanEvent builds one fanotify event with a DFID_NAME record the way the kernel lays it out
func fanEvent(mask uint64, handle []byte, name string) []byte {
	nameLen := (len(name) + 1 + 3) &^ 3
	infoLen := 4 + 8 + 8 + len(handle) + nameLen
	ev := make([]byte, 24+infoLen)
	binary.LittleEndian.PutUint32(ev[0:], uint32(len(ev)))
	ev[4] = 3
	binary.LittleEndian.PutUint16(ev[6:], 24)
	binary.LittleEndian.PutUint64(ev[8:], mask)
	binary.LittleEndian.PutUint32(ev[16:], 0xffffffff)
	info := ev[24:]
	info[0] = fanInfoDfidName
	binary.LittleEndian.PutUint16(info[2:], uint16(infoLen))
	binary.LittleEndian.PutUint32(info[12:], uint32(len(handle)))
	binary.LittleEndian.PutUint32(info[16:], 129)
	copy(info[20:], handle)
	copy(info[20+len(handle):], name)
	return ev
}

func TestParseEvents(t *testing.T) {
	dirs := map[string]string{"AAAAAAAA": vol + "/example.com", "BBBBBBBB": "/var/log", "CCCCCCCC": vol}
	calls := 0
	w := &watcher{ext: parseExtensions(defaultExtensions), cache: map[string]string{}}
	w.resolveFn = func(h []byte) string {
		calls++
		return dirs[string(h[8:])]
	}
	var buf []byte
	buf = append(buf, fanEvent(fanCloseWrite, []byte("AAAAAAAA"), "shell.php")...)
	buf = append(buf, fanEvent(fanCloseWrite, []byte("AAAAAAAA"), "photo.jpg")...)
	buf = append(buf, fanEvent(fanCloseWrite, []byte("BBBBBBBB"), "evil.php")...)
	buf = append(buf, fanEvent(fanCloseWrite, []byte("AAAAAAAA"), "second.php")...)
	overflow := make([]byte, 24)
	binary.LittleEndian.PutUint32(overflow[0:], 24)
	binary.LittleEndian.PutUint16(overflow[6:], 24)
	binary.LittleEndian.PutUint64(overflow[8:], fanQOverflow)
	binary.LittleEndian.PutUint32(overflow[16:], 0xffffffff)
	buf = append(buf, overflow...)

	var got []target
	w.parse(buf, func(p string, dir bool) { got = append(got, target{p, dir}) })
	want := []target{{vol + "/example.com/shell.php", false}, {vol + "/example.com/second.php", false}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if w.overflow.Load() != 1 {
		t.Errorf("overflow not counted: %d", w.overflow.Load())
	}
	// photo.jpg never needs its folder looked up, and the second php in the same folder comes from the cache
	if calls != 2 {
		t.Errorf("resolve called %d times, want 2", calls)
	}

	// a folder moved into a volume is scanned as a whole, our own quarantine is not
	got = nil
	buf = append(fanEvent(fanMovedTo|fanOndir, []byte("CCCCCCCC"), "newsite"), fanEvent(fanMovedTo|fanOndir, []byte("CCCCCCCC"), ".quarantine")...)
	w.parse(buf, func(p string, dir bool) { got = append(got, target{p, dir}) })
	if !reflect.DeepEqual(got, []target{{vol + "/newsite", true}}) {
		t.Fatalf("got %v", got)
	}
}
