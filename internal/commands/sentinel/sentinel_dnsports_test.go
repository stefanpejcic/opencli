package sentinel

import (
	"strings"
	"testing"
)

func TestPinDNSPorts(t *testing.T) {
	file := func(ports ...string) string {
		return "services:\n  bind9:\n    ports:\n      - \"" + strings.Join(ports, "\"\n      - \"") + "\"\n    restart: unless-stopped\n"
	}
	host := []string{"192.0.2.1", "192.0.2.2", "172.20.0.1"}
	for name, c := range map[string]struct {
		in, want []string
		host     []string
	}{
		"no ip":            {[]string{"53:53/tcp", "53:53/udp"}, []string{"192.0.2.1:53:53/tcp", "192.0.2.1:53:53/udp"}, host},
		"lost ip":          {[]string{"198.51.100.7:53:53/tcp", "198.51.100.7:53:53/udp"}, []string{"192.0.2.1:53:53/tcp", "192.0.2.1:53:53/udp"}, host},
		"all addresses":    {[]string{"0.0.0.0:53:53/tcp"}, []string{"192.0.2.1:53:53/tcp"}, host},
		"extra ip":         {[]string{"192.0.2.1:53:53/tcp", "192.0.2.1:53:53/udp", "192.0.2.2:53:53/tcp", "192.0.2.2:53:53/udp"}, nil, host},
		"extra ip not up":  {[]string{"192.0.2.1:53:53/tcp", "192.0.2.2:53:53/tcp"}, nil, []string{"192.0.2.1"}},
		"other order":      {[]string{"192.0.2.2:53:53/tcp", "192.0.2.2:53:53/udp"}, nil, host},
		"moved with extra": {[]string{"198.51.100.7:53:53/tcp", "192.0.2.2:53:53/tcp"}, nil, []string{"192.0.2.2"}},
		"no network":       {[]string{"198.51.100.7:53:53/tcp"}, nil, nil},
	} {
		want := c.want
		if want == nil {
			want = c.in
		}
		if got := pinDNSPorts(file(c.in...), c.host); got != file(want...) {
			t.Errorf("%s: got\n%s", name, got)
		}
	}
}
