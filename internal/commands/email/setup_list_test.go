package email

import "testing"

func TestFormatEmailList(t *testing.T) {
	raw := "a@example.com|{X}y\n# off@example.com|x\nb@example.com|{X}y\nc@example.com|{X}y\n== aliases\ninfo@example.com a@example.com,b@example.com\n\n== quota 1\nUsername\tQuota name\tType\tValue\tLimit\t%\na@example.com\tuser\tSTORAGE\t1536\t10485760\t0\na@example.com\tuser\tMESSAGE\t2\t-\t0\nb@example.com\tuser\tSTORAGE\t0\t-\t0\n"
	want := "* a@example.com ( 1.5M / 10G ) [0%]\n    [ aliases -> info@example.com ]\n\n* b@example.com ( 0 / ~ ) [0%]\n    [ aliases -> info@example.com ]\n\n* c@example.com ( 0 / ~ ) [0%]\n\n"
	if got := formatEmailList(raw); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if formatEmailList("broken") != "" {
		t.Fatal("a cut answer has to fall back to setup")
	}
}
