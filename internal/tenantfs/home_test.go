package tenantfs

import (
	"os"
	"testing"
)

// the account owns its home and can swap any folder in it for a link
func TestLinkedVolumeDoesNotLeaveHome(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to make links of another user")
	}
	old := homes
	defer func() { homes = old }()
	base := t.TempDir()
	homes = base + "/home"
	etc := base + "/etc"
	vol := homes + "/ana/docker-data/volumes/ana_webserver_data"
	os.MkdirAll(vol, 0o755)
	os.MkdirAll(etc, 0o755)
	os.WriteFile(etc+"/a.com.conf", []byte("theirs"), 0o600)
	root := vol + "/_data"
	read := func() string { b, _ := os.ReadFile(etc + "/a.com.conf"); return string(b) }

	os.Symlink(etc, root)
	os.Lchown(root, 1005, 1005)
	if err := Write(root, root+"/a.com.conf", 0o644, []byte("x")); err == nil || read() != "theirs" {
		t.Fatalf("wrote through the account's link: %v %q", err, read())
	}
	if b, err := Read(root, root+"/a.com.conf"); err == nil {
		t.Fatalf("read through the account's link: %q", b)
	}
	if err := Chown(vol, root, "1005:1005"); err == nil {
		t.Fatal("chowned the target of a link")
	}
	// further up too
	os.Remove(root)
	os.MkdirAll(etc+"/volumes/ana_webserver_data/_data", 0o755)
	os.RemoveAll(homes + "/ana/docker-data")
	os.Symlink(etc, homes+"/ana/docker-data")
	os.Lchown(homes+"/ana/docker-data", 1005, 1005)
	if err := Write(root, root+"/b.conf", 0o644, []byte("x")); err == nil {
		t.Fatal("wrote through a link higher up")
	}
	// the administrator may keep docker-data on another disk
	os.Lchown(homes+"/ana/docker-data", 0, 0)
	if err := Write(root, root+"/b.conf", 0o644, []byte("x")); err != nil {
		t.Fatal(err)
	}
	// a link that stays in the home is the account's own business
	os.Remove(homes + "/ana/docker-data")
	os.MkdirAll(vol, 0o755)
	os.MkdirAll(homes+"/ana/www", 0o755)
	os.Symlink(homes+"/ana/www", root)
	os.Lchown(root, 1005, 1005)
	if err := Write(root, root+"/c.conf", 0o644, []byte("x")); err != nil {
		t.Fatal(err)
	}
}
