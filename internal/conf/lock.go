package conf

import (
	"os"
	"strings"
	"syscall"
)

// LockDir keeps one lock file per edited file, the edited file itself is replaced so it can't be the lock
var LockDir = "/run/lock/opencli"

// Lock makes edits of a file by other opencli commands wait, two that read it at once would otherwise lose one of the changes.
// Not reentrant: never call it for the same file while holding it. Without a lock dir the edit goes on unlocked
func Lock(path string) (unlock func()) {
	unlock, _ = lock(path, syscall.LOCK_EX)
	return unlock
}

// TryLock is Lock that doesn't wait, ok is false when another command has it
func TryLock(path string) (unlock func(), ok bool) {
	return lock(path, syscall.LOCK_EX|syscall.LOCK_NB)
}

func lock(path string, how int) (unlock func(), ok bool) {
	os.MkdirAll(LockDir, 0o700)
	f, err := os.OpenFile(LockDir+"/"+strings.ReplaceAll(strings.Trim(path, "/"), "/", "_")+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return func() {}, true
	}
	for {
		if err = syscall.Flock(int(f.Fd()), how); err != syscall.EINTR {
			break
		}
	}
	return func() { f.Close() }, err != syscall.EWOULDBLOCK
}
