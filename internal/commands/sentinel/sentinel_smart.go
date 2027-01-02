// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_smart.go
// Description: Check system services, traffic and resource usage, and log/send custom notifications on request.
// Usage: opencli sentinel [--startup] [--report] [--action=<name> --title=<title> --message=<msg> [--severity=<level>] [--details=<json> [--merge-key=<key>]] [--no-send]] [--relay=<server> [--relay-ip=<ip>]]
// Author: Stefan Pejcic
// Created: 29.12.2026
// Last Modified: 29.12.2026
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

package sentinel

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"opencli/internal/ojson"
	"opencli/internal/smart"
)

const (
	smartEvery      = 3600 // seconds between two reads of the disks
	smartForgetGone = 7 * 24 * time.Hour
	wornAt          = 90 // percent of the writes the maker promised
)

// OpenAdmin shows this file in Resource usage > Disk
var (
	smartFile = "/var/lib/openpanel/disk_health.json"
	smartVirt = func() string { return tmo(10, "systemd-detect-virt").Str() }
	smartTool = func() bool { _, err := exec.LookPath("smartctl"); return err == nil }
	smartctl  = func(args ...string) string { return tmo(60, "smartctl", append([]string{"-j"}, args...)...).Str() }
	smartRead = smart.Read
	sysBlock  = "/sys/block"
)

type smartProblem struct {
	Kind     string `json:"kind"`
	Severity string `json:"severity"`
	Value    int64  `json:"value"`
	Title    string `json:"title"`
	Text     string `json:"text"`
}

type smartDisk struct {
	Name       string         `json:"name"`
	Model      string         `json:"model"`
	Serial     string         `json:"serial"`
	Type       string         `json:"type"`
	Size       int64          `json:"size"`
	Temp       int64          `json:"temp"`
	Hours      int64          `json:"hours"`
	Wear       *int64         `json:"wear"`
	BadSectors int64          `json:"bad_sectors"`
	Unreadable int64          `json:"unreadable"`
	Problems   []smartProblem `json:"problems"`
	GoneSince  int64          `json:"gone_since,omitempty"`
	// what the admin already knows, by kind, a count is reported again only when it doubles
	Reported map[string]int64 `json:"reported"`
	Hot      int              `json:"hot"`    // checks in a row over the limit
	Silent   int              `json:"silent"` // checks in a row without an answer
}

type smartState struct {
	CheckedAt int64       `json:"checked_at"`
	Disks     []smartDisk `json:"disks"`
}

// smartOutput is the part of smartctl -j we use, ATA, SCSI and NVMe disks each fill some of it
type smartOutput struct {
	Devices []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"devices"`
	Model        string `json:"model_name"`
	ScsiVendor   string `json:"scsi_vendor"`
	ScsiProduct  string `json:"scsi_product"`
	Serial       string `json:"serial_number"`
	RotationRate int64  `json:"rotation_rate"`
	Capacity     struct {
		Bytes int64 `json:"bytes"`
	} `json:"user_capacity"`
	Status *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
	Temperature struct {
		Current int64 `json:"current"`
	} `json:"temperature"`
	PowerOn struct {
		Hours int64 `json:"hours"`
	} `json:"power_on_time"`
	Endurance *struct {
		Percent int64 `json:"current_percent"`
	} `json:"endurance_used"`
	ScsiWear   *int64 `json:"scsi_percentage_used_endurance_indicator"`
	ScsiGrown  int64  `json:"scsi_grown_defect_list"`
	Attributes struct {
		Table []struct {
			ID    int    `json:"id"`
			Name  string `json:"name"`
			Value int64  `json:"value"`
			Raw   struct {
				Value int64 `json:"value"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMe *struct {
		Warning        int64 `json:"critical_warning"`
		Spare          int64 `json:"available_spare"`
		SpareThreshold int64 `json:"available_spare_threshold"`
		Used           int64 `json:"percentage_used"`
		MediaErrors    int64 `json:"media_errors"`
	} `json:"nvme_smart_health_information_log"`
}

