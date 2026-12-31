package mail

import "testing"

func TestSameProblem(t *testing.T) {
	ssl := func(left string) string {
		return "These certificates need attention:\n\n- example.com: the AutoSSL certificate expires on 2027-01-05 10:00 UTC (" + left + ").\n"
	}
	if !sameProblem(ssl("5 day(s) left"), ssl("4 day(s) left")) {
		t.Error("only the time left changed, that's the same problem")
	}
	if sameProblem(ssl("5 day(s) left"), ssl("1 day(s) left")) || !sameProblem(ssl("1 day(s) left"), ssl("less than a day left")) {
		t.Error("the last day is reported once more")
	}
	if sameProblem(ssl("5 day(s) left"), ssl("5 day(s) left")+"\n- example.org: expired") {
		t.Error("another domain is a new problem")
	}
	if !sameProblem("- a: failing. Last error: 429, id 1", "- a: failing. Last error: 429, id 2") {
		t.Error("the text of the last error must not matter")
	}
	if got := checkTimeRe.ReplaceAllString("Account demo is close to its limit, checked 2026-12-31 06:15:00 CET.\n\nScanned: 2026-12-31 06:15:00 +0530", ""); got != "Account demo is close to its limit.\n\n" {
		t.Errorf("%q", got)
	}
}

func TestUsageText(t *testing.T) {
	got := usageText(`[{"title":"Disk space","used":"9.10 GB","total":"10.00 GB","percent":91,"limit":85}]`)
	if got != "\n\n- Disk space: 9.10 GB of 10.00 GB (91%)" {
		t.Errorf("got %q", got)
	}
	if usageText("") != "" || usageText("[]") != "" {
		t.Error("no usage gives no text")
	}
}
