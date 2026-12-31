package files

import (
	"os"
	"strings"
	"testing"

	"opencli/internal/conf"
	"opencli/internal/notify"
	"opencli/internal/reseller"
)

func TestLimitAlert(t *testing.T) {
	for _, c := range []struct {
		used, max int64
		want      string
	}{
		{5, 0, ""}, {89, 100, ""}, {90, 100, "You're close to your disk limit"}, {100, 100, "You've reached your disk limit"}, {1, 2, ""}, {2, 2, "You've reached your disk limit"},
	} {
		if got, _, _ := limitAlert("disk", c.used, c.max); got != c.want {
			t.Errorf("%d of %d: got %q, want %q", c.used, c.max, got, c.want)
		}
	}
}

func TestCalcLimitsTellsOnce(t *testing.T) {
	dir, set := notify.ResellerDir, reseller.Dir
	notify.ResellerDir, reseller.Dir = t.TempDir(), t.TempDir()
	defer func() { notify.ResellerDir, reseller.Dir = dir, set }()
	count := func() int { return strings.Count(conf.Read(notify.ResellerLog("alfa")), `"id"`) }
	calcLimits("alfa", 95, 100, 1, 10)
	os.Remove(notify.ResellerLog("alfa"))
	calcLimits("alfa", 96, 100, 1, 10)
	if count() != 0 {
		t.Fatal("a deleted notification came back")
	}
	calcLimits("alfa", 100, 100, 1, 10)
	calcLimits("alfa", 10, 100, 1, 10)
	if log := conf.Read(notify.ResellerLog("alfa")); count() != 1 || !strings.Contains(log, "resolved_at") {
		t.Fatalf("full and resolved again: %s", log)
	}
	calcLimits("alfa", 95, 100, 10, 10)
	if count() != 3 {
		t.Fatal("a limit that's close again is news, and so is the account limit")
	}
	os.WriteFile(reseller.NotifySettings("beta"), []byte("[DEFAULT]\nlimits=no\n"), 0o644)
	calcLimits("beta", 100, 100, 10, 10)
	if conf.Read(notify.ResellerLog("beta")) != "" {
		t.Fatal("turned off")
	}
}
