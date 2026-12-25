package dnszone

import (
	"strings"
	"testing"
)

const base = `$TTL 1h
@       IN      SOA     ns1.example.net. root.example.com. (
                        2026122101      ; Serial number
                        1h              ; Refresh interval
                        15m             ; Retry interval
                        1w              ; Expire interval
                        1h )            ; Minimum TTL
@ IN NS      ns1.example.net.
example.com.     14400     IN      A       192.0.2.1
www     14400     IN      CNAME   example.com.
mail    14400     IN      CNAME   example.com.
example.com.    14400     IN      TXT       "v=spf1 ip4:192.0.2.1 +a +mx ~all"
`

const goodA = "shop.example.com.    14400     IN      A       192.0.2.1\n"
const goodSPF = `shop.example.com.    14400     IN      TXT     "v=spf1 ip4:192.0.2.1 +a +mx ~all"` + "\n"

// what opencli wrote before 2.0.40
const bad = "shop.example.com    14400     IN      A       192.0.2.1\n" +
	"shop.example.com    14400     IN      TXT     'v=spf1 ip4:192.0.2.1 +a +mx ~all'\n"

func TestAddHost(t *testing.T) {
	if got := AddHost(base, "example.com", "shop.example.com", "192.0.2.1"); got != base+goodA+goodSPF {
		t.Fatalf("got\n%s", got)
	}
	v6 := AddHost(base, "example.com", "shop.example.com", "2001:db8::1")
	if !strings.Contains(v6, "IN      AAAA       2001:db8::1\n") || !strings.Contains(v6, `"v=spf1 ip6:2001:db8::1 `) {
		t.Fatalf("ipv6:\n%s", v6)
	}
	// nothing may land next to a CNAME, and what the user has is kept
	for _, n := range []string{"mail.example.com", "www.example.com"} {
		if got := AddHost(base, "example.com", n, "192.0.2.1"); got != base {
			t.Fatalf("%s got records next to its CNAME:\n%s", n, got)
		}
	}
	own := base + "shop 300 IN A 192.0.2.9\n"
	if got := AddHost(own, "example.com", "shop.example.com", "192.0.2.1"); got != own+goodSPF {
		t.Fatalf("own A record:\n%s", got)
	}
	if got := AddHost(base, "example.com", "shop.example.com", ""); got != base {
		t.Fatal("no ip must change nothing")
	}
	twice := AddHost(base+goodA+goodSPF, "example.com", "shop.example.com", "192.0.2.1")
	if twice != base+goodA+goodSPF {
		t.Fatal("added twice")
	}
}

func TestRepair(t *testing.T) {
	got, names := Repair(base+bad, "example.com")
	if got != base+goodA+goodSPF || len(names) != 1 || names[0] != "shop.example.com" {
		t.Fatalf("%v\n%s", names, got)
	}
	if again, n := Repair(got, "example.com"); again != got || n != nil {
		t.Fatal("not idempotent")
	}
	// domains-dns default wrote tabs and good quotes
	tabs := "shop.example.com\t14400\tIN\tA\t192.0.2.1\nshop.example.com\t14400\tIN\tTXT\t\"v=spf1 ip4:192.0.2.1 +a +mx ~all\"\n"
	if got, _ := Repair(base+tabs, "example.com"); got != base+goodA+goodSPF {
		t.Fatalf("tabs:\n%s", got)
	}
	// fixed by hand already, relative or absolute
	if got, _ := Repair(base+bad+goodA+goodSPF, "example.com"); got != base+goodA+goodSPF {
		t.Fatalf("fixed by hand:\n%s", got)
	}
	hand := base + "shop 300 IN CNAME other.example.net.\n"
	if got, _ := Repair(hand+bad, "example.com"); got != hand {
		t.Fatalf("CNAME by hand:\n%s", got)
	}
	// other records and names stay
	for _, keep := range []string{
		"shop.example.com 14400 IN MX 0 mx.example.net.\n",
		"shop.example.com 14400 IN TXT \"token\"\n",
		"notexample.com 14400 IN A 192.0.2.1\n",
		"shop.example.com. 14400 IN A 192.0.2.1\n",
		"$ORIGIN com.\nshop.example 14400 IN A 192.0.2.1\n",
		"shop.example.com 14400 IN A 192.0.2.1\n\t14400 IN MX 0 mx.example.net.\n",
	} {
		if got, n := Repair(base+keep, "example.com"); got != base+keep || n != nil {
			t.Fatalf("changed %q:\n%s", keep, got)
		}
	}
}

func TestRemoveHost(t *testing.T) {
	got, ok := RemoveHost(base+bad+goodA+goodSPF, "shop.example.com")
	if !ok || got != base {
		t.Fatalf("%v\n%s", ok, got)
	}
	if got, ok := RemoveHost(base, "shop.example.com"); ok || got != base {
		t.Fatal("changed a zone without the name")
	}
}

func TestSetNS(t *testing.T) {
	const zone = "$TTL 1h\n@ IN SOA ns1.old.com. root.a.com. (\n    2026010101 ; Serial number\n    1h 1h 1w 1h )\n@ 14400 IN NS ns1.old.com.\n        IN NS ns2.old.com.\n@ IN A 1.2.3.4\nshop IN NS ns1.other.com.\na.com. IN NS ns3.old.com.\n"
	const want = "$TTL 1h\n@ IN SOA ns1.old.com. root.a.com. (\n    2026010101 ; Serial number\n    1h 1h 1w 1h )\na.com. IN NS ns1.new.com.\na.com. IN NS ns2.new.com.\n@ IN A 1.2.3.4\nshop IN NS ns1.other.com.\n"
	got := SetNS(zone, "a.com", []string{"ns1.new.com", "ns2.new.com"})
	if got != want {
		t.Fatalf("got\n%s", got)
	}
	if again := SetNS(got, "a.com", []string{"ns1.new.com", "ns2.new.com"}); again != got {
		t.Fatalf("not the same the second time\n%s", again)
	}
}
