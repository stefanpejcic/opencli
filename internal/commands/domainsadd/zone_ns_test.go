package domainsadd

import (
	"strings"
	"testing"
)

func TestZoneNS(t *testing.T) {
	zone := "$TTL 1h\n@ IN SOA ns1.example.com. root.Example.org. ( 1 1h 15m 1w 1h )\n\n@ IN NS      ns1.example.com.\n@ IN NS      ns2.example.com.\n\nsub.example.org. IN NS ns.other.example.\nwww 14400 IN CNAME example.org.\n"
	got := zoneNS(zone, "Example.org", []string{"ns1.example.com", "ns2.example.com", "ns3.example.com"})
	if !strings.Contains(got, "@ IN NS      ns1.example.com.\n@ IN NS      ns2.example.com.\n@ IN NS      ns3.example.com.\n") {
		t.Errorf("nameservers aren't written like in the template:\n%s", got)
	}
	if !strings.Contains(got, "sub.example.org. IN NS ns.other.example.") || strings.Count(got, " IN NS ") != 4 {
		t.Errorf("a delegated subdomain changed:\n%s", got)
	}
}
