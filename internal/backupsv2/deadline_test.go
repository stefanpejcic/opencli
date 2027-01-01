package backupsv2

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestDeadline(t *testing.T) {
	oldRun, oldStop, oldState := runContainer, stopContainer, StateDir
	defer func() { runContainer, stopContainer, StateDir = oldRun, oldStop, oldState }()
	StateDir = t.TempDir()
	stopped := make(chan string, 1)
	stopContainer = func(name string) { stopped <- name }
	runContainer = func(_, _ []string, _, e io.Writer) int {
		fmt.Fprintln(e, "Load(<config/0000000000>, 0, 0) returned error, retrying after 1.2s: dial tcp 192.0.2.1:9000: connect: connection refused")
		<-stopped
		return 130
	}
	j := &Job{Ctx: "ann", Log: &bytes.Buffer{}, name: "slow", repo: Repo{URL: "s3:https://192.0.2.1:9000/b"}, deadline: time.Now().Add(20 * time.Millisecond)}
	if _, err := j.restic(call{}, "cat", "config"); err == nil || !strings.Contains(err.Error(), "did not answer in time: dial tcp 192.0.2.1:9000: connect: connection refused") {
		t.Errorf("%v", err)
	}
	runContainer = func(_, _ []string, _, e io.Writer) int {
		fmt.Fprintln(e, "Save(<key/c9>) returned error, retrying after 1s: Upload: PUT https://a.example.com/b\n-----\nRESPONSE 403: 403 Server failed to authenticate the request.\nERROR CODE: AuthenticationFailed")
		<-stopped
		return 130
	}
	j.deadline = time.Now().Add(20 * time.Millisecond)
	if _, err := j.restic(call{}, "init"); err == nil || err.Error() != "the storage refused the request: 403 Server failed to authenticate the request." {
		t.Errorf("%v", err)
	}
}
