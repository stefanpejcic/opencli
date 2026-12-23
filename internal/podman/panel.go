package podman

import (
	"os"
	"strings"
	"time"

	"opencli/internal/sh"
)

const (
	// written by pid 1 in the container: "<ready|waiting|starting|failed> <number of switches> [reason]", its start time is in the name so one from before a restart doesn't count
	PanelStatusFile = `"/run/openpanel.handover.$(cut -d' ' -f22 /proc/1/stat)"`

	PanelWaiting = "waiting"
	PanelFailed  = "failed: "
)

// vars so tests can change them
var (
	PanelPodman     = func(args ...string) (string, error) { return sh.C("podman", args...).NoErr().Out() }
	PanelSwitchWait = 2 * time.Minute
	PanelHoldWait   = 30 * time.Second
)

// PanelStatus is empty when the container isn't running or its OpenPanel is older than 2.0.39
func PanelStatus() (state, count string) {
	state, count, _ = panelStatusReason()
	return state, count
}

func panelStatusReason() (state, count, reason string) {
	out, err := PanelPodman("exec", "openpanel", "sh", "-c", "cat "+PanelStatusFile)
	if err != nil {
		return "", "", ""
	}
	f := append(strings.SplitN(strings.TrimSpace(out), " ", 3), "", "")
	return f[0], f[1], f[2]
}

// signalPanel checks and signals in one go, a HUP while the container is only starting would stop it, and after podman kill it isn't started again
func signalPanel() bool {
	_, err := PanelPodman("exec", "openpanel", "sh", "-c", "[ -s "+PanelStatusFile+" ] && kill -HUP 1")
	return err == nil
}

// StartNewPanel has pid 1 in the container start /openpanel again next to the running one, count is the number of switches before it
// when false, why is PanelWaiting, PanelFailed plus the reason, or empty when the container has to be restarted
func StartNewPanel(count string) (switched bool, why string) {
	if !signalPanel() {
		return false, ""
	}
	start := time.Now()
	// a failed status from an earlier try stays there until pid 1 gets the signal
	time.Sleep(500 * time.Millisecond)
	for time.Since(start) < PanelSwitchWait {
		s, c, reason := panelStatusReason()
		switch {
		case s == "ready" && c != count:
			clearRestartFlag()
			return true, ""
		case s == "failed":
			return false, PanelFailed + reason
		case s == "waiting" && time.Since(start) > PanelHoldWait:
			return false, PanelWaiting
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false, PanelFailed + "no answer from the container"
}

// clearRestartFlag drops OpenAdmin's "restart needed" notice, emptied and not deleted since the container mounts the file
func clearRestartFlag() {
	_ = os.Truncate("/root/openpanel_restart_needed", 0)
}

// panelMissing is true only when podman answers that there is no OpenPanel container, a new server has none until its first user is added
func panelMissing() bool {
	out, err := PanelPodman("ps", "-a", "--filter", "name=^openpanel$", "--format", "{{.Names}}")
	return err == nil && strings.TrimSpace(out) == ""
}

// ReloadPanel makes OpenPanel read its settings again without interrupting users, only panels before 2.0.39 need the container restart
// without a container there is nothing to reload, it reads the settings when it's created
func ReloadPanel() bool {
	if panelMissing() {
		clearRestartFlag()
		return true
	}
	if state, count := PanelStatus(); state != "" {
		if switched, why := StartNewPanel(count); switched || why == PanelWaiting {
			return true
		}
	}
	_, err := PanelPodman("restart", "openpanel")
	if err == nil {
		clearRestartFlag()
	}
	return err == nil
}

// recreatePanel replaces only the panel's container. podman-compose first takes down everything the panel depends on when the compose file
// was edited, --no-deps or not, so it gets a podman that skips stop and rm: the database and redis keep running.
const recreatePanel = `w=$(mktemp /root/.podman-XXXXXX) && printf '#!/bin/sh\ncase "$1" in stop|rm) exit 0 ;; esac\nexec podman "$@"\n' > "$w" && chmod 700 "$w" || exit 1
podman rm -f -t 10 openpanel
cd /root && podman-compose --podman-path "$w" up -d openpanel
rm -f "$w"`

// RecreatePanelBackground is for changed mounts and ports, a reload doesn't apply those
func RecreatePanelBackground() {
	sh.Bash(recreatePanel).Quiet().Background()
}

// ReloadPanelBackground is ReloadPanel without waiting for the result
func ReloadPanelBackground() {
	if state, _ := PanelStatus(); state != "" {
		if signalPanel() {
			return
		}
	}
	sh.C("podman", "restart", "openpanel").Quiet().Background()
}
