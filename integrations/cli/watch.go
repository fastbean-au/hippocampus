package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/spf13/pflag"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fastbean-au/hippocampus/contract"
)

// watchCursorHeader is the response header naming where a stream starts in the service's change
// log. It is the service's hippocampus.cursorHeader, spelled again because the CLI is a separate
// module that sees only the wire.
const watchCursorHeader = "hippocampus-watch-seq"

// watchReconnectDelay and watchReconnectMaxDelay bound --follow's backoff between reconnects. Vars
// so tests can shorten them.
var (
	watchReconnectDelay    = time.Second
	watchReconnectMaxDelay = 30 * time.Second
)

// runWatch follows the store's changes until interrupted, one event per line. It needs the gRPC
// transport: the gateway cannot stream, and the HTTP client says so. --resume replays the change log
// after --after-seq first, which the service refuses when it keeps no change log.
//
// --follow keeps the watch going across a dropped connection or a restarting instance. It remembers
// the last seq it passed - from each event, progress events included, and from the response header
// before any event arrives - and reconnects resuming after it, so nothing between the two streams is
// missed or printed twice. It needs the change log, since without one there is no cursor to resume
// from; a cursor the log has since removed ends the watch, because only a re-read can recover.
func runWatch(ctx context.Context, client contract.HippocampusClient, fs *pflag.FlagSet, r *renderer) error {
	var kinds []contract.CallbackKind

	for _, value := range strs(fs, "kind") {
		kind, err := callbackKindNamed(value, "kind")
		if err != nil {
			return err
		}

		kinds = append(kinds, kind)
	}

	request := &contract.WatchRequest{
		Kinds:    kinds,
		Resume:   b(fs, "resume"),
		AfterSeq: i64(fs, "after-seq"),
	}

	follow := b(fs, "follow")
	delay := watchReconnectDelay

CONNECT:
	for {
		cursor, sent, err := watchOnce(ctx, client, request, follow, r)

		switch {

		case ctx.Err() != nil:
			return nil

		case !follow:
			return err

		case err != nil && !reconnectable(err):
			return err

		}

		// A stream that delivered anything was a working connection, so the next failure starts the
		// backoff again rather than waiting as long as the last outage did.
		if sent {
			delay = watchReconnectDelay
		}

		if !r.json {
			r.line("stream ended; reconnecting in %s, resuming after #%d", delay, cursor)
		}

		select {

		case <-ctx.Done():
			return nil

		case <-time.After(delay):

		}

		delay = min(delay*2, watchReconnectMaxDelay)

		request = &contract.WatchRequest{Kinds: kinds, Resume: true, AfterSeq: cursor}

		continue CONNECT
	}
}

// watchOnce runs one stream to its end and returns the last seq it passed and whether it delivered
// anything. A stream the service ended cleanly returns no error.
func watchOnce(
	ctx context.Context,
	client contract.HippocampusClient,
	request *contract.WatchRequest,
	follow bool,
	r *renderer,
) (int64, bool, error) {
	cursor := request.GetAfterSeq()

	stream, err := client.Watch(ctx, request)
	if err != nil {
		return cursor, false, err
	}

	if follow {
		header, err := stream.Header()
		if err != nil {
			return cursor, false, err
		}

		values := header.Get(watchCursorHeader)

		if len(values) == 0 {
			return cursor, false, fmt.Errorf("--follow needs the service's change log (watch.changeLog.enabled), which it does not keep")
		}

		start, err := strconv.ParseInt(values[0], 10, 64)
		if err != nil {
			return cursor, false, fmt.Errorf("the service sent an unreadable %s header %q: %w", watchCursorHeader, values[0], err)
		}

		cursor = start
	}

	sent := false

	for {
		event, err := stream.Recv()

		switch {

		case err == nil:

		case ctx.Err() != nil, errors.Is(err, io.EOF):
			// Interrupted, which is how a watch is meant to end, or ended by the service.
			return cursor, sent, nil

		default:
			return cursor, sent, err

		}

		sent = true

		if event.GetSeq() > cursor {
			cursor = event.GetSeq()
		}

		if err := r.renderWatchEvent(event); err != nil {
			return cursor, sent, err
		}
	}
}

// reconnectable reports whether --follow should reconnect after an error: a connection that dropped
// or an instance shutting down, not a refusal that would only be repeated.
func reconnectable(err error) bool {
	switch status.Code(err) {

	case codes.Unavailable, codes.Aborted:
		return true

	}

	return false
}
