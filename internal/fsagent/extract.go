package fsagent

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// the same member checks and size cap as the panel's paths/archive.go, done here so one request unpacks a whole archive

var errTooLarge = errors.New("archive expands past the size limit")

func memberName(name string) (string, bool) {
	name = strings.ReplaceAll(name, "\\", "/")
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", false
		}
	}
	return strings.TrimPrefix(path.Clean("/"+name), "/"), true
}

func memberTarget(destRel, name string, strip int) (string, bool) {
	clean, ok := memberName(name)
	if !ok {
		return "", false
	}
	if strip > 0 {
		parts := strings.Split(clean, "/")
		if len(parts) <= strip {
			return "", true
		}
		clean = path.Join(parts[strip:]...)
	}
	if clean == "" {
		return destRel, true
	}
	return path.Join(destRel, clean), true
}

// extracted files get the archive's mode minus a 022 umask, like tar --no-same-permissions
func extractMode(mode os.FileMode, dir bool) os.FileMode {
	perm := mode.Perm() &^ 0o022
	if dir {
		return perm | 0o700
	}
	if perm == 0 {
		return 0o644
	}
	return perm
}

// budget counts what an extraction wrote, left < 0 means no cap
type budget struct {
	ctx     context.Context
	left    int64
	written int64
}

func (b *budget) reader(r io.Reader) io.Reader { return budgetReader{b, r} }

type budgetReader struct {
	b *budget
	r io.Reader
}

func (br budgetReader) Read(p []byte) (int, error) {
	if err := br.b.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := br.r.Read(p)
	br.b.written += int64(n)
	if br.b.left >= 0 && br.b.written > br.b.left {
		return n, errTooLarge
	}
	return n, err
}

func writeFileFrom(rt *os.Root, name string, r io.Reader, perm os.FileMode) error {
	if err := rt.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	if info, err := rt.Lstat(name); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if err := rt.Remove(name); err != nil {
			return err
		}
	}
	f, err := rt.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func replaceSymlink(rt *os.Root, target, name string) error {
	if err := rt.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	if info, err := rt.Lstat(name); err == nil && !info.IsDir() {
		if err := rt.Remove(name); err != nil {
			return err
		}
	}
	return rt.Symlink(target, name)
}

func extractTar(b *budget, rt *os.Root, destRel string, r io.Reader, gz bool, strip int) error {
	if gz {
		z, err := gzip.NewReader(r)
		if err != nil {
			return err
		}
		defer z.Close()
		r = z
	}
	tr := tar.NewReader(r)
	for {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target, ok := memberTarget(destRel, hdr.Name, strip)
		if !ok {
			return fmt.Errorf("unsafe path in archive: %s", hdr.Name)
		}
		if target == "" {
			continue
		}
		mode := hdr.FileInfo().Mode()
		switch hdr.Typeflag {
		case tar.TypeDir:
			err = rt.MkdirAll(target, extractMode(mode, true))
		case tar.TypeReg:
			err = writeFileFrom(rt, target, b.reader(tr), extractMode(mode, false))
		case tar.TypeSymlink:
			err = replaceSymlink(rt, hdr.Linkname, target)
		case tar.TypeLink:
			src, ok := memberTarget(destRel, hdr.Linkname, strip)
			if !ok || src == "" {
				return fmt.Errorf("unsafe hard link in archive: %s", hdr.Name)
			}
			if fi, statErr := rt.Lstat(target); statErr == nil && !fi.IsDir() {
				_ = rt.Remove(target)
			}
			err = rt.Link(src, target)
		}
		if err != nil {
			return err
		}
	}
}

func extractZip(b *budget, rt *os.Root, destRel string, f *os.File, strip int) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(f, fi.Size())
	if err != nil {
		return err
	}
	for _, zf := range zr.File {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		target, ok := memberTarget(destRel, zf.Name, strip)
		if !ok {
			return fmt.Errorf("unsafe path in archive: %s", zf.Name)
		}
		if target == "" {
			continue
		}
		mode := zf.Mode()
		switch {
		case mode.IsDir() || strings.HasSuffix(zf.Name, "/"):
			err = rt.MkdirAll(target, extractMode(mode, true))
		case mode&os.ModeSymlink != 0:
			var rc io.ReadCloser
			if rc, err = zf.Open(); err == nil {
				var link []byte
				link, err = io.ReadAll(io.LimitReader(rc, 4096))
				_ = rc.Close()
				if err == nil {
					err = replaceSymlink(rt, string(link), target)
				}
			}
		case mode.IsRegular():
			var rc io.ReadCloser
			if rc, err = zf.Open(); err == nil {
				err = writeFileFrom(rt, target, b.reader(rc), extractMode(mode, false))
				_ = rc.Close()
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
