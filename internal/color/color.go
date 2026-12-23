// ##############################################################################
// Script Name: internal/color/color.go
// Description: Colors for people at a terminal, plain text for scripts, pipes, cron and the panels.
// Usage: color.Red(text), color.Code(escape)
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
package color

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	red    = "\033[31m"
	orange = "\033[38;5;208m"
	green  = "\033[32m"
	reset  = "\033[0m"
)

// On says if a person sees stdout, --json output must never use colors even then
var On = enabled(isTTY(os.Stdout), os.Getenv("NO_COLOR"), os.Getenv("TERM"))

func enabled(tty bool, noColor, term string) bool {
	return tty && noColor == "" && term != "dumb"
}

// isTTY is [ -t fd ], a char device alone isn't enough since /dev/null is one too
func isTTY(f *os.File) bool {
	var t syscall.Termios
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return e == 0
}

// Code is the escape sequence itself, empty when colors are off
func Code(esc string) string {
	if On {
		return esc
	}
	return ""
}

func wrap(c, s string) string {
	if !On || s == "" {
		return s
	}
	return c + s + reset
}

// Red is for things that don't work
func Red(s string) string { return wrap(red, s) }

// Orange is for things that need attention soon
func Orange(s string) string { return wrap(orange, s) }

// Green is for things that work
func Green(s string) string { return wrap(green, s) }

// State is Green when ok and Red when not
func State(ok bool, s string) string {
	if ok {
		return Green(s)
	}
	return Red(s)
}
