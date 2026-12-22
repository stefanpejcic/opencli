package fsagent

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// tree is a served folder with links out of it, and a neighbour that must stay as it is
func tree(t *testing.T) (served string, check func()) {
	d := t.TempDir()
	served, out := filepath.Join(d, "served"), filepath.Join(d, "out")
	os.MkdirAll(served+"/dir", 0o755)
	os.Chmod(served, 0o755)
	os.Mkdir(out, 0o755)
	os.WriteFile(out+"/secret", []byte("secret"), 0o600)
	os.WriteFile(served+"/f", []byte("f"), 0o644)
	os.Symlink(out, served+"/link")
	os.Symlink("../out/secret", served+"/file-link")
	return served, func() {
		t.Helper()
		if fi, err := os.Stat(served); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("the served folder itself changed: %v %v", fi, err)
		}
		// a folder in it may have lost its rights, the cleanup needs them
		os.Chmod(served+"/dir", 0o755)
		es, err := os.ReadDir(out)
		b, _ := os.ReadFile(out + "/secret")
		fi, serr := os.Stat(out + "/secret")
		if err != nil || serr != nil || len(es) != 1 || string(b) != "secret" || fi.Mode().Perm() != 0o600 {
			t.Fatalf("something outside changed: %v %v %q", err, es, b)
		}
		if top, _ := os.ReadDir(d); len(top) != 2 {
			t.Fatalf("something new beside the served folder: %v", top)
		}
	}
}

func FuzzSystemAgent(f *testing.F) {
	for _, s := range [][3]string{{"open", "f", ""}, {"open", "link/secret", ""}, {"open", "../out/secret", ""}, {"rename", "f", "link/x"}, {"removeall", "link/", ""}, {"chmod", "file-link", ""}, {"mkdirall", "dir/../../out/x", ""}, {"symlink", "l", "/etc"}, {"link", "file-link", "x"}} {
		f.Add(s[0], s[1], s[2], os.O_CREATE|os.O_WRONLY|os.O_TRUNC, uint32(0o4777))
	}
	f.Fuzz(func(t *testing.T, op, p, p2 string, flag int, mode uint32) {
		served, check := tree(t)
		a, err := NewSystem([]string{served})
		if err != nil {
			t.Fatal(err)
		}
		r := Request{Op: op, Path: served + "/" + p, Flag: flag, Mode: mode}
		if p2 != "" {
			r.Path2 = served + "/" + p2
		}
		if resp, out := a.do(r, nil); out != nil {
			b := make([]byte, 16)
			if n, _ := out.Read(b); string(b[:n]) == "secret" {
				t.Fatalf("%+v read a file outside: %+v", r, resp)
			}
			out.WriteString("x")
			out.Close()
		}
		check()
	})
}

func FuzzExtractTar(f *testing.F) {
	mk := func(hs ...tar.Header) []byte {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		for _, h := range hs {
			if h.Typeflag == tar.TypeReg {
				h.Size = 1
			}
			h.Mode = 0o4777
			w.WriteHeader(&h)
			if h.Typeflag == tar.TypeReg {
				w.Write([]byte("x"))
			}
		}
		w.Close()
		return b.Bytes()
	}
	f.Add(mk(tar.Header{Typeflag: tar.TypeSymlink, Name: "l", Linkname: "../out"}, tar.Header{Typeflag: tar.TypeReg, Name: "l/x"}), 0)
	f.Add(mk(tar.Header{Typeflag: tar.TypeReg, Name: "../out/x"}), 0)
	f.Add(mk(tar.Header{Typeflag: tar.TypeLink, Name: "h", Linkname: "file-link"}, tar.Header{Typeflag: tar.TypeReg, Name: "h"}), 0)
	f.Add(mk(tar.Header{Typeflag: tar.TypeDir, Name: "link/new"}), 1)
	f.Add(mk(tar.Header{Typeflag: tar.TypeReg, Name: "file-link"}), 0)
	f.Fuzz(func(t *testing.T, b []byte, strip int) {
		if strip < 0 || strip > 5 {
			return
		}
		served, check := tree(t)
		rt, err := os.OpenRoot(served)
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		bud := &budget{ctx: context.Background(), left: 1 << 20}
		_ = extractTar(bud, rt, "dir", bytes.NewReader(b), false, strip)
		_ = extractTar(bud, rt, ".", bytes.NewReader(b), false, strip)
		check()
	})
}
