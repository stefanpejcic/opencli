package panelsvc

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
)

// gitDirHome is where homes live, tests point it at a temp dir
var gitDirHome = "/home"

// gitDir makes /home/<user>/git the openpanel user's, the panel keeps the account's git logins and keys there out of the account's reach
func gitDir(username string) error {
	u, err := user.Lookup("openpanel")
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return makeGitDir(filepath.Join(gitDirHome, username), uid, gid)
}

func makeGitDir(home string, uid, gid int) error {
	h, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer h.Close()
	if err := h.Mkdir("git", 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := h.Lstat("git")
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok {
		return fmt.Errorf("%s/git is not a directory", home)
	}
	// the account could have made it, then nothing in it is trusted and nothing is chowned
	if st.Uid != 0 && int(st.Uid) != uid {
		return fmt.Errorf("%s/git is not owned by root or the panel", home)
	}
	g, err := h.OpenRoot("git")
	if err != nil {
		return err
	}
	defer g.Close()
	// a dir an older panel made as root goes to the panel's user, hard links are skipped so nothing outside comes along
	return fs.WalkDir(g.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if s, ok := info.Sys().(*syscall.Stat_t); ok && (int(s.Uid) != uid || int(s.Gid) != gid) && (d.IsDir() || s.Nlink == 1) {
			_ = g.Lchown(p, uid, gid)
		}
		if p == "." {
			_ = g.Chmod(".", 0o700)
		}
		return nil
	})
}