func count(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// fromTool reads the smartctl -j output of a disk behind a RAID controller, those can't be asked directly
func fromTool(raw string) (d smart.Disk, ok bool) {
	var o smartOutput
	if json.Unmarshal([]byte(raw), &o) != nil || o.Status == nil {
		return d, false
	}
	d = smart.Disk{Model: o.Model, Serial: o.Serial, HDD: o.RotationRate > 0, Size: o.Capacity.Bytes, Passed: o.Status.Passed,
		Temp: o.Temperature.Current, Hours: o.PowerOn.Hours, Wear: -1, BadSectors: o.ScsiGrown}
	if d.Model == "" {
		d.Model = strings.TrimSpace(o.ScsiVendor + " " + o.ScsiProduct)
	}
	if o.ScsiWear != nil {
		d.Wear = *o.ScsiWear
	}
	if o.Endurance != nil {
		d.Wear = o.Endurance.Percent
	}
	for _, a := range o.Attributes.Table {
		switch a.ID {
		case 5:
			d.BadSectors = a.Raw.Value
		case 197, 198:
			d.Pending = max(d.Pending, a.Raw.Value)
		}
	}
	return d, true
}

// judge turns what a disk says into what we show and report
func judge(name string, s smart.Disk) smartDisk {
	d := smartDisk{Name: name, Model: s.Model, Serial: s.Serial, Size: s.Size, Temp: s.Temp, Hours: s.Hours, Type: "SSD", BadSectors: s.BadSectors, Unreadable: s.Pending}
	if s.Wear >= 0 {
		d.Wear = &s.Wear
	}
	id := d.identity()
	add := func(kind, severity string, value int64, title, text string) {
		d.Problems = append(d.Problems, smartProblem{kind, severity, value, title, text})
	}
	hot := int64(70)
	if s.HDD {
		d.Type, hot = "HDD", 60
	}
	if s.NVMe {
		hot = 80
		if s.Warning&8 != 0 {
			add("readonly", "critical", 1, "Disk "+name+" is read-only", id+" stopped accepting writes to protect its data. Back it up now and replace the disk.")
		}
		if s.Warning&1 != 0 || s.Spare < s.SpareMin {
			add("spare", "critical", 1, "Disk "+name+" has no spare blocks left", fmt.Sprintf("%s has %d%% of its spare blocks left, the minimum is %d%%. Back up its data and replace the disk.", id, s.Spare, s.SpareMin))
		}
	}
	// an NVMe disk fails the check for heat and the two above too, those have their own alert
	if !s.Passed && (!s.NVMe || s.Warning&^(1|2|8) != 0) {
		add("failing", "critical", 1, "Disk "+name+" is failing", id+" reports that it's about to fail. Back up its data now and replace the disk.")
	}
	if n := d.Unreadable; n > 0 {
		severity := "warning"
		if n >= 10 {
			severity = "critical"
		}
		if s.NVMe {
			add("unreadable", severity, n, fmt.Sprintf("Disk %s had %s", name, count(n, "read error", "read errors")), id+" couldn't read some of its data, so files may be damaged. Back up its data and plan a replacement.")
		} else {
			add("unreadable", severity, n, fmt.Sprintf("Disk %s has %s", name, count(n, "unreadable sector", "unreadable sectors")), id+" can't read some of its data, so files may be damaged. Back up its data and plan a replacement.")
		}
	}
	if n := d.BadSectors; n > 0 {
		add("bad", "warning", n, fmt.Sprintf("Disk %s has %s", name, count(n, "bad sector", "bad sectors")), id+" moved the data from bad sectors to spare ones, nothing is lost yet. Make sure there is a backup, you get another alert if the number doubles.")
	}
	if s.Wear >= wornAt {
		add("worn", "warning", s.Wear, "Disk "+name+" is almost worn out", fmt.Sprintf("%s used %d%% of the writes it's made for. Plan a replacement.", id, s.Wear))
	}
	if d.Temp >= hot {
		add("hot", "warning", d.Temp, "Disk "+name+" is too hot", fmt.Sprintf("%s is at %d°C, it should stay under %d°C. Check the fans and the airflow in the server.", id, d.Temp, hot))
	}
	return d
}

// key follows a disk when the server gives it another name after a restart
func (d smartDisk) key() string {
	if d.Serial != "" {
		return d.Serial
	}
	return d.Name
}

func (d smartDisk) identity() string {
	var in []string
	for _, s := range []string{d.Model, d.Serial} {
		if s != "" {
			in = append(in, s)
		}
	}
	if len(in) == 2 {
		in[1] = "serial " + in[1]
	}
	if len(in) == 0 {
		return "Disk " + d.Name
	}
	return "Disk " + d.Name + " (" + strings.Join(in, ", ") + ")"
}

// newsFor is true when the admin has to hear about it again
func newsFor(p smartProblem, reported map[string]int64) bool {
	last, known := reported[p.Kind]
	switch {
	case !known, p.Severity == "critical":
		// critical ones go to notify every time, it keeps quiet while there is an unread or acknowledged one
		return true
	case p.Kind == "bad" || p.Kind == "unreadable":
		return p.Value >= 2*last
	case p.Kind == "worn":
		return last < 100 && p.Value >= 100
	}
	return false
}

func readSmartState() (s smartState) {
	if b, err := os.ReadFile(smartFile); err == nil {
		json.Unmarshal(b, &s)
	}
	return s
}

func writeSmartState(s smartState) {
	s.CheckedAt = time.Now().Unix()
	b, _ := json.Marshal(s)
	os.MkdirAll(filepath.Dir(smartFile), 0o755)
	tmp := smartFile + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, smartFile)
	}
}

