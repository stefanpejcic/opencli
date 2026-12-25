package domains

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	appURLRe     = rx.New(`(?i)\b(?:https?|wss?|h2c?|grpcs?|fcgi|scgi|uwsgi|ajp)://([a-z0-9][a-z0-9._-]*)`)
	appPassRe    = rx.New(`(?i)^\s*(?:server|grpc_pass|uwsgi_pass|scgi_pass|fastcgi_pass)\s+([a-z0-9][a-z0-9._-]*)(?::[0-9]+)?[\s;]`)
	phpServiceRe = regexp.MustCompile(`php-fpm-[0-9]+\.[0-9]+`)
	// the account's own services, other websites and features use them too
	sharedServiceRe = rx.New(`^(php-fpm-.*|nginx|openresty|apache|openlitespeed|litespeed|caddy|varnish|tor|docker-proxy|socket-proxy|cron|backup|mysql|mariadb|postgres|mongodb|redis|valkey|memcached|elasticsearch|opensearch)$`)
)

// lineApps are the names a vhost line sends visitors to
func lineApps(l string) []string {
	l = strings.TrimSpace(l)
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

// vhostOff is put after a suspended website's vhost, webservers only load *.conf. With its app off nginx couldn't start for any website of the account
const vhostOff = ".suspended"

type vhostFile struct {
	text string
	off  bool
}

// accountVhosts are the vhosts in an account's webserver volume by domain
func accountVhosts(context string) map[string]vhostFile {
	out := map[string]vhostFile{}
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
		name, off := strings.CutSuffix(n, vhostOff)
		domain, ok := strings.CutSuffix(name, ".conf")
		if !ok || out[domain].off {
			continue
		}
		if b, err := tenantfs.Read(root, root+"/"+n); err == nil {
			out[domain] = vhostFile{string(b), off}
		}
	}
	return out
}

// renameVhost turns a domain's vhost off or on
func renameVhost(context, domain string, off bool) error {
	root := tenantfs.Volume(context, "webserver_data")
	r, err := tenantfs.OpenDir(root, root)
	if err != nil {
		return nil // caddy mode has none
	}
	defer r.Close()
	if err := renameIn(r, domain, off); err != nil {
		return err
	}
	return olsEdit(context, func(s string) (string, error) { return olsHold(s, domain, off) })
}

func renameIn(r *os.Root, domain string, off bool) error {
	on := filepath.Base(domain) + ".conf"
	from, to := on, on+vhostOff
	if !off {
		from, to = to, from
	}
	if _, err := r.Lstat(on + vhostOff); err == nil && off {
		// it's off already, a restore made a new default one next to it
		if err := r.Remove(on); !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := r.Rename(from, to); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func websiteSuspended(domain string) bool {
	return suspendedRe.MatchString(conf.Read("/etc/openpanel/caddy/domains/" + filepath.Base(domain) + ".conf"))
}

func appContainers(context string) []string {
	return strings.Fields(podman.User(context, "ps", "-a", "--format", "{{.Names}}").NoErr().Timeout(20 * time.Second).Str())
}

func stopSite(domain, by string) {
	context := domainContext(domain)
	if context == "" {
		return
	}
	stopApps(context, domain, by)
}

func startSite(domain string) {
	if context := domainContext(domain); context != "" {
		startApps(context, domain)
	}
}

// stopApps stops the containers behind a suspended website, one that another running website uses stays on
func stopApps(context, domain, by string) {
	vhosts := accountVhosts(context)
	apps := vhostApps(vhosts[domain].text, appContainers(context))
	for d, v := range vhosts {
		// the ones suspended before this existed too
		if v.off || d != domain && !websiteSuspended(d) {
			continue
		}
		if err := renameVhost(context, d, true); err != nil {
			fmt.Printf("WARNING: the vhost of %s could not be turned off, its containers keep running: %v\n", d, err)
			return
		}
	}
	var stop []string
	for _, c := range apps {
		usedBy := ""
		for d, v := range vhosts {
			if d != domain && !v.off && !websiteSuspended(d) && len(vhostApps(v.text, []string{c})) > 0 {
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
	if podman.User(context, append([]string{"stop", "-t", "10"}, stop...)...).Quiet().Timeout(2*time.Minute).Run() != nil {
		fmt.Println("WARNING: some containers could not be stopped: " + strings.Join(stop, ", "))
		return
	}
	fmt.Println("Stopped containers of the website: " + strings.Join(stop, ", "))
}

// startApps starts what was stopped with the website, also when it was another domain's suspension that stopped it
func startApps(context, domain string) {
	vhost := accountVhosts(context)[domain].text
	st := domainlock.Load(domain)
	start := vhostApps(vhost, domainlock.Stopped(context))
	// an app the vhost doesn't mention anymore, unless another suspended website has it too
	own := st.Stopped
	if len(own) > 0 {
		st.Stopped = nil
		domainlock.Save(domain, st)
	}
	others := domainlock.Stopped(context)
	for _, c := range own {
		if !slices.Contains(start, c) && !slices.Contains(others, c) {
			start = append(start, c)
		}
	}
	for _, c := range start {
		domainlock.DropStopped(context, c)
	}
	// sentinel may have stopped a php version only this website uses
	for _, v := range phpServiceRe.FindAllString(vhost, -1) {
		if !slices.Contains(start, v) && !podman.CtxIsRunning(context, v) {
			start = append(start, v)
		}
	}
	var ok []string
	for _, c := range start {
		if podman.User(context, "start", c).Quiet().Timeout(time.Minute).OK() ||
			podman.ComposeUser(context, "up", "-d", "--no-deps", c).Dir("/home/"+context).Quiet().Timeout(3*time.Minute).OK() {
			ok = append(ok, c)
		} else {
			fmt.Println("WARNING: container " + c + " could not be started.")
		}
	}
	if err := renameVhost(context, domain, false); err != nil {
		fmt.Printf("WARNING: the vhost of %s could not be turned on: %v\n", domain, err)
	}
	if ws := conf.Env("/home/"+context+"/.env", "WEB_SERVER"); ws != "" && ws != "caddy" && vhost != "" && podman.CtxIsRunning(context, ws) {
		switch {
		case ws == "openlitespeed" && podman.RegisterOLSVhosts(context):
		case ws == "litespeed": // reads the vhosts only when it starts, same as for a new domain
			podman.RestartWebserver(context, ws)
		default:
			podman.ReloadWebserver(context, ws)
		}
	}
	if len(ok) > 0 {
		fmt.Println("Started containers of the website: " + strings.Join(ok, ", "))
	}
}
