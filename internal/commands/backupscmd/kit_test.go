package backupscmd

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	v2 "opencli/internal/backupsv2"
	"opencli/internal/cli"
)

// server is one machine of two, switched by its folders
func server(t *testing.T, tmp string) {
	setup(t)
	v2.Dir, v2.StateDir, v2.KeysDir = tmp+"/v2", tmp+"/state", tmp+"/keys"
	planOf = func(string) string { return "Small" }
}

func withStdin(t *testing.T, v any, fn func()) {
	b, _ := json.Marshal(v)
	f, err := os.CreateTemp(t.TempDir(), "in")
	if err != nil {
		t.Fatal(err)
	}
	f.Write(b)
	f.Seek(0, 0)
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old; f.Close() }()
	fn()
}

func adminDest(t *testing.T, where string) {
	c := v2.Defaults()
	c.Enabled = true
	c.Destination = v2.Destination{Type: "local", Values: map[string]string{"LOCAL_PATH": where}}
	if err := v2.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
}

func TestHandoffAndTakeover(t *testing.T) {
	one, two := t.TempDir(), t.TempDir()
	server(t, one)
	adminDest(t, "/backup-one")
	v2.SaveEnrolled("ann", v2.Enrolled{Enabled: true, Paused: true, OldOff: true})
	key, err := v2.EnsureKey("ann")
	if err != nil {
		t.Fatal(err)
	}
	out, err := handoff([]string{"--account=ann"})
	if err != nil {
		t.Fatal(err)
	}
	k := out.(v2.Kit)
	if k.Key == nil || *k.Key != key || !k.Enrolled.Enabled || !k.Enrolled.Paused || k.Settings.Destination.Values["LOCAL_PATH"] != "/backup-one" || k.Account.Plan != "Small" {
		t.Fatalf("%+v", k)
	}
	// nothing runs here any more, the old system doesn't wake up either
	for _, name := range []string{"enable", "resume", "run", "check", "prune"} {
		if code := cli.Lookup("backups-" + name).Run([]string{"--account=ann", "--json"}); code != 1 {
			t.Errorf("backups-%s works after the handoff", name)
		}
	}
	if _, err := v2.Open("ann", "backup", k.Settings, nil); !errors.Is(err, v2.ErrMoved) {
		t.Errorf("open: %v", err)
	}
	if !v2.TakesOver("ann") {
		t.Error("the old backups came back")
	}
	all, _ := readAccounts()
	if d := due(all, time.Now().AddDate(0, 0, 2)); len(d) != 0 {
		t.Errorf("due: %v", d)
	}
	// a second handoff gives the same kit
	if again, err := handoff([]string{"--account=ann"}); err != nil || !again.(v2.Kit).Enrolled.Paused || *again.(v2.Kit).Key != key {
		t.Errorf("%v %+v", err, again)
	}

	server(t, two)
	adminDest(t, "/backup-two")
	other, _ := v2.EnsureKey("ann")
	withStdin(t, k, func() {
		if out, err := takeover([]string{"--account=ann"}); err != nil || strings.Contains(out.(string), key.Password) {
			t.Errorf("%v %v", out, err)
		}
	})
	if got, _ := v2.LoadKey("ann"); got != key {
		t.Errorf("the key is %+v", got)
	}
	kept := false
	files, _ := os.ReadDir(v2.KeysDir)
	for _, f := range files {
		b, _ := os.ReadFile(v2.KeysDir + "/" + f.Name())
		kept = kept || strings.Contains(string(b), other.Password)
	}
	if !kept {
		t.Error("the key that was here is gone")
	}
	if e := v2.LoadEnrolled("ann"); !e.Enabled || !e.Paused || e.Moved != nil {
		t.Errorf("%+v", e)
	}
	// older backups are read from where they are, new ones go where this server sends them
	if c, _, _ := v2.ForReading("ann", ""); c.Destination.Values["LOCAL_PATH"] != "/backup-one" {
		t.Errorf("read from %v", c.Destination)
	}
	if c, _, _ := v2.ForAccount("ann", ""); c.Destination.Values["LOCAL_PATH"] != "/backup-two" {
		t.Errorf("write to %v", c.Destination)
	}

	// the move is cancelled
	server(t, one)
	if _, err := handoff([]string{"--account=ann", "--undo"}); err != nil {
		t.Fatal(err)
	}
	if e := v2.LoadEnrolled("ann"); !e.Enabled || !e.Paused || !e.OldOff || e.Moved != nil {
		t.Errorf("after undo: %+v", e)
	}
	if _, err := handoff([]string{"--account=ann", "--undo"}); err != nil {
		t.Errorf("second undo: %v", err)
	}
}

