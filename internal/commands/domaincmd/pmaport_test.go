package domaincmd

import (
	"slices"
	"testing"
)

func TestEditTCPIn(t *testing.T) {
	for _, c := range []struct {
		name, in, want string
		open           bool
	}{
		{"close", `TCP_IN = "22,2053,8888,2083"`, `TCP_IN = "22,2053,2083"`, false},
		{"close v6", `TCP6_IN = "22,8888"`, `TCP6_IN = "22"`, false},
		{"close only the exact port", `TCP_IN = "18888,88881,8000:9000"`, `TCP_IN = "18888,88881,8000:9000"`, false},
		{"open", `TCP_IN = "22,2053"`, `TCP_IN = "22,2053,8888"`, true},
		{"open twice", `TCP_IN = "22,8888"`, `TCP_IN = "22,8888"`, true},
		{"open in a range", `TCP_IN = "22,8000:9000"`, `TCP_IN = "22,8000:9000"`, true},
		{"outgoing ports stay", `TCP_OUT = "22,8888"`, `TCP_OUT = "22,8888"`, false},
	} {
		in := []string{"# csf", c.in}
		got, changed := editTCPIn(in, 8888, c.open)
		if !slices.Equal(got, []string{"# csf", c.want}) || changed != (c.in != c.want) {
			t.Errorf("%s: %v changed=%v", c.name, got, changed)
		}
	}
}

func TestPortInList(t *testing.T) {
	for list, want := range map[string]bool{"22,2053": true, "2000:2100": true, "22,20530": false, "": false} {
		if got := portInList(list, 2053); got != want {
			t.Errorf("%q = %v", list, got)
		}
	}
}
