package domainsadd

import (
	"slices"
	"testing"
)

func TestBgServices(t *testing.T) {
	flags, services := bgServices([]string{"up", "-d", "--no-deps", "nginx", "varnish"})
	if !slices.Equal(flags, []string{"up", "-d", "--no-deps"}) || !slices.Equal(services, []string{"nginx", "varnish"}) {
		t.Errorf("got %v %v", flags, services)
	}
}