func TestKitIsForTheAdmin(t *testing.T) {
	server(t, t.TempDir())
	v2.EnsureKey("ben")
	for name, fn := range map[string]func([]string) (any, error){"kit": kit, "handoff": handoff, "takeover": takeover, "recover": recoverAccount} {
		if _, err := fn([]string{"--account=ben", "--reseller=bob"}); !errors.Is(err, errAdminOnly) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if v2.LoadEnrolled("ben").Moved != nil {
		t.Error("a reseller handed an account over")
	}
	if out, err := kit([]string{"--all"}); err != nil || len(out.([]v2.Kit)) != 1 {
		t.Errorf("%v %v", out, err)
	}
}

func TestRecoverRefuses(t *testing.T) {
	server(t, t.TempDir())
	adminDest(t, "/backup")
	v2.EnsureKey("ann")
	out, _ := kit([]string{"--account=ann"})
	k := out.(v2.Kit)
	before, _ := v2.LoadKey("ann")
	makeAccount = func(string, string, string) error { t.Error("an account was made"); return nil }
	systemUserExists = func(ctx string) bool { return ctx == "taken" }
	try := func(k any, args ...string) {
		t.Helper()
		withStdin(t, k, func() {
			if _, err := recoverAccount(args); err == nil {
				t.Errorf("taken: %v", args)
			}
		})
	}
	try(k, "--account=ann")
	try(k, "--account=ann", "--as=ben")
	try(k, "--account=ann", "--as=cat")
	try(k, "--account=ann", "--as=taken")
	try(k, "--account=ann", "--as=../x")
	try(k, "--account=ann", "--as=")
	try(k, "--account=zed")
	try(map[string]any{"version": 1, "account": map[string]string{"username": "zed", "context": "zed"}}, "--account=zed")
	bad := k
	bad.Account.Context = "../etc"
	try(bad, "--account=ann")
	badKey := *k.Key
	badKey.Folder = "../../x"
	bad = k
	bad.Key = &badKey
	try(bad, "--account=ann", "--as=fresh")
	if now, _ := v2.LoadKey("ann"); now != before {
		t.Error("the key of the existing account changed")
	}
	// the destination doesn't answer, so nothing may stay behind
	k.Account.Username, k.Account.Context = "zed", "zed"
	v2.Image = "invalid.example.com/none:0"
	try(k, "--account=zed")
	if _, err := v2.LoadKey("zed"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a key was left: %v", err)
	}
	if left, _ := os.ReadDir(v2.StateDir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	if e := v2.LoadEnrolled("zed"); e.Enabled {
		t.Error("left enrolled")
	}
}

func TestDeletedAccountKeepsItsKey(t *testing.T) {
	server(t, t.TempDir())
	adminDest(t, "/backup")
	old, _ := v2.EnsureKey("ann")
	v2.SaveEnrolled("ann", v2.Enrolled{Enabled: true})
	out, _ := kit([]string{"--account=ann"})
	if err := v2.Retire(out.(v2.Kit)); err != nil {
		t.Fatal(err)
	}
	if v2.LoadEnrolled("ann").Enabled {
		t.Error("the next account with this name would be backed up")
	}
	fresh, _ := v2.EnsureKey("ann")
	if fresh.Folder == old.Folder || fresh.Password == old.Password {
		t.Error("the next account with this name opens the old backups")
	}
	list, _ := kit([]string{"--deleted"})
	if ks := list.([]v2.Kit); len(ks) != 1 || *ks[0].Key != old || ks[0].Deleted == "" {
		t.Errorf("%+v", list)
	}
}
