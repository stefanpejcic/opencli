// ##############################################################################
// Script Name: internal/commands/domains/update_ns.go
// Description: Change nameservers for a single or all dns zones.
// Usage: opencli domains-update_ns <DOMAIN_NAME | --all> [-y]
// Author: Stefan Pejcic
// Created: 20.08.2023
// Last Modified: 20.11.2026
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

package domains

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/dnszone"
	"opencli/internal/reseller"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "domains-update_ns",
		Desc:  "Change nameservers for a single or all dns zones.",
		Usage: "opencli domains-update_ns <DOMAIN_NAME | --all | --reseller=<NAME>> [-y]",
		Run:   updateNS,
	})
}

const nsZoneDir = "/etc/bind/zones"

// cutField2 is the value of every key= line, up to the next =
func cutField2(file, key string) string {
	var res []string
	for _, l := range conf.Lines(file) {
		if strings.HasPrefix(l, key+"=") {
			f := strings.Split(l, "=")
			res = append(res, f[1])
		}
	}
	return strings.Join(res, "\n")
}

func nsUpdateZone(zoneFile string, nameservers []string) {
	backupDir := nsZoneDir + "/backups"
	os.MkdirAll(backupDir, 0o755)
	content, err := os.ReadFile(zoneFile)
	if err == nil {
		os.WriteFile(backupDir+"/"+filepath.Base(zoneFile)+".bak", content, 0o644)
	}

	if err != nil {
		return
	}
	domain := strings.TrimSuffix(filepath.Base(zoneFile), ".zone")
	out := dnszone.SetNS(string(content), domain, nameservers)
	if out != string(content) {
		conf.WriteInPlace(zoneFile, dnszone.BumpSerial(out, time.Now().UTC()))
	}
}

// domainResellers maps each domain whose account belongs to a reseller to that reseller
func domainResellers() (map[string]string, error) {
	rows, err := db.Cmd("SELECT d.domain_url, u.owner FROM domains d JOIN users u ON d.user_id = u.id WHERE u.owner IS NOT NULL AND u.owner NOT IN ('', 'root');", "-N", "-B").Out()
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, l := range strings.Split(rows, "\n") {
		if d, o, ok := strings.Cut(l, "\t"); ok {
			out[strings.ToLower(d)] = o
		}
	}
	return out, nil
}

func updateNS(args []string) int {
	const configFile = "/etc/openpanel/openpanel/conf/openpanel.config"
	if !conf.IsFile(configFile) {
		fmt.Println("Configuration file not found: " + configFile)
		return 1
	}
	ns1, ns2 := cutField2(configFile, "ns1"), cutField2(configFile, "ns2")
	ns3, ns4 := cutField2(configFile, "ns3"), cutField2(configFile, "ns4")
	var nameservers []string
	if ns1 != "" && ns2 != "" {
		nameservers = []string{ns1, ns2}
		for _, n := range []string{ns3, ns4} {
			if n != "" {
				nameservers = append(nameservers, n)
			}
		}
	}
	owners, err := domainResellers()
	if err != nil {
		fmt.Println("Could not check which resellers the domains belong to, nothing was changed.")
		return 1
	}
	// a reseller's own nameservers win over the server's
	update := func(domain string) bool {
		ns := nameservers
		if own := reseller.Nameservers(owners[strings.ToLower(domain)]); own != nil {
			ns = own
		}
		if len(ns) == 0 {
			fmt.Println("ns1 and ns2 must be set in the configuration file.")
			return false
		}
		nsUpdateZone(nsZoneDir+"/"+domain+".zone", ns)
		return true
	}

	switch a := cli.Arg(args, 0); a {
	case "--all":
		// stop before the first zone, not at the first one without its own
		if len(nameservers) == 0 {
			fmt.Println("ns1 and ns2 must be set in the configuration file.")
			return 1
		}
		if cli.Arg(args, 1) != "-y" {
			fmt.Println("You are about to update all zone files. This action cannot be undone.")
			fmt.Println("Proceed? (y/n)")
			ch := make(chan string, 1)
			go func() {
				l, _ := bufio.NewReader(os.Stdin).ReadString('\n')
				ch <- strings.TrimSuffix(l, "\n")
			}()
			confirm := ""
			select {
			case confirm = <-ch:
			case <-time.After(10 * time.Second):
			}
			if confirm != "y" {
				fmt.Println("Operation aborted.")
				return 1
			}
		}
		zones, _ := filepath.Glob(nsZoneDir + "/*.zone")
		for _, z := range zones {
			if conf.IsFile(z) && !update(strings.TrimSuffix(filepath.Base(z), ".zone")) {
				return 1
			}
		}
	case "":
		fmt.Println("Usage: /usr/local/opencli/domains/update_ns.sh [--all | --all -y | --reseller=<name> | domain_name]")
		fmt.Println("Options:")
		fmt.Println("  --all       Update all zone files.")
		fmt.Println("  --all -y    Update all zone files without confirmation.")
		fmt.Println("  --reseller=<name> Update the zone files of all domains of the reseller's accounts.")
		fmt.Println("  domain_name Update the zone file for the specified domain.")
		return 1
	default:
		if name, ok := strings.CutPrefix(a, "--reseller="); ok {
			n := 0
			for d, o := range owners {
				if name == "" || o != name || !conf.IsFile(nsZoneDir+"/"+d+".zone") {
					continue
				}
				if !update(d) {
					return 1
				}
				n++
			}
			if n == 0 {
				fmt.Println("No DNS zones found for the accounts of reseller " + name + ".")
				return 0
			}
			break
		}
		zone := nsZoneDir + "/" + a + ".zone"
		if !conf.IsFile(zone) {
			fmt.Printf("Zone file for %s not found: %s\n", a, zone)
			return 1
		}
		if !update(a) {
			return 1
		}
	}

	// rndc reload rereads the changed zone files, reconfig only picks up new zones; bind9 only gets started when it isn't running
	if !sh.C("podman", "exec", "openpanel_dns", "rndc", "reload").Quiet().OK() {
		sh.C("podman-compose", "up", "-d", "bind9").Dir("/root").Quiet().Run()
	}

	fmt.Println("Nameservers have been updated and BIND9 zones reloaded.")
	return 0
}
