package sentinel

import (
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRebootCause(t *testing.T) {
	const (
		rebooted = "  203.0.113.5  Rebooted the server"
		viaAPI   = "  203.0.113.9  POST /api/server/reboot (via API)"
		old      = "2026-12-01 09:00:00  203.0.113.5  Updated plans\n"
		kernel   = "2026-12-30T08:00:00+0100 s1 kernel: Linux version 6.8.0"
		asked    = "2026-12-30T14:02:26+0100 s1 systemd-logind[700]: The system will reboot now!"
		going    = "2026-12-30T14:02:27+0100 s1 systemd-logind[700]: System is rebooting."
		sudo     = "2026-12-30T14:02:25+0100 s1 sudo:     bob : TTY=pts/0 ; PWD=/ ; USER=root ; COMMAND=/usr/sbin/reboot"
		unknown  = "Cause: restarted from inside the server. The OpenAdmin activity log doesn't show whether it was done from OpenAdmin."
		command  = "Cause: restarted with the reboot command or by another program on the server, not from Server reboot in OpenAdmin."
		alice    = "Cause: restarted from OpenAdmin by administrator alice (IP 203.0.113.5) at 2026-12-30 14:02:11"
		noClean  = "Cause: no clean shutdown in the logs, the server lost power or was hard reset (crash, host node failure or a forced reset from the provider's panel)."
	)
	zone := time.Local
	time.Local = time.FixedZone("CET", 3600)
	t.Cleanup(func() { time.Local = zone })
	dir := adminActivityDir
	t.Cleanup(func() { adminActivityDir = dir })
	boot := time.Date(2026, 12, 30, 14, 3, 0, 0, time.Local)
	clean := []string{kernel, asked, going}

	for name, c := range map[string]struct {
		markers []string
		logs    map[string]string
		mtime   string // of every log, after this boot when empty
		want    string
	}{
		"OpenAdmin":               {clean, map[string]string{"alice.log": old + "2026-12-30 14:02:11" + rebooted + "\n", "bob.log": old}, "", alice + "."},
		"OpenAdmin, UTC journal":  {[]string{kernel, "2026-12-30T13:02:26+00:00 s1 systemd-logind[700]: The system will reboot now!"}, map[string]string{"alice.log": "2026-12-30 14:02:11" + rebooted}, "", alice + "."},
		"timezone changed":        {clean, map[string]string{"alice.log": old + "2026-12-30 08:02:11" + rebooted + "\n"}, "2026-12-30T14:02:11+01:00", alice + "."},
		"first of two requests":   {clean, map[string]string{"alice.log": "2026-12-30 14:02:11" + rebooted, "bob.log": "2026-12-30 14:02:20" + rebooted}, "", alice + "."},
		"API":                     {clean, map[string]string{"alice.log": "2026-12-30 14:02:26" + viaAPI}, "", "Cause: restarted from the OpenAdmin API by administrator alice (IP 203.0.113.9) at 2026-12-30 14:02:26."},
		"no IP, name with dots":   {clean, map[string]string{"alice.log-x.log": "2026-12-30 14:02:11  0.0.0.0  Rebooted the server"}, "", "Cause: restarted from OpenAdmin by administrator alice.log-x at 2026-12-30 14:02:11."},
		"hard":                    {[]string{kernel}, map[string]string{"alice.log": "2026-12-30 14:02:11" + rebooted + "\n\x00\x00"}, "", alice + ", without a clean shutdown (hard reboot)."},
		"hard after a freeze":     {[]string{kernel, "2026-12-30T13:50:00+0100 s1 kernel: watchdog: BUG: soft LOCKUP"}, map[string]string{"alice.log": "2026-12-30 14:02:11" + rebooted}, "", alice + ", without a clean shutdown (hard reboot)."},
		"slow shutdown":           {[]string{kernel, strings.Replace(asked, "14:02", "13:32", 1), going}, map[string]string{"alice.log": "2026-12-30 13:32:11" + rebooted}, "", strings.Replace(alice, "14:02", "13:32", 1) + "."},
		"power loss":              {[]string{kernel}, map[string]string{"alice.log": old}, "", noClean},
		"command":                 {clean, map[string]string{"alice.log": old}, "", command},
		"command with sudo":       {[]string{kernel, sudo, asked}, map[string]string{"alice.log": old}, "", "Cause: restarted with a command on the server (bob ran /usr/sbin/reboot), not from Server reboot in OpenAdmin."},
		"failed in OpenAdmin":     {clean, map[string]string{"alice.log": "2026-12-30 14:01:11" + rebooted + " (failed)"}, "", command},
		"reboot in another entry": {clean, map[string]string{"alice.log": "2026-12-30 14:02:11  203.0.113.5  Edited plan 'Rebooted the server'"}, "", command},
		"earlier boot":            {[]string{strings.Replace(kernel, "08:00", "14:00", 1), asked}, map[string]string{"alice.log": "2026-12-30 13:59:30" + rebooted}, "", command},
		"earlier today":           {clean, map[string]string{"alice.log": "2026-12-30 09:00:00" + rebooted}, "", command},
		"maybe held back":         {[]string{kernel, going}, map[string]string{"alice.log": "2026-12-30 13:40:00" + rebooted}, "", unknown},
		"no folder":               {clean, nil, "", unknown},
		"empty folder":            {clean, map[string]string{}, "", unknown},
		"emptied log":             {clean, map[string]string{"alice.log": old, "bob.log": ""}, "", unknown},
		"starts after the boot":   {clean, map[string]string{"alice.log": "2026-12-30 14:04:00" + rebooted}, "", unknown},
		"rotated":                 {clean, map[string]string{"alice.log": "", "alice.log.1": "2026-12-30 14:02:11" + rebooted}, "", alice + "."},
		"rotated and packed":      {clean, map[string]string{"alice.log.2.gz": "2026-12-30 14:02:11" + rebooted}, "", alice + "."},
		"unreadable":              {clean, map[string]string{"alice.log": old, "bob.log": "DIR"}, "", unknown},
		"unattended-upgrades":     {[]string{kernel, "2026-12-30T14:02:20+0100 s1 unattended-upgrade[9]: Rebooting, reboot required", asked}, map[string]string{"alice.log": old}, "", "Cause: automatic reboot by unattended-upgrades after installing updates."},
		"powered off":             {[]string{kernel, "2026-12-30T14:02:26+0100 s1 systemd-logind[700]: The system will power off now!"}, map[string]string{"alice.log": old}, "", "Cause: powered off from inside the server (shutdown/poweroff command)."},
	} {
		t.Run(name, func(t *testing.T) {
			adminActivityDir = filepath.Join(t.TempDir(), "activity")
			if c.logs != nil {
				os.Mkdir(adminActivityDir, 0o700)
			}
			mtime := boot.Add(time.Hour)
			if c.mtime != "" {
				mtime, _ = time.Parse(time.RFC3339, c.mtime)
			}
			for f, text := range c.logs {
				p := filepath.Join(adminActivityDir, f)
				switch {
				case text == "DIR": // can't be read as a file, also when the tests run as root
					os.Mkdir(p, 0o700)
				case strings.HasSuffix(f, ".gz"):
					w, _ := os.Create(p)
					gz := gzip.NewWriter(w)
					gz.Write([]byte(text))
					gz.Close()
					w.Close()
				default:
					os.WriteFile(p, []byte(text), 0o600)
				}
				if err := os.Chtimes(p, mtime, mtime); err != nil {
					t.Fatal(err)
				}
			}
			got, _, _ := strings.Cut(rebootCause(boot, c.markers, "2026-12-30T14:02:30+0100"), "\n")
			if got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}
