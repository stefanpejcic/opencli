// ##############################################################################
// Script Name: internal/commands/update/update_php_test.go
// Description: Tests for adding PHP versions to compose files with any indentation.
// Usage: go test ./internal/commands/update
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

package update

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const phpSrc = `services:
  nginx:
    image: nginx
  php-fpm-8.5:
    image: openpanel/php-fpm:8.5
    volumes:
      - ./sockets/php:/run/php
      - /etc/openpanel/php/ioncube/8.5.so:/usr/local/lib/ioncube.so:ro

  php-fpm-8.6:
    image: openpanel/php-fpm:8.6
    deploy:
      resources:
        limits:
          pids: 100
    volumes:
      - ./sockets/php:/run/php

  # next service
  mongodb:
    image: mongo

networks:
  www:
`

func phpMerge(t *testing.T, dst string) string {
	t.Helper()
	dir := t.TempDir()
	src, file := filepath.Join(dir, "src.yml"), filepath.Join(dir, "dst.yml")
	os.WriteFile(src, []byte(phpSrc), 0o644)
	os.WriteFile(file, []byte(dst), 0o644)
	merge := func() string {
		mergePHPCompose(src, file)
		mergePHPMounts(src, file)
		b, _ := os.ReadFile(file)
		return string(b)
	}
	first := merge()
	if second := merge(); second != first {
		t.Errorf("second run changed the file:\n%s", second)
	}
	return first
}

func TestMergePHPIndent2(t *testing.T) {
	dst := strings.Replace(phpSrc, phpSrc[strings.Index(phpSrc, "  php-fpm-8.6:"):strings.Index(phpSrc, "  # next")], "", 1)
	if got := phpMerge(t, dst); got != phpSrc {
		t.Errorf("got:\n%s", got)
	}
}

func TestMergePHPIndent4(t *testing.T) {
	dst := `networks:
    www: null
services:
    php-fpm-8.5:
        image: openpanel/php-fpm:8.5
        volumes:
        - ./sockets/php:/run/php
        user: root
    varnish:
        image: varnish
`
	want := `networks:
    www: null
services:
    php-fpm-8.5:
        image: openpanel/php-fpm:8.5
        volumes:
        - ./sockets/php:/run/php
        - /etc/openpanel/php/ioncube/8.5.so:/usr/local/lib/ioncube.so:ro
        user: root

    php-fpm-8.6:
        image: openpanel/php-fpm:8.6
        deploy:
            resources:
                limits:
                    pids: 100
        volumes:
            - ./sockets/php:/run/php
    varnish:
        image: varnish
`
	if got := phpMerge(t, dst); got != want {
		t.Errorf("got:\n%s", got)
	}
}

func TestMergePHPLongVolumes(t *testing.T) {
	dst := `services:
   "php-fpm-8.5": # custom
      volumes:
         - type: bind
           source: ./sockets/php
           target: /run/php
   php-fpm-8.6:
      image: custom
`
	got := phpMerge(t, dst)
	if strings.Count(got, "php-fpm-8.5") != 1 || strings.Count(got, "php-fpm-8.6") != 1 {
		t.Errorf("existing services were added again:\n%s", got)
	}
	if !strings.Contains(got, "target: /run/php\n         - /etc/openpanel/php/ioncube/8.5.so") {
		t.Errorf("mount not added after the long entry:\n%s", got)
	}
}
