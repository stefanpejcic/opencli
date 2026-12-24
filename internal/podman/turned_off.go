package podman

import (
	"strings"
	"time"

	"opencli/internal/sh"
)

// TurnedOff tells if the admin stopped a system container and set it to restart policy no
func TurnedOff(name string) bool {
	return turnedOff(sh.C("podman", "inspect", "--type", "container", name, "--format", "{{.State.Running}} {{.HostConfig.RestartPolicy.Name}}").Timeout(10 * time.Second).NoErr().Str())
}

func turnedOff(state string) bool { return strings.TrimSpace(state) == "false no" }
