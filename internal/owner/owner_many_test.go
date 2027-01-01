package owner

import (
	"fmt"
	"sync"
	"testing"
)

func TestManyDomainsAreReadOnce(t *testing.T) {
	oldOne, oldAll := Lookup, LookupAll
	defer func() { Lookup, LookupAll = oldOne, oldAll; Reset() }()
	Reset()
	var mu sync.Mutex
	one, all := 0, 0
	Lookup = func(d string) (string, error) { mu.Lock(); one++; mu.Unlock(); return "user1", nil }
	LookupAll = func() ([][]string, error) {
		mu.Lock()
		all++
		mu.Unlock()
		var out [][]string
		for i := range 500 {
			out = append(out, []string{fmt.Sprintf("site%d.example.com", i), "user1"})
		}
		return out, nil
	}
	var wg sync.WaitGroup
	for i := range 500 {
		wg.Go(func() {
			if u, err := Domain(fmt.Sprintf("site%d.example.com", i)); u != "user1" || err != nil {
				t.Error(u, err)
			}
		})
	}
	wg.Wait()
	if one > 4 || all != 1 {
		t.Fatalf("%d single and %d full lookups", one, all)
	}
}
