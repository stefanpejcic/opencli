package smart

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"unsafe"
)

// what the kernel expects, a wrong size would hand it garbage
func TestStructSizes(t *testing.T) {
	if s := unsafe.Sizeof(sgHeader{}); s != 88 {
		t.Errorf("sg_io_hdr is %d bytes", s)
	}
	if s := unsafe.Sizeof(nvmeCommand{}); s != 72 {
		t.Errorf("nvme_admin_cmd is %d bytes", s)
	}
}

func ident(model, serial string, rotation uint16) []byte {
	b := make([]byte, 512)
	put := func(at, n int, s string) {
		s = fmt.Sprintf("%-*s", n, s)
		for i := 0; i < n; i += 2 {
			b[at+i], b[at+i+1] = s[i+1], s[i]
		}
	}
	put(20, 20, serial)
	put(54, 40, model)
	binary.LittleEndian.PutUint16(b[2*82:], 1)
	binary.LittleEndian.PutUint16(b[2*85:], 1)
	binary.LittleEndian.PutUint16(b[2*217:], rotation)
	return b
}

type attr struct {
	id, value byte
	raw       uint64
}

func page(attrs ...attr) []byte {
	b := make([]byte, 512)
	for i, a := range attrs {
		o := 2 + 12*i
		b[o], b[o+3] = a.id, a.value
		var raw [8]byte
		binary.LittleEndian.PutUint64(raw[:], a.raw)
		copy(b[o+5:o+11], raw[:6])
	}
	var sum byte
	for _, x := range b {
		sum += x
	}
	b[511] = -sum
	return b
}

func regs(s string) []byte {
	b, _ := hex.DecodeString(s)
	return append(b, make([]byte, 32-len(b))...)
}

var good, failing = regs("7201001d0000000e090c000000000000004f00c20050"), regs("7201001d0000000e090c00000000000000f4002c0050")

func TestParseATA(t *testing.T) {
	// the numbers of a real Samsung PM883
	d, err := parseATA(ident("SAMSUNG MZ7LH480HAHQ-00005", "S45PNA0M", 1), page(attr{5, 100, 0}, attr{9, 89, 50924}, attr{177, 81, 1362}, attr{190, 69, 31}, attr{194, 69, 158915428383}, attr{197, 100, 0}, attr{202, 100, 0}), good)
	if err != nil || d.Model != "SAMSUNG MZ7LH480HAHQ-00005" || d.Serial != "S45PNA0M" || d.HDD || !d.Passed || d.Temp != 31 || d.Hours != 50924 || d.Wear != 19 || d.BadSectors != 0 || d.Pending != 0 {
		t.Fatalf("%v %+v", err, d)
	}
	d, err = parseATA(ident("ST4000NM0035", "ZC1", 7200), page(attr{5, 90, 248}, attr{9, 60, 1 << 40 / 7}, attr{177, 10, 5}, attr{194, 40, 44}, attr{197, 99, 8}, attr{198, 99, 16}), failing)
	if err != nil || !d.HDD || d.Passed || d.BadSectors != 248 || d.Pending != 16 || d.Wear != -1 || d.Temp != 44 {
		t.Fatalf("%v %+v", err, d)
	}
	broken := page(attr{5, 100, 0})
	broken[40]++
	off := ident("X", "Y", 1)
	off[2*85] = 0
	for name, in := range map[string][2][]byte{"bad checksum": {ident("X", "Y", 1), broken}, "SMART is off": {off, page(attr{5, 100, 0})}, "empty": {ident("X", "Y", 1), make([]byte, 512)}} {
		if _, err := parseATA(in[0], in[1], good); err == nil {
			t.Errorf("%s was taken as an answer", name)
		}
	}
}

func TestParseNVMe(t *testing.T) {
	b := make([]byte, 512)
	b[0], b[3], b[4], b[5] = 1, 4, 10, 92
	binary.LittleEndian.PutUint16(b[1:], 318)
	binary.LittleEndian.PutUint64(b[128:], 9000)
	binary.LittleEndian.PutUint64(b[160:], 3)
	d, err := parseNVMe(b)
	if err != nil || d.Passed || d.Warning != 1 || d.Temp != 45 || d.Spare != 4 || d.SpareMin != 10 || d.Wear != 92 || d.Hours != 9000 || d.Pending != 3 {
		t.Fatalf("%v %+v", err, d)
	}
	if _, err := parseNVMe(make([]byte, 512)); err == nil {
		t.Fatal("an empty page isn't an answer")
	}
}

// SMART_PRINT=1 reads the disks of the machine it runs on and prints them, nothing is written
func TestPrintDisks(t *testing.T) {
	if os.Getenv("SMART_PRINT") == "" {
		t.Skip("only by hand")
	}
	entries, _ := os.ReadDir(sysBlock)
	for _, e := range entries {
		d, err := Read(e.Name())
		if err == ErrNone {
			continue
		}
		if d.Serial != "" {
			d.Serial = "(has one)"
		}
		b, _ := json.Marshal(d)
		fmt.Println(e.Name(), err, string(b))
	}
}
