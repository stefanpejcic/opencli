// ##############################################################################
// Script Name: internal/commands/files/calculate_resellers_storage.go
// Description: Calculates total disk usage for all resellers.
// Usage: opencli files-calculate_resellers_storage
// Author: Stefan Pejcic
// Created: 24.09.2025
// Last Modified: 20.11.2026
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

package files

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/ojson"
	"opencli/internal/reseller"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "files-calculate_resellers_storage",
		Desc:  "Calculates total disk usage for all resellers.",
		Usage: "opencli files-calculate_resellers_storage",
		Run:   calcResellersStorage,
	})
}

func calcResellersStorage(args []string) int {
	db.Require()
	resellers := ""
	out, _ := sh.Opencli("admin", "list").Out()
	var names []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "|")
		if len(f) >= 3 && f[1] == "reseller" && f[2] == "1" {
			names = append(names, f[0])
		}
	}
	resellers = strings.Join(names, "\n")
	fmt.Println("Total resellers: " + strconv.Itoa(len(strings.Fields(resellers))))
	fmt.Println()

	used := calcDiskUsed(sh.Opencli("user-quota").NoErr().Str())

	for _, rs := range strings.Fields(resellers) {
		users, _ := db.Cmd("SELECT server FROM users WHERE owner='"+db.Escape(rs)+"';", "-N").Out()
		if users == "" {
			fmt.Println(rs + " has no user accounts.")
			// usage from before the last account was deleted would keep the reseller over the limit
			if file := reseller.Dir + "/" + rs + ".json"; conf.IsFile(file) {
				calcSave(file, 0)
			}
			continue
		}
		fmt.Printf("%s has (%d) accounts - total disk blocks usage:\n", rs, len(strings.Fields(users)))

		var totalUsed int64
		file := reseller.Dir + "/" + rs + ".json"
		var hard any = json.Number("0")
		var obj *ojson.Object
		var loadErr error
		if st, err := os.Stat(file); err == nil && st.Mode().IsRegular() {
			obj, loadErr = reseller.Load(file)
			if loadErr == nil {
				if v, ok := obj.Get("max_disk_blocks"); ok && v != nil && v != false {
					hard = v
				}
			}
		} else {
			fmt.Println("Warning: Reseller config file not found: " + file)
		}

		for _, u := range strings.Fields(users) {
			totalUsed += used[u]
		}

		if loadErr == nil && obj != nil {
			loadErr = calcSave(file, totalUsed)
		}
		if loadErr != nil {
			fmt.Fprintf(os.Stderr, "Error: could not save usage in %s: %s\n", file, loadErr)
		}

		fmt.Printf("%d / %s (blocks)\n", totalUsed, ojson.Text(hard))
		fmt.Println()
		fmt.Println("------------------------------------------------")
	}
	return 0
}

func calcSave(file string, used int64) error {
	return reseller.Update(file, func(o *ojson.Object) {
		o.Set("current_disk_blocks", json.Number(strconv.FormatInt(used, 10)))
		if v, ok := o.Get("max_disk_blocks"); !ok || v == nil || v == false {
			o.Set("max_disk_blocks", json.Number("0"))
		}
	})
}

func calcUmask() os.FileMode {
	m := syscall.Umask(0)
	syscall.Umask(m)
	return os.FileMode(m)
}

// calcDiskUsed is disk_used summed per user
func calcDiskUsed(quota string) map[string]int64 {
	res := map[string]int64{}
	v, err := ojson.Parse(quota)
	if err != nil {
		return res
	}
	top, ok := v.(*ojson.Object)
	if !ok {
		return res
	}
	arr, _ := top.Get("users")
	list, ok := arr.([]any)
	if !ok {
		return res
	}
	for _, it := range list {
		o, ok := it.(*ojson.Object)
		if !ok {
			continue
		}
		name := o.Str("username")
		d, _ := o.Get("disk_used")
		var n int64
		switch x := d.(type) {
		case json.Number:
			n, _ = strconv.ParseInt(x.String(), 10, 64)
		}
		res[name] += n
	}
	return res
}
