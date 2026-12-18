// ##############################################################################
// Script Name: internal/phplisten/caddy_proxy_test.go
// Description: Accounts left on the removed caddy mode get their reverse_proxy block back.
// Usage: go test ./internal/phplisten
// Author: Stefan Pejcic
// Created: 18.12.2026
// Last Modified: 18.12.2026
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package phplisten

import (
	"os"
	"path/filepath"
	"testing"
)

// accounts left on the removed caddy mode still have to get their reverse_proxy block back
func TestCaddyConfProxy(t *testing.T) {
	const direct = `https://a.com {
  route {
    #php-direct-begin
    root * /home/u/docker-data/volumes/u_html_data/_data/a.com
    php_fastcgi unix//home/u/sockets/php/php-fpm-8.5/www.sock {
      root /var/www/html/a.com
    }
    file_server
    #php-direct-end
#php-proxy#     reverse_proxy https://127.0.0.1:32770 {
#php-proxy#       lb_try_duration 15s
#php-proxy#       transport http {
#php-proxy#         tls_insecure_skip_verify
#php-proxy#       }
#php-proxy#     }
  }
}
`
	const want = `https://a.com {
  route {
    reverse_proxy https://127.0.0.1:32770 {
      lb_try_duration 15s
      transport http {
        tls_insecure_skip_verify
      }
    }
  }
}
`
	f := filepath.Join(t.TempDir(), "a.com.conf")
	if err := os.WriteFile(f, []byte(direct), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CaddyConfProxy(f); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f); string(b) != want {
		t.Errorf("got:\n%s", b)
	}
}
