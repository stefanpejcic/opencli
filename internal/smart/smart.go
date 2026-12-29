// Package smart reads the health SATA and NVMe disks keep about themselves, straight from the disk without smartctl. It only sends read commands.
package smart

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const sysBlock = "/sys/block"

var (
	ErrAsleep = errors.New("the disk is asleep")
	ErrNone   = errors.New("the disk doesn't report its health")
)

// Disk is what one disk says, Wear is -1 when it doesn't say
type Disk struct {
	Model, Serial   string
	HDD, NVMe       bool
	Size            int64
	Passed          bool
	Temp, Hours     int64
	Wear            int64
	BadSectors      int64
	Pending         int64 // sectors that can't be read, read errors on NVMe
	Warning         int64 // NVMe critical warning bits
	Spare, SpareMin int64
}

func sysValue(name, file string) string {
	b, _ := os.ReadFile(filepath.Join(sysBlock, name, file))
	return strings.TrimSpace(string(b))
}

// Read asks one disk by its name in /sys/block, a sleeping one isn't woken up
func Read(name string) (Disk, error) {
	var d Disk
	var err error
	switch {
	case strings.HasPrefix(name, "nvme"):
		d, err = readNVMe(name)
	// SATA disks have ATA here, for a RAID volume or a USB stick it's the maker and those don't get ATA commands
	case strings.HasPrefix(name, "sd") && sysValue(name, "device/vendor") == "ATA":
		d, err = readATA(name)
	default:
		return d, ErrNone
	}
	if err != nil {
		return d, err
	}
	sectors, _ := strconv.ParseInt(sysValue(name, "size"), 10, 64)
	d.Size = sectors * 512
	return d, nil
}

// sgHeader is struct sg_io_hdr from scsi/sg.h
type sgHeader struct {
	interfaceID                            int32
	direction                              int32
	cmdLen, maxSense                       uint8
	iovecCount                             uint16
	dataLen                                uint32
	data, cmd, sense                       unsafe.Pointer
	timeout, flags                         uint32
	packID                                 int32
	usrPtr                                 unsafe.Pointer
	status, maskedStatus, msgStatus, wrote uint8
	hostStatus, driverStatus               uint16
	resid                                  int32
	duration, info                         uint32
}

const (
	sgIO       = 0x2285
	ataIdent   = 0xEC
	ataPower   = 0xE5
	ataSmart   = 0xB0
	smartRead  = 0xD0
	smartCheck = 0xDA
)

// ata sends one command that only reads, data is false for commands that answer in the registers
func ata(f *os.File, command, feature byte, data bool) (buf [512]byte, regs [32]byte, err error) {
	cdb := [16]byte{0: 0x85, 1: 3 << 1, 2: 0x20, 4: feature, 14: command}
	h := sgHeader{interfaceID: 'S', direction: -1, cmdLen: 16, maxSense: 32, cmd: unsafe.Pointer(&cdb), sense: unsafe.Pointer(&regs), timeout: 10000}
	if data {
		cdb[1], cdb[2], cdb[6] = 4<<1, 0x0e, 1
		h.direction, h.dataLen, h.data = -3, 512, unsafe.Pointer(&buf)
	}
	if command == ataSmart {
		cdb[10], cdb[12] = 0x4F, 0xC2
	}
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), sgIO, uintptr(unsafe.Pointer(&h)))
	runtime.KeepAlive(&cdb)
	switch {
	case e != 0:
		err = e
	case h.hostStatus != 0 || data && h.resid != 0 || regs[0] == 0x72 && regs[8] == 9 && regs[21]&1 != 0:
		err = ErrNone
	}
	return
}

func readATA(name string) (Disk, error) {
	f, err := os.OpenFile("/dev/"+name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return Disk{}, err
	}
	defer f.Close()
	if _, regs, err := ata(f, ataPower, 0, false); err == nil && regs[0] == 0x72 && regs[8] == 9 && regs[13] == 0 {
		return Disk{}, ErrAsleep
	}
	ident, _, err := ata(f, ataIdent, 0, true)
	if err != nil {
		return Disk{}, err
	}
	data, _, err := ata(f, ataSmart, smartRead, true)
	if err != nil {
		return Disk{}, err
	}
	_, regs, err := ata(f, ataSmart, smartCheck, false)
	if err != nil {
		return Disk{}, err
	}
	d, err := parseATA(ident[:], data[:], regs[:])
	if err == nil && binary.LittleEndian.Uint16(ident[434:]) == 0 {
		d.HDD = sysValue(name, "queue/rotational") == "1"
	}
	return d, err
}

