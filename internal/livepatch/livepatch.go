// ##############################################################################
// Script Name: internal/livepatch/livepatch.go
// Description: Which livepatch service, if any, patches the running kernel without a reboot.
// Usage: livepatch.Tool()
// Author: Stefan Pejcic
// Created: 21.12.2026
// Last Modified: 21.12.2026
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

package livepatch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

// vars so tests can point them at a temp dir
var (
	Dir      = "/sys/kernel/livepatch"
	KcareDir = "/proc/kcare"
	Pro      = proEnabled
)

// proEnabled covers Canonical Livepatch turned on before it has loaded its first patch
func proEnabled() bool {
	if !sh.Has("pro") {
		return false
	}
	var st struct {
		Services []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"services"`
	}
	if json.Unmarshal([]byte(sh.C("pro", "status", "--format", "json").Timeout(15*time.Second).NoErr().Str()), &st) != nil {
		return false
	}
	for _, s := range st.Services {
		if s.Name == "livepatch" && s.Status == "enabled" {
			return true
		}
	}
	return false
}

// Tool names the service that patches the running kernel without a reboot, empty when there is none
func Tool() string {
	if _, err := os.Stat(KcareDir); err == nil {
		return "KernelCare"
	}
	// Canonical Livepatch and kpatch both load klp modules, enabled is 1 while the patch is in use
	files, _ := filepath.Glob(filepath.Join(Dir, "*", "enabled"))
	for _, f := range files {
		if strings.TrimSpace(conf.Read(f)) != "1" {
			continue
		}
		switch name := filepath.Base(filepath.Dir(f)); {
		case strings.HasPrefix(name, "lkp_"):
			return "Canonical Livepatch"
		case strings.HasPrefix(name, "kpatch"):
			return "kpatch"
		default:
			return "Kernel livepatch"
		}
	}
	if Pro() {
		return "Canonical Livepatch"
	}
	return ""
}
