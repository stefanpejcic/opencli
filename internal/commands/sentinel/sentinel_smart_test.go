package sentinel

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opencli/internal/notify"
	"opencli/internal/smart"
)

func healthy() smart.Disk {
	return smart.Disk{Model: "SAMSUNG MZ7LH480", Serial: "S1", Passed: true, Temp: 31, Hours: 50924, Wear: 19, Size: 480103981056}
}

func kinds(d smartDisk) string {
	var out []string
	for _, p := range d.Problems {
		out = append(out, p.Kind+":"+p.Severity)
	}
	return strings.Join(out, " ")
}

func TestJudge(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*smart.Disk)
		want   string
	}{
		"healthy":           {func(*smart.Disk) {}, ""},
		"no wear":           {func(d *smart.Disk) { d.Wear = -1 }, ""},
		"failing":           {func(d *smart.Disk) { d.Passed = false }, "failing:critical"},
		"one bad sector":    {func(d *smart.Disk) { d.BadSectors = 1 }, "bad:warning"},
		"few unreadable":    {func(d *smart.Disk) { d.Pending = 9 }, "unreadable:warning"},
		"many unreadable":   {func(d *smart.Disk) { d.Pending = 10 }, "unreadable:critical"},
		"worn":              {func(d *smart.Disk) { d.Wear = 90 }, "worn:warning"},
		"SSD at 65":         {func(d *smart.Disk) { d.Temp = 65 }, ""},
		"HDD at 65":         {func(d *smart.Disk) { d.HDD, d.Temp = true, 65 }, "hot:warning"},
		"NVMe at 75":        {func(d *smart.Disk) { d.NVMe, d.Temp = true, 75 }, ""},
		"NVMe hot warning":  {func(d *smart.Disk) { d.NVMe, d.Passed, d.Warning, d.Temp = true, false, 2, 85 }, "hot:warning"},
		"NVMe read-only":    {func(d *smart.Disk) { d.NVMe, d.Passed, d.Warning = true, false, 8 }, "readonly:critical"},
		"NVMe no spare":     {func(d *smart.Disk) { d.NVMe, d.Spare, d.SpareMin = true, 4, 10 }, "spare:critical"},
		"NVMe not reliable": {func(d *smart.Disk) { d.NVMe, d.Passed, d.Warning = true, false, 4 }, "failing:critical"},
	} {
		s := healthy()
		c.change(&s)
		if got := kinds(judge("sda", s)); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	s := healthy()
	s.BadSectors = 1
	if p := judge("sda", s).Problems[0]; p.Title != "Disk sda has 1 bad sector" || !strings.HasPrefix(p.Text, "Disk sda (SAMSUNG MZ7LH480, serial S1) ") {
		t.Errorf("%q %q", p.Title, p.Text)
	}
}

