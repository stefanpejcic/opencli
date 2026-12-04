// ##############################################################################
// Script Name: internal/commands/userreport/check_test.go
// Description: Tests for user-check.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 05.12.2026
// Last Modified: 05.12.2026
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

package userreport

import (
	"reflect"
	"testing"
)

const nnpCompose = `services:

  nginx:
    image: nginx:latest
    container_name: nginx
    security_opt:
      - no-new-privileges:true
    volumes:
      - html_data:/var/www/html/

  # old account, never got it
  mysql:
    image: mysql:latest
    environment:
      - MYSQL_ROOT_PASSWORD=x

  flow:
    security_opt: [label=disable, "no-new-privileges"]

  off:
    security_opt:
      - no-new-privileges:false
    command: echo no-new-privileges:true is just text here

  other:
    security_opt:
      - label=disable

volumes:
  html_data:
    driver: local

networks:
  www:
`

func TestServicesWithoutNoNewPrivileges(t *testing.T) {
	want := []string{"mysql", "off", "other"}
	if got := servicesWithoutNoNewPrivileges(nnpCompose); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
	crlf := "services:\r\n  web:\r\n    security_opt:\r\n      - no-new-privileges=true\r\n"
	if got := servicesWithoutNoNewPrivileges(crlf); got != nil {
		t.Errorf("crlf: %v", got)
	}
	if got := servicesWithoutNoNewPrivileges("volumes:\n  x:\n"); got != nil {
		t.Errorf("no services: %v", got)
	}
}