func ataText(b []byte) string {
	out := make([]byte, len(b))
	for i := 0; i+1 < len(b); i += 2 {
		out[i], out[i+1] = b[i+1], b[i]
	}
	return strings.TrimSpace(string(out))
}

// every maker counts wear in its own attribute, and the same number means something else on another maker's disk
var wearAttribute = []struct {
	model *regexp.Regexp
	id    byte
}{
	{regexp.MustCompile(`(?i)samsung|^MZ7`), 177},
	{regexp.MustCompile(`(?i)crucial|micron|^CT\d|^MTFD`), 202},
	{regexp.MustCompile(`(?i)intel|^SSDSC`), 233},
	{regexp.MustCompile(`(?i)kingston`), 231},
}

func parseATA(ident, data, regs []byte) (Disk, error) {
	word := func(n int) uint16 { return binary.LittleEndian.Uint16(ident[2*n:]) }
	var sum byte
	for _, b := range data {
		sum += b
	}
	if word(82)&1 == 0 || word(85)&1 == 0 || sum != 0 || data[2] == 0 {
		return Disk{}, ErrNone
	}
	d := Disk{Serial: ataText(ident[20:40]), Model: ataText(ident[54:94]), HDD: word(217) > 1, Wear: -1, Passed: true}
	// the disk swaps 4F C2 for F4 2C once it expects to fail
	if regs[0] == 0x72 && regs[17] == 0xF4 && regs[19] == 0x2C {
		d.Passed = false
	}
	var wear byte
	for _, w := range wearAttribute {
		if !d.HDD && w.model.MatchString(d.Model) {
			wear = w.id
			break
		}
	}
	var pending, offline, airflow int64
	for o := 2; o < 362; o += 12 {
		a := data[o : o+12]
		raw := int64(binary.LittleEndian.Uint32(a[5:]))
		switch a[0] {
		case 0:
			continue
		case 5:
			d.BadSectors = raw & 0xFFFF
		case 9:
			// some disks count minutes or seconds, no disk ran for 25 years
			if raw < 220000 {
				d.Hours = raw
			}
		case 190:
			airflow = raw & 0xFF
		case 194:
			d.Temp = raw & 0xFF
		case 197:
			pending = raw
		case 198:
			offline = raw
		}
		if a[0] == wear && a[3] <= 100 {
			d.Wear = 100 - int64(a[3])
		}
	}
	if d.Temp == 0 {
		d.Temp = airflow
	}
	// the same sector is usually in both
	d.Pending = max(pending, offline)
	return d, nil
}

// nvmeCommand is struct nvme_admin_cmd from linux/nvme_ioctl.h
type nvmeCommand struct {
	opcode, flags        uint8
	_                    uint16
	nsid, cdw2, cdw3     uint32
	metadata             uint64
	addr                 unsafe.Pointer
	metadataLen, dataLen uint32
	cdw10, cdw11, cdw12  uint32
	cdw13, cdw14, cdw15  uint32
	timeoutMS, result    uint32
}

func readNVMe(name string) (Disk, error) {
	f, err := os.OpenFile("/dev/"+name, os.O_RDONLY, 0)
	if err != nil {
		return Disk{}, err
	}
	defer f.Close()
	var log [512]byte
	// get log page 2, the health information
	c := nvmeCommand{opcode: 2, nsid: 0xFFFFFFFF, addr: unsafe.Pointer(&log), dataLen: 512, cdw10: 2 | (512/4-1)<<16, timeoutMS: 10000}
	status, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), 0xC0484E41, uintptr(unsafe.Pointer(&c)))
	if e != 0 {
		return Disk{}, e
	}
	if status != 0 {
		return Disk{}, ErrNone
	}
	d, err := parseNVMe(log[:])
	d.Model, d.Serial = sysValue(name, "device/model"), sysValue(name, "device/serial")
	return d, err
}

func parseNVMe(log []byte) (Disk, error) {
	kelvin := int64(binary.LittleEndian.Uint16(log[1:]))
	if kelvin == 0 && log[3] == 0 {
		return Disk{}, ErrNone
	}
	d := Disk{NVMe: true, Passed: log[0] == 0, Warning: int64(log[0]), Spare: int64(log[3]), SpareMin: int64(log[4]), Wear: int64(log[5]),
		Hours: int64(binary.LittleEndian.Uint64(log[128:])), Pending: int64(binary.LittleEndian.Uint64(log[160:]))}
	if kelvin > 273 {
		d.Temp = kelvin - 273
	}
	return d, nil
}
