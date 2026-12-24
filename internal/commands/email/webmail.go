// ##############################################################################
// Script Name: internal/commands/email/webmail.go
// Description: Display or update the domain used for accessing webmail, or switch the webmail client.
// Usage: opencli email-webmail [--debug] [domain <domain>] [client [roundcube|golub]]
// Author: Stefan Pejcic
// Created: 18.08.2024
// Last Modified: 27.11.2026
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

package email

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/podman"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "email-webmail",
		Desc:  "Display or update the domain used for accessing webmail, or switch the webmail client.",
		Usage: "opencli email-webmail [--debug] [domain <domain>] [client [roundcube|golub]]",
		Docs:  "https://openpanel.com/docs/opencli/email/",
		Run:   webmail,
	})
}

const (
	wmProxyFile = "/etc/openpanel/caddy/redirects.conf"
	wmDomainDir = "/etc/openpanel/caddy/domains/"
)

var (
	wmDomainRe = rx.New(`^([a-zA-Z0-9-]+\.)+[a-zA-Z]{2,}$`)
	wmIPRe     = rx.New(`^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$`)
	wmRedirRe  = rx.New(`^redir @webmail https?://[^ ]+`)
)

func wmUsage() {
	fmt.Println("Usage: opencli email-webmail [--debug] [domain <domain>] [client [roundcube|golub]]")
	fmt.Println()
	fmt.Println("Examples:")
	fmt.Println("  opencli email-webmail                            # Display webmail domain.")
	fmt.Println("  opencli email-webmail domain webmail.example.com # Set webmail.example.com as domain.")
	fmt.Println("  opencli email-webmail client                     # Display the webmail client: roundcube or golub.")
	fmt.Println("  opencli email-webmail client golub               # Switch the webmail client to Golub.")
	fmt.Println("")
	cli.Exit(1)
}

func webmail(args []string) int {
	if len(args) > 2 {
		wmUsage()
	}
	debug := false
	requireEnterprise(msgUnlimited, 1)

	for len(args) > 0 {
		switch args[0] {
		case "--debug":
			fmt.Println("")
			fmt.Println("----------------- DISPLAY DEBUG INFORMATION ------------------")
			fmt.Println("")
			debug = true
		case "client":
			return wmClient(args[1:])
		case "domain":
			args = args[1:]
			if len(args) == 0 || args[0] == "" {
				fmt.Println("Error: No domain specified after 'domain'.")
				fmt.Println("Usage: opencli email-webmail domain mail.example.com")
				return 1
			}
			wmUpdate(args[0], debug)
		default:
			fmt.Printf("Invalid option: %s\n", args[0])
			wmUsage()
		}
		if len(args) > 0 {
			args = args[1:]
		}
	}

	if !conf.IsFile(wmProxyFile) {
		fmt.Printf("Configuration file not found at %s\n", wmProxyFile)
		return 1
	}
	// grab the domain out of the /webmail redir line
	var doms []string
	for _, l := range recLines(conf.Read(wmProxyFile)) {
		if !strings.HasPrefix(l, "redir @webmail") {
			continue
		}
		d := ""
		if f := awkFields(l); len(f) > 2 {
			d = f[2]
		}
		d = strings.Replace(d, "https://", "", 1)
		d = strings.Replace(d, "http://", "", 1)
		if i := strings.Index(d, ":"); i >= 0 {
			d = d[:i]
		}
		doms = append(doms, d)
	}
	domain := strings.TrimRight(strings.Join(doms, "\n"), "\n")
	if domain == "" {
		fmt.Println("No domain configured for /webmail")
		return 0
	}
	fmt.Println(domain)
	return 0
}

