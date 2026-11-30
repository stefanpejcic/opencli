package sentinel

import (
	"strings"
	"testing"
)

// real lines from a server with SMTP_BLOCK on, plus ones the check has to ignore
const smtpBlockKlog = `2026-11-30T14:58:14+0000 openpanel kernel: Firewall: *TCP_OUT Blocked* IN= OUT=eth0 SRC=188.40.166.168 DST=10.0.2.100 LEN=60 TOS=0x00 PREC=0x00 TTL=64 ID=65060 DF PROTO=TCP SPT=32846 DPT=25 WINDOW=65280 RES=0x00 SYN URGP=0 UID=1004 GID=1004
2026-11-30T14:58:16+0000 openpanel kernel: Firewall: *TCP6OUT Blocked* IN= OUT=eth0 SRC=2a01:04f8:0121:50a9:0000:0000:0000:000a DST=2a00:1450:400c:0c1d:0000:0000:0000:001a LEN=80 TC=0 HOPLIMIT=64 FLOWLBL=367628 PROTO=TCP SPT=39220 DPT=25 WINDOW=64320 RES=0x00 SYN URGP=0 UID=1004 GID=1004
2026-11-30T15:30:45+0000 openpanel kernel: Firewall: *TCP_OUT Blocked* IN= OUT=eth0 SRC=188.40.166.168 DST=64.233.167.26 LEN=60 TOS=0x00 PREC=0x00 TTL=64 ID=27706 DF PROTO=TCP SPT=39868 DPT=25 WINDOW=65280 RES=0x00 SYN URGP=0 UID=1004 GID=1004
2026-11-30T15:31:00+0000 openpanel kernel: Firewall: *TCP_OUT Blocked* IN= OUT=eth0 SRC=188.40.166.168 DST=64.233.167.26 LEN=60 TOS=0x00 PREC=0x00 TTL=64 ID=27707 DF PROTO=TCP SPT=39870 DPT=25 WINDOW=65280 RES=0x00 SYN URGP=0 UID=1009 GID=1009
2026-11-30T15:31:05+0000 openpanel kernel: Firewall: *TCP_OUT Blocked* IN= OUT=eth0 SRC=188.40.166.168 DST=1.2.3.4 LEN=60 TOS=0x00 PREC=0x00 TTL=64 ID=1 DF PROTO=TCP SPT=25 DPT=8443 WINDOW=65280 RES=0x00 SYN URGP=0 UID=1004 GID=1004
2026-11-30T15:31:06+0000 openpanel kernel: Firewall: *TCP_IN Blocked* IN=eth0 OUT= SRC=5.6.7.8 DST=188.40.166.168 LEN=60 PROTO=TCP SPT=40000 DPT=25 WINDOW=65280 RES=0x00 SYN URGP=0
2026-11-30T15:31:07+0000 openpanel kernel: Firewall: *UDP_OUT Blocked* IN= OUT=eth0 SRC=188.40.166.168 DST=9.9.9.9 LEN=60 PROTO=UDP SPT=40000 DPT=25 LEN=40 UID=1004 GID=1004
2026-11-30T15:31:08+0000 openpanel kernel: oom-kill:constraint=CONSTRAINT_MEMCG,pid=25
`

func TestParseSMTPBlockedGroupsByUID(t *testing.T) {
	hits := parseSMTPBlocked(smtpBlockKlog, map[string]bool{"25": true})
	if len(hits) != 2 {
		t.Fatalf("got %d users, want 2: %+v", len(hits), hits)
	}
	a, b := hits[0], hits[1]
	if a.uid != "1004" || a.attempts != 3 || len(a.dsts) != 3 {
		t.Fatalf("first user = %+v, want uid 1004 with 3 attempts to 3 servers", a)
	}
	if a.first == "" || a.last == "" || a.first == a.last {
		t.Fatalf("first/last not set from the timestamps: %q %q", a.first, a.last)
	}
	if b.uid != "1009" || b.attempts != 1 || len(b.dsts) != 1 || b.first != b.last {
		t.Fatalf("second user = %+v, want uid 1009 with 1 attempt", b)
	}
}

func TestParseSMTPBlockedFollowsSMTPPorts(t *testing.T) {
	if hits := parseSMTPBlocked(smtpBlockKlog, map[string]bool{"587": true}); len(hits) != 0 {
		t.Fatalf("port 587 only should match nothing, got %+v", hits)
	}
	klog := strings.Replace(smtpBlockKlog, "DPT=8443", "DPT=465", 1)
	hits := parseSMTPBlocked(klog, map[string]bool{"25": true, "465": true})
	if len(hits) != 2 || hits[0].attempts != 4 {
		t.Fatalf("with 465 covered uid 1004 should have 4 attempts, got %+v", hits[0])
	}
}

func TestParseSMTPBlockedWithoutUID(t *testing.T) {
	klog := "2026-11-30T15:31:00+0000 host kernel: Firewall: *TCP_OUT Blocked* IN= OUT=eth0 SRC=1.1.1.1 DST=2.2.2.2 PROTO=TCP SPT=1 DPT=25 SYN URGP=0 \n"
	hits := parseSMTPBlocked(klog, map[string]bool{"25": true})
	if len(hits) != 1 || hits[0].uid != "" {
		t.Fatalf("got %+v, want one hit with an empty uid", hits)
	}
	if who, panel := smtpHitWho("", nil); panel || !strings.Contains(who, "DROP_UID_LOGGING") {
		t.Fatalf("who = %q, panel = %v", who, panel)
	}
}

func TestSMTPBlockSettings(t *testing.T) {
	on, ports := smtpBlockSettings([]string{`# SMTP_BLOCK = "1"`, `SMTP_BLOCK = "1"`, `SMTP_PORTS = "25, 465"`})
	if !on || !ports["25"] || !ports["465"] || len(ports) != 2 {
		t.Fatalf("on = %v, ports = %v", on, ports)
	}
	on, ports = smtpBlockSettings([]string{`SMTP_BLOCK = "0"`, `SMTP_PORTS = ""`})
	if on || !ports["25"] || len(ports) != 1 {
		t.Fatalf("off case: on = %v, ports = %v", on, ports)
	}
	if on, _ := smtpBlockSettings(nil); on {
		t.Fatal("no csf.conf must read as off")
	}
}

func TestSMTPHitWho(t *testing.T) {
	// uid 0 exists everywhere and is never a panel account
	if who, panel := smtpHitWho("0", map[string]bool{"stefan": true}); who != "system user root" || panel {
		t.Fatalf("who = %q, panel = %v", who, panel)
	}
	if who, panel := smtpHitWho("0", map[string]bool{"root": true}); who != "root" || !panel {
		t.Fatalf("who = %q, panel = %v", who, panel)
	}
	if who, panel := smtpHitWho("4294967", nil); who != "UID 4294967" || panel {
		t.Fatalf("who = %q, panel = %v", who, panel)
	}
}

func TestSMTPHitLine(t *testing.T) {
	h := &smtpHit{attempts: 14, dsts: map[string]bool{"a": true, "b": true}, first: "2026-11-30 14:58", last: "2026-11-30 15:30"}
	if got, want := smtpHitLine("stefan", h), "- stefan: at least 14 attempts to 2 mail servers, 2026-11-30 14:58 to 2026-11-30 15:30"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	h = &smtpHit{attempts: 1, dsts: map[string]bool{"a": true}, first: "2026-11-30 14:58", last: "2026-11-30 14:58"}
	if got, want := smtpHitLine("stefan", h), "- stefan: at least 1 attempt to 1 mail server, at 2026-11-30 14:58"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
