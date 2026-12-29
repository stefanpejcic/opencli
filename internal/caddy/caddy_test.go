package caddy

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"opencli/internal/conf"
)

func fake(t *testing.T, fn func() error) *atomic.Int32 {
	t.Helper()
	oldRun, oldDir := run, conf.LockDir
	conf.LockDir = t.TempDir()
	t.Cleanup(func() { run, conf.LockDir = oldRun, oldDir })
	var n atomic.Int32
	run = func(time.Duration) (string, error) {
		n.Add(1)
		return "", fn()
	}
	return &n
}

func TestReloadsThatWaitShareOne(t *testing.T) {
	var file, loaded atomic.Int32
	n := fake(t, func() error {
		v := file.Load()
		time.Sleep(100 * time.Millisecond)
		loaded.Store(v)
		return nil
	})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			mine := file.Add(1)
			if _, err := Reload(10 * time.Second); err != nil {
				t.Error(err)
			}
			if loaded.Load() < mine {
				t.Errorf("returned before change %d was loaded", mine)
			}
		})
	}
	wg.Wait()
	if got := n.Load(); got > 4 {
		t.Errorf("%d reloads for 20 changes made at once", got)
	}
}

func TestReloadAfterReloadRunsAgain(t *testing.T) {
	n := fake(t, func() error { return nil })
	Reload(time.Second)
	Reload(time.Second)
	if n.Load() != 2 {
		t.Fatalf("%d reloads, a later change needs its own", n.Load())
	}
}

func TestFailedReloadIsNotShared(t *testing.T) {
	n := fake(t, func() error { time.Sleep(20 * time.Millisecond); return errors.New("bad config") })
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, err := Reload(5 * time.Second); err == nil {
				t.Error("a failure was reported as success")
			}
		})
	}
	wg.Wait()
	if n.Load() != 3 {
		t.Fatalf("%d reloads, want 3", n.Load())
	}
}
