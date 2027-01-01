package backupsv2

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func parse(t *testing.T, env string) Settings {
	t.Helper()
	s, err := Parse(env)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func dest(t *testing.T, env, identity string) Destination {
	s := parse(t, env)
	s.values["SSH_IDENTITY"] = identity
	return Destination{s.Target, s.values}
}

func TestParse(t *testing.T) {
	// the template alone has settings but no destination
	if _, err := Parse("SSH_PORT=22\nAWS_ENDPOINT=s3.amazonaws.com\n# AWS_S3_BUCKET_NAME=x\n"); !errors.Is(err, ErrNoDestination) {
		t.Fatalf("template: %v", err)
	}
	s := parse(t, "SSH_HOST_NAME=\"backup.example.com\"\nBACKUP_RETENTION_DAYS=14\nBACKUP_EXCLUDE_REGEXP=\\.(log|tar\\.gz)$\nNOTIFICATION_URLS=smtp://a, ntfy://b\nAZURE_STORAGE_CONTAINER_NAME=x\n")
	if s.Target != "ssh" || s.values["SSH_HOST_NAME"] != "backup.example.com" || s.KeepDays != 14 || len(s.NotifyURLs) != 2 || len(s.Ignored) != 1 {
		t.Fatalf("%+v", s)
	}
	for env, want := range map[string]int{"-1": 0, "0": 1, "7": 7, "": 0} {
		if s := parse(t, "AWS_S3_BUCKET_NAME=x\nBACKUP_RETENTION_DAYS="+env); s.KeepDays != want {
			t.Errorf("retention %q: %d, want %d", env, s.KeepDays, want)
		}
	}
	for _, bad := range []string{"BACKUP_RETENTION_DAYS=week", "BACKUP_EXCLUDE_REGEXP=("} {
		if _, err := Parse("AWS_S3_BUCKET_NAME=x\n" + bad); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func TestUnsupported(t *testing.T) {
	for env, want := range map[string]string{"WEBDAV_URL=https://dav.example.com": "WebDAV", "DROPBOX_REFRESH_TOKEN=x": "Dropbox"} {
		c, notes, err := FromOld(env+"\n", "", nil)
		if err != nil || c.Destination.Type != "" || len(notes) == 0 || !strings.Contains(notes[0], want) {
			t.Errorf("%s: %v %v %v", want, c.Destination, notes, err)
		}
		// another destination in the same file is taken
		if c, _, _ := FromOld(env+"\nAWS_S3_BUCKET_NAME=b\n", "", nil); c.Destination.Type != "s3" {
			t.Errorf("%s next to S3: %v", want, c.Destination)
		}
	}
}

func TestRepo(t *testing.T) {
	for name, c := range map[string]struct{ env, url, arg, err string }{
		"s3":       {"AWS_S3_BUCKET_NAME=b\nAWS_S3_PATH=/p/\nAWS_ACCESS_KEY_ID=i\nAWS_SECRET_ACCESS_KEY=s\nAWS_STORAGE_CLASS=STANDARD_IA", "s3:https://s3.amazonaws.com/b/p/backups-v2/acc-1", "s3.storage-class=STANDARD_IA", ""},
		"s3 http":  {"AWS_S3_BUCKET_NAME=b\nAWS_ACCESS_KEY_ID=i\nAWS_SECRET_ACCESS_KEY=s\nAWS_ENDPOINT=10.0.0.1:9000\nAWS_ENDPOINT_PROTO=http", "s3:http://10.0.0.1:9000/b/backups-v2/acc-1", "", ""},
		"glacier":  {"AWS_S3_BUCKET_NAME=b\nAWS_ACCESS_KEY_ID=i\nAWS_SECRET_ACCESS_KEY=s\nAWS_STORAGE_CLASS=GLACIER", "", "", "GLACIER"},
		"iam":      {"AWS_S3_BUCKET_NAME=b\nAWS_IAM_ROLE_ENDPOINT=http://x", "", "", "AWS_IAM_ROLE_ENDPOINT"},
		"azure":    {"AZURE_STORAGE_CONTAINER_NAME=c\nAZURE_STORAGE_ACCOUNT_NAME=n\nAZURE_STORAGE_PRIMARY_ACCOUNT_KEY=k\nAZURE_STORAGE_ENDPOINT=https://{{ .AccountName }}.blob.core.windows.net/\nAZURE_STORAGE_ACCESS_TIER=cool", "azure:c:/backups-v2/acc-1", "azure.access-tier=Cool", ""},
		"archive":  {"AZURE_STORAGE_CONTAINER_NAME=c\nAZURE_STORAGE_ACCOUNT_NAME=n\nAZURE_STORAGE_PRIMARY_ACCOUNT_KEY=k\nAZURE_STORAGE_ACCESS_TIER=Archive", "", "", "Archive"},
		"azure cs": {"AZURE_STORAGE_CONTAINER_NAME=c\nAZURE_STORAGE_CONNECTION_STRING=DefaultEndpointsProtocol=https;AccountName=n;AccountKey=a==;EndpointSuffix=core.windows.net", "azure:c:/backups-v2/acc-1", "", ""},
		"no host":  {"SSH_HOST_NAME=h\nSSH_USER=u", "", "", "SSH_HOST_PUBLIC_KEY"},
		"no key":   {"SSH_HOST_NAME=h\nSSH_USER=u\nSSH_PASSWORD=p\nSSH_HOST_PUBLIC_KEY=ssh-ed25519 AAAA", "", "", "no SSH key"},
	} {
		r, err := dest(t, c.env, "").Repo("acc-1")
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: error %v, want %s", name, err, c.err)
			}
			continue
		}
		if err != nil || r.URL != c.url || !strings.Contains(strings.Join(r.Args, " "), c.arg) {
			t.Errorf("%s: %q %v %v", name, r.URL, r.Args, err)
		}
	}
	if _, err := dest(t, "AWS_S3_BUCKET_NAME=x", "").Repo("../other"); err == nil {
		t.Error("a folder that leaves the destination was accepted")
	}
}

func TestKeys(t *testing.T) {
	KeysDir = filepath.Join(t.TempDir(), "keys")
	a, err := EnsureKey("acc")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := EnsureKey("acc"); err != nil || a != b {
		t.Fatalf("a second key was made: %v", err)
	}
	p := filepath.Join(KeysDir, "acc.json")
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
	os.WriteFile(p, []byte("{"), 0o600)
	if _, err := EnsureKey("acc"); err == nil {
		t.Error("a damaged key was replaced, its backups would be lost")
	}
	if _, err := EnsureKey("../x"); err == nil {
		t.Error("a name with a path was accepted")
	}
}

func tool(t *testing.T, env string) string {
	p := os.Getenv(env)
	if p == "" {
		t.Skip(env + " is not set")
	}
	return p
}

func resticRun(t *testing.T, r Repo, args ...string) string {
	t.Helper()
	c := exec.Command(tool(t, "TEST_RESTIC"), append(append([]string{"--no-cache"}, r.Args...), args...)...)
	dir, err := secretsDir(t.TempDir(), r.Files)
	if err != nil {
		t.Fatal(err)
	}
	for i := range c.Args {
		c.Args[i] = strings.ReplaceAll(c.Args[i], "/secrets/", dir+"/")
	}
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "RESTIC_PASSWORD=x", "RESTIC_REPOSITORY=" + r.URL}
	for k, v := range r.Env {
		c.Env = append(c.Env, k+"="+v)
	}
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("restic %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// the excludes have to skip the same files with names that mean something in a glob
func TestExcludes(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	os.MkdirAll(src, 0o755)
	names := []string{"a.log", "[x]*.log", "q?.log", "$HOME.log", `b\c.log`, "#c.log", "!d.log", "x1.log2", "keep.php", "a.log.txt"}
	for _, n := range names {
		os.WriteFile(filepath.Join(src, n), []byte(n), 0o644)
	}
	re := regexp.MustCompile(`\.(log|tar\.gz)$`)
	var list bytes.Buffer
	if n, err := WriteExcludes(&list, src, src, re); err != nil || n != 7 {
		t.Fatalf("%d %v\n%s", n, err, &list)
	}
	f := filepath.Join(t.TempDir(), "ex")
	os.WriteFile(f, list.Bytes(), 0o600)
	r := Repo{URL: filepath.Join(t.TempDir(), "repo")}
	resticRun(t, r, "init")
	resticRun(t, r, "backup", "--exclude-file", f, src)
	ls := resticRun(t, r, "ls", "latest")
	for _, n := range names {
		if got, want := strings.Contains(ls, "/"+n+"\n"), !re.MatchString(n); got != want {
			t.Errorf("%s: in backup %v, want %v", n, got, want)
		}
	}
}

// TEST_ENV_FILE is a backup.env of a live destination, TEST_IDENTITY its key
func TestLive(t *testing.T) {
	env, _ := os.ReadFile(tool(t, "TEST_ENV_FILE"))
	id, _ := os.ReadFile(os.Getenv("TEST_IDENTITY"))
	r, err := dest(t, string(env), string(id)).Repo(fmt.Sprintf("acc-%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "a"), []byte("hello"), 0o644)
	resticRun(t, r, "init")
	resticRun(t, r, "backup", src)
	if out := resticRun(t, r, "dump", "latest", filepath.Join(src, "a")); !strings.Contains(out, "hello") {
		t.Fatal(out)
	}
}
