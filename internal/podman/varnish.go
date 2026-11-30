package podman

import (
	"io"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var (
	varnishSvc   = regexp.MustCompile(`^(\s+)varnish:\s*$`)
	varnishImage = regexp.MustCompile(`^(\s+)image:\s*['"]?varnish:`)
	varnishUser  = regexp.MustCompile(`^\s+user:`)
	// vcl_hit in the template had return (miss), which Varnish 6+ rejects so the VCL doesn't compile
	vclMiss = regexp.MustCompile(`return\s*\(\s*miss\s*\)\s*;[^\n]*`)
)

func indentOf(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }

// varnishComposeUserRoot adds user: root under the varnish service when it has no user set, false when nothing changed
func varnishComposeUserRoot(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	for s, l := range lines {
		if !varnishSvc.MatchString(l) {
			continue
		}
		base := indentOf(l)
		img := -1
		for i := s + 1; i < len(lines); i++ {
			li := lines[i]
			t := strings.TrimSpace(li)
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if indentOf(li) <= base {
				break
			}
			if varnishUser.MatchString(li) {
				return text, false
			}
			if img < 0 && varnishImage.MatchString(li) {
				img = i
			}
		}
		if img < 0 {
			// a depends_on: or links: entry named varnish, keep looking for the service itself
			continue
		}
		ind := varnishImage.FindStringSubmatch(lines[img])[1]
		out := append([]string{}, lines[:img+1]...)
		out = append(out, ind+"user: root")
		out = append(out, lines[img+1:]...)
		return strings.Join(out, "\n"), true
	}
	return text, false
}

// fixInPlace rewrites a file in an account's home through one fd opened with O_NOFOLLOW, so a symlink the account
// puts in its place can't make root read or write another file; anything but a regular file with a single link is left alone.
// Written in place: owner, mode and inode stay, default.vcl is bind mounted into varnish
func fixInPlace(path string, fix func(string) (string, bool)) bool {
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st syscall.Stat_t
	if syscall.Fstat(fd, &st) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 {
		return false
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return false
	}
	out, ok := fix(string(b))
	if !ok {
		return false
	}
	if _, err := f.WriteAt([]byte(out), 0); err != nil {
		return false
	}
	return f.Truncate(int64(len(out))) == nil
}

// RepairVarnish brings an account's varnish files up to what the current varnish image needs (#1403):
// newer images run as user varnish, which can't write /etc/varnish/default.vcl, and reject return (miss) in vcl_hit
// returns true when a file was changed, the varnish container then has to be recreated
func RepairVarnish(ctx string) bool {
	if isRoot(ctx) {
		return false
	}
	compose := fixInPlace(ComposeFile(ctx), varnishComposeUserRoot)
	vcl := fixInPlace("/home/"+ctx+"/default.vcl", func(t string) (string, bool) {
		if !vclMiss.MatchString(t) {
			return t, false
		}
		return vclMiss.ReplaceAllString(t, "return (pass);  # past ttl and grace, fetch from the backend"), true
	})
	return compose || vcl
}

// VarnishStable is true when varnish is running and didn't restart within a few seconds,
// a container in a restart loop shows up in podman ps and inspects as running between attempts
func VarnishStable(ctx string) bool {
	sample := func() string {
		return Ctx(ctx, "inspect", "-f", "{{.State.Running}} {{.RestartCount}}", "varnish").NoErr().Str()
	}
	a := sample()
	if !strings.HasPrefix(a, "true ") {
		return false
	}
	time.Sleep(4 * time.Second)
	return sample() == a
}

// VarnishLogTail is the end of varnish's log, shown when it doesn't stay up
func VarnishLogTail(ctx string) string {
	// varnishd writes the VCL errors to stderr, which podman logs passes on as its own stderr
	out, _ := Ctx(ctx, "logs", "--tail", "8", "varnish").Combined()
	return strings.TrimSpace(out)
}

// RecreateVarnish removes the varnish container and starts it again from the compose file, varnish keeps nothing outside tmpfs
func RecreateVarnish(ctx string) {
	Ctx(ctx, "rm", "-f", "varnish").Quiet().Run()
	ComposeUser(ctx, "up", "-d", "--no-deps", "varnish").Dir("/home/" + ctx).NoErr().Run()
	// the entrypoint rewrites the VCL before varnishd starts
	time.Sleep(3 * time.Second)
}
