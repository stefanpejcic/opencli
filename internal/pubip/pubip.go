// Package pubip finds the server's public IP address: the service set in openpanel.config first, then ours, then ifconfig.me
package pubip

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"opencli/internal/conf"
)

const (
	URL         = "https://ip.openpanel.com"
	FallbackURL = "https://ifconfig.me/ip"
)

type source struct {
	url     string
	timeout time.Duration
}

// ours gets 1 second, then ifconfig.me
var sources = []source{{URL, time.Second}, {FallbackURL, 3 * time.Second}}

// Setting is public_ip_url from openpanel.config: a service, the server's IP itself, "off", or empty when it isn't usable
func Setting() string { return usable(conf.Get(conf.Panel, "public_ip_url")) }

// Off means no service is asked, the address comes from an interface
const Off = "off"

func usable(s string) string {
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), `"'`))
	if strings.EqualFold(s, Off) || strings.EqualFold(s, "no") {
		return Off
	}
	if ip := net.ParseIP(s); ip != nil {
		return ip.String()
	}
	if strings.ContainsAny(s, " \t\r\n\"'`$;|&<>\\") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return ""
	}
	return s
}

// ordered puts the configured service before ours
func ordered(set string) []source {
	if set == Off || net.ParseIP(set) != nil {
		return nil
	}
	if set == "" || set == sources[0].url {
		return sources
	}
	return append([]source{{set, sources[0].timeout}}, sources...)
}

// Lookup is the public IPv4 as seen from outside, empty when no service answers
func Lookup() string { return lookup(Setting(), "tcp4") }

// Lookup6 is Lookup for IPv6
func Lookup6() string { return lookup(Setting(), "tcp6") }

// Get is Lookup, or the first address on an interface when no service answers
func Get() string {
	if set := Setting(); net.ParseIP(set) != nil {
		return set
	}
	if ip := Lookup(); ip != "" {
		return ip
	}
	return Local()
}

func lookup(set, network string) string {
	if ip := net.ParseIP(set); ip != nil && (ip.To4() != nil) == (network == "tcp4") {
		return ip.String()
	}
	for _, s := range ordered(set) {
		if ip := fetch(s, network); ip != nil && (ip.To4() != nil) == (network == "tcp4") {
			return ip.String()
		}
	}
	return ""
}

// fetch returns nil for anything that isn't an address, an error page for example
func fetch(s source, network string) net.IP {
	c := &http.Client{Timeout: s.timeout, Transport: &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
	resp, err := c.Get(s.url)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return nil
	}
	return net.ParseIP(strings.TrimSpace(string(b)))
}

// Local is the first global IPv4 on an interface, or IPv6 when there is no IPv4
func Local() string {
	ifaces, _ := net.Interfaces()
	v6 := ""
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.IsLoopback() || n.IP.IsLinkLocalUnicast() {
				continue
			}
			if n.IP.To4() != nil {
				return n.IP.String()
			}
			if v6 == "" {
				v6 = n.IP.String()
			}
		}
	}
	return v6
}
