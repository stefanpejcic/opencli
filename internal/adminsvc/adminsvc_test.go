package adminsvc

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

type fake struct {
	pid               string
	signals, restarts int
	onSignal          func()
}

func setup(t *testing.T, f *fake) string {
	t.Helper()
	dir := t.TempDir()
	oHF, oEF, oRF, oW := HandoverFile, HandoverErrFile, RestartFlag, HandoverWait
	oM, oS, oR, oA := MainPID, Signal, Restart, Active
	HandoverFile, HandoverErrFile, RestartFlag = filepath.Join(dir, "h"), filepath.Join(dir, "e"), filepath.Join(dir, "flag")
	HandoverWait = 3 * time.Second
	MainPID = func() string { return f.pid }
	Signal = func(string) bool { f.signals++; f.onSignal(); return true }
	Restart = func() bool { f.restarts++; return true }
	Active = func() bool { return true }
	t.Cleanup(func() {
		HandoverFile, HandoverErrFile, RestartFlag, HandoverWait = oHF, oEF, oRF, oW
		MainPID, Signal, Restart, Active = oM, oS, oR, oA
	})
	return dir
}

func TestReloadHandsOver(t *testing.T) {
	f := &fake{pid: "10"}
	f.onSignal = func() { f.pid = "11"; os.WriteFile(HandoverFile, []byte("11\n"), 0o644) }
	setup(t, f)
	os.WriteFile(HandoverFile, []byte("10\n"), 0o644)
	os.WriteFile(RestartFlag, []byte("x"), 0o644)
	if r := Reload(); r != Reloaded || f.restarts != 0 || f.signals != 1 {
		t.Fatalf("r=%v %+v", r, f)
	}
	if _, err := os.Stat(RestartFlag); err == nil {
		t.Fatal("restart notice kept")
	}
}

func TestReloadOldOpenAdminRestarts(t *testing.T) {
	f := &fake{pid: "10", onSignal: func() {}}
	setup(t, f)
	// no handover file: before 2.0.39, SIGHUP would kill it
	if r := Reload(); r != Restarted || f.signals != 0 || f.restarts != 1 {
		t.Fatalf("r=%v %+v", r, f)
	}
}

func TestReloadBusyWaits(t *testing.T) {
	f := &fake{pid: "10"}
	f.onSignal = func() { os.WriteFile(HandoverErrFile, []byte("busy: an account is being moved\n"), 0o644) }
	setup(t, f)
	os.WriteFile(HandoverFile, []byte("10\n"), 0o644)
	if r := Reload(); r != Later || f.restarts != 0 {
		t.Fatalf("r=%v %+v", r, f)
	}
	if _, err := os.Stat(RestartFlag); err != nil {
		t.Fatal("no restart notice")
	}
}

func TestReloadFailedHandoverRestarts(t *testing.T) {
	f := &fake{pid: "10"}
	f.onSignal = func() { os.WriteFile(HandoverErrFile, []byte("failed: exec\n"), 0o644) }
	setup(t, f)
	os.WriteFile(HandoverFile, []byte("10\n"), 0o644)
	if r := Reload(); r != Restarted || f.restarts != 1 {
		t.Fatalf("r=%v %+v", r, f)
	}
}

func TestReloadStoppedIsLeftAlone(t *testing.T) {
	f := &fake{pid: "0", onSignal: func() {}}
	setup(t, f)
	Active = func() bool { return false }
	if r := Reload(); r != Stopped || f.restarts != 0 || f.signals != 0 {
		t.Fatalf("r=%v %+v", r, f)
	}
}
