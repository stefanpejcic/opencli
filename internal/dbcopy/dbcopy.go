// Package dbcopy copies the databases of an account to another server while they keep running
package dbcopy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"opencli/internal/podman"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/text"
)

var (
	imageRe     = rx.New(`(^|[/_-])(mysql|mariadb|percona|postgres|postgresql)([:@_-]|$)`)
	ContainerRe = rx.New(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	// Volumes are the ends of the volume names that hold databases
	Volumes = []string{"_mysql_data", "_pg_data"}
)

// Running lists the database containers of an account and the ends of their volume names
func Running(context string) (names, volumes []string) {
	for _, l := range text.Lines(podman.User(context, "ps", "--format", "{{.Names}} {{.Image}}").NoErr().Timeout(20 * time.Second).Str()) {
		if f := strings.Fields(l); len(f) == 2 && ContainerRe.MatchString(f[0]) && imageRe.MatchString(f[1]) {
			names = append(names, f[0])
			if strings.Contains(f[1], "postgres") {
				volumes = append(volumes, "_pg_data")
			} else {
				volumes = append(volumes, "_mysql_data")
			}
		}
	}
	return names, volumes
}

const (
	// Ready waits for the server over tcp, the image's first start also runs a temporary server that only listens on the socket
	Ready = `for i in $(seq 60); do if command -v pg_isready >/dev/null; then pg_isready -q -h 127.0.0.1 && exit 0; elif command -v mariadb-admin >/dev/null; then mariadb-admin ping -h 127.0.0.1 --silent && exit 0; else mysqladmin ping -h 127.0.0.1 --silent && exit 0; fi; sleep 1; done; exit 1`

	// Dump is a snapshot of everything with its users, taken without locks so the websites don't notice
	Dump = `if command -v pg_dumpall >/dev/null; then exec pg_dumpall -U "${POSTGRES_USER:-postgres}"; fi
O="--all-databases --single-transaction --skip-lock-tables --quick --routines --events --triggers --hex-blob --flush-privileges"
if command -v mariadb-dump >/dev/null; then exec mariadb-dump $O; fi
mysqldump --help 2>/dev/null | grep -q set-gtid-purged && O="$O --set-gtid-purged=OFF"
exec mysqldump $O`

	Import = `if command -v pg_dumpall >/dev/null; then exec psql -q -U "${POSTGRES_USER:-postgres}" -d postgres >/dev/null; fi
C=$(command -v mariadb || command -v mysql)
"$C" -e "SELECT 1" >/dev/null 2>&1 || export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"
exec "$C" -uroot`
)

var dbDumpEnd = regexp.MustCompile(`-- (Dump completed|PostgreSQL database cluster dump complete)`)

// tail keeps the end of a dump, a cut off one has no last line
type tail struct {
	w io.Writer
	b []byte
	n int64
}

func (t *tail) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	t.n += int64(n)
	t.b = append(t.b, p[:n]...)
	if len(t.b) > 4096 {
		t.b = append([]byte{}, t.b[len(t.b)-1024:]...)
	}
	return n, err
}

// Pipe streams a dump into the import, both have to finish and the dump has to be whole
func Pipe(from, to *sh.Cmd) (int64, error) {
	pr, pw := io.Pipe()
	res := make(chan error, 1)
	var msg bytes.Buffer
	go func() {
		err := to.StdinReader(pr).NoOut().Stderr(&msg).Run()
		pr.CloseWithError(io.ErrClosedPipe)
		res <- err
	}()
	end := &tail{w: pw}
	err := from.Stdout(end).NoErr().Run()
	if err == nil && !dbDumpEnd.Match(end.b) {
		err = errors.New("the dump is incomplete")
	}
	if err != nil {
		// an import that sees the end would look fine
		pw.CloseWithError(err)
	} else {
		_ = pw.Close()
	}
	if ierr := <-res; ierr != nil {
		return end.n, fmt.Errorf("import failed: %v %s", ierr, strings.TrimSpace(text.FirstLine(msg.String())))
	}
	return end.n, err
}
