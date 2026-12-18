package podman

import (
	"os"
	"path/filepath"
	"testing"
)

func writeStore(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSharedLayersLastHolder(t *testing.T) {
	shared, root, home := t.TempDir(), t.TempDir(), t.TempDir()
	writeStore(t, shared, map[string]string{
		"overlay-layers/layers.json": `[{"id":"alpine"},{"id":"redis","parent":"alpine"},{"id":"nginx","parent":"alpine"},
			{"id":"debian"},{"id":"mysql","parent":"debian"},{"id":"busybox"},{"id":"whole"}]`,
		"overlay-images/images.json": `[{"id":"i-redis","layer":"redis"},{"id":"i-nginx","layer":"nginx"},{"id":"i-mysql","layer":"mysql"},
			{"id":"i-busybox","layer":"busybox"},{"id":"i-whole","layer":"whole"}]`,
	})
	writeStore(t, root, map[string]string{
		"overlay-layers/layers.json": `[{"id":"caddy","parent":"alpine"}]`,
		"overlay-images/images.json": `[{"id":"i-caddy","layer":"caddy"},{"id":"i-whole","layer":"whole"}]`,
	})
	writeStore(t, home, map[string]string{"overlay-layers/volatile-layers.json": `[{"id":"ctr","parent":"debian"}]`})

	s, err := readSharedLayers(shared, []string{root, home})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"i-redis": false, "i-nginx": false, "i-mysql": true, "i-busybox": false, "i-whole": true} {
		if got := s.lastHolder(id); got != want {
			t.Errorf("%s: got %v, want %v", id, got, want)
		}
	}
	// with redis gone nginx is the only one left with the Alpine layer caddy is built on
	delete(s.chain, "i-redis")
	if !s.lastHolder("i-nginx") {
		t.Error("i-nginx should be kept once i-redis is removed")
	}

	writeStore(t, home, map[string]string{"overlay-layers/layers.json": `[{"id":`})
	if _, err := readSharedLayers(shared, []string{root, home}); err == nil {
		t.Error("a layers.json that can't be parsed should stop the cleanup")
	}
}

func TestSharedImagesInUse(t *testing.T) {
	shared, home := t.TempDir(), t.TempDir()
	writeStore(t, shared, map[string]string{
		"overlay-layers/layers.json": `[{"id":"old"},{"id":"rm"},{"id":"free"}]`,
		"overlay-images/images.json": `[{"id":"i-old","layer":"old"},{"id":"i-rm","layer":"rm"},{"id":"i-free","layer":"free"}]`,
	})
	writeStore(t, home, map[string]string{
		"overlay-containers/containers.json":          `[{"id":"c1","image":"i-old"}]`,
		"overlay-containers/volatile-containers.json": `[{"id":"c2","image":"i-rm"}]`,
	})
	s, err := readSharedImages(shared, []string{home})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"i-old": true, "i-rm": true, "i-free": false} {
		if got := s.InUse(id); got != want {
			t.Errorf("%s: got %v, want %v", id, got, want)
		}
	}
	writeStore(t, home, map[string]string{"overlay-containers/containers.json": `[{`})
	if _, err := readSharedImages(shared, []string{home}); err == nil {
		t.Error("a containers.json that can't be parsed should stop the cleanup")
	}
}
