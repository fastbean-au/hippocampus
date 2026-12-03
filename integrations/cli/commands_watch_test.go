package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/fastbean-au/hippocampus/contract"
)

// watchFlags parses args against the watch command's own flags.
func watchFlags(t *testing.T, args ...string) *pflag.FlagSet {
	t.Helper()

	fs := pflag.NewFlagSet("watch", pflag.ContinueOnError)
	commands()["watch"].flags(fs)

	if err := fs.Parse(args); err != nil {
		t.Fatalf("parsing %v: %s", args, err)
	}

	return fs
}

var watchedEvents = []*contract.WatchEvent{
	{
		Kind:  contract.CallbackKind_CALLBACK_KIND_MEMORY_STORED,
		Time:  1,
		Items: []*contract.WatchItem{{Id: "m1", Group: "g"}},
	},
	{
		Kind:    contract.CallbackKind_CALLBACK_KIND_MEMORY_FORGOTTEN,
		Cause:   contract.DeleteCause_DELETE_CAUSE_CONSOLIDATION,
		Time:    2,
		Items:   []*contract.WatchItem{{Id: "m1"}, {Id: "m2"}},
		Dropped: 3,
	},
	{
		Kind:  contract.CallbackKind_CALLBACK_KIND_SLEEP_COMPLETED,
		Time:  3,
		Cycle: &contract.CycleReport{MemoriesConsolidated: 2},
	},
}

func TestRunWatchRendersEachEventOnALine(t *testing.T) {
	client := &fakeClient{watchEvents: watchedEvents}

	var out bytes.Buffer

	fs := watchFlags(t, "--kind", "memory-stored", "--kind", "memory-forgotten", "--kind", "sleep")

	if err := runWatch(context.Background(), client, fs, &renderer{out: &out}); err != nil {
		t.Fatalf("runWatch: %s", err)
	}

	request, ok := client.req.(*contract.WatchRequest)
	if !ok || len(request.GetKinds()) != 3 || request.GetKinds()[2] != contract.CallbackKind_CALLBACK_KIND_SLEEP_COMPLETED {
		t.Errorf("the request is %v, want the three kinds named", client.req)
	}

	text := out.String()

	for _, want := range []string{"memory-stored  m1", "memory-forgotten (consolidation)  m1, m2", "3 events dropped", "consolidated 2"} {
		if !strings.Contains(text, want) {
			t.Errorf("the output does not contain %q:\n%s", want, text)
		}
	}
}

