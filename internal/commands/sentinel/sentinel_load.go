package sentinel

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

// accounts live here, a limited system container is not something an account did
const userSlices = "/sys/fs/cgroup/user.slice"

const (
	loadCPUBusy   = 80 // percent of all cores, above it the server really has no CPU left
	loadIOWait    = 20 // percent of the last minute with something waiting on the disk
	loadMemWait   = 10 // same for memory
	loadSampleFor = 3 * time.Second
)

// limitedAccount is an account whose container ran into its own CPU limit during the sample
type limitedAccount struct {
	name, program string
	cores         float64
}

// loadState is what the server is really waiting for while the load average is high
type loadState struct {
	cpu, cores int
	io, mem    float64 // share of the last minute, from /proc/pressure
	outside    int     // threads running or waiting that don't belong to a limited account
	limited    []limitedAccount
}

// onlyLimited is true when the CPU, disk and memory are free and nobody but the accounts at their own limit waits.
// Anything it can't explain stays an alert.
func (s loadState) onlyLimited() bool {
	return len(s.limited) > 0 && s.cpu < loadCPUBusy && s.io < loadIOWait && s.mem < loadMemWait && s.outside <= s.cores
}

// reason names the shortage in the alert, empty when none stands out
func (s loadState) reason() string {
	var out []string
	if s.cpu >= loadCPUBusy {
		out = append(out, fmt.Sprintf("The CPU is %d%% busy.", s.cpu))
	}
	if s.io >= loadIOWait {
		out = append(out, fmt.Sprintf("Processes waited on the disk for %.0f%% of the last minute.", s.io))
	}
	if s.mem >= loadMemWait {
		out = append(out, fmt.Sprintf("Processes waited on memory for %.0f%% of the last minute.", s.mem))
	}
	return strings.Join(out, " ")
}

func (s loadState) accounts() string {
	var out []string
	for _, a := range s.limited {
		what := "limit of " + strconv.FormatFloat(a.cores, 'f', -1, 64) + " CPU cores"
		if a.cores == 1 {
			what = "limit of 1 CPU core"
		}
		if a.program != "" {
			what += " (" + a.program + ")"
		}
		out = append(out, a.name+" is at its "+what)
	}
	return strings.Join(out, ", ")
}

// pressureAvg60 reads the some avg60 value of a /proc/pressure file
func pressureAvg60(content string) float64 {
	for _, l := range strings.Split(content, "\n") {
		if strings.HasPrefix(l, "some ") {
			f, _ := strconv.ParseFloat(strings.TrimPrefix(field(l, 3), "avg60="), 64)
			return f
		}
	}
	return 0
}

type throttle struct{ periods, throttled int64 }

func readThrottle(stat string) (t throttle) {
	for _, l := range strings.Split(stat, "\n") {
		n, _ := strconv.ParseInt(field(l, 2), 10, 64)
		switch field(l, 1) {
		case "nr_periods":
			t.periods = n
		case "nr_throttled":
			t.throttled = n
		}
	}
	return t
}

// atLimit is true when the cgroup was stopped by its limit in at least half of the periods between two reads
func atLimit(a, b throttle) bool {
	p := b.periods - a.periods
	return p > 0 && 2*(b.throttled-a.throttled) >= p
}

// quotaCores turns cpu.max into cores, 0 is no limit
func quotaCores(max string) float64 {
	q, err1 := strconv.ParseFloat(field(max, 1), 64)
	p, err2 := strconv.ParseFloat(field(max, 2), 64)
	if err1 != nil || err2 != nil || p <= 0 {
		return 0
	}
	return q / p
}

// limitedGroups maps every account cgroup with a CPU limit to its throttle counters
func limitedGroups(root string) map[string]throttle {
	out := map[string]throttle{}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// containers come and go while this walks
			return nil
		}
		if d.IsDir() && quotaCores(readTrim(p+"/cpu.max")) > 0 {
			out[p] = readThrottle(conf.Read(p + "/cpu.stat"))
		}
		return nil
	})
	return out
}

