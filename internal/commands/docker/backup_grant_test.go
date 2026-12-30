package docker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"opencli/internal/grant"
)

func TestBackupGrant(t *testing.T) {
	d := t.TempDir()
	k, p, r, e := grant.KeyFile, grant.PubFile, grant.RevokedFile, grant.EnforceFile
	grant.KeyFile, grant.PubFile, grant.RevokedFile, grant.EnforceFile = filepath.Join(d, "k"), filepath.Join(d, "p"), filepath.Join(d, "revoked", "list.json"), filepath.Join(d, "enforce")
	t.Cleanup(func() { grant.KeyFile, grant.PubFile, grant.RevokedFile, grant.EnforceFile = k, p, r, e })

	now := time.Now()
	if g, _, err := backupGrant("ana", "ana1", now); g != "" || err != nil {
		t.Fatalf("not enforced: %q %v", g, err)
	}
	os.WriteFile(grant.EnforceFile, nil, 0o644)
	g, end, err := backupGrant("ana", "ana1", now)
	if err != nil {
		t.Fatal(err)
	}
	var agent grant.Set
	if _, err := agent.Add(g, now); err != nil {
		t.Fatal(err)
	}
	if !agent.HasContext("ana1", now) || agent.HasContext("bob", now) {
		t.Fatal("the grant should be for its own account only")
	}
	if agent.HasContext("ana1", now.Add(backupGrantTTL)) {
		t.Fatal("the grant outlives its hour")
	}
	if _, err := agent.Add(g, now); err != nil {
		t.Fatal(err)
	}
	end()
	if agent.HasContext("ana1", time.Now()) {
		t.Fatal("the grant works after the reindex")
	}
	if _, err := grant.ParseFull(g, time.Now()); !errors.Is(err, grant.ErrRevoked) {
		t.Fatalf("want revoked, got %v", err)
	}
}
