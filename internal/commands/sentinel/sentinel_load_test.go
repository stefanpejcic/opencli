package sentinel

import "testing"

func TestOnlyLimited(t *testing.T) {
	promo := []limitedAccount{{"promobox", "php-fpm", 2}}
	ok := loadState{cpu: 30, cores: 18, io: 3, outside: 4, limited: promo}
	if !ok.onlyLimited() {
		t.Error("a limited account on a free server should not alert")
	}
	for name, change := range map[string]func(*loadState){
		"busy CPU":       func(s *loadState) { s.cpu = 85 },
		"disk":           func(s *loadState) { s.io = 40 },
		"memory":         func(s *loadState) { s.mem = 15 },
		"others waiting": func(s *loadState) { s.outside = 19 },
		"no account":     func(s *loadState) { s.limited = nil },
	} {
		s := ok
		change(&s)
		if s.onlyLimited() {
			t.Errorf("%s has to alert", name)
		}
	}
	if got := ok.accounts(); got != "promobox is at its limit of 2 CPU cores (php-fpm)" {
		t.Error(got)
	}
	if ok.reason() != "" || (loadState{io: 40}).reason() == "" {
		t.Error("reason")
	}
}

func TestLoadParsing(t *testing.T) {
	if got := pressureAvg60("some avg10=0.74 avg60=2.88 avg300=2.40 total=5\nfull avg10=0.02 avg60=9.17 avg300=0.13 total=3\n"); got != 2.88 {
		t.Error(got)
	}
	if quotaCores("200000 100000") != 2 || quotaCores("50000 100000") != 0.5 || quotaCores("max 100000") != 0 || quotaCores("") != 0 {
		t.Error("quotaCores")
	}
	a := readThrottle("usage_usec 5\nnr_periods 100\nnr_throttled 10\n")
	if a != (throttle{100, 10}) || !atLimit(a, throttle{120, 20}) || atLimit(a, throttle{120, 19}) || atLimit(a, a) {
		t.Error("throttle")
	}
	if threadState("12 (a) R b) S 1 2") != 'S' || threadState("") != 0 {
		t.Error("threadState")
	}
	if uidOfSlice("/sys/fs/cgroup/user.slice/user-1030.slice/user@1030.service") != "1030" || uidOfSlice("/x") != "" {
		t.Error("uidOfSlice")
	}
}

func TestAccountsAtLimit(t *testing.T) {
	scope := userSlices + "/user-1030.slice/user@1030.service/user.slice/libpod-a.scope"
	limited := map[string]float64{scope: 2, scope + "/container": 2, userSlices + "/user-9.slice": 4}
	if enclosing(scope+"/container/x", limited) != scope+"/container" || enclosing("/sys/fs/cgroup/system.slice/a", limited) != "" {
		t.Error("enclosing")
	}
	got := accountsAtLimit(limited, map[string]map[string]int{scope + "/container": {"php-fpm": 17, "sh": 1}}, func(uid string) string {
		return map[string]string{"1030": "promobox"}[uid]
	})
	if len(got) != 1 || got[0] != (limitedAccount{"promobox", "php-fpm", 2}) {
		t.Errorf("got %v", got)
	}
}
