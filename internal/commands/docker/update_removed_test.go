package docker

import "testing"

func TestUpdAddRemoved(t *testing.T) {
	before := updParseServices("mariadb mariadb\nphp-fpm-8.5 php-fpm-8.5\napache apache\nmanual \n")
	cases := []struct{ name, dependents, after, want string }{
		{"webserver removed, inspect found nothing", "", "mariadb mariadb", "apache "},
		{"webserver already known", "apache ", "mariadb mariadb", "apache "},
		{"nothing else removed", "", "mariadb mariadb\napache apache", ""},
	}
	for _, c := range cases {
		if got := updAddRemoved(c.dependents, "php-fpm-8.5", "php-fpm-8.5", before, updParseServices(c.after)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