func TestNewsFor(t *testing.T) {
	bad := func(n int64) smartProblem { return smartProblem{Kind: "bad", Severity: "warning", Value: n} }
	known := map[string]int64{"bad": 8, "worn": 92, "failing": 1}
	for name, c := range map[string]struct {
		p    smartProblem
		want bool
	}{
		"same number":      {bad(8), false},
		"a few more":       {bad(15), false},
		"doubled":          {bad(16), true},
		"new kind":         {smartProblem{Kind: "hot", Severity: "warning"}, true},
		"still wearing":    {smartProblem{Kind: "worn", Severity: "warning", Value: 95}, false},
		"worn out":         {smartProblem{Kind: "worn", Severity: "warning", Value: 100}, true},
		"critical repeats": {smartProblem{Kind: "failing", Severity: "critical", Value: 1}, true},
	} {
		if got := newsFor(c.p, known); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestFromTool(t *testing.T) {
	d, ok := fromTool(`{"scsi_vendor":"SEAGATE","scsi_product":"ST4000NM","serial_number":"Z1","rotation_rate":7200,"user_capacity":{"bytes":4000787030016},"smart_status":{"passed":true},"temperature":{"current":33},"power_on_time":{"hours":100},"scsi_grown_defect_list":3}`)
	if !ok || d.Model != "SEAGATE ST4000NM" || !d.HDD || d.BadSectors != 3 || d.Wear != -1 || d.Temp != 33 {
		t.Fatalf("%v %+v", ok, d)
	}
	if _, ok := fromTool(`{"smartctl":{"exit_status":2}}`); ok {
		t.Fatal("a disk that didn't answer isn't healthy")
	}
}

// disks is a server with the given disks, run does one check an hour after the last one
type fakeServer struct {
	t     *testing.T
	disks map[string]smart.Disk
	errs  map[string]error
}

func newFakeServer(t *testing.T) *fakeServer {
	if f, err := os.OpenFile(notify.Log, os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Skip("this machine has a real notifications log")
	}
	s := &fakeServer{t, map[string]smart.Disk{}, map[string]error{}}
	dir := t.TempDir()
	of, ov, ot, or, ob, oq := smartFile, smartVirt, smartTool, smartRead, sysBlock, queueOn
	t.Cleanup(func() {
		smartFile, smartVirt, smartTool, smartRead, sysBlock, queueOn, queue = of, ov, ot, or, ob, oq, nil
	})
	smartFile, sysBlock, queueOn = filepath.Join(dir, "health.json"), filepath.Join(dir, "block"), true
	smartVirt = func() string { return "none\n" }
	smartTool = func() bool { return false }
	smartRead = func(n string) (smart.Disk, error) { return s.disks[n], s.errs[n] }
	return s
}

func (s *fakeServer) run() (out string, state smartState) {
	os.RemoveAll(sysBlock)
	for n := range s.disks {
		os.MkdirAll(filepath.Join(sysBlock, n), 0o755)
	}
	old := readSmartState()
	if len(old.Disks) > 0 {
		old.CheckedAt -= smartEvery
		b, _ := json.Marshal(old)
		os.WriteFile(smartFile, b, 0o644)
	}
	var b bytes.Buffer
	(&run{out: &b}).checkSmart()
	return b.String(), readSmartState()
}

func TestCheckSmart(t *testing.T) {
	s := newFakeServer(t)
	a, b := healthy(), healthy()
	b.Serial = "S2"
	s.disks["sda"], s.disks["sdb"] = a, b
	if out, st := s.run(); !strings.Contains(out, "Disk health is good (2 disks)") || len(st.Disks) != 2 {
		t.Fatalf("%s %+v", out, st)
	}
	var again bytes.Buffer
	(&run{out: &again}).checkSmart()
	if !strings.Contains(again.String(), "skipped (last run") {
		t.Fatalf("read again right away: %s", again.String())
	}

	// one warm check is nothing, the second one is
	b.Temp = 75
	s.disks["sdb"] = b
	if _, st := s.run(); kinds(st.Disks[1]) != "" {
		t.Fatalf("one hot check was reported: %+v", st.Disks[1])
	}
	if _, st := s.run(); kinds(st.Disks[1]) != "hot:warning" {
		t.Fatalf("%+v", st.Disks[1])
	}
	b.Temp = 30
	s.disks["sdb"] = b

	// asleep keeps the last numbers, no answer twice in a row is a problem
	s.errs["sda"] = smart.ErrAsleep
	for range 3 {
		if _, st := s.run(); kinds(st.Disks[0]) != "" || st.Disks[0].Temp != 31 {
			t.Fatalf("%+v", st.Disks[0])
		}
	}
	s.errs["sda"] = errors.New("input/output error")
	if _, st := s.run(); kinds(st.Disks[0]) != "" {
		t.Fatalf("%+v", st.Disks[0])
	}
	if out, st := s.run(); kinds(st.Disks[0]) != "silent:critical" || !strings.Contains(out, "Disk sda stopped answering") {
		t.Fatalf("%s %+v", out, st.Disks[0])
	}
	delete(s.errs, "sda")
	if _, st := s.run(); kinds(st.Disks[0]) != "" {
		t.Fatalf("it answers again: %+v", st.Disks[0])
	}

	// the names swapped after a restart, nobody is missing
	s.disks["sda"], s.disks["sdb"] = b, a
	if _, st := s.run(); len(st.Disks) != 2 || kinds(st.Disks[0])+kinds(st.Disks[1]) != "" {
		t.Fatalf("%+v", st)
	}
	delete(s.disks, "sdb")
	out, st := s.run()
	if len(st.Disks) != 2 || kinds(st.Disks[1]) != "gone:critical" || !strings.Contains(out, "Disk sdb disappeared") {
		t.Fatalf("%s %+v", out, st)
	}
	st.Disks[1].GoneSince -= 8 * 86400
	writeSmartState(st)
	if _, st = s.run(); len(st.Disks) != 1 {
		t.Fatalf("still remembered after a week: %+v", st)
	}
}

func TestCheckSmartVirtual(t *testing.T) {
	s := newFakeServer(t)
	s.disks["sda"] = healthy()
	s.run()
	smartVirt = func() string { return "kvm\n" }
	smartRead = func(string) (smart.Disk, error) {
		t.Fatal("a virtual server's disk was asked")
		return smart.Disk{}, nil
	}
	var b bytes.Buffer
	(&run{out: &b}).checkSmart()
	if _, err := os.Stat(smartFile); err == nil || !strings.Contains(b.String(), "virtual server") {
		t.Fatalf("%v %s", err, b.String())
	}
}

// the switch in OpenAdmin stops the alerts, the health is still read and nothing is lost when it's on again
func TestCheckSmartAlertsOff(t *testing.T) {
	s := newFakeServer(t)
	t.Cleanup(func() { optSmart = "" })
	d := healthy()
	d.Wear = 92
	s.disks["sda"] = d
	optSmart = "no"
	if _, st := s.run(); kinds(st.Disks[0]) != "worn:warning" || len(st.Disks[0].Reported) != 0 || len(queue) != 0 {
		t.Fatalf("%+v, %d alerts", st.Disks[0], len(queue))
	}
	optSmart = "yes"
	if _, st := s.run(); st.Disks[0].Reported["worn"] != 92 || len(queue) == 0 {
		t.Fatalf("%+v, %d alerts", st.Disks[0], len(queue))
	}
}
