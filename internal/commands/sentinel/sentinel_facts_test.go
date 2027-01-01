package sentinel

import (
	"strings"
	"testing"

	"opencli/internal/ojson"
)

func TestServiceFacts(t *testing.T) {
	d := func() *ojson.Object { return ojson.New().Set("service", "caddy") }
	for _, c := range []struct {
		f    []string
		want string
	}{
		{[]string{"exited", "137", "true", ""}, `{"service":"caddy","state":"exited","exit_code":137,"oom_killed":true}`},
		{[]string{"running", "0", "false", ""}, `{"service":"caddy","state":"running"}`},
		{[]string{"created", "127", "false", "bind: address already in use"}, `{"service":"caddy","state":"created","exit_code":127,"error":"bind: address already in use"}`},
		{[]string{"created", "0", "false", ""}, `{"service":"caddy","state":"created"}`},
		{[]string{""}, `{"service":"caddy"}`},
	} {
		if got := serviceFacts(d(), c.f); got != c.want {
			t.Errorf("got %s, want %s", got, c.want)
		}
	}
}

func TestAlertDetailsHidesSecrets(t *testing.T) {
	got := alertDetails("a", "b", "c", "x\npassword=hunter22\n")
	if strings.Contains(got, "hunter22") || !strings.Contains(got, "\n\nLast log lines:\nx\n") {
		t.Errorf("got %q", got)
	}
}

func TestActionByPerson(t *testing.T) {
	for a, want := range map[string]bool{"user_create": true, "user_plan": true, "user_quota": false, "waf": true, "update": false, "docker_backup": false, "cluster": false, "domains_ssl": true} {
		if actionByPerson(a) != want {
			t.Errorf("%s: want %v", a, want)
		}
	}
}