// uidOfSlice is the uid in .../user-1030.slice/...
func uidOfSlice(path string) string {
	_, rest, ok := strings.Cut(path, "/user-")
	if !ok {
		return ""
	}
	uid, _, ok := strings.Cut(rest, ".slice")
	if !ok || strings.Contains(uid, "/") {
		return ""
	}
	return uid
}

// enclosing finds the limited cgroup a process is in, itself or any parent
func enclosing(group string, limited map[string]float64) string {
	for g := group; len(g) > 1; g = filepath.Dir(g) {
		if _, ok := limited[g]; ok {
			return g
		}
	}
	return ""
}

// threadState is the letter after the command in /proc/<pid>/task/<tid>/stat, a command can hold spaces and brackets
func threadState(stat string) byte {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 || i+2 >= len(stat) {
		return 0
	}
	return stat[i+2]
}

// activeThreads counts what the load average counts, split into threads inside limited cgroups and all the others
func activeThreads(limited map[string]float64, programs map[string]map[string]int) (outside int) {
	self := strconv.Itoa(os.Getpid())
	stats, _ := filepath.Glob("/proc/[0-9]*/task/[0-9]*/stat")
	for _, f := range stats {
		pid := strings.SplitN(f, "/", 4)[2]
		if pid == self {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if st := threadState(string(b)); st != 'R' && st != 'D' {
			continue
		}
		group := ""
		for _, l := range conf.Lines("/proc/" + pid + "/cgroup") {
			if strings.HasPrefix(l, "0::") {
				group = "/sys/fs/cgroup" + strings.TrimPrefix(l, "0::")
			}
		}
		g := enclosing(group, limited)
		if g == "" {
			outside++
			continue
		}
		if programs[g] == nil {
			programs[g] = map[string]int{}
		}
		programs[g][readTrim("/proc/"+pid+"/comm")]++
	}
	return outside
}

// readLoadState watches the server for a few seconds, only called once the load has stayed over the threshold
func readLoadState() loadState {
	s := loadState{
		cores: runtime.NumCPU(),
		io:    pressureAvg60(conf.Read("/proc/pressure/io")),
		mem:   pressureAvg60(conf.Read("/proc/pressure/memory")),
	}
	before := limitedGroups(userSlices)
	s.cpu = cpuPct(loadSampleFor)
	limited := map[string]float64{}
	for g, a := range before {
		if atLimit(a, readThrottle(conf.Read(g+"/cpu.stat"))) {
			limited[g] = quotaCores(readTrim(g + "/cpu.max"))
		}
	}
	programs := map[string]map[string]int{}
	const samples = 3
	total := 0
	for i := 0; i < samples; i++ {
		total += activeThreads(limited, programs)
	}
	s.outside = (total + samples - 1) / samples
	s.limited = accountsAtLimit(limited, programs, func(uid string) string {
		return sh.C("id", "-nu", uid).NoErr().Str()
	})
	return s
}

// accountsAtLimit joins the limited cgroups of one account, a container counts twice since its scope and the cgroup in it share the limit
func accountsAtLimit(limited map[string]float64, programs map[string]map[string]int, nameOf func(string) string) []limitedAccount {
	type found struct {
		limitedAccount
		threads int
	}
	best := map[string]found{}
	for g, cores := range limited {
		uid := uidOfSlice(g)
		if uid == "" {
			continue
		}
		f := found{limitedAccount: limitedAccount{cores: cores}}
		for prog, n := range programs[g] {
			if n > f.threads || n == f.threads && prog < f.program {
				f.program, f.threads = prog, n
			}
		}
		if old, ok := best[uid]; !ok || f.threads > old.threads || f.threads == old.threads && f.cores < old.cores {
			best[uid] = f
		}
	}
	var out []limitedAccount
	for uid, f := range best {
		if f.name = nameOf(uid); f.name != "" {
			out = append(out, f.limitedAccount)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}
