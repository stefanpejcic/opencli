package userreport

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPHPIniDiffOldDefaults(t *testing.T) {
	const key = "opcache.memory_consumption"
	for _, c := range []struct {
		name, def, user string
		want            [][4]string
	}{
		{"account from before the new default", key + "=256\n", key + " = 128\n", nil},
		{"same as the template", key + "=256\n", key + "=256\n", nil},
		{"set by the user", key + "=256\n", key + "=64\n", [][4]string{{"changed", key, "256", "64"}}},
		{"template not updated yet", key + "=128\n", key + "=256\n", [][4]string{{"changed", key, "128", "256"}}},
		{"admin's own template", key + "=512\n", key + "=128\n", [][4]string{{"changed", key, "512", "128"}}},
		{"removed", key + "=256\n", "", [][4]string{{"removed", key, "256", ""}}},
		{"other keys still show", "memory_limit=256\n", "memory_limit=128\n", [][4]string{{"changed", "memory_limit", "256", "128"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			def, user := filepath.Join(dir, "def.ini"), filepath.Join(dir, "user.ini")
			for f, s := range map[string]string{def: c.def, user: c.user} {
				if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := phpIniDiff(def, user); !reflect.DeepEqual(got, c.want) {
				t.Errorf("phpIniDiff() = %v, want %v", got, c.want)
			}
		})
	}
}