// diskNames are the disks the kernel sees, a USB stick comes and goes so it isn't one of them
func diskNames() (names []string) {
	entries, _ := os.ReadDir(sysBlock)
	for _, e := range entries {
		n := e.Name()
		link, _ := filepath.EvalSymlinks(filepath.Join(sysBlock, n))
		if !strings.Contains(link, "/usb") && (strings.HasPrefix(n, "sd") || strings.HasPrefix(n, "nvme")) {
			names = append(names, n)
		}
	}
	return names
}

// raidDisks asks smartctl for the disks behind a hardware RAID controller, only when the admin has it installed
func raidDisks() (out []smartDisk) {
	if !smartTool() {
		return nil
	}
	var scan smartOutput
	json.Unmarshal([]byte(smartctl("--scan")), &scan)
	for _, d := range scan.Devices {
		kind, port, ok := strings.Cut(d.Type, ",")
		switch strings.TrimPrefix(kind, "sat+") {
		case "megaraid", "cciss", "3ware", "aacraid", "areca":
			if s, read := fromTool(smartctl("-n", "standby", "-i", "-H", "-A", "-d", d.Type, d.Name)); ok && read {
				out = append(out, judge("RAID "+port, s))
			}
		}
	}
	return out
}

// checkSmart reads the health the disks report about themselves, a virtual server only sees the host's virtual disk so it's skipped there
func (r *run) checkSmart() {
	if virt := strings.TrimSpace(smartVirt()); virt != "none" {
		os.Remove(smartFile)
		r.pass++
		r.printf("%s Disk health check skipped, this is a virtual server.\n", cOK)
		return
	}
	old := readSmartState()
	if age := time.Now().Unix() - old.CheckedAt; age >= 0 && age < smartEvery {
		r.pass++
		r.printf("%s Disk health check skipped (last run %s ago).\n", cOK, formatDuration(int(age)))
		return
	}

	known := map[string]smartDisk{}
	byName := map[string]smartDisk{}
	for _, d := range old.Disks {
		known[d.key()] = d
		byName[d.Name] = d
	}
	now := smartState{Disks: []smartDisk{}}
	seen := map[string]bool{}
	names, trouble := diskNames(), false
	take := func(d smartDisk) {
		// two paths to one disk
		if seen[d.key()] {
			return
		}
		seen[d.key()] = true
		r.reportDisk(&d, known[d.key()])
		now.Disks = append(now.Disks, d)
	}
	for _, name := range names {
		s, err := smartRead(name)
		if err == nil {
			take(judge(name, s))
			continue
		}
		last, had := byName[name]
		if !had || last.GoneSince > 0 || seen[last.key()] {
			trouble = trouble || err != smart.ErrNone
			continue
		}
		// what it said last still stands, one that is only asleep is fine
		d := last
		d.Problems = nil
		for _, p := range last.Problems {
			if p.Kind != "silent" {
				d.Problems = append(d.Problems, p)
			}
		}
		if err == smart.ErrAsleep {
			d.Silent = 0
		} else if d.Silent++; d.Silent >= streakRuns {
			d.Problems = append(d.Problems, smartProblem{"silent", "critical", 1, "Disk " + name + " stopped answering", d.identity() + " doesn't answer anymore when Sentinel asks for its health. Back up its data now and check the disk and its cable."})
		}
		take(d)
	}
	for _, d := range raidDisks() {
		take(d)
	}
	for _, d := range old.Disks {
		if d.Serial == "" || seen[d.key()] || len(names) == 0 || trouble || strings.HasPrefix(d.Name, "RAID ") {
			continue
		}
		if r.reportGone(&d) {
			now.Disks = append(now.Disks, d)
		}
	}
	writeSmartState(now)

	bad := 0
	for _, d := range now.Disks {
		if len(d.Problems) > 0 {
			bad++
		}
	}
	switch {
	case len(now.Disks) == 0:
		r.pass++
		r.printf("%s No disk reports its health.\n", cOK)
	case bad == 0:
		r.pass++
		r.printf("%s Disk health is good (%s).\n", cOK, count(int64(len(now.Disks)), "disk", "disks"))
	}
}

