package reseller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"opencli/internal/conf"
	"opencli/internal/ojson"
)

func TestUpdatesAtOnceKeepEachOther(t *testing.T) {
	conf.LockDir = t.TempDir()
	file := filepath.Join(t.TempDir(), "r.json")
	os.WriteFile(file, []byte(`{"max_accounts":3}`), 0o644)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Update(file, func(o *ojson.Object) { o.Set("k"+strconv.Itoa(i), json.Number("1")) }); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	o, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		if !o.Has("k" + strconv.Itoa(i)) {
			t.Errorf("k%d is lost", i)
		}
	}
	if o.Str("max_accounts") != "3" && num(o, "max_accounts") != 3 {
		t.Error("the limit is lost")
	}
}

func TestOneNewAccountAtATime(t *testing.T) {
	conf.LockDir = t.TempDir()
	unlock := conf.Lock(AccountsLock("resa"))
	if _, ok := conf.TryLock(AccountsLock("resa")); ok {
		t.Error("two accounts of a reseller are checked at once")
	}
	free, ok := conf.TryLock(AccountsLock("resb"))
	if !ok {
		t.Error("another reseller has to wait")
	}
	free()
	unlock()
	if again, ok := conf.TryLock(AccountsLock("resa")); !ok {
		t.Error("the lock stays after the first is done")
	} else {
		again()
	}
}
