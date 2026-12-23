package update

import "testing"

func TestCaddyAdminPending(t *testing.T) {
	compose := "  caddy:\n    environment:\n      - CADDY_ADMIN=unix//run/caddy-admin.sock\n"
	for _, c := range []struct {
		name, compose, env string
		want               bool
	}{
		{"compose changed", compose, "PATH=/bin\n", true},
		{"already recreated", compose, "CADDY_ADMIN=unix//run/caddy-admin.sock\n", false},
		{"old compose file", "  caddy:\n", "PATH=/bin\n", false},
	} {
		if got := caddyAdminPending(c.compose, c.env); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
