// ##############################################################################
// Script Name: internal/commands/user/varnish.go
// Description: Enable/disable Varnish Caching for user and display current status.
// Usage: opencli user-varnish <USERNAME> [enable|disable|status]
// Author: Stefan Pejcic
// Created: 20.03.2025
// Last Modified: 16.12.2026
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

package user

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/podman"
	"opencli/internal/rx"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "user-varnish",
		Desc:  "Enable/disable Varnish Caching for user and display current status.",
		Usage: "opencli user-varnish <USERNAME> [enable|disable|status]",
		Run:   varnish,
	})
}

var varnishWS = rx.New(`nginx|openresty|apache|openlitespeed|litespeed`)

type varnishCtx struct {
	ctx string
}

func (v *varnishCtx) toggle(args ...string) {
	podman.ComposeUser(v.ctx, args...).Dir("/home/" + v.ctx).NoErr().Run()
}

func (v *varnishCtx) check(action string) {
	// podman-compose ps takes no service name so enable always reported failure, and a varnish in a restart loop (#1403) isn't running either
	running := false
	if action == "stop" {
		running = podman.CtxIsRunning(v.ctx, "varnish")
	} else {
		running = podman.VarnishStable(v.ctx)
	}
	switch action {
	case "start":
		if running {
			fmt.Println("Varnish Cache is now enabled.")
		} else {
			fmt.Println("Failed to enable Varnish Cache.")
			if logs := podman.VarnishLogTail(v.ctx); logs != "" {
				fmt.Println("Varnish log:\n" + logs)
			}
		}
	case "stop":
		if !running {
			fmt.Println("Varnish Cache is now disabled.")
		} else {
			fmt.Println("Failed to disable Varnish Cache.")
		}
	case "status":
		if running {
			fmt.Println("Varnish Cache is enabled.")
		} else {
			fmt.Println("Varnish Cache is disabled.")
		}
	}
}

// sedRange replaces from with to between container_name: WS and HTTPS_PORT in the compose file
func varnishSedRange(file, ws, from, to string) {
	b, err := os.ReadFile(file)
	if err != nil {
		cli.Errf("sed: can't read %s: No such file or directory", file)
		return
	}
	// compose files saved from a browser have \r\n line ends
	start := regexp.MustCompile("container_name: " + ws + `\s*$`)
	end := regexp.MustCompile("HTTPS_PORT")
	lines := strings.Split(string(b), "\n")
	in := false
	for i, l := range lines {
		if !in {
			if start.MatchString(l) {
				in = true
			} else {
				continue
			}
		} else if end.MatchString(l) {
			in = false
		}
		lines[i] = strings.Replace(l, from, to, 1)
	}
	conf.WriteFileKeep(file, strings.Join(lines, "\n"), false)
}

func varnishEnvSwap(file, from, to string) {
	b, err := os.ReadFile(file)
	if err != nil {
		return
	}
	lines := strings.Split(string(b), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, from) {
			lines[i] = to + l[len(from):]
		}
	}
	conf.WriteFileKeep(file, strings.Join(lines, "\n"), false)
}

func varnish(args []string) int {
	username := cli.Arg(args, 0)
	action := cli.Arg(args, 1)
	if username == "" {
		cli.Fail("Usage: opencli user-varnish <user> [enable|disable]")
	}
	username = db.ContextOf(username)
	v := &varnishCtx{ctx: username}
	envFile := "/home/" + username + "/.env"
	composeFile := podman.ComposeFile(username)
	if !conf.IsFile(envFile) {
		cli.Fail("Error: %s not found!", envFile)
	}

	if action == "" {
		status := "Unknown"
		hasOff, hasOn := false, false
		for _, l := range conf.Lines(envFile) {
			if strings.HasPrefix(l, "#PROXY_HTTP_PORT=") {
				hasOff = true
			}
			if strings.HasPrefix(l, "PROXY_HTTP_PORT=") {
				hasOn = true
			}
		}
		if hasOff {
			status = "Off"
		} else if hasOn {
			status = "On"
		}
		fmt.Println("Current status: " + status)
		return 0
	}

	ws := ""
	for _, l := range conf.Lines(envFile) {
		if !strings.HasPrefix(l, "WEB_SERVER=") {
			continue
		}
		f := strings.SplitN(l, "=", 3)[1]
		f = strings.Join(strings.Fields(f), "")
		if len(f) >= 2 && f[0] == '"' && f[len(f)-1] == '"' {
			f = f[1 : len(f)-1]
		}
		if m := varnishWS.FindString(f); m != "" {
			ws = m
			break
		}
	}
	switch action {
	case "enable":
		v.toggle("down", ws)
		varnishEnvSwap(envFile, "#PROXY_HTTP_PORT=", "PROXY_HTTP_PORT=")
		// podman-compose can't resolve nested ${VAR:-${VAR}} defaults, so the compose file's webserver port is kept flat and swapped here instead
		varnishSedRange(composeFile, ws, "${HTTP_PORT}", "${PROXY_HTTP_PORT}")
		// accounts created before the current varnish image need user: root and a VCL it compiles, an existing container is recreated to pick them up
		podman.RepairVarnish(username)
		podman.Ctx(username, "rm", "-f", "varnish").Quiet().Run()
		v.toggle("up", "-d", ws, "varnish")
		v.check("start")
	case "disable":
		v.toggle("down", ws)
		varnishEnvSwap(envFile, "PROXY_HTTP_PORT=", "#PROXY_HTTP_PORT=")
		varnishSedRange(composeFile, ws, "${PROXY_HTTP_PORT}", "${HTTP_PORT}")
		v.toggle("down", "varnish")
		v.toggle("up", "-d", ws)
		v.check("stop")
	case "status":
		v.check("status")
	default:
		cli.Fail("Invalid action. Use 'status', 'enable' or 'disable'.")
	}
	return 0
}