// reportDisk sends what is new about one disk and closes what is over
func (r *run) reportDisk(d *smartDisk, last smartDisk) {
	d.Reported = map[string]int64{}
	if last.GoneSince > 0 {
		r.resolveNotification("Disk "+last.Name+" disappeared", false)
	}
	var problems []smartProblem
	active := map[string]bool{}
	for _, p := range d.Problems {
		if p.Kind == "hot" {
			d.Hot = last.Hot + 1
			// one warm hour during a backup isn't worth an alert
			if d.Hot < streakRuns {
				continue
			}
		}
		active[p.Kind] = true
		problems = append(problems, p)
		if p.Severity == "critical" {
			r.fail++
			r.status = 2
			r.printf("%s %s. %s\n", cFail, p.Title, p.Text)
		} else {
			r.warn++
			r.atLeast1()
			r.printf("%s %s. %s\n", cWarn, p.Title, p.Text)
		}
		if v, known := last.Reported[p.Kind]; known {
			d.Reported[p.Kind] = v
		}
		// turned off it's still read for Resource usage, and what is wrong gets reported once it's on again
		if optSmart != "no" && newsFor(p, last.Reported) {
			d.Reported[p.Kind] = p.Value
			r.writeNotification(p.Severity, "resources", p.Title, p.Text, d.details())
		}
	}
	d.Problems = problems
	for _, p := range last.Problems {
		if !active[p.Kind] {
			r.resolveNotification(p.Title, false)
		}
	}
}

// reportGone is for a disk that was here before, false once it's been gone long enough to forget
func (r *run) reportGone(d *smartDisk) bool {
	if d.GoneSince == 0 {
		d.GoneSince = time.Now().Unix()
		for _, p := range d.Problems {
			r.resolveNotification(p.Title, false)
		}
		p := smartProblem{"gone", "critical", 1, "Disk " + d.Name + " disappeared", d.identity() + " was here on the last check and the server doesn't see it anymore. If you didn't remove it, it may have died or lost its connection."}
		d.Problems = []smartProblem{p}
		if optSmart != "no" {
			r.writeNotification(p.Severity, "resources", p.Title, p.Text, d.details())
		}
	} else if time.Since(time.Unix(d.GoneSince, 0)) > smartForgetGone {
		r.resolveNotification("Disk "+d.Name+" disappeared", false)
		return false
	}
	r.fail++
	r.status = 2
	r.printf("%s %s.\n", cFail, d.Problems[0].Title)
	return true
}

func (d smartDisk) details() string {
	o := ojson.New().Set("kind", "smart").Set("disk", d.Name).Set("model", d.Model).Set("serial", d.Serial).Set("type", d.Type).
		Set("size", d.Size).Set("temp", d.Temp).Set("hours", d.Hours).Set("bad_sectors", d.BadSectors).Set("unreadable", d.Unreadable)
	if d.Wear != nil {
		o.Set("wear", *d.Wear)
	}
	return ojson.Compact(o)
}
