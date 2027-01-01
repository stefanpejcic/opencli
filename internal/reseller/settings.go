// ##############################################################################
// Script Name: internal/reseller/settings.go
// Description: Branding, nameservers and theme a reseller sets for the accounts they own.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 31.12.2026
// Last Modified: 31.12.2026
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package reseller

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"

	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

// Setting is one value of the reseller's file that also goes into the .env of every account they own, --Key= sets it
type Setting struct {
	Key, Env string
	valid    func(string) bool
	hint     string
}

const urlHint = "use a plain http:// or https:// URL without quotes, spaces, $, ` or \\."

// Settings are written into the accounts because the panel can't read the resellers folder
var Settings = []Setting{
	{"brand_name", "RESELLER_BRAND_NAME", brandNameValid, "use up to 60 characters without quotes, $, ` or \\."},
	{"logo_url", "RESELLER_LOGO_URL", urlValid, urlHint},
	{"logo_dark_url", "RESELLER_LOGO_DARK_URL", urlValid, urlHint},
	{"favicon_url", "RESELLER_FAVICON_URL", urlValid, urlHint},
	{"support_url", "RESELLER_SUPPORT_URL", supportURLValid, "use a http:// or https:// URL or mailto: with an address."},
	{"ns1", "RESELLER_NS1", hostValid, hostHint},
	{"ns2", "RESELLER_NS2", hostValid, hostHint},
	{"ns3", "RESELLER_NS3", hostValid, hostHint},
	{"ns4", "RESELLER_NS4", hostValid, hostHint},
	{"theme", "RESELLER_THEME", themeValid, "it has to be default or an installed theme."},
}

const hostHint = "use a hostname like ns1.example.com."

// ThemesDir has a folder with a readme.txt for each installed panel theme
var ThemesDir = "/etc/openpanel/openpanel/templates"

// builtinTheme comes with OpenPanel and needs no folder
const builtinTheme = "graphite"

var (
	plainURL  = rx.New(`^https?://[A-Za-z0-9._~:/?#@!&()*+,;=%\[\]-]+$`)
	mailtoURL = rx.New(`^mailto:[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+$`)
	brandName = rx.New("^[^\\x00-\\x1f\\x7f\"'$`\\\\]*$")
	hostName  = rx.New(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])$`)
	themeName = rx.New(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
)

func urlValid(v string) bool { return len(v) <= 2048 && plainURL.MatchString(v) }
func supportURLValid(v string) bool {
	return urlValid(v) || (len(v) <= 254 && mailtoURL.MatchString(v))
}
func hostValid(v string) bool { return len(v) <= 253 && hostName.MatchString(v) }
func brandNameValid(v string) bool {
	return len([]rune(v)) <= 60 && v == strings.TrimSpace(v) && brandName.MatchString(v)
}

func themeValid(v string) bool {
	return v == "default" || v == builtinTheme || (themeName.MatchString(v) && conf.IsFile(ThemesDir+"/"+v+"/readme.txt"))
}

// Normalize cleans a value from the command line and checks it, empty is always fine and means the server's own
func (s Setting) Normalize(v string) (string, error) {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(s.Key, "ns") {
		v = strings.TrimSuffix(strings.ToLower(v), ".")
	}
	if v != "" && !s.valid(v) {
		return "", errors.New("Invalid --" + s.Key + ", " + s.hint)
	}
	return v, nil
}

// values are the reseller's settings by key, ones that wouldn't pass the check anymore are left out
func values(owner string) map[string]string {
	out := map[string]string{}
	if owner == "" || owner == "root" || strings.ContainsAny(owner, "/\\") {
		return out
	}
	o, err := Load(Dir + "/" + owner + ".json")
	if err != nil {
		return out
	}
	for _, s := range Settings {
		if v, err := s.Normalize(o.Str(s.Key)); err == nil && v != "" {
			out[s.Key] = v
		}
	}
	return out
}

// Nameservers are the ones the reseller set for their accounts, nil when it's the server's
func Nameservers(owner string) []string {
	v := values(owner)
	if v["ns1"] == "" || v["ns2"] == "" {
		return nil
	}
	ns := []string{v["ns1"], v["ns2"]}
	for _, k := range []string{"ns3", "ns4"} {
		if v[k] != "" {
			ns = append(ns, v[k])
		}
	}
	return ns
}

// drops the old lines, adds the ones in $@ and leaves the file alone when nothing changed
const envScript = `
        f="$1"; shift
        [[ -f "$f" ]] || exit 1
        t=$(mktemp "$f.XXXXXX") || exit 1
        trap 'rm -f "$t"' EXIT
        { grep -vE "^RESELLER_(BRAND_NAME|LOGO_URL|LOGO_DARK_URL|FAVICON_URL|SUPPORT_URL|NS[1-4]|THEME)=" "$f"; for l in "$@"; do printf '%s\n' "$l"; done; } > "$t"
        [[ -s "$t" ]] || exit 1
        cmp -s "$t" "$f" || cat "$t" > "$f"
    `

func envLines(owner string) []string {
	v := values(owner)
	var out []string
	for _, s := range Settings {
		if v[s.Key] != "" {
			out = append(out, s.Env+`="`+v[s.Key]+`"`)
		}
	}
	return out
}

// SyncEnv writes the owner's settings into an account's .env as the account's own uid, so a planted symlink can't reach root files
func SyncEnv(envFile, owner string) bool {
	st, err := os.Stat(dirOf(envFile))
	if err != nil {
		return false
	}
	s := st.Sys().(*syscall.Stat_t)
	if s.Uid < 1000 {
		return false
	}
	args := []string{"--reuid=" + strconv.Itoa(int(s.Uid)), "--regid=" + strconv.Itoa(int(s.Gid)), "--clear-groups", "--",
		"bash", "-c", envScript, "_", envFile}
	return sh.C("setpriv", append(args, envLines(owner)...)...).OK()
}

// SyncAccount gives an account the settings of whoever owns it now, or takes the old owner's away
func SyncAccount(username string) bool {
	row := db.Cmd("SELECT server, IFNULL(owner,'') FROM users WHERE username='"+db.Escape(username)+"' LIMIT 1;", "-N", "-B").NoErr().Str()
	ctx, owner, _ := strings.Cut(row, "\t")
	return ctx != "" && SyncEnv("/home/"+ctx+"/.env", owner)
}

func dirOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i > 0 {
		return p[:i]
	}
	return "."
}
