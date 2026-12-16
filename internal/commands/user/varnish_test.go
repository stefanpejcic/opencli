package user

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVarnishSedRange(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		in := "    container_name: nginx" + eol + `      - "${HTTP_PORT}"` + eol + `      - "${HTTPS_PORT}"` + eol +
			"    container_name: apache" + eol + `      - "${HTTP_PORT}"` + eol + `      - "${HTTPS_PORT}"` + eol +
			"    container_name: varnish" + eol + `      - "${HTTP_PORT}"` + eol
		want := "    container_name: nginx" + eol + `      - "${HTTP_PORT}"` + eol + `      - "${HTTPS_PORT}"` + eol +
			"    container_name: apache" + eol + `      - "${PROXY_HTTP_PORT}"` + eol + `      - "${HTTPS_PORT}"` + eol +
			"    container_name: varnish" + eol + `      - "${HTTP_PORT}"` + eol
		f := filepath.Join(t.TempDir(), "docker-compose.yml")
		os.WriteFile(f, []byte(in), 0o644)
		varnishSedRange(f, "apache", "${HTTP_PORT}", "${PROXY_HTTP_PORT}")
		if got, _ := os.ReadFile(f); string(got) != want {
			t.Fatalf("enable with %q line ends:\n%q", eol, got)
		}
		varnishSedRange(f, "apache", "${PROXY_HTTP_PORT}", "${HTTP_PORT}")
		if got, _ := os.ReadFile(f); string(got) != in {
			t.Fatalf("disable with %q line ends:\n%q", eol, got)
		}
	}
}
