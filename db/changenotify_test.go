package db

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fastbean-au/hippocampus/types"
)

// Waking the change log's readers (TODO-3 item 209). On PostgreSQL a committed change wakes a
// listener, as does a cycle's completion and the listener's own connection; a store that cannot
// notify refuses to listen, as does a pool too small to spare the connection; a listener that fails
// retries until it is stopped.

// listenForTest runs ListenForChanges until the test ends, counting its wakes into the returned
// channel.
func listenForTest(t *testing.T, d *DB) <-chan struct{} {
	t.Helper()

	wakes := make(chan struct{}, 100)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() {
		done <- d.ListenForChanges(ctx, func() { wakes <- struct{}{} })
	}()

	t.Cleanup(func() {
		cancel()

		if err := <-done; err != nil {
			t.Errorf("ListenForChanges ended with %v, want nil once stopped", err)
		}
	})

	return wakes
}

// expectWake waits up to a second for a wake.
func expectWake(t *testing.T, wakes <-chan struct{}, what string) {
	t.Helper()

	select {

	case <-wakes:

	case <-time.After(time.Second):
		t.Fatalf("no wake within a second of %s", what)

	}
}

// TestACommittedChangeWakesAListener: on a store that notifies, the listener wakes once on
// connecting, then for a write and for a cycle's completion - each delivered at commit.
func TestACommittedChangeWakesAListener(t *testing.T) {
	d, _ := changeLogTestDB(t, ChangeLogPolicy{})

	if !d.ChangeNotifying() {
		t.Skipf("the %s dialect has no change notification", d.dialect().name)
	}

	wakes := listenForTest(t, d)

	expectWake(t, wakes, "listening")

	if _, err := d.CreateMemory(context.Background(), types.Memory{Id: "m1", Body: "x", TimeStamp: 100, Significance: 5}); err != nil {
		t.Fatalf("CreateMemory: %s", err)
	}

	expectWake(t, wakes, "a write")

	if err := d.AppendChange(context.Background(), Change{Kind: CallbackKindSleepCompleted, CycleId: 1}); err != nil {
		t.Fatalf("AppendChange: %s", err)
	}

	expectWake(t, wakes, "a cycle's completion")
}

// TestAStoreThatCannotNotifyRefusesToListen: with the change log off, or on a dialect with no
// notification, ListenForChanges returns at once with ErrNoChangeNotifications.
func TestAStoreThatCannotNotifyRefusesToListen(t *testing.T) {
	d := newTestDB(t)

	if d.ChangeNotifying() {
		t.Fatal("a store with the change log off reports that it notifies")
	}

	if err := d.ListenForChanges(context.Background(), func() {}); !errors.Is(err, ErrNoChangeNotifications) {
		t.Errorf("ListenForChanges with the change log off = %v, want ErrNoChangeNotifications", err)
	}

	d.SetChangeLogPolicy(ChangeLogPolicy{Enabled: true})

	if d.dialect().notifyChange != "" {

		return
	}

	if err := d.ListenForChanges(context.Background(), func() {}); !errors.Is(err, ErrNoChangeNotifications) {
		t.Errorf("ListenForChanges on %s = %v, want ErrNoChangeNotifications", d.dialect().name, err)
	}
}

// notifyingMockDB is a mocked PostgreSQL store with the change log on, which is a store that
// notifies as far as everything before the connection is concerned.
func notifyingMockDB(t *testing.T) (*DB, sqlmock.Sqlmock) {
	t.Helper()

	d, mock := newMockDB(t, driverPostgres)
	d.changeLogTable = true
	d.SetChangeLogPolicy(ChangeLogPolicy{Enabled: true})

	return d, mock
}

// TestASmallPoolIsLeftToThePoll: a pool that cannot spare a connection beside the instance lock
// and the work is not listened on, since holding one would starve the RPCs.
func TestASmallPoolIsLeftToThePoll(t *testing.T) {
	d, _ := notifyingMockDB(t)

	d.SetPoolLimits(minPoolForListener-1, 0)

	if err := d.ListenForChanges(context.Background(), func() {}); !errors.Is(err, ErrNoChangeNotifications) {
		t.Errorf("ListenForChanges on a pool of %d = %v, want ErrNoChangeNotifications", minPoolForListener-1, err)
	}
}

// TestAFailedListenerRetriesUntilStopped: a listener that cannot be established - here a connection
// that is not pgx's - wakes nothing, retries rather than giving up, and returns nil when stopped.
func TestAFailedListenerRetriesUntilStopped(t *testing.T) {
	d, _ := notifyingMockDB(t)

	woken := false
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() {
		done <- d.ListenForChanges(ctx, func() { woken = true })
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {

	case err := <-done:
		if err != nil {
			t.Errorf("ListenForChanges = %v, want nil once stopped", err)
		}

	case <-time.After(time.Second):
		t.Fatal("ListenForChanges did not return once stopped")

	}

	if woken {
		t.Error("a listener that never connected woke the reader")
	}
}

// TestTheNotificationIsSentWithTheChange: on PostgreSQL the notification is a statement inside the
// change's own transaction, after its row, so it is delivered when - and only if - the row commits.
func TestTheNotificationIsSentWithTheChange(t *testing.T) {
	d, mock := notifyingMockDB(t)

	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO ` + changeLogTable).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`pg_notify\('` + changeNotifyChannel + `', current_schema\(\)\)`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()

	tx, err := d.sql.Begin()
	if err != nil {
		t.Fatalf("Begin: %s", err)
	}

	if err := d.logChanges(tx, []CallbackDelivery{{Kind: CallbackKindMemoryStored}}); err != nil {
		t.Fatalf("logChanges: %s", err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %s", err)
	}

	expectationsMet(t, mock)
}
