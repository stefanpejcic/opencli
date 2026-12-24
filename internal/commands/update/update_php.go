// ##############################################################################
// Script Name: internal/commands/update/update_php.go
// Description: Check if update is available, install updates.
// Usage: opencli update [--check | --force [--no-restart] | --admin | --panel | --cli | --translations | --system | --modules | --compose | --env | --php | --wp | --ols | --litespeed | --apache | --clamav | --phpmyadmin | --postgres | --skeleton | --ssh | --varnish | --cron | --caddy]
// Author: Stefan Pejcic
// Created: 10.10.2023
// Last Modified: 18.12.2026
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

package update

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/podman"
	"opencli/internal/requirement"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

// ---------------------- PHP: SYNC FILES AND ADD NEW PHP VERSIONS ---------------------- #
var phpSvcRe = rx.New(`^ *["']?php-fpm-([0-9][0-9.]*)["']?:[[:space:]]*(#.*)?$`)

func lineIndent(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

// blank lines and comments say nothing about the structure
func yamlSkip(l string) bool {
	t := strings.TrimSpace(l)
	return t == "" || strings.HasPrefix(t, "#")
}

// servicesSection is the line range under services: and the indent of its service names, files rewritten by a yaml dumper use 4 instead of 2
func servicesSection(lines []string) (start, end, indent int) {
	for i, l := range lines {
		if !strings.HasPrefix(l, "services:") {
			continue
		}
		start, end = i+1, i+1
		for j := start; j < len(lines); j++ {
			if yamlSkip(lines[j]) {
				continue
			}
			n := lineIndent(lines[j])
			if n == 0 {
				break
			}
			if indent == 0 {
				indent = n
			}
			end = j + 1
		}
		return
	}
	return
}

type svcBlock struct {
	name       string
	start, end int // end is exclusive, blank lines and comments after the block are not part of it
}

func serviceBlocks(lines []string) []svcBlock {
	start, end, indent := servicesSection(lines)
	var out []svcBlock
	for i := start; i < end; i++ {
		if yamlSkip(lines[i]) {
			continue
		}
		if lineIndent(lines[i]) <= indent {
			name, _, _ := strings.Cut(strings.TrimSpace(lines[i]), ":")
			out = append(out, svcBlock{name: strings.Trim(name, `"'`), start: i})
		}
		out[len(out)-1].end = i + 1
	}
	return out
}

func findService(lines []string, svc string) (svcBlock, bool) {
	for _, b := range serviceBlocks(lines) {
		if b.name == svc {
			return b, true
		}
	}
	return svcBlock{}, false
}

// X.Y for every php-fpm-X.Y service in a compose file
func phpVersionsInCompose(file string) []string {
	lines := awkLines(conf.Read(file))
	var v []string
	for _, b := range serviceBlocks(lines) {
		if m := phpSvcRe.FindStringSubmatch(lines[b.start]); m != nil {
			v = append(v, m[1])
		}
	}
	return sortUniqV(v)
}

// the whole service block from src, indented like dst
func extractServiceBlock(src, svc, dst string) string {
	lines := awkLines(conf.Read(src))
	b, ok := findService(lines, svc)
	if !ok {
		return ""
	}
	_, _, from := servicesSection(lines)
	_, _, to := servicesSection(awkLines(conf.Read(dst)))
	if to == 0 {
		to = from
	}
	var out strings.Builder
	for _, l := range lines[b.start:b.end] {
		l = strings.ReplaceAll(l, "\r", "")
		if strings.TrimSpace(l) != "" {
			l = strings.Repeat(" ", lineIndent(l)*to/from) + strings.TrimLeft(l, " ")
		}
		out.WriteString(l + "\n")
	}
	return out.String()
}

// line after which a new php-fpm block goes: end of the last php-fpm service, or end of services, 0 appends
func phpInsertLine(file string) int {
	last, lastphp := 0, 0
	for _, b := range serviceBlocks(awkLines(conf.Read(file))) {
		last = b.end
		if strings.HasPrefix(b.name, "php-fpm-") {
			lastphp = b.end
		}
	}
	if lastphp != 0 {
		return lastphp
	}
	return last
}

// inserts block after line n of file, optionally with a blank line in front, cat keeps owner and permissions
func insertAfterLine(file string, n int, block string, gap bool) {
	var b strings.Builder
	done := false
	dump := func() {
		if gap {
			b.WriteString("\n")
		}
		for _, l := range awkLines(block) {
			b.WriteString(l + "\n")
		}
		done = true
	}
	for i, l := range awkLines(conf.Read(file)) {
		b.WriteString(l + "\n")
		if i+1 == n {
			dump()
		}
	}
	if !done {
		dump()
	}
	conf.WriteInPlace(file, b.String())
}

// adds missing php-fpm services from src to dst
func mergePHPCompose(src, dst string) []string {
	var added []string
	have := phpVersionsInCompose(dst)
	for _, v := range phpVersionsInCompose(src) {
		if contains(have, v) {
			continue
		}
		block := extractServiceBlock(src, "php-fpm-"+v, dst)
		if block == "" {
			continue
		}
		insertAfterLine(dst, phpInsertLine(dst), block, true)
		added = append(added, "php-fpm-"+v)
	}
	return added
}

func lastLineWithPrefix(file, prefix string) int {
	n := 0
	for i, l := range awkLines(conf.Read(file)) {
		if strings.HasPrefix(l, prefix) {
			n = i + 1
		}
	}
	return n
}

// adds missing PHP_FPM_X_Y_* vars from src to dst
func mergePHPEnv(src, dst string, versions []string) []string {
	var added []string
	for _, v := range versions {
		key := "PHP_FPM_" + strings.ReplaceAll(v, ".", "_") + "_"
		var missing, names []string
		for _, l := range awkLines(conf.Read(src)) {
			if !strings.HasPrefix(l, key) {
				continue
			}
			l = strings.ReplaceAll(l, "\r", "")
			name, _, _ := strings.Cut(l, "=")
			if lastLineWithPrefix(dst, name+"=") == 0 {
				missing = append(missing, l)
				names = append(names, name)
			}
		}
		if len(missing) == 0 {
			continue
		}
		if line := lastLineWithPrefix(dst, key); line > 0 {
			insertAfterLine(dst, line, strings.Join(missing, "\n")+"\n", false)
		} else {
			insertAfterLine(dst, lastLineWithPrefix(dst, "PHP_FPM_"), "# PHP "+v+"\n"+strings.Join(missing, "\n")+"\n", true)
		}
		added = append(added, names...)
	}
	return added
}

type volLine struct {
	end    int // last line of the entry, 1-based
	indent int
	source string
	target string
	line   string
}

// volume entries of a service, the list can be indented under volumes: or start in its column like yaml dumpers write it
func serviceVolumes(file, svc string) []volLine {
	lines := awkLines(conf.Read(file))
	b, ok := findService(lines, svc)
	if !ok {
		return nil
	}
	var out []volLine
	keyIndent, in := -1, false
	for i := b.start + 1; i < b.end; i++ {
		l := strings.ReplaceAll(lines[i], "\r", "")
		if yamlSkip(l) {
			continue
		}
		n, t := lineIndent(l), strings.TrimSpace(l)
		if keyIndent < 0 {
			keyIndent = n
		}
		item := strings.HasPrefix(t, "- ")
		if n <= keyIndent && !(in && item) {
			in = strings.HasPrefix(t, "volumes:")
			continue
		}
		if !in {
			continue
		}
		if item && (len(out) == 0 || n == out[0].indent) {
			v := volLine{end: i + 1, indent: n, line: t}
			v.source, v.target = volumeParts(t)
			out = append(out, v)
			continue
		}
		if len(out) == 0 {
			continue
		}
		// long syntax, type/source/target on their own lines
		last := &out[len(out)-1]
		last.end = i + 1
		if k, v, ok := strings.Cut(t, ":"); ok {
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			switch k {
			case "source":
				last.source = v
			case "target":
				last.target = v
			}
		}
	}
	return out
}

// host and container side of a volume line, "- ./a:/b:ro" -> ./a and /b
func volumeParts(l string) (string, string) {
	l = strings.NewReplacer(`"`, "", "'", "").Replace(strings.TrimSpace(strings.TrimPrefix(l, "-")))
	f := strings.Split(l, ":")
	if len(f) < 2 {
		return l, l
	}
	if k := strings.TrimSpace(f[0]); k == "source" || k == "target" || k == "type" {
		v := strings.TrimSpace(f[1])
		switch k {
		case "source":
			return v, ""
		case "target":
			return "", v
		}
		return "", ""
	}
	return f[0], f[1]
}

// adds volumes of svc from src that are missing in dst, only lines containing want
func mergeServiceMounts(src, dst, svc, want string) []string {
	var added []string
	for _, sv := range serviceVolumes(src, svc) {
		if !strings.Contains(sv.line, want) {
			continue
		}
		vols := serviceVolumes(dst, svc)
		if len(vols) == 0 {
			break
		}
		dup := false
		for _, dv := range vols {
			if dv.target == sv.target {
				dup = true
			}
		}
		if dup {
			continue
		}
		// put it next to mounts from the same dir, else at the end of volumes
		dir := sv.source
		if i := strings.LastIndex(dir, "/"); i >= 0 {
			dir = dir[:i]
		}
		at := vols[len(vols)-1].end
		for _, dv := range vols {
			if strings.HasPrefix(dv.source, dir+"/") {
				at = dv.end
			}
		}
		insertAfterLine(dst, at, strings.Repeat(" ", vols[0].indent)+sv.line+"\n", false)
		added = append(added, svc+":"+sv.source)
	}
	return added
}

// adds missing php mounts to openlitespeed and missing ionCube mounts to existing php-fpm services
func mergePHPMounts(src, dst string) []string {
	added := mergeServiceMounts(src, dst, "openlitespeed", "php")
	for _, v := range phpVersionsInCompose(dst) {
		added = append(added, mergeServiceMounts(src, dst, "php-fpm-"+v, "ioncube")...)
	}
	return added
}

func composeConfigValid(dir string) bool {
	return podman.AsOwner(sh.C("podman-compose", "config"), dir).Quiet().Run() == nil
}

func (u *updater) updatePHP() bool {
	requirement.Command("podman-compose")
	repoURL := "https://github.com/stefanpejcic/openpanel-configuration/archive/refs/heads/main.tar.gz"
	templateDir := "/etc/openpanel/docker/compose/2.0"
	ts := time.Now().Format("20060102_150405")
	tmpDir, _ := os.MkdirTemp("", "tmp.")

	u.header("Updating PHP")

	// 1. fresh copy of the configuration repo
	u.info("Downloading configuration files from github")
	if wgetDownload(bgCtx(), repoURL, tmpDir+"/cfg.tar.gz", 30*time.Second, 2) != 0 || !sh.C("tar", "-xzf", tmpDir+"/cfg.tar.gz", "-C", tmpDir).OK() {
		u.err("Failed to download " + repoURL)
		os.RemoveAll(tmpDir)
		return false
	}
	src := firstSubdir(tmpDir)
	if !isDir(src+"/php") || !isFile(src+"/docker/compose/2.0/docker-compose.yml") || !isFile(src+"/docker/compose/2.0/.env") {
		u.err("Downloaded archive is missing php/ or docker/compose/2.0/ files")
		os.RemoveAll(tmpDir)
		return false
	}
	remoteCompose := src + "/docker/compose/2.0/docker-compose.yml"
	remoteEnv := src + "/docker/compose/2.0/.env"
	versions := phpVersionsInCompose(remoteCompose)
	u.info("PHP versions on github: " + strings.Join(versions, " ") + " ")

	// 2. overwrite everything in /etc/openpanel/php/
	u.info("Overwriting /etc/openpanel/php/")
	os.MkdirAll("/etc/openpanel/php", 0o755)
	copyTree(src+"/php", "/etc/openpanel/php")
	u.info("[✔] /etc/openpanel/php/ updated")

	// 3. template files, then 4. every user, same steps for both
	total, changed, unchanged, failed, skipped := 0, 0, 0, 0, 0
	var summary []string

	// merge into dir, label is for output
	mergeDir := func(dir, label string) string {
		compose, env := dir+"/docker-compose.yml", dir+"/.env"
		if !isFile(compose) || !isFile(env) {
			u.warn("[" + label + "] docker-compose.yml or .env missing, skipping")
			return "skipped"
		}
		if !composeConfigValid(dir) {
			u.warn("[" + label + "] config is already invalid before changes, skipping")
			return "skipped"
		}
		cb, eb := compose+".php_"+ts+".bak", env+".php_"+ts+".bak"
		copyFile(compose, cb, true)
		copyFile(env, eb, true)

		added := mergePHPCompose(remoteCompose, compose)
		added = append(added, mergePHPEnv(remoteEnv, env, versions)...)
		mounts := mergePHPMounts(remoteCompose, compose)

		if len(added) == 0 && len(mounts) == 0 {
			os.Remove(cb)
			os.Remove(eb)
			u.info("[" + label + "] up to date")
			return "unchanged"
		}
		if !composeConfigValid(dir) {
			copyFile(cb, compose, true)
			copyFile(eb, env, true)
			u.err("[" + label + "] config invalid after changes, restored backup")
			return "failed"
		}

		// the new services mount ./php.ini/X.Y.ini so it has to exist
		if isDir(dir + "/php.ini") {
			for _, v := range versions {
				ini := dir + "/php.ini/" + v + ".ini"
				if !isFile(ini) && isFile("/etc/openpanel/php/ini/"+v+".ini") {
					copyFile("/etc/openpanel/php/ini/"+v+".ini", ini, false)
					if st, err := os.Stat(dir + "/php.ini"); err == nil {
						s := st.Sys().(*syscall.Stat_t)
						os.Chown(ini, int(s.Uid), int(s.Gid))
					}
					added = append(added, "php.ini/"+v+".ini")
				}
			}
		}

		res := "changed:"
		if len(added) > 0 {
			u.info("[" + label + "] added: " + strings.Join(added, " "))
			res += " " + strings.Join(added, " ")
		}
		if len(mounts) > 0 {
			u.info("[" + label + "] mounts added: " + strings.Join(mounts, " "))
			res += " | mounts: " + strings.Join(mounts, " ")
		}
		u.info("[" + label + "] backups: " + cb + ", " + eb)
		return res
	}

	u.info("Checking template in " + templateDir)
	summary = append(summary, "template: "+mergeDir(templateDir, "template"))

	homes, _ := filepath.Glob("/home/*")
	sort.Strings(homes)
	for _, home := range homes {
		home = strings.TrimSuffix(home, "/")
		if !isDir(home) || !isFile(home+"/docker-compose.yml") {
			continue
		}
		user := filepath.Base(home)
		total++
		u.info("Checking user " + user + " (" + strconv.Itoa(total) + ")")
		switch r := mergeDir(home, user); r {
		case "unchanged":
			unchanged++
		case "skipped":
			skipped++
			summary = append(summary, user+": skipped")
		case "failed":
			failed++
			summary = append(summary, user+": failed, restored")
		default:
			changed++
			summary = append(summary, user+": "+r)
		}
	}

	os.RemoveAll(tmpDir)

	u.header("PHP update summary")
	for _, s := range summary {
		u.printf("  %s\n", s)
	}
	u.printf("  Users checked: %d | updated: %d | up to date: %d | skipped: %d | failed: %d\n", total, changed, unchanged, skipped, failed)
	return failed == 0
}
