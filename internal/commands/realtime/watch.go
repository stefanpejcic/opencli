// ##############################################################################
// Script Name: internal/commands/realtime/watch.go
// Description: Real-time malware scanning: fanotify watcher for changed files under /home.
// Usage: opencli malware-realtime <status [--json]|enable [--scanner=<name>] [--action=<name>]|disable|scanner <auto|imunify|clamav|maldet>|action <quarantine|notify>|exclude <list|add <folder>|remove <folder>>|notify-user <yes|no>>
// Author: Stefan Pejcic
// Created: 30.11.2026
// Last Modified: 30.11.2026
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

package realtime

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// fanotify numbers from linux/fanotify.h, the syscall package only has the syscall numbers
const (
	fanCloexec        = 0x1
	fanUnlimitedQueue = 0x10
	fanReportDfidName = 0xc00

	fanCloseWrite = 0x8
	fanMovedTo    = 0x80
	fanQOverflow  = 0x4000
	fanOndir      = 0x40000000

	fanMarkAdd        = 0x1
	fanMarkFilesystem = 0x100

	fanInfoDfidName = 2

	oPath = 0x200000
)

// watcher gets every finished write and move on the filesystem that holds /home, no per-folder watches and no startup walk
type watcher struct {
	fd      int
	mountFd int
	ext     extSet
	cache   map[string]string
	// swapped out in tests, the real one needs a live filesystem handle
	resolveFn func(handle []byte) string
	events    atomic.Int64
	overflow  atomic.Int64
	// held while events are taken from the kernel and passed on
	mu sync.Mutex
}

// watchFDEnv is the fanotify fd a replaced daemon passes to the new version, changes made meanwhile wait in it
const watchFDEnv = "OPENCLI_REALTIME_FD"

// inheritedWatcher picks up the watch of the version that ran before us
func inheritedWatcher(ext extSet) *watcher {
	fd, err := strconv.Atoi(os.Getenv(watchFDEnv))
	os.Unsetenv(watchFDEnv)
	if err != nil || fd < 3 {
		return nil
	}
	syscall.CloseOnExec(fd)
	mfd, err := syscall.Open(homeBase, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		syscall.Close(fd)
		return nil
	}
	w := &watcher{fd: fd, mountFd: mfd, ext: ext, cache: map[string]string{}}
	w.resolveFn = w.resolve
	return w
}

