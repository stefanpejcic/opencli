package redis

import (
	"bufio"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// serve answers each command with the next reply and returns what was sent
func serve(t *testing.T, replies ...string) *[][]string {
	t.Helper()
	old := socketPath
	socketPath = filepath.Join(t.TempDir(), "r.sock")
	l, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close(); socketPath = old })
	var got [][]string
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			r := bufio.NewReader(c)
			for len(replies) > 0 {
				head, err := r.ReadString('\n')
				if err != nil {
					break
				}
				n, _ := strconv.Atoi(strings.TrimSpace(head[1:]))
				var args []string
				for range n {
					r.ReadString('\n')
					a, _ := r.ReadString('\n')
					args = append(args, strings.TrimRight(a, "\r\n"))
				}
				got = append(got, args)
				c.Write([]byte(replies[0]))
				replies = replies[1:]
			}
			c.Close()
		}
	}()
	return &got
}

func TestDropPatternScansAndUnlinksOverTheSocket(t *testing.T) {
	got := serve(t, "*2\r\n$1\r\n7\r\n*1\r\n$3\r\na:1\r\n", "*2\r\n$1\r\n0\r\n*2\r\n$3\r\na:1\r\n$3\r\na:2\r\n", ":2\r\n")
	DropPattern("a:*")
	if len(*got) != 3 || !slices.Equal((*got)[1], []string{"SCAN", "7", "MATCH", "a:*", "COUNT", "1000"}) || !slices.Equal((*got)[2], []string{"UNLINK", "a:1", "a:2"}) {
		t.Fatalf("%q", *got)
	}
}

func TestKeysReportsBrokenReplies(t *testing.T) {
	for _, bad := range []string{"-ERR no\r\n", "$99999999999\r\n", "?\r\n", "*1\r\n$1\r\n0\r\n"} {
		serve(t, bad)
		c, err := dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.keys("x"); err == nil {
			t.Errorf("%q gave no error", bad)
		}
	}
}
