package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
)

// Waking the change log's readers (TODO-3 item 209).
//
// Each instance's reader polls the log (hippocampus/watchlog.go), so a change reaches a watcher up
// to a poll interval after it commits. Where the dialect can notify - PostgreSQL's LISTEN/NOTIFY,
// and nothing on MySQL, MariaDB or SQLite - the transaction that records a change also sends a
// notification, and a reader holding a listening connection reads the log as soon as it arrives.
//
// Three properties make this an addition under the cursor rather than a second feed.
//
//  1. The notification CARRIES NOTHING but the schema it came from. It says "read the log", and the
//     reader reads it exactly as a poll would - the cursor, the gap handling and every client are
//     untouched. Notifications sent in one transaction collapse to one, and a reader woken while
//     a read is already pending is not queued twice, so a burst costs one read, not one per row.
//
//  2. It is sent FROM THE CHANGE'S OWN TRANSACTION, and PostgreSQL delivers it at commit. A reader
//     woken by it can therefore see the row; one that a rollback would have woken never is.
//
//  3. The poll STAYS, as the fallback for everything a notification can miss: a listener that has
//     dropped and not yet reconnected, a dialect with no notification, and a gap the reader is
//     holding for a seq that rolled back (which sends nothing). The listener wakes the reader
//     whenever it (re)connects, since whatever committed while it was not listening sent nothing it
//     heard.
//
// The listening connection comes from the pool and is held for the life of the reader, so it counts
// against storage.pool.maxOpenConns as the instance lock's does. A pool too small to spare it -
// fewer than minPoolForListener connections - is left to the poll, with a warning, rather than
// starved of the connections the RPCs need.

// changeNotifyChannel is the channel the change log's notifications are sent on.
const changeNotifyChannel = "hippocampus_changes"

// minPoolForListener is the smallest bounded pool a listener is taken from: one connection for the
// instance lock a consolidator pins, one for the listener, and one left for everything else.
const minPoolForListener = 3

// changeListenRetry and changeListenRetryMax bound the backoff between attempts to (re)establish a
// listener: doubled on each failure from the first to the second, and reset by a connection that
// was established.
var (
	changeListenRetry    = time.Second
	changeListenRetryMax = 30 * time.Second
)

// ErrNoChangeNotifications is ListenForChanges refusing to listen: the store keeps no change log,
// its dialect has no notification, or its pool cannot spare the connection.
var ErrNoChangeNotifications = errors.New("this store cannot notify the change log's readers")

// ChangeNotifying reports whether this store wakes the change log's readers when a change commits,
// so a reader can listen rather than only poll.
func (d *DB) ChangeNotifying() bool {
	return d.ChangeLogging() && d.dialect().notifyChange != ""
}

// notifyChanges sends the change log's notification through exec, which is the transaction that
// recorded the change, or the pool straight after an AppendChange. A no-op where the dialect has no
// notification.
func (d *DB) notifyChanges(ctx context.Context, exec changeExecer) error {
	statement := d.dialect().notifyChange
	if statement == "" {

		return nil
	}

	if _, err := exec.ExecContext(ctx, statement); err != nil {
		log.Errorf("failed to notify the change log's readers: %s", err.Error())

		return err
	}

	return nil
}

// ListenForChanges holds a listening connection until ctx ends, calling wake whenever a change to
// this store commits and whenever the listener (re)connects. wake must not block; the reader's is a
// send on a one-slot channel. A lost connection is re-established with a backoff, during which the
// reader's poll carries the feed.
//
// It returns nil once ctx ends, and ErrNoChangeNotifications at once when the store cannot notify -
// in which case the reader polls alone.
func (d *DB) ListenForChanges(ctx context.Context, wake func()) error {
	log.Trace("func() db.ListenForChanges")

	if !d.ChangeNotifying() {

		return ErrNoChangeNotifications
	}

	if limit := d.sql.Stats().MaxOpenConnections; limit > 0 && limit < minPoolForListener {
		log.Warnf(
			"storage.pool.maxOpenConns is %d, too few to hold a connection listening for changes "+
				"(%d or more); Watch will hear of changes by polling the change log alone",
			limit,
			minPoolForListener,
		)

		return fmt.Errorf("%w: a pool of %d connections cannot spare one", ErrNoChangeNotifications, limit)
	}

	retry := changeListenRetry

	for {
		established, err := d.listenOnce(ctx, wake)

		if ctx.Err() != nil {

			return nil
		}

		if established {
			retry = changeListenRetry
		}

		log.Warnf("watch: lost the change log's listener, polling until it is back in %s: %v", retry, err)

		select {

		case <-ctx.Done():
			return nil

		case <-time.After(retry):

		}

		retry = min(retry*2, changeListenRetryMax)
	}
}

// listenOnce takes a connection from the pool, listens on it until it fails or ctx ends, and
// discards it: a connection that has listened must not go back to the pool, where a later borrower
// would inherit its subscription. It reports whether the listener was established, which resets
// the caller's backoff.
func (d *DB) listenOnce(ctx context.Context, wake func()) (bool, error) {
	conn, err := d.sql.Conn(ctx)
	if err != nil {

		return false, fmt.Errorf("taking a connection to listen on: %w", err)
	}

	defer func() { _ = conn.Close() }()

	return d.awaitChangeNotifications(ctx, conn, wake)
}
