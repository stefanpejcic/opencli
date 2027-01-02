// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_relay.go
// Description: Emails and webhooks of a cluster slave go out from its master, and from the slave itself when the master is silent.
// Usage: opencli sentinel [--startup] [--report] [--action=<name> --title=<title> --message=<msg> [--severity=<level>] [--details=<json> [--merge-key=<key>]] [--no-send]] [--relay=<server> [--relay-ip=<ip>]]
// Author: Stefan Pejcic
// Created: 02.01.2027
// Last Modified: 02.01.2027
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

package sentinel

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// OpenAdmin on a slave touches master_seen on every check by a master that can send, and hands outbox.jsonl over to it
var clusterDir = "/etc/openpanel/openadmin/cluster"

const (
	masterSilent = 5 * time.Minute
	maxOutbox    = 1 << 20
	maxRelay     = 100
)

// set while this server sends for another one of its cluster
var relayFrom, relayIP string

func masterListens() bool {
	fi, err := os.Stat(filepath.Join(clusterDir, "master_seen"))
	return err == nil && time.Since(fi.ModTime()) < masterSilent
}

// withOutbox runs fn while OpenAdmin can't touch the outbox
func withOutbox(fn func(path string) error) error {
	lock, err := os.OpenFile(filepath.Join(clusterDir, "outbox.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	return fn(filepath.Join(clusterDir, "outbox.jsonl"))
}

// leaveForMaster is false when this server has to send the message itself
func leaveForMaster(subject, body, items string) bool {
	if relayFrom != "" || !masterListens() {
		return false
	}
	// paused here means nothing goes out, from the master neither
	if notificationsPaused() {
		return true
	}
	if items == "" {
		items = "[]"
	}
	line, err := json.Marshal(map[string]any{"id": token64(), "subject": subject, "body": body, "items": json.RawMessage(items)})
	if err != nil {
		return false
	}
	return withOutbox(func(path string) error {
		if fi, err := os.Stat(path); err == nil && fi.Size()+int64(len(line)) > maxOutbox {
			return os.ErrInvalid
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write(append(line, '\n'))
		return err
	}) == nil
}

// sendLeftovers sends what the master never picked up before it went silent
func (r *run) sendLeftovers() {
	if masterListens() || !isFile(filepath.Join(clusterDir, "outbox.jsonl")) {
		return
	}
	var raw []byte
	err := withOutbox(func(path string) error {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		raw = b
		return os.Remove(path)
	})
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(raw), "\n") {
		var m struct {
			Subject, Body string
			Items         json.RawMessage
		}
		if json.Unmarshal([]byte(line), &m) == nil && m.Subject != "" {
			r.deliverNotification(m.Subject, m.Body, string(m.Items))
		}
	}
}

var relayNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,99}$`)

// relay sends the alerts of another server from stdin and logs nothing here, they are on that server's Notifications page
func (r *run) relay(name, ip string, in io.Reader) int {
	if !relayNameRe.MatchString(name) {
		r.println("Error: --relay needs the name of the server.")
		return 1
	}
	raw, err := io.ReadAll(io.LimitReader(in, 2*maxOutbox))
	var items []struct{ Severity, Title, Message string }
	if err != nil || json.Unmarshal(raw, &items) != nil || len(items) == 0 {
		r.println("Error: --relay needs a JSON list of alerts on stdin.")
		return 1
	}
	if len(items) > maxRelay {
		items = items[:maxRelay]
	}
	relayFrom, relayIP, hostname = name, ip, name
	queueOn = true
	for _, it := range items {
		title := strings.Join(strings.Fields(it.Title), " ")
		if title == "" {
			continue
		}
		r.sendNotification(shorten(it.Severity, 20), shorten(title, 300), shorten(it.Message, 20000))
	}
	r.flushNotificationQueue()
	r.printf("Relayed alerts of %s.\n", name)
	return 0
}

func shorten(s string, n int) string {
	if c := []rune(s); len(c) > n {
		return string(c[:n])
	}
	return s
}
