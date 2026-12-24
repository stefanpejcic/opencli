// ##############################################################################
// Script Name: internal/broker/resetmail.go
// Description: The email with a password reset link, made and sent here so the panel never has the link.
// Usage: sendReset(address, token, texts)
// Author: Stefan Pejcic
// Created: 22.12.2026
// Last Modified: 22.12.2026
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

package broker

import (
	"crypto/tls"
	_ "embed"
	"errors"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/hostcert"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

//go:embed reset_email.html
var resetEmailHTML string

// texts are the panel's translations, only words: the template escapes them, so they can't carry the link anywhere
type texts map[string]string

// Get is what the template calls, the English text when there is no translation
func (t texts) Get(key string) string {
	if v := t[key]; v != "" && len(v) <= 500 {
		return v
	}
	return key
}

func line(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	return s
}

var themeRe = rx.New(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

var themesDir = "/etc/openpanel/openpanel/templates"

// themeTemplate is the admin theme's own email, only when root wrote it
func themeTemplate() string {
	name := conf.Get(conf.Panel, "template")
	if !themeRe.MatchString(name) {
		return ""
	}
	f, err := os.OpenFile(filepath.Join(themesDir, name, "user/email_template.html"), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o022 != 0 {
		return ""
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(f, 256<<10))
	return string(b)
}

func renderReset(src string, data map[string]any) (string, error) {
	t, err := template.New("mail").Parse(src)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	err = t.ExecuteTemplate(&b, "reset_password_email", data)
	if err == nil && !strings.Contains(b.String(), "/reset_password/") {
		err = errors.New("no reset link in it")
	}
	return b.String(), err
}

func publicIP() string {
	client := &http.Client{Timeout: 3 * time.Second}
	for _, u := range []string{"https://ip.openpanel.com", "https://ifconfig.me/ip"} {
		resp, err := client.Get(u)
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
		resp.Body.Close()
		if ip := net.ParseIP(strings.TrimSpace(string(b))); ip != nil {
			return ip.String()
		}
	}
	return ""
}

// sendReset is a var so tests can look at the token
var sendReset = func(to, tok string, tr texts) {
	name := sh.Opencli("domain").NoErr().Str()
	base := "https://" + name
	if name == "" || !hostcert.Has(name) {
		host := name
		if net.ParseIP(host) == nil {
			if ip := publicIP(); ip != "" {
				host = ip
			}
		}
		base = "http://" + host
	}
	data := map[string]any{
		"Title":        line(tr.Get("Password Reset Requested")),
		"ResetLink":    base + "/reset_password/" + tok,
		"Hostname":     name,
		"LoginURL":     base + "/login",
		"IsEnterprise": strings.HasPrefix(conf.Get(conf.Panel, "key"), "enterprise"),
		"T":            tr,
	}
	body := ""
	if src := themeTemplate(); src != "" {
		var err error
		if body, err = renderReset(src, data); err != nil {
			log.Printf("password reset: the theme's email_template.html: %v, sending the built-in one", err)
			body = ""
		}
	}
	if body == "" {
		var err error
		if body, err = renderReset(resetEmailHTML, data); err != nil {
			log.Printf("password reset: %v", err)
			return
		}
	}
	subject := line(tr.Get("Subject"))
	if tr["Subject"] == "" {
		subject = "OpenPanel [" + name + "] - Password Reset Requested"
	}
	if err := sendMail(smtpFromConfig(), to, subject, body); err != nil {
		log.Printf("password reset: the email was not sent: %v", err)
	}
}

// smtpConfig is the [SMTP] part of openpanel.config, set in OpenAdmin > Settings > Notifications
type smtpConfig struct {
	host, port, user, pass, from string
	ssl, tls                     bool
}

func smtpFromConfig() smtpConfig {
	get := func(k string) string { return conf.Get(conf.Panel, k) }
	c := smtpConfig{host: get("mail_server"), port: get("mail_port"), user: get("mail_username"), pass: get("mail_password"),
		from: get("mail_default_sender"), ssl: strings.EqualFold(get("mail_use_ssl"), "true"), tls: strings.EqualFold(get("mail_use_tls"), "true")}
	if c.port == "" {
		c.port = "465"
	}
	if c.from == "" {
		c.from = c.user
	}
	return c
}

func sendMail(c smtpConfig, to, subject, html string) error {
	if c.host == "" || c.from == "" {
		return errors.New("no mail server in openpanel.config")
	}
	msg := "From: " + c.from + "\r\nTo: " + to + "\r\nSubject: " + subject +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\n\r\n" + html
	tc := &tls.Config{ServerName: c.host, MinVersion: tls.VersionTLS12}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(c.host, c.port), 15*time.Second)
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	if c.ssl {
		conn = tls.Client(conn, tc)
	}
	cl, err := smtp.NewClient(conn, c.host)
	if err != nil {
		conn.Close()
		return err
	}
	defer cl.Close()
	if !c.ssl && c.tls {
		if ok, _ := cl.Extension("STARTTLS"); ok {
			if err := cl.StartTLS(tc); err != nil {
				return err
			}
		}
	}
	if c.user != "" {
		if ok, _ := cl.Extension("AUTH"); ok {
			if err := cl.Auth(smtp.PlainAuth("", c.user, c.pass, c.host)); err != nil {
				return err
			}
		}
	}
	if err := cl.Mail(c.from); err != nil {
		return err
	}
	if err := cl.Rcpt(to); err != nil {
		return err
	}
	w, err := cl.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return cl.Quit()
}
