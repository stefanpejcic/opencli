package admin

import (
	"reflect"
	"testing"
)

func TestSettingFlag(t *testing.T) {
	if s, v, ok := settingFlag("--ns1=ns1.example.com"); !ok || s.Key != "ns1" || v != "ns1.example.com" {
		t.Errorf("got %v %q %v", s.Key, v, ok)
	}
	if _, v, ok := settingFlag("--logo_url="); !ok || v != "" {
		t.Error("an empty value has to clear it")
	}
	for _, a := range []string{"ns1=x", "--ns5=x", "--max_accounts=3", "--ns1", "reseller1"} {
		if _, _, ok := settingFlag(a); ok {
			t.Errorf("%s isn't a setting", a)
		}
	}
}

func TestNSElsewhere(t *testing.T) {
	old := digA
	defer func() { digA = old }()
	digA = func(h string) string {
		return map[string]string{"ns1.example.com": "192.0.2.1", "ns2.example.com": "198.51.100.7"}[h]
	}
	got := nsElsewhere([]string{"ns1.example.com", "ns2.example.com", "ns3.example.com"}, []string{"10.0.0.1", "192.0.2.1"})
	if want := [][2]string{{"ns2.example.com", "198.51.100.7"}, {"ns3.example.com", ""}}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v", got)
	}
}
