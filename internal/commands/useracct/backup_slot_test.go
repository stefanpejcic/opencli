package useracct

import (
	"testing"
	"time"

	"opencli/internal/conf"
)

func TestBackupSlotsHoldTheThird(t *testing.T) {
	oldDir, oldPoll := conf.LockDir, backupSlotPoll
	conf.LockDir, backupSlotPoll = t.TempDir(), 5*time.Millisecond
	defer func() { conf.LockDir, backupSlotPoll = oldDir, oldPoll }()
	first := waitBackupSlot(func() { t.Error("the first one waited") })
	defer waitBackupSlot(func() { t.Error("the second one waited") })()
	told := 0
	got := make(chan func())
	waiting := make(chan struct{})
	go func() { got <- waitBackupSlot(func() { told++; close(waiting) }) }()
	<-waiting
	select {
	case <-got:
		t.Fatal("a third backup started")
	case <-time.After(40 * time.Millisecond):
	}
	first()
	(<-got)()
	if told != 1 {
		t.Errorf("told %d times", told)
	}
}