// waitReadable blocks until fd has data
func waitReadable(fd int) error {
	p := struct {
		fd              int32
		events, revents int16
	}{int32(fd), 1, 0}
	_, _, e := syscall.Syscall6(syscall.SYS_PPOLL, uintptr(unsafe.Pointer(&p)), 1, 0, 0, 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

func newWatcher(ext extSet) (*watcher, error) {
	fd, _, e := syscall.Syscall(syscall.SYS_FANOTIFY_INIT, fanCloexec|fanUnlimitedQueue|fanReportDfidName, uintptr(syscall.O_RDONLY|syscall.O_CLOEXEC), 0)
	if e != 0 {
		if e == syscall.EINVAL {
			return nil, errors.New("this kernel can't report file names with fanotify, Linux 5.9 or newer is needed")
		}
		return nil, fmt.Errorf("fanotify_init: %v", e)
	}
	w := &watcher{fd: int(fd), mountFd: -1, ext: ext, cache: map[string]string{}}
	p, _ := syscall.BytePtrFromString(homeBase)
	atFdcwd := -100
	_, _, e = syscall.Syscall6(syscall.SYS_FANOTIFY_MARK, fd, fanMarkAdd|fanMarkFilesystem, fanCloseWrite|fanMovedTo|fanOndir, uintptr(atFdcwd), uintptr(unsafe.Pointer(p)), 0)
	if e != 0 {
		w.close()
		return nil, fmt.Errorf("can't watch the filesystem of %s: %v", homeBase, e)
	}
	mfd, err := syscall.Open(homeBase, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		w.close()
		return nil, fmt.Errorf("open %s: %v", homeBase, err)
	}
	w.mountFd = mfd
	w.resolveFn = w.resolve
	return w, nil
}

func (w *watcher) close() {
	syscall.Close(w.fd)
	if w.mountFd >= 0 {
		syscall.Close(w.mountFd)
	}
}

// run blocks reading events and calls emit for every path worth a scan
func (w *watcher) run(emit func(path string, dir bool)) error {
	buf := make([]byte, 256*1024)
	for {
		if err := waitReadable(w.fd); err == syscall.EINTR {
			continue
		} else if err != nil {
			return fmt.Errorf("waiting for fanotify events: %v", err)
		}
		w.mu.Lock()
		n, err := syscall.Read(w.fd, buf)
		if err == nil {
			w.parse(buf[:n], emit)
		}
		w.mu.Unlock()
		if err != nil && err != syscall.EINTR {
			return fmt.Errorf("reading fanotify events: %v", err)
		}
	}
}

// parse walks the fanotify_event_metadata records in one read
func (w *watcher) parse(buf []byte, emit func(path string, dir bool)) {
	for off := 0; off+24 <= len(buf); {
		evLen := int(binary.LittleEndian.Uint32(buf[off:]))
		metaLen := int(binary.LittleEndian.Uint16(buf[off+6:]))
		mask := binary.LittleEndian.Uint64(buf[off+8:])
		fd := int32(binary.LittleEndian.Uint32(buf[off+16:]))
		if evLen < 24 || metaLen < 24 || off+evLen > len(buf) {
			return
		}
		if fd >= 0 {
			syscall.Close(int(fd))
		}
		if mask&fanQOverflow != 0 {
			w.overflow.Add(1)
		} else {
			w.events.Add(1)
			w.info(buf[off+metaLen:off+evLen], mask, emit)
		}
		off += evLen
	}
}

// info reads the folder handle and file name that follow the event header
func (w *watcher) info(rec []byte, mask uint64, emit func(path string, dir bool)) {
	for len(rec) >= 4 {
		l := int(binary.LittleEndian.Uint16(rec[2:]))
		if l < 4 || l > len(rec) {
			return
		}
		if rec[0] == fanInfoDfidName && l >= 20 {
			w.named(rec[:l], mask, emit)
		}
		rec = rec[l:]
	}
}

func (w *watcher) named(rec []byte, mask uint64, emit func(path string, dir bool)) {
	hb := int(binary.LittleEndian.Uint32(rec[12:]))
	if hb <= 0 || 20+hb >= len(rec) {
		return
	}
	name := rec[20+hb:]
	if i := indexZero(name); i >= 0 {
		name = name[:i]
	}
	n := string(name)
	if n == "" || n == "." {
		return
	}
	isDir := mask&fanOndir != 0
	if isDir {
		// a renamed folder makes the cached paths below it wrong
		w.cache = map[string]string{}
		if mask&fanMovedTo == 0 {
			return
		}
	} else if !w.ext.want(n) {
		return
	}
	dir := w.dirPath(rec[4:20+hb], rec[12:20+hb])
	if dir == "" {
		return
	}
	full := dir + "/" + n
	if watched(full) {
		emit(full, isDir)
	}
}

func indexZero(b []byte) int {
	for i, c := range b {
		if c == 0 {
			return i
		}
	}
	return -1
}

// dirPath turns a folder handle into its path on the host, "" for folders outside the html volumes
func (w *watcher) dirPath(key, handle []byte) string {
	k := string(key)
	if p, ok := w.cache[k]; ok {
		return p
	}
	if len(w.cache) >= 8192 {
		w.cache = map[string]string{}
	}
	p := w.resolveFn(handle)
	if !watched(p) {
		p = ""
	}
	w.cache[k] = p
	return p
}

// open_by_handle_at is missing from the syscall package's tables
func sysOpenByHandleAt() uintptr {
	if runtime.GOARCH == "arm64" {
		return 265
	}
	return 304
}

func (w *watcher) resolve(handle []byte) string {
	fd, _, e := syscall.Syscall(sysOpenByHandleAt(), uintptr(w.mountFd), uintptr(unsafe.Pointer(&handle[0])), uintptr(oPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC))
	if e != 0 {
		return ""
	}
	defer syscall.Close(int(fd))
	p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil || !strings.HasPrefix(p, "/") || strings.HasSuffix(p, " (deleted)") {
		return ""
	}
	return p
}
