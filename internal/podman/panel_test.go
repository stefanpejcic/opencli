package podman

import (
	"errors"
	"testing"
)

func TestReloadPanelWithoutContainer(t *testing.T) {
	old := PanelPodman
	t.Cleanup(func() { PanelPodman = old })

	for _, c := range []struct {
		name       string
		psOut      string
		psErr      error
		restartErr error
		want       bool
		restarts   int
	}{
		{"no container yet", "", nil, errors.New("no such container"), true, 0},
		{"container is there", "openpanel\n", nil, nil, true, 1},
		{"restart fails", "openpanel\n", nil, errors.New("failed"), false, 1},
		{"podman doesn't answer", "", errors.New("podman"), errors.New("podman"), false, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			restarts := 0
			PanelPodman = func(args ...string) (string, error) {
				switch args[0] {
				case "ps":
					return c.psOut, c.psErr
				case "restart":
					restarts++
					return "", c.restartErr
				}
				return "", errors.New("not running")
			}
			if got := ReloadPanel(); got != c.want || restarts != c.restarts {
				t.Errorf("ReloadPanel() = %v with %d restarts, want %v with %d", got, restarts, c.want, c.restarts)
			}
		})
	}
}
