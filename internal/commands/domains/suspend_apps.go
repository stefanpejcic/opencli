package domains

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/domainlock"
	"opencli/internal/podman"
	"opencli/internal/rx"
	"opencli/internal/tenantfs"
)

var (
	appURLRe      = rx.New(`(?i)\b(?:https?|wss?|h2c?|grpcs?|fcgi|scgi|uwsgi|ajp)://([a-z0-9][a-z0-9._-]*)`)
	appPassRe     = rx.New(`(?i)^\s*(?:server|grpc_pass|uwsgi_pass|scgi_pass|fastcgi_pass)\s+([a-z0-9][a-z0-9._-]*)(?::[0-9]+)?[\s;]`)
	nginxUpstream = rx.New(`^\s*(?:proxy_pass|grpc_pass|uwsgi_pass|scgi_pass|server)\s`)
	// the account's own services, other websites and features use them too
	sharedServiceRe = rx.New(`^(php-fpm-.*|nginx|openresty|apache|openlitespeed|litespeed|caddy|varnish|tor|docker-proxy|socket-proxy|cron|backup|mysql|mariadb|postgres|mongodb|redis|valkey|memcached|elasticsearch|opensearch)$`)
)

// a line nginx can't start with once its container is off
const vhostOff = "return 503; #suspended "

// lineApps are the names a vhost line sends visitors to
func lineApps(l string) []string {
	l = strings.TrimSpace(l)
	l = strings.TrimPrefix(l, vhostOff)
	l = strings.TrimPrefix(l, upstreamOff)
	if strings.HasPrefix(l, "#") {
		return nil
	}
	var out []string
	for _, m := range appURLRe.FindAllStringSubmatch(l, -1) {
		out = append(out, strings.ToLower(m[1]))
	}
	if m := appPassRe.FindStringSubmatch(l); m != nil {
		out = append(out, strings.ToLower(m[1]))
	}
	return out
}

// vhostApps are the containers of the account a vhost points to, without php and the other shared services
func vhostApps(vhost string, containers []string) []string {
	var out []string
	for _, l := range strings.Split(vhost, "\n") {
		for _, name := range lineApps(l) {
			for _, c := range containers {
				if strings.EqualFold(c, name) && !sharedServiceRe.MatchString(c) && !slices.Contains(out, c) {
					out = append(out, c)
				}
			}
		}
	}
	return out
}

const upstreamOff = "server 127.0.0.1:9 down; #suspended "

// holdLines turns off the nginx lines that need a stopped container, nginx looks their names up when it starts and wouldn't run for any website
func holdLines(vhost string, stopped []string) string {
	lines := strings.Split(vhost, "\n")
	for i, l := range lines {
		if strings.Contains(l, vhostOff) || strings.Contains(l, upstreamOff) || !nginxUpstream.MatchString(l) {
			continue
		}
		if !slices.ContainsFunc(lineApps(l), func(n string) bool {
			return slices.ContainsFunc(stopped, func(c string) bool { return strings.EqualFold(c, n) })
		}) {
			continue
		}
		text := strings.TrimLeft(l, " \t")
		off := vhostOff
		if strings.HasPrefix(text, "server") {
			off = upstreamOff
		}
		lines[i] = l[:len(l)-len(text)] + off + text
	}
	return strings.Join(lines, "\n")
}

// releaseLines undoes it for the containers that run again
func releaseLines(vhost string, started []string) string {
	lines := strings.Split(vhost, "\n")
	for i, l := range lines {
		for _, off := range []string{vhostOff, upstreamOff} {
			if strings.Contains(l, off) && slices.ContainsFunc(lineApps(l), func(n string) bool {
				return slices.ContainsFunc(started, func(c string) bool { return strings.EqualFold(c, n) })
			}) {
				lines[i] = strings.Replace(l, off, "", 1)
			}
		}
	}
	return strings.Join(lines, "\n")
}

// accountVhosts are the vhosts in an account's webserver volume by domain
func accountVhosts(context string) map[string]string {
	out := map[string]string{}
	root := tenantfs.Volume(context, "webserver_data")
	r, err := tenantfs.OpenDir(root, root)
	if err != nil {
		return out
	}
	defer r.Close()
	d, err := r.Open(".")
	if err != nil {
		return out
	}
	names, _ := d.Readdirnames(-1)
	d.Close()
	for _, n := range names {
		if domain, ok := strings.CutSuffix(n, ".conf"); ok {
			if b, err := tenantfs.Read(root, root+"/"+n); err == nil {
				out[domain] = string(b)
			}
		}
	}
	return out
}

