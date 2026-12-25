package domains

import (
	"strings"
	"testing"
)

const olsConf = `serverName x
virtualhost a.com {
  vhRoot            /var/www/html/
  configFile            /usr/local/lsws/conf/vhosts/a.com.conf
  rewrite  {
    enable 1
    # }
    rules RewriteCond %{HTTP_HOST} ^x {2}
  }
}

virtualhost sub.a.com {
  vhRoot            /var/www/html/
}

virtualhost b.com {
}

listener HTTP {
  address                 *:80
  map                     a.com a.com
  map                     sub.a.com sub.a.com
  map                     b.com b.com
}
#suspended by hand
vhTemplate docker {
}
`

func TestOLSHold(t *testing.T) {
	off, err := olsHold(olsConf, "a.com", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(off, "\n") {
		if !strings.HasPrefix(l, "#") && strings.Contains(strings.ReplaceAll(l, "sub.a.com", ""), "a.com") {
			t.Errorf("still active: %q", l)
		}
	}
	if n := strings.Count(off, olsHeld); n != 11 {
		t.Errorf("held %d lines:\n%s", n, off)
	}
	if again, _ := olsHold(off, "a.com", true); again != off {
		t.Error("suspending twice has to change nothing")
	}
	both, _ := olsHold(off, "b.com", true)
	one, _ := olsHold(both, "a.com", false)
	if want, _ := olsHold(olsConf, "b.com", true); one != want {
		t.Errorf("b.com has to stay off:\n%s", one)
	}
	if on, _ := olsHold(one, "b.com", false); on != olsConf {
		t.Errorf("not the same after unsuspend:\n%s", on)
	}
	const want = `serverName x
virtualhost sub.a.com {
  vhRoot            /var/www/html/
}

virtualhost b.com {
}

listener HTTP {
  address                 *:80
  map                     sub.a.com sub.a.com
  map                     b.com b.com
}
#suspended by hand
vhTemplate docker {
}
`
	// deleted while it works and while it's suspended
	for _, text := range []string{olsConf, off} {
		if gone, err := olsDrop(text, "a.com"); err != nil || gone != want {
			t.Errorf("%v\n%s", err, gone)
		}
	}
	if same, _ := olsDrop(want, "a.com"); same != want {
		t.Error("nothing of a.com is there")
	}
	if _, err := olsHold("virtualhost a.com {\n x 1\n", "a.com", true); err == nil {
		t.Error("a block without an end has to be refused")
	}
}
