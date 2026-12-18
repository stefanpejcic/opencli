package email

import (
	"reflect"
	"testing"
)

// dump lines as printed by postfwd 2.03
const rlTestDump = `
%Rate_Cache -> %op_account=ana -> @list                         -> 'limit_ana_rate+100_3600'
%Rate_Cache -> %op_account=ana -> %limit_ana_rate+100_3600 -> $count    -> '42'
%Rate_Cache -> %op_account=ana -> %limit_ana_rate+100_3600 -> $maxcount -> '100'
%Rate_Cache -> %op_account=ana -> %limit_ana_rate+100_3600 -> $until    -> '2000.58058'
%Rate_Cache -> %op_account=ana -> %limit_ana_rate+50_3600 -> $count    -> '9'
%Rate_Cache -> %op_account=ana -> %limit_ana_rate+50_3600 -> $until    -> '2000.5'
%Rate_Cache -> %op_account=bob_x -> %limit_bob_x_rate+300_3600 -> $count    -> '7'
%Rate_Cache -> %op_account=bob_x -> %limit_bob_x_rate+300_3600 -> $until    -> '900.1'
`

func TestRlCounters(t *testing.T) {
	rules := rlBuildRule("bob_x", "300", "b.com") + rlBuildRule("ana", "100", "z.com") + rlBuildRule("ana", "100", "a.com") + rlBuildRule("ana", "25", "c.com")
	got := rlCounters(rules, rlTestDump, 1000)
	want := []*rlCounter{
		{user: "ana", limit: 100, used: 42, until: 2000, domains: []string{"a.com", "z.com"}},
		{user: "ana", limit: 25, domains: []string{"c.com"}},
		{user: "bob_x", limit: 300, domains: []string{"b.com"}}, // expired
	}
	if !reflect.DeepEqual(got, want) {
		for _, c := range got {
			t.Logf("%+v", *c)
		}
		t.Fatal("unexpected counters")
	}
}
