package dnsguard

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestGateways(t *testing.T) {
	d := t.TempDir()
	for name, text := range map[string]string{
		"aardvark.pid": "2242",
		"a_network":    "10.89.0.1\n6ab2 10.89.0.2  db,db\n",
		"b_network":    "172.20.0.1,fd00:1::1 8.8.8.8\nd787 172.20.0.10  web\n",
		"c_network":    "10.89.0.1\n",
		"d_network":    "",
	} {
		os.WriteFile(filepath.Join(d, name), []byte(text), 0o644)
	}
	v4, v6 := gateways(d)
	if !reflect.DeepEqual(v4, []string{"10.89.0.1", "172.20.0.1"}) || !reflect.DeepEqual(v6, []string{"fd00:1::1"}) {
		t.Fatalf("got %v %v", v4, v6)
	}
}

func TestRuleset(t *testing.T) {
	got := ruleset([]string{"10.89.0.1", "172.20.0.1"}, nil)
	if !strings.Contains(got, "meta skuid 1000-4294967294 ip daddr { 10.89.0.1, 172.20.0.1 } meta l4proto { tcp, udp } th dport 53 reject\n") {
		t.Errorf("no rule for accounts:\n%s", got)
	}
	// an empty set is a syntax error for nft
	if strings.Contains(got, "ip6") {
		t.Errorf("ip6 rule without addresses:\n%s", got)
	}
}