func wmUpdate(newDomain string, debug bool) {
	os.MkdirAll(wmDomainDir, 0o755)
	if !wmDomainRe.MatchString(newDomain) {
		// kept as is, this is the error the command always printed here
		fmt.Fprintln(os.Stderr, "/usr/local/opencli/email/webmail.sh: line 89: log_error: command not found")
		wmUsage()
	}
	if !conf.IsFile(wmProxyFile) {
		cli.Fail("Error: Caddy file not found at %s", wmProxyFile)
	}
	const caddyfile = "/etc/openpanel/caddy/Caddyfile"
	re := wmHostRe(newDomain)
	// not used by system domains, the webmail block itself doesn't count: the installer already writes webmail.<hostname> there
	if conf.IsFile(caddyfile) && re.MatchString(wmStripBlock(conf.Read(caddyfile))) {
		cli.Fail("Error: Rejecting to save domain '%s' as it is already used for another system service.", newDomain)
	}
	// and not in user domains
	used := false
	filepath.WalkDir(wmDomainDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && re.MatchString(conf.Read(p)) {
			used = true
			return filepath.SkipAll
		}
		return nil
	})
	if used {
		cli.Fail("Error: Aborting - domain '%s' is already associated with an existing user. Remove the domain from that user before continuing.", newDomain)
	}

	proxy := conf.Read(wmProxyFile)
	has := false
	for _, l := range strings.Split(proxy, "\n") {
		if strings.HasPrefix(l, "redir @webmail") {
			has = true
		}
	}
	if !has {
		cli.Fail("Error: No redir @webmail line found in %s", wmProxyFile)
	}
	if debug {
		fmt.Printf("Updating webmail redirect domain to: %s\n", newDomain)
	}
	proto := "https"
	if wmIPRe.MatchString(newDomain) {
		proto = "http"
	}
	lines := strings.SplitAfter(proxy, "\n")
	for i, l := range lines {
		if loc := wmRedirRe.FindStringIndex(l); loc != nil {
			lines[i] = "redir @webmail " + proto + "://" + newDomain + l[loc[1]:]
		}
	}
	conf.WriteFileKeep(wmProxyFile, strings.Join(lines, ""), false)

	// so caddy can generate le
	touch := wmDomainDir + newDomain + ".conf"
	if f, err := os.OpenFile(touch, os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		f.Close()
	}
	os.Chtimes(touch, nowT(), nowT())

	if conf.IsFile(caddyfile) {
		cf := conf.Read(caddyfile)
		if strings.Contains(cf, "# START WEBMAIL DOMAIN #") {
			if debug {
				fmt.Printf("Updating Caddyfile webmail block to: %s\n", newDomain)
			}
			out := wmCaddyBlock(cf, newDomain)
			conf.WriteInPlace(caddyfile, out)
		} else {
			fmt.Printf("Warning: Webmail domain block not found in %s\n", caddyfile)
		}
	} else {
		fmt.Printf("Warning: %s does not exist\n", caddyfile)
	}
	fmt.Printf("Webmail domain updated to %s://%s\n", proto, newDomain)
	podman.CaddyReload()
	// closes http://IP:8080 once the domain works
	sh.Opencli("domain-bg", "webmail-port").Quiet().Background()
	cli.Exit(0)
}

// wmCaddyBlock replaces what's between the WEBMAIL DOMAIN markers, markers included
func wmCaddyBlock(cf, domain string) string {
	repl := "# START WEBMAIL DOMAIN #\n" + domain + " {\n    reverse_proxy localhost:8080\n}\n# END WEBMAIL DOMAIN #\n"
	var out strings.Builder
	in := false
	for _, l := range strings.SplitAfter(cf, "\n") {
		if l == "" {
			continue
		}
		t := strings.TrimSuffix(l, "\n")
		if !in {
			if strings.Contains(t, "# START WEBMAIL DOMAIN #") {
				in = true
				continue
			}
			out.WriteString(l)
			continue
		}
		if strings.Contains(t, "# END WEBMAIL DOMAIN #") {
			in = false
			out.WriteString(repl)
		}
	}
	return out.String()
}

// wmHostRe matches domain as a whole hostname, so mail.example.com doesn't hit webmail.example.com and dots are literal
func wmHostRe(domain string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[^A-Za-z0-9.-])` + regexp.QuoteMeta(domain) + `($|[^A-Za-z0-9.-])`)
}

// wmStripBlock drops the # START/END WEBMAIL DOMAIN # block
func wmStripBlock(cf string) string {
	var out strings.Builder
	in := false
	for _, l := range strings.SplitAfter(cf, "\n") {
		switch {
		case strings.Contains(l, "# START WEBMAIL DOMAIN #"):
			in = true
		case strings.Contains(l, "# END WEBMAIL DOMAIN #"):
			in = false
		case !in:
			out.WriteString(l)
		}
	}
	return out.String()
}
