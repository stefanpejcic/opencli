// ##############################################################################
// Script Name: internal/landlock/landlock.go
// Description: Limits which files this process can open, whatever user it runs as.
// Usage: landlock.Restrict(rules)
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

// Package landlock limits a process, and what it starts, to the files it names. Root can't get around it, unlike file modes
package landlock

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

const (
	sysCreate, sysAdd, sysRestrict = 444, 445, 446 // same on every arch
	oPath                          = 0x200000

	execute, writeFile, readFile, readDir = 1 << 0, 1 << 1, 1 << 2, 1 << 3
	refer, truncate                       = 1 << 13, 1 << 14
	allV2                                 = 1<<14 - 1
	allV3                                 = 1<<15 - 1
	// the rights a rule on a single file may have
	fileRights = execute | writeFile | readFile | truncate
)

// ErrUnsupported is a kernel without Landlock, or one too old to move files between folders under it
var ErrUnsupported = errors.New("the kernel has no usable landlock")

// Access is what a rule allows under its path
type Access int

const (
	// Read reads and runs, Edit also writes files that exist, Full makes and removes too
	Read Access = iota
	Edit
	Full
)

// Rule opens one path, one that doesn't exist is skipped
type Rule struct {
	Path   string
	Access Access
}

func (a Access) rights(all uint64) uint64 {
	switch a {
	case Full:
		return all
	case Edit:
		return (execute | readFile | readDir | writeFile | truncate) & all
	}
	return execute | readFile | readDir
}

// Restrict leaves the process only the rules' paths. It holds for all its threads and children and can't be undone.
// Files opened before stay open. The binary has to be built without cgo
func Restrict(rules []Rule) error {
	abi, _, errno := syscall.RawSyscall(sysCreate, 0, 0, 1)
	if errno != 0 || int(abi) < 2 {
		return ErrUnsupported
	}
	all := uint64(allV2)
	if abi >= 3 {
		all = allV3
	}
	attr := struct{ fs uint64 }{all}
	rs, _, errno := syscall.RawSyscall(sysCreate, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return os.NewSyscallError("landlock_create_ruleset", errno)
	}
	defer syscall.Close(int(rs))
	for _, r := range rules {
		if err := add(int(rs), r, all); err != nil {
			return err
		}
	}
	const prSetNoNewPrivs = 38
	if _, _, errno := syscall.AllThreadsSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); errno != 0 {
		return os.NewSyscallError("prctl", errno)
	}
	if _, _, errno := syscall.AllThreadsSyscall(sysRestrict, rs, 0, 0); errno != 0 {
		return os.NewSyscallError("landlock_restrict_self", errno)
	}
	return nil
}

func add(rs int, r Rule, all uint64) error {
	fd, err := syscall.Open(r.Path, oPath|syscall.O_CLOEXEC, 0)
	if err == syscall.ENOENT || err == syscall.ENOTDIR {
		return nil
	}
	if err != nil {
		return &os.PathError{Op: "landlock", Path: r.Path, Err: err}
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "landlock", Path: r.Path, Err: err}
	}
	rights := r.Access.rights(all)
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		rights &= fileRights
	}
	// packed in the kernel: 8 bytes of rights, then the fd
	var a [12]byte
	*(*uint64)(unsafe.Pointer(&a[0])) = rights
	*(*int32)(unsafe.Pointer(&a[8])) = int32(fd)
	const rulePathBeneath = 1
	if _, _, errno := syscall.RawSyscall6(sysAdd, uintptr(rs), rulePathBeneath, uintptr(unsafe.Pointer(&a[0])), 0, 0, 0); errno != 0 {
		return &os.PathError{Op: "landlock", Path: r.Path, Err: errno}
	}
	return nil
}
