// Package extdata downloads the public data OpenPanel needs (support dates, domain suffixes, Cloudflare ranges) from our API and knows which outside services are turned off
package extdata

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"opencli/internal/cluster"
	"opencli/internal/conf"
)

const (
	EOLURL        = "https://api.openpanel.com/eol/"
	SuffixListURL = "https://api.openpanel.com/publicsuffix/public_suffix_list.dat"
	CloudflareURL = "https://api.openpanel.com/cloudflare-ips/"
)

// ErrNotFound: the service answered that it doesn't have it
var ErrNotFound = errors.New("not found")

// ErrOff: the admin turned this download off
var ErrOff = errors.New("turned off in OpenAdmin > Settings > OpenPanel > Privacy")

// settings that turn off the two lists
const (
	SuffixKey     = "suffix_list"
	CloudflareKey = "cloudflare_ranges"
)

const maxBody = 16 << 20

// swapped in tests
var (
	fromMaster = cluster.MasterFetch
	config     = conf.Panel
)

// Get asks the master first when this server is a slave, then the service itself
func Get(address string, timeout time.Duration) ([]byte, error) {
	if body, found, ok := fromMaster(address, timeout); ok {
		if !found {
			return nil, ErrNotFound
		}
		return body, nil
	}
	c := &http.Client{Timeout: timeout}
	resp, err := c.Get(address)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", address, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBody))
}

// Setting is a value from openpanel.config in lower case, without quotes
func Setting(key string) string {
	return strings.ToLower(strings.TrimSpace(conf.StripQuotes(strings.TrimSpace(conf.Get(config, key)))))
}

// Off is true when the admin turned the service off, a missing setting is on
func Off(key string) bool {
	v := Setting(key)
	return v == "off" || v == "no"
}

// EOLBase is where the support dates come from, empty when it's turned off
func EOLBase() string {
	if Off("eol_url") {
		return ""
	}
	set := strings.TrimSpace(conf.StripQuotes(strings.TrimSpace(conf.Get(config, "eol_url"))))
	if u, err := url.Parse(set); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || strings.ContainsAny(set, " \t\"'<>\\") {
		return EOLURL
	}
	return strings.TrimSuffix(set, "/") + "/"
}

// SuffixList is the public suffix list, anything else (an error page for example) is refused
func SuffixList() ([]byte, error) {
	if Off(SuffixKey) {
		return nil, ErrOff
	}
	b, err := Get(SuffixListURL, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(string(b), "// ===BEGIN ICANN DOMAINS===") || !strings.Contains(string(b), "\ncom\n") {
		return nil, errors.New("the answer is not a suffix list")
	}
	return b, nil
}

// CloudflareRanges is Cloudflare's IPv4 and IPv6 ranges, Caddy trusts these so one odd line refuses the whole list
func CloudflareRanges() (v4, v6 []string, err error) {
	if Off(CloudflareKey) {
		return nil, nil, ErrOff
	}
	if v4, err = ranges("ips-v4", 4); err != nil {
		return nil, nil, err
	}
	v6, err = ranges("ips-v6", 6)
	return v4, v6, err
}

func ranges(name string, family int) ([]string, error) {
	b, err := Get(CloudflareURL+name, 10*time.Second)
	if err != nil {
		return nil, err
	}
	list := strings.Fields(string(b))
	if len(list) < 5 {
		return nil, fmt.Errorf("%s is too short", name)
	}
	for _, r := range list {
		ip, n, err := net.ParseCIDR(r)
		if err != nil {
			return nil, fmt.Errorf("%s has a line that is not a range", name)
		}
		bits, _ := n.Mask.Size()
		if (ip.To4() != nil) != (family == 4) || (family == 4 && bits < 8) || (family == 6 && bits < 16) {
			return nil, fmt.Errorf("%s has an unexpected range %s", name, r)
		}
	}
	return list, nil
}
