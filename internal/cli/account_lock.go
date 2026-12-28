package cli

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/rx"
)

// Commands that change a whole account wait for each other. Two at once left half deleted or half moved accounts,
// an account suspended during a transfer came out unsuspended on the other server

const (
	// accountLockEnv has the accounts locked by the command that started this one, it would wait for its own parent
	accountLockEnv = "OPENCLI_LOCKED_ACCOUNTS"
	accountLockDir = "/run/lock/opencli/accounts"
)

var (
	accountLockWait = 2 * time.Minute
	suspendedNameRe = rx.New(`^SUSPENDED_[0-9]{14}_`)
	accountNameRe   = rx.New(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)
	lockDir         = accountLockDir
	// these take from minutes to hours, so the others are refused right away instead of waiting
	longCommands = []string{"user-transfer", "user-restore", "domains-transfer"}
)

// accountsOf gives the accounts a command changes, shared is for commands that can run next to each other but not next to the rest
func accountsOf(command string, args []string) (names []string, shared bool) {
	switch command {
	case "user-delete", "user-suspend", "user-unsuspend", "user-change_plan", "user-add":
		return []string{Arg(args, 0)}, false
	case "user-rename":
		return []string{Arg(args, 0), Arg(args, 1)}, false
	case "user-transfer":
		for i, a := range args {
			if a == "--account" {
				return []string{Arg(args, i+1)}, false
			}
		}
	case "domains-add":
		return []string{Arg(args, 1)}, true
	}
	return nil, false
}

// LockAccounts holds the accounts until unlock or the end of the command, msg says what is in the way
func LockAccounts(command string, names []string, shared bool) (unlock func(), msg string) {
	before := os.Getenv(accountLockEnv)
	held := strings.Split(before, ",")
	var files []*os.File
	unlock = func() {
		for _, f := range files {
			if !shared {
				f.Truncate(0)
			}
			f.Close()
		}
		files = nil
		os.Setenv(accountLockEnv, before)
	}
	want := []string{}
	for _, n := range names {
		n = strings.ToLower(suspendedNameRe.ReplaceAllString(n, ""))
		if accountNameRe.MatchString(n) && !slices.Contains(held, n) {
			want = append(want, n)
		}
	}
	// always in the same order, so two renames can't wait for each other
	slices.Sort(want)
	for _, n := range slices.Compact(want) {
		os.MkdirAll(lockDir, 0o700)
		f, err := os.OpenFile(lockDir+"/"+n, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			continue
		}
		if by := waitLock(f, shared); by != "" {
			f.Close()
			unlock()
			return func() {}, "Account '" + n + "' is busy (" + by + "), try again when it's done."
		}
		files = append(files, f)
		if !shared {
			f.Truncate(0)
			f.WriteAt([]byte(fmt.Sprintf("%s %d", command, os.Getpid())), 0)
		}
		held = append(held, n)
	}
	os.Setenv(accountLockEnv, strings.Trim(strings.Join(held, ","), ","))
	return unlock, ""
}

// waitLock is "" once f is locked, or the command that has it
func waitLock(f *os.File, shared bool) string {
	how := syscall.LOCK_EX
	if shared {
		how = syscall.LOCK_SH
	}
	for end := time.Now().Add(accountLockWait); ; time.Sleep(250 * time.Millisecond) {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			return ""
		}
		by := lockHolder(f)
		if slices.Contains(longCommands, by) || time.Now().After(end) {
			if by == "" {
				by = "another command"
			}
			return by + " is running"
		}
	}
}

// lockHolder is the command written in f, "" when that process is gone and only left its name
func lockHolder(f *os.File) string {
	b := make([]byte, 100)
	n, _ := f.ReadAt(b, 0)
	command, pid, ok := strings.Cut(string(b[:n]), " ")
	if !ok || !conf.IsDir("/proc/"+pid) {
		return ""
	}
	return command
}
