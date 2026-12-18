// ##############################################################################
// Script Name: internal/commands/domains/varnish_test.go
// Description: Tests for switching a domain between Varnish and its webserver.
// Usage: go test ./internal/commands/domains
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

package domains

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetVarnish(t *testing.T) {
	for _, wait := range []string{"", "      lb_try_duration 15s\n"} {
		commented := ""
		if wait != "" {
			commented = "#" + wait
		}
		off := "  route {\n    # Handle HTTPS traffic (port 443)\n    reverse_proxy https://127.0.0.1:2 {\n" + wait + "      transport http {\n        tls_insecure_skip_verify\n      }\n      header_up Host {host}\n    }\n\n" +
			"#    # Terminate TLS and pass to Varnish\n#    reverse_proxy http://127.0.0.1:1 {\n" + commented + "#      header_up Host {host}\n#    }\n\n  }\n"
		on := "  route {\n#    # Handle HTTPS traffic (port 443)\n#    reverse_proxy https://127.0.0.1:2 {\n" + commented + "#      transport http {\n#        tls_insecure_skip_verify\n#      }\n#      header_up Host {host}\n#    }\n\n" +
			"    # Terminate TLS and pass to Varnish\n    reverse_proxy http://127.0.0.1:1 {\n" + wait + "      header_up Host {host}\n    }\n\n  }\n"
		f := filepath.Join(t.TempDir(), "d.conf")
		os.WriteFile(f, []byte(off), 0o644)
		for _, step := range []struct {
			on   bool
			want string
		}{{true, on}, {true, on}, {false, off}, {false, off}} {
			setVarnish(f, step.on)
			if b, _ := os.ReadFile(f); string(b) != step.want {
				t.Fatalf("on=%v wait=%v:\n%s", step.on, strings.TrimSpace(wait), b)
			}
		}
	}
}
