// ##############################################################################
// Script Name: internal/updatelog/updatelog.go
// Description: Update log files, root-only and with passwords and tokens masked.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 29.11.2026
// Last Modified: 29.11.2026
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

package updatelog

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"

	"opencli/internal/rx"
)

// https://github.com/stefanpejcic/OpenPanel/security/advisories/GHSA-mv84-pchp-qmxm
const Dir = "/var/log/openpanel/updates"

// podman-compose prints whole podman run lines, -e MYSQL_ROOT_PASSWORD=... included
var secretRe = rx.New(`(?i)\b([A-Z0-9_.-]*(?:PASSWORD|PASSWD|SECRET|TOKEN|API_?KEY|PRIVATE_?KEY)[A-Z0-9_.-]*)=("[^"]*"|'[^']*'|[^\s'",\]]+)`)

// Redact masks every KEY=value whose key looks like a password, secret or token
func Redact(b []byte) []byte {
	return secretRe.ReplaceAll(b, []byte("$1=***"))
}

// Writer appends to a log file, masking secrets line by line
type Writer struct {
	mu  sync.Mutex
	f   *os.File
	buf []byte
}

// Open appends to path, creating it root-only, nil if it can't be opened
func Open(path string) *Writer {
	os.MkdirAll(filepath.Dir(path), 0o700)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil
	}
	f.Chmod(0o600)
	return &Writer{f: f}
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if i := bytes.LastIndexByte(w.buf, '\n'); i >= 0 {
		if _, err := w.f.Write(Redact(w.buf[:i+1])); err != nil {
			return 0, err
		}
		w.buf = append([]byte(nil), w.buf[i+1:]...)
	}
	return len(p), nil
}

func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.f.Write(Redact(w.buf))
		w.buf = nil
	}
	return w.f.Close()
}

// Append writes s to path through the same masking
func Append(path, s string) {
	if w := Open(path); w != nil {
		w.Write([]byte(s))
		w.Close()
	}
}

// Secure makes the update logs root-only and masks secrets already in them
func Secure() {
	os.MkdirAll(Dir, 0o700)
	os.Chmod(Dir, 0o700)
	files, _ := filepath.Glob(Dir + "/*")
	for _, f := range files {
		st, err := os.Lstat(f)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		os.Chmod(f, 0o600)
		data, err := os.ReadFile(f)
		if err != nil || !secretRe.Match(data) {
			continue
		}
		if clean := Redact(data); !bytes.Equal(clean, data) {
			os.WriteFile(f, clean, 0o600)
		}
	}
}