func TestRunWatchWritesOneJSONObjectPerLine(t *testing.T) {
	var out bytes.Buffer

	if err := runWatch(context.Background(), &fakeClient{watchEvents: watchedEvents}, watchFlags(t), &renderer{out: &out, json: true}); err != nil {
		t.Fatalf("runWatch: %s", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")

	if len(lines) != len(watchedEvents) {
		t.Fatalf("wrote %d lines for %d events:\n%s", len(lines), len(watchedEvents), out.String())
	}

	for _, line := range lines {
		if !strings.HasPrefix(line, "{") || !strings.HasSuffix(line, "}") {
			t.Errorf("a line is not one JSON object: %s", line)
		}
	}
}

func TestRunWatchResumesFromACursor(t *testing.T) {
	client := &fakeClient{watchEvents: []*contract.WatchEvent{{
		Kind:  contract.CallbackKind_CALLBACK_KIND_MEMORY_STORED,
		Time:  1,
		Seq:   43,
		Items: []*contract.WatchItem{{Id: "m1"}},
	}}}

	var out bytes.Buffer

	if err := runWatch(context.Background(), client, watchFlags(t, "--resume", "--after-seq", "42"), &renderer{out: &out}); err != nil {
		t.Fatalf("runWatch: %s", err)
	}

	request, ok := client.req.(*contract.WatchRequest)
	if !ok || !request.GetResume() || request.GetAfterSeq() != 42 {
		t.Errorf("the request is %v, want a resume after 42", client.req)
	}

	if !strings.Contains(out.String(), "#43  memory-stored  m1") {
		t.Errorf("the output does not carry the event's seq:\n%s", out.String())
	}
}

func TestRunWatchRefusesAnUnknownKind(t *testing.T) {
	if err := runWatch(context.Background(), &fakeClient{}, watchFlags(t, "--kind", "everything"), &renderer{out: &bytes.Buffer{}}); err == nil {
		t.Error("an unknown kind was accepted")
	}
}

// TestWatchIsExemptFromTheRequestTimeout: --timeout-seconds would end a watch after thirty seconds.
func TestWatchIsExemptFromTheRequestTimeout(t *testing.T) {
	if !commands()["watch"].streaming {
		t.Error("watch is not marked streaming, so the per-request timeout ends it")
	}
}

// TestTheHTTPTransportRefusesWatch: the gateway cannot stream, so the HTTP client says so rather
// than issuing a request no route answers.
func TestTheHTTPTransportRefusesWatch(t *testing.T) {
	_, err := echoGatewayClient(t).Watch(context.Background(), &contract.WatchRequest{})

	if status.Code(err) != codes.Unimplemented {
		t.Errorf("Watch over HTTP = %v, want Unimplemented", err)
	}
}

// scriptedStream is one Watch stream: its starting header, its events, and how it ends.
type scriptedStream struct {
	grpc.ClientStream

	header metadata.MD
	events []*contract.WatchEvent
	end    error
}

func (s *scriptedStream) Header() (metadata.MD, error) {
	return s.header, nil
}

func (s *scriptedStream) Recv() (*contract.WatchEvent, error) {
	if len(s.events) == 0 {
		return nil, s.end
	}

	event := s.events[0]
	s.events = s.events[1:]

	return event, nil
}

// followClient hands out one scripted stream per Watch call and keeps each request; once the script
// runs out it cancels the watch, as an operator's Ctrl-C would.
type followClient struct {
	fakeClient

	streams  []*scriptedStream
	requests []*contract.WatchRequest
	cancel   context.CancelFunc
}

func (f *followClient) Watch(_ context.Context, in *contract.WatchRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[contract.WatchEvent], error) {
	f.requests = append(f.requests, in)

	if len(f.streams) == 0 {
		f.cancel()

		return &scriptedStream{end: context.Canceled}, nil
	}

	stream := f.streams[0]
	f.streams = f.streams[1:]

	return stream, nil
}

// shortenReconnect makes --follow's backoff instant for the test.
func shortenReconnect(t *testing.T) {
	t.Helper()

	delay, maxDelay := watchReconnectDelay, watchReconnectMaxDelay
	watchReconnectDelay, watchReconnectMaxDelay = time.Millisecond, time.Millisecond

	t.Cleanup(func() {
		watchReconnectDelay, watchReconnectMaxDelay = delay, maxDelay
	})
}

// TestRunWatchFollowResumesAcrossADroppedStream: a stream the service drops is reopened resuming
// after the last seq passed - progress included - and a stream that drops before its first event
// resumes from its header's cursor.
func TestRunWatchFollowResumesAcrossADroppedStream(t *testing.T) {
	shortenReconnect(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	unavailable := status.Error(codes.Unavailable, "the service is shutting down")

	client := &followClient{cancel: cancel, streams: []*scriptedStream{
		{
			header: metadata.Pairs(watchCursorHeader, "10"),
			events: []*contract.WatchEvent{
				{Kind: contract.CallbackKind_CALLBACK_KIND_MEMORY_STORED, Seq: 11, Items: []*contract.WatchItem{{Id: "m1"}}},
				{Seq: 15, Progress: true},
			},
			end: unavailable,
		},
		{header: metadata.Pairs(watchCursorHeader, "15"), end: unavailable},
		{
			header: metadata.Pairs(watchCursorHeader, "15"),
			events: []*contract.WatchEvent{{Kind: contract.CallbackKind_CALLBACK_KIND_MEMORY_STORED, Seq: 16, Items: []*contract.WatchItem{{Id: "m2"}}}},
			end:    io.EOF,
		},
	}}

	var out bytes.Buffer

	if err := runWatch(ctx, client, watchFlags(t, "--follow"), &renderer{out: &out}); err != nil {
		t.Fatalf("runWatch: %s", err)
	}

	if len(client.requests) != 4 {
		t.Fatalf("made %d Watch calls, want 4: %v", len(client.requests), client.requests)
	}

	if client.requests[0].GetResume() {
		t.Errorf("the first call resumed: %v", client.requests[0])
	}

	for i, want := range []int64{15, 15, 16} {
		request := client.requests[i+1]

		if !request.GetResume() || request.GetAfterSeq() != want {
			t.Errorf("reconnect %d is %v, want a resume after %d", i+1, request, want)
		}
	}

	text := out.String()

	for _, want := range []string{"#11  memory-stored  m1", "#16  memory-stored  m2", "resuming after #15"} {
		if !strings.Contains(text, want) {
			t.Errorf("the output does not contain %q:\n%s", want, text)
		}
	}

	if strings.Contains(text, "#15  ") {
		t.Errorf("a progress event was printed as a change:\n%s", text)
	}
}

// TestRunWatchFollowStopsOnARefusal: a pruned cursor is answered only by a re-read, so following
// stops rather than retrying it forever.
func TestRunWatchFollowStopsOnARefusal(t *testing.T) {
	shortenReconnect(t)

	client := &followClient{cancel: func() {}, streams: []*scriptedStream{{
		header: metadata.Pairs(watchCursorHeader, "10"),
		end:    status.Error(codes.OutOfRange, "the change log no longer holds seq 10"),
	}}}

	err := runWatch(context.Background(), client, watchFlags(t, "--follow"), &renderer{out: &bytes.Buffer{}})

	if status.Code(err) != codes.OutOfRange || len(client.requests) != 1 {
		t.Errorf("runWatch returned %v after %d calls, want OutOfRange after 1", err, len(client.requests))
	}
}

// TestRunWatchFollowNeedsTheChangeLog: with no cursor header there is nothing to resume from.
func TestRunWatchFollowNeedsTheChangeLog(t *testing.T) {
	client := &followClient{cancel: func() {}, streams: []*scriptedStream{{header: metadata.MD{}, end: io.EOF}}}

	err := runWatch(context.Background(), client, watchFlags(t, "--follow"), &renderer{out: &bytes.Buffer{}})

	if err == nil || !strings.Contains(err.Error(), "watch.changeLog.enabled") {
		t.Errorf("runWatch returned %v, want the change log named", err)
	}
}
