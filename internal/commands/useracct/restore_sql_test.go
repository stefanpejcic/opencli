package useracct

import (
	"strings"
	"testing"
)

func TestParseInsertsBackupFormat(t *testing.T) {
	in := "INSERT INTO users (username, password, email, plan_id) VALUES\n('stefan', '$6$x\\'y', 'a@b.c', NULL),\n;\n"
	ins, err := parseInserts(in)
	if err != nil || len(ins) != 1 || len(ins[0].rows) != 1 {
		t.Fatalf("got %v %v", ins, err)
	}
	q := buildInsert("users", ins[0].cols, ins[0].rows[0], map[string]bool{"username": true, "password": true, "email": true, "plan_id": true}, map[string]sqlVal{"username": {s: "new"}})
	if !strings.Contains(q, "'new'") || !strings.Contains(q, `'$6$x\'y'`) || !strings.Contains(q, "NULL") {
		t.Fatal(q)
	}
}

func TestParseInsertsRefusesStatements(t *testing.T) {
	for _, in := range []string{
		"INSERT INTO users (a) VALUES ('x'); UPDATE users SET password='x';",
		"INSERT INTO users (a) VALUES ('x'), (SELECT 1);",
		"INSERT INTO users (a) VALUES (x);",
		"\\! id\nINSERT INTO users (a) VALUES ('x');",
		"INSERT INTO users (a`) VALUES ('x');",
		"INSERT INTO users (a, b) VALUES ('x');",
	} {
		if _, err := parseInserts(in); err == nil {
			t.Errorf("accepted %q", in)
		}
	}
}

func TestSQLQuote(t *testing.T) {
	if got := sqlQuote("a'\\\x00\n"); got != `'a\'\\\0\n'` {
		t.Fatal(got)
	}
}

func TestParseTuplesSites(t *testing.T) {
	rows, err := parseTuples("-- sites export (x)\n('wp', 3, 'a@b.c', '6.5', '2026-01-01', 'wordpress', NULL, '/var/www/html', 'php', 'example.com'),\n;\n")
	if err != nil || len(rows) != 1 || rows[0][9].s != "example.com" || !rows[0][6].null {
		t.Fatalf("%v %v", rows, err)
	}
}
