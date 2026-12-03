package hippocampus

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/fastbean-au/hippocampus/db"
	"github.com/fastbean-au/hippocampus/db/dbtest"
)

// The reader woken by the store's notifications (TODO-3 item 209): on PostgreSQL a write reaches
// the reader as it commits however long the poll interval, and another schema's writes do not wake
// it; over any store, a nudge reads at once, a listener that cannot be held leaves the reader
// polling, and a gap is re-read when its grace runs out rather than at the next poll.

// listeningReader starts a reader over store that polls every ten minutes, so anything it reads
// sooner it read because it was woken, and waits until its listener is up and its startup reads are
// done.
func listeningReader(t *testing.T, store db.Store) *Server {
	t.Helper()

	s := &Server{db: store, changeLogPoll: 10 * time.Minute}
	s.startWatch()

	t.Cleanup(s.stopChangeReader)

	deadline := time.Now().Add(5 * time.Second)

	for s.changes.woken.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the reader's listener never came up")
		}

		time.Sleep(time.Millisecond)
	}

	// The read the listener's connection prompted, and the one the loop starts with.
	time.Sleep(100 * time.Millisecond)

	return s
}

// notifyingStore opens a store recording a change log, skipping the test where it cannot notify.
func notifyingStore(t *testing.T) *db.DB {
	t.Helper()

	store := dbtest.Open(t)
	store.SetChangeLogPolicy(db.ChangeLogPolicy{Enabled: true})

	if !store.ChangeNotifying() {
		t.Skip("this store's dialect has no change notification; the reader polls")
	}

	return store
}

// TestAWriteReachesTheReaderWithoutAPoll: with a poll interval of minutes, a write reaches the
// reader - and so every watcher - within a second of committing.
func TestAWriteReachesTheReaderWithoutAPoll(t *testing.T) {
	t.Parallel()

	store := notifyingStore(t)
	s := listeningReader(t, store)

	start := s.changes.settled.Load()

	createMemories(t, store, "m", 1)

	deadline := time.Now().Add(time.Second)

	for s.changes.settled.Load() <= start {
		if time.Now().After(deadline) {
			t.Fatal("a write did not reach the reader within a second; it waited for the poll")
		}

		time.Sleep(time.Millisecond)
	}
}

// TestAnotherSchemasChangesDoNotWakeTheReader: stores sharing a database in separate schemas share
// the notification channel, and each reader wakes only for its own. Notifications arrive in commit
// order, so by the time this store's write has woken the reader, the other's would have too.
func TestAnotherSchemasChangesDoNotWakeTheReader(t *testing.T) {
	t.Parallel()

	store := notifyingStore(t)
	other := notifyingStore(t)
	s := listeningReader(t, store)

	before := s.changes.woken.Load()

	createMemories(t, other, "other", 1)
	createMemories(t, store, "m", 1)

	deadline := time.Now().Add(time.Second)

	for s.changes.woken.Load() == before {
		if time.Now().After(deadline) {
			t.Fatal("this store's write did not wake the reader")
		}

		time.Sleep(time.Millisecond)
	}

	if woken := s.changes.woken.Load() - before; woken != 1 {
		t.Errorf("the reader was woken %d times for one write of its own, want 1", woken)
	}
}

// listenerStore is a change log the test appends to, with a listener the test drives: listen runs
// as ListenForChanges, and nudges is where the reader's wake is handed over.
type listenerStore struct {
	db.Store

	mu      sync.Mutex
	changes []db.Change

	listen func(ctx context.Context, wake func()) error
}

func (l *listenerStore) ChangeLogging() bool {
	return true
}

func (l *listenerStore) ChangeNotifying() bool {
	return true
}

func (l *listenerStore) ChangeLogHead(_ context.Context) (int64, error) {
	return 0, nil
}

func (l *listenerStore) ListenForChanges(ctx context.Context, wake func()) error {
	return l.listen(ctx, wake)
}

func (l *listenerStore) ReadChanges(_ context.Context, afterSeq int64, _ int64, _ int) ([]db.Change, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	var out []db.Change

	for _, change := range l.changes {
		if change.Seq > afterSeq {
			out = append(out, change)
		}
	}

	return out, nil
}

func (l *listenerStore) append(seq int64) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.changes = append(l.changes, db.Change{Seq: seq, Kind: db.CallbackKindMemoryStored})
}

// TestANudgeReadsAtOnce: a reader polling hourly reads as soon as its listener wakes it, and stops
// its listener when it stops.
func TestANudgeReadsAtOnce(t *testing.T) {
	t.Parallel()

	wakes := make(chan func(), 1)
	stopped := make(chan struct{})

	store := &listenerStore{listen: func(ctx context.Context, wake func()) error {
		wakes <- wake

		<-ctx.Done()
		close(stopped)

		return nil
	}}

	s := &Server{db: store, changeLogPoll: time.Hour}
	s.startWatch()

	wake := <-wakes

	// Let the loop's opening read find nothing, so the change below can only be read on the nudge.
	time.Sleep(50 * time.Millisecond)

	store.append(1)
	wake()

	waitForSettled(t, s, 1)

	s.stopChangeReader()

	select {

	case <-stopped:

	default:
		t.Error("the reader stopped without stopping its listener")

	}
}

// TestAReaderWhoseListenerFailsPolls: a listener the store cannot hold leaves the reader polling,
// and stopping it does not wait on a listener that has already gone.
func TestAReaderWhoseListenerFailsPolls(t *testing.T) {
	t.Parallel()

	store := &listenerStore{listen: func(_ context.Context, _ func()) error {
		return errors.New("no room to listen")
	}}

	s := &Server{db: store, changeLogPoll: 5 * time.Millisecond}
	s.startWatch()

	t.Cleanup(s.stopChangeReader)

	store.append(1)

	waitForSettled(t, s, 1)
}

// TestAHeldGapIsReReadWhenItsGraceRunsOut: a rolled-back seq sends no notification, so with a long
// poll the reader would hold the changes behind it until the next poll; it re-reads when the grace
// runs out instead.
func TestAHeldGapIsReReadWhenItsGraceRunsOut(t *testing.T) {
	t.Parallel()

	now := time.Now()
	reader := &changeReader{interval: time.Hour, gapGrace: 10 * time.Second}

	if wait := reader.nextRead(now); wait != time.Hour {
		t.Errorf("with no gap the reader waits %s, want the poll interval", wait)
	}

	reader.gapSeq = 5
	reader.gapSince = now.Add(-4 * time.Second)

	if wait := reader.nextRead(now); wait != 6*time.Second {
		t.Errorf("with a gap 4s into its grace the reader waits %s, want 6s", wait)
	}

	reader.gapSince = now.Add(-time.Minute)

	if wait := reader.nextRead(now); wait != 0 {
		t.Errorf("with a gap past its grace the reader waits %s, want 0", wait)
	}

	reader.interval = time.Second

	if wait := reader.nextRead(now.Add(-time.Minute + time.Second)); wait != time.Second {
		t.Errorf("with a poll due before the grace runs out the reader waits %s, want the poll interval", wait)
	}
}
