package sentinel

import "testing"

func TestActiveUnits(t *testing.T) {
	units := []string{"a.socket", "b.socket", "c.socket"}
	up := activeUnits(units, "active\nfailed\nactive")
	if !up["a.socket"] || up["b.socket"] || !up["c.socket"] {
		t.Errorf("got %v", up)
	}
	if up := activeUnits(units, "active\nactive"); len(up) != 0 {
		t.Errorf("a short answer can't be matched to units, got %v", up)
	}
}

func TestFewerCores(t *testing.T) {
	if got := fewerCores(18, ""); len(got) != 1 || got[0] != "GOMAXPROCS=2" {
		t.Errorf("got %v", got)
	}
	if fewerCores(2, "") != nil || fewerCores(18, "8") != nil {
		t.Error("small servers and a value the admin set stay as they are")
	}
}
