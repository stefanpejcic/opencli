package cli

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func lockSetup(t *testing.T, wait time.Duration) {
	oldDir, oldWait := lockDir, accountLockWait
	lockDir, accountLockWait = t.TempDir(), wait
	t.Setenv(accountLockEnv, "")
	t.Cleanup(func() { lockDir, accountLockWait = oldDir, oldWait })
}

// another process doesn't have our environment
func asOther(t *testing.T) { t.Helper(); os.Setenv(accountLockEnv, "") }

func TestAccountsOf(t *testing.T) {
	for _, c := range []struct {
		cmd    string
		args   []string
		want   []string
		shared bool
	}{
		{"user-delete", []string{"ana", "-y"}, []string{"ana"}, false}, {"user-rename", []string{"ana", "bob"}, []string{"ana", "bob"}, false},
		{"user-transfer", []string{"--host", "1.2.3.4", "--account", "ana"}, []string{"ana"}, false}, {"user-transfer", nil, nil, false},
		{"domains-add", []string{"a.com", "ana"}, []string{"ana"}, true}, {"user-password", []string{"ana"}, nil, false},
	} {
		if got, shared := accountsOf(c.cmd, c.args); !slices.Equal(got, c.want) || shared != c.shared {
			t.Errorf("%s %v: %v %v", c.cmd, c.args, got, shared)
		}
	}
}

func TestAccountLock(t *testing.T) {
	lockSetup(t, 600*time.Millisecond)
	unlock, msg := LockAccounts("user-delete", []string{"ana"}, false)
	if msg != "" {
		t.Fatal(msg)
	}
	// started by the delete itself
	if _, msg := LockAccounts("user-suspend", []string{"SUSPENDED_20260101000000_ana"}, false); msg != "" {
		t.Errorf("a command waits for the one that started it: %s", msg)
	}
	asOther(t)
	if _, msg := LockAccounts("user-suspend", []string{"SUSPENDED_20260101000000_ana"}, false); !strings.Contains(msg, "user-delete is running") {
		t.Errorf("suspend during a delete: %q", msg)
	}
	if u, msg := LockAccounts("user-suspend", []string{"bob"}, false); msg != "" {
		t.Errorf("another account: %s", msg)
	} else {
		u()
	}
	asOther(t)
	go func() { time.Sleep(200 * time.Millisecond); unlock() }()
	if u, msg := LockAccounts("user-suspend", []string{"ana"}, false); msg != "" {
		t.Errorf("didn't wait for the delete to end: %s", msg)
	} else {
		u()
	}
}

func TestLongCommandsRefuseAtOnce(t *testing.T) {
	lockSetup(t, time.Minute)
	unlock, _ := LockAccounts("user-transfer", []string{"ana"}, false)
	defer unlock()
	asOther(t)
	start := time.Now()
	for _, shared := range []bool{false, true} {
		if _, msg := LockAccounts("user-change_plan", []string{"ana"}, shared); !strings.Contains(msg, "user-transfer is running") {
			t.Errorf("got %q", msg)
		}
	}
	if time.Since(start) > 5*time.Second {
		t.Error("it waited")
	}
}

func TestSharedAccountLocks(t *testing.T) {
	lockSetup(t, 300*time.Millisecond)
	a, _ := LockAccounts("domains-add", []string{"ana"}, true)
	asOther(t)
	b, msg := LockAccounts("domains-add", []string{"ana"}, true)
	if msg != "" {
		t.Errorf("two domains at once: %s", msg)
	}
	asOther(t)
	if _, msg := LockAccounts("user-delete", []string{"ana"}, false); msg == "" {
		t.Error("deleted while a domain is being added")
	}
	a()
	b()
	asOther(t)
	if u, msg := LockAccounts("user-delete", []string{"ana"}, false); msg != "" {
		t.Error(msg)
	} else {
		u()
	}
}

// a rename that can't get the second name lets go of the first
func TestRenameLetsGo(t *testing.T) {
	lockSetup(t, 200*time.Millisecond)
	bob, _ := LockAccounts("user-delete", []string{"bob"}, false)
	defer bob()
	asOther(t)
	if _, msg := LockAccounts("user-rename", []string{"ana", "bob"}, false); msg == "" {
		t.Fatal("renamed to a name that is being deleted")
	}
	asOther(t)
	if u, msg := LockAccounts("user-suspend", []string{"ana"}, false); msg != "" {
		t.Error(msg)
	} else {
		u()
	}
}
