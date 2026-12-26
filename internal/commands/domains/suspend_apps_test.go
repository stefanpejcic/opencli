package domains

import (
	"os"
	"strings"
	"testing"
)

const nginxVhost = `upstream pool {
    server api:4000 weight=2;
}
server {
    server_name a.com;
    location / {
        proxy_pass http://node_a:3000/;
        proxy_set_header X-Site https://worker;
    }
    location ^~ /py/ {
        set $openpanel_upstream http://py.app:8000;
        proxy_pass $openpanel_upstream;
    }
    # proxy_pass http://old:1;
    location ~ \.php$ {
        fastcgi_pass php-fpm-8.3:9000;
    }
    location /x/ { proxy_pass http://127.0.0.1:81/; }
    location /db/ { proxy_pass http://elasticsearch:9200/; }
}`

func TestVhostApps(t *testing.T) {
	all := []string{"nginx", "php-fpm-8.3", "elasticsearch", "node_a", "py.app", "api", "old", "unused", "a"}
	for _, c := range []struct{ name, vhost, want string }{
		{"nginx", nginxVhost, "api node_a py.app"},
		{"apache", "<VirtualHost *:80>\n\tProxyPreserveHost On\n\tProxyPass / http://Node_A:3000/ upgrade=websocket\n\tProxyPassReverse / http://node_a:3000/\n\tSetHandler \"proxy:fcgi://php-fpm-8.3:9000\"\n</VirtualHost>", "node_a"},
		{"openlitespeed", "extprocessor py_app {\n  type  proxy\n  address  http://py.app:8000\n}\n", "py.app"},
		{"only php", "fastcgi_pass php-fpm-8.3:9000;\nserver_name old;\nserver {", ""},
	} {
		if got := strings.Join(vhostApps(c.vhost, all), " "); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRenameVhost(t *testing.T) {
	r, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put := func(name, text string) { r.WriteFile(name, []byte(text), 0o644) }
	get := func(name string) string { b, _ := r.ReadFile(name); return string(b) }
	put("a.com.conf", "mine")
	for range 2 {
		if err := renameIn(r, "a.com", true); err != nil || get("a.com.conf") != "" || get("a.com.conf.suspended") != "mine" {
			t.Fatal(err, get("a.com.conf.suspended"))
		}
	}
	// domains-add makes a default one while restoring
	put("a.com.conf", "default")
	renameIn(r, "a.com", true)
	if get("a.com.conf") != "" || get("a.com.conf.suspended") != "mine" {
		t.Fatal("the website's own vhost has to win")
	}
	put("a.com.conf", "default")
	if err := renameIn(r, "a.com", false); err != nil || get("a.com.conf") != "mine" || get("a.com.conf.suspended") != "" {
		t.Fatal(err, get("a.com.conf"))
	}
	if err := renameIn(r, "a.com", false); err != nil || get("a.com.conf") != "mine" {
		t.Fatal(err)
	}
}
