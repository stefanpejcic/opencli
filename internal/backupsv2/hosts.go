// ##############################################################################
// Script Name: internal/backupsv2/hosts.go
// Description: Keeps resellers away from private addresses and sends the notifications.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 01.01.2027
// Last Modified: 01.01.2027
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

package backupsv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/smtp"
	"net/url"
	"os"
	"strings"
	"time"
)

var lookupHost = func(h string) ([]netip.Addr, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
}

var notPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "2002::/16", "2001::/32", "fec0::/10"} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

func public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// publicIP resolves a host and refuses it when any of its addresses is not public
func publicIP(host string) (netip.Addr, error) {
	host = strings.Trim(host, "[]")
	ips := []netip.Addr{}
	if a, err := netip.ParseAddr(host); err == nil {
		ips = append(ips, a)
	} else if ips, err = lookupHost(host); err != nil || len(ips) == 0 {
		return netip.Addr{}, fmt.Errorf("the address of %s could not be found", host)
	}
	for _, a := range ips {
		if !public(a) {
			return netip.Addr{}, fmt.Errorf("%s is not a public address, only the administrator can use it", host)
		}
	}
	// the container may have no IPv6
	for _, a := range ips {
		if a.Unmap().Is4() {
			return a.Unmap(), nil
		}
	}
	return ips[0], nil
}

// host is the server the destination connects to, empty for the big providers
func (d Destination) host() (string, error) {
	v := d.Values
	switch d.Type {
	case "ssh":
		return v["SSH_HOST_NAME"], nil
	case "webdav":
		u, err := url.Parse(v["WEBDAV_URL"])
		if err != nil {
			return "", err
		}
		return u.Hostname(), nil
	case "s3":
		if v["AWS_ENDPOINT"] == "" {
			return "", nil
		}
		u, err := url.Parse("//" + v["AWS_ENDPOINT"])
		if err != nil || u.Hostname() == "" || u.User != nil {
			return "", errors.New("AWS_ENDPOINT is not a valid address")
		}
		return u.Hostname(), nil
	case "azure":
		r, err := d.Repo("check")
		if err != nil || r.Env["AZURE_ENDPOINT_SUFFIX"] == "" {
			return "", err
		}
		return r.Env["AZURE_ACCOUNT_NAME"] + ".blob." + r.Env["AZURE_ENDPOINT_SUFFIX"], nil
	}
	return "", nil
}

// pins checks a reseller's hosts and returns --add-host values, so the name can't point somewhere else once the check is done
func (c Config) pins() ([]string, error) {
	if c.reseller == "" {
		return nil, nil
	}
	h, err := c.Destination.host()
	if err != nil || h == "" {
		return nil, err
	}
	ip, err := publicIP(h)
	if err != nil {
		return nil, err
	}
	if _, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil {
		return nil, nil
	}
	return []string{h + ":" + ip.String()}, nil
}

// notifyHost is the server behind a notification address, an error when the kind is not supported
func notifyHost(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("a notification address is not valid")
	}
	switch u.Scheme {
	case "discord":
		if u.Host != "" && u.User != nil {
			return "discord.com", nil
		}
	case "slack":
		if slackHook(u) != "" {
			return "hooks.slack.com", nil
		}
	case "telegram":
		if u.User != nil && u.Query().Get("chats")+u.Query().Get("channels") != "" {
			return "api.telegram.org", nil
		}
	case "ntfy", "gotify", "http", "https":
		if u.Hostname() != "" {
			return u.Hostname(), nil
		}
	case "smtp":
		if u.Hostname() != "" && u.Query().Get("toaddresses")+u.Query().Get("to") != "" {
			return u.Hostname(), nil
		}
	}
	return "", fmt.Errorf("the %s notification address is not supported, use discord, slack, telegram, ntfy, gotify, smtp or https", u.Scheme)
}

// slackHook is the webhook path of slack://hook:A-B-C@webhook
func slackHook(u *url.URL) string {
	p := ""
	if u.User != nil {
		p, _ = u.User.Password()
	}
	if strings.Count(p, "-") != 2 {
		return ""
	}
	return strings.ReplaceAll(p, "-", "/")
}