func editVhosts(context string, fn func(string) string) {
	root := tenantfs.Volume(context, "webserver_data")
	for domain, vhost := range accountVhosts(context) {
		if fn(vhost) == vhost {
			continue
		}
		if err := tenantfs.Edit(root, root+"/"+domain+".conf", func(in []byte) ([]byte, error) { return []byte(fn(string(in))), nil }); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not change the vhost of %s: %v\n", domain, err)
		}
	}
}

func websiteSuspended(domain string) bool {
	return suspendedRe.MatchString(conf.Read("/etc/openpanel/caddy/domains/" + filepath.Base(domain) + ".conf"))
}

func appContainers(context string) []string {
	return strings.Fields(podman.User(context, "ps", "-a", "--format", "{{.Names}}").NoErr().Timeout(20 * time.Second).Str())
}

// stopApps stops the containers behind a suspended website, one that another running website uses stays on
func stopApps(domain, by string) {
	context := domainContext(domain)
	if context == "" {
		return
	}
	vhosts := accountVhosts(context)
	apps := vhostApps(vhosts[domain], appContainers(context))
	var stop []string
	for _, c := range apps {
		usedBy := ""
		for d, v := range vhosts {
			if d != domain && !websiteSuspended(d) && len(vhostApps(v, []string{c})) > 0 {
				usedBy = d
			}
		}
		if usedBy != "" {
			fmt.Printf("Container %s keeps running, %s uses it too.\n", c, usedBy)
			continue
		}
		stop = append(stop, c)
	}
	if len(stop) == 0 {
		return
	}
	// saved first, sentinel starts what's down and isn't on this list
	st := domainlock.Load(domain)
	st.Context = context
	if len(st.Services) == 0 {
		st.By = by
	}
	for _, c := range stop {
		if !slices.Contains(st.Stopped, c) {
			st.Stopped = append(st.Stopped, c)
		}
	}
	if err := domainlock.Save(domain, st); err != nil {
		fmt.Printf("WARNING: the website's containers were not stopped: %v\n", err)
		return
	}
	switch conf.Env("/home/"+context+"/.env", "WEB_SERVER") {
	case "nginx", "openresty":
		editVhosts(context, func(v string) string { return holdLines(v, stop) })
	}
	if podman.User(context, append([]string{"stop", "-t", "10"}, stop...)...).Quiet().Timeout(2*time.Minute).Run() != nil {
		fmt.Println("WARNING: some containers could not be stopped: " + strings.Join(stop, ", "))
		return
	}
	fmt.Println("Stopped containers of the website: " + strings.Join(stop, ", "))
}

// startApps starts what was stopped with the website, also when it was another domain's suspension that stopped it
func startApps(domain string) {
	st := domainlock.Load(domain)
	context := st.Context
	if context == "" {
		if context = domainContext(domain); context == "" {
			return
		}
	}
	off := domainlock.Stopped(context)
	if len(off) == 0 {
		return
	}
	start := vhostApps(accountVhosts(context)[domain], off)
	// an app the vhost doesn't mention anymore, unless another suspended website has it too
	own := st.Stopped
	st.Stopped = nil
	domainlock.Save(domain, st)
	others := domainlock.Stopped(context)
	for _, c := range own {
		if !slices.Contains(start, c) && !slices.Contains(others, c) {
			start = append(start, c)
		}
	}
	if len(start) == 0 {
		return
	}
	var ok []string
	for _, c := range start {
		domainlock.DropStopped(context, c)
		if podman.User(context, "start", c).Quiet().Timeout(time.Minute).OK() ||
			podman.ComposeUser(context, "up", "-d", "--no-deps", c).Dir("/home/"+context).Quiet().Timeout(3*time.Minute).OK() {
			ok = append(ok, c)
		} else {
			fmt.Println("WARNING: container " + c + " could not be started.")
		}
	}
	if len(ok) == 0 {
		return
	}
	editVhosts(context, func(v string) string { return releaseLines(v, ok) })
	// the containers have new addresses
	if ws := conf.Env("/home/"+context+"/.env", "WEB_SERVER"); ws != "" && podman.CtxIsRunning(context, ws) {
		podman.ReloadWebserver(context, ws)
	}
	fmt.Println("Started containers of the website: " + strings.Join(ok, ", "))
}