// clientFor connects only to public addresses for a reseller, redirects included
func (c Config) clientFor() *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second}
	t := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if c.reseller != "" {
			h, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ip, err := publicIP(h)
			if err != nil {
				return nil, err
			}
			addr = net.JoinHostPort(ip.String(), port)
		}
		return d.DialContext(ctx, network, addr)
	}}
	return &http.Client{Timeout: 20 * time.Second, Transport: t}
}

// Tell sends the result of a run where the settings say
func (c Config) Tell(bad bool, title, text string) {
	if !bad && c.Notify.Level != "info" {
		return
	}
	for _, u := range c.Notify.URLs {
		if err := c.send(u, title, text); err != nil {
			fmt.Fprintln(os.Stderr, "Warning: notification not sent, "+err.Error())
		}
	}
}

// send delivers one message, errors never have the address since it carries a token
func (c Config) send(raw, title, text string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("bad address")
	}
	post := func(to, kind, body string, head map[string]string) error {
		req, err := http.NewRequest("POST", to, strings.NewReader(body))
		if err != nil {
			return errors.New("bad address")
		}
		req.Header.Set("Content-Type", kind)
		for k, v := range head {
			req.Header.Set(k, v)
		}
		resp, err := c.clientFor().Do(req)
		if err != nil {
			return fmt.Errorf("%s did not answer", u.Scheme)
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("%s answered %s", u.Scheme, resp.Status)
		}
		return nil
	}
	both, q := title+"\n"+text, u.Query()
	switch u.Scheme {
	case "discord":
		return post("https://discord.com/api/webhooks/"+u.Host+"/"+u.User.Username(), "application/json", jsonText("content", both), nil)
	case "slack":
		return post("https://hooks.slack.com/services/"+slackHook(u), "application/json", jsonText("text", both), nil)
	case "telegram":
		pass, _ := u.User.Password()
		for _, chat := range strings.Split(q.Get("chats")+q.Get("channels"), ",") {
			form := url.Values{"chat_id": {chat}, "text": {both}}
			if err := post("https://api.telegram.org/bot"+u.User.Username()+":"+pass+"/sendMessage", "application/x-www-form-urlencoded", form.Encode(), nil); err != nil {
				return err
			}
		}
		return nil
	case "ntfy":
		head := map[string]string{"Title": title}
		if u.User != nil {
			pass, _ := u.User.Password()
			req := http.Request{Header: http.Header{}}
			req.SetBasicAuth(u.User.Username(), pass)
			head["Authorization"] = req.Header.Get("Authorization")
		}
		return post("https://"+u.Host+u.Path, "text/plain", text, head)
	case "gotify":
		dir, token := "", strings.Trim(u.Path, "/")
		if i := strings.LastIndex(token, "/"); i >= 0 {
			dir, token = "/"+token[:i], token[i+1:]
		}
		return post("https://"+u.Host+dir+"/message?token="+url.QueryEscape(token), "application/x-www-form-urlencoded", url.Values{"title": {title}, "message": {text}}.Encode(), nil)
	case "http", "https":
		return post(raw, "application/json", jsonText("title", title, "message", text), nil)
	case "smtp":
		if c.reseller != "" {
			if _, err := publicIP(u.Hostname()); err != nil {
				return err
			}
		}
		port := u.Port()
		if port == "" {
			port = "587"
		}
		from, to := q.Get("fromaddress")+q.Get("from"), strings.Split(q.Get("toaddresses")+q.Get("to"), ",")
		var auth smtp.Auth
		if u.User != nil {
			pass, _ := u.User.Password()
			auth = smtp.PlainAuth("", u.User.Username(), pass, u.Hostname())
			if from == "" {
				from = u.User.Username()
			}
		}
		msg := "From: " + from + "\r\nTo: " + strings.Join(to, ", ") + "\r\nSubject: " + title + "\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + text + "\r\n"
		if smtp.SendMail(net.JoinHostPort(u.Hostname(), port), auth, from, to, []byte(msg)) != nil {
			return errors.New("the mail server did not take the message")
		}
		return nil
	}
	return errors.New("not supported")
}

func jsonText(kv ...string) string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	b, _ := json.Marshal(m)
	return string(b)
}
