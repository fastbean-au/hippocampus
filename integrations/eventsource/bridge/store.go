package bridge

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/fastbean-au/hippocampus/observability"
	log "github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fastbean-au/hippocampus/contract"
)

// hippocampusClient is the narrow slice of the generated Hippocampus client the Store needs, so
// tests can substitute a fake. contract.HippocampusClient satisfies it.
//
// It names seven RPCs and no more, deliberately: this interface IS the module's statement of what a
// bridge is permitted to do to a store. A bridge writes memories, opens the events they belong to,
// relates them to each other, reinforces what an upstream stream tells it was engaged with, honours
// an upstream deletion, and seeds a store from an upstream that already has history. It does not
// list, search, export, summarise, or clear. Dial hands back the whole generated client, so this declaration is the only
// thing standing between an adapter and Purge - widening it wants a reason in the commit message.
//
// StoreMemories grants nothing StoreMemory did not: it is the same write, the same validation and
// the same TierWriter, applied to many memories in one call rather than one call each. It is here
// because a polled source hands back a page at a time - a feed poll is a hundred posts - and a call
// per post spent a round trip, an interceptor chain, a rate-limit token and a transaction on each.
//
// ImportBatch is the one that deserves its reason here. It is a full-state upsert that carries
// recall history, which StoreMemory deliberately refuses to (a fresh memory is never pre-reinforced,
// or a create could arrive already unforgettable). A bridge reading a source that reports engagement
// it did not witness - a ranked feed that hands back a post's like count, say - has no other way to
// express "this was returned to N times", and the alternative encodings all lie: significance says
// the author mattered more, and issuing N recalls both resets the decay clock to now and hammers the
// service. It is TierWriter, the same tier StoreMemory already needs, so it grants no new privilege.
type hippocampusClient interface {
	StoreMemory(ctx context.Context, in *contract.Memory, opts ...grpc.CallOption) (*contract.StoreMemoryResponse, error)
	StoreMemories(ctx context.Context, in *contract.StoreMemoriesRequest, opts ...grpc.CallOption) (*contract.StoreMemoriesResponse, error)
	StoreEvent(ctx context.Context, in *contract.Event, opts ...grpc.CallOption) (*contract.StoreEventResponse, error)
	RecallMemories(ctx context.Context, in *contract.RecallMemoriesRequest, opts ...grpc.CallOption) (*contract.GetMemoriesResponse, error)
	DeleteMemories(ctx context.Context, in *contract.DeleteMemoriesRequest, opts ...grpc.CallOption) (*contract.GeneralResponse, error)
	ImportBatch(ctx context.Context, in *contract.ImportBatchRequest, opts ...grpc.CallOption) (*contract.ImportBatchResponse, error)
	LinkMemories(ctx context.Context, in *contract.LinkMemoriesRequest, opts ...grpc.CallOption) (*contract.GeneralResponse, error)
}

// Store turns delivered broker messages into Hippocampus memories and writes them over gRPC. It is
// the piece every broker adapter shares: an adapter's consume loop normalises each native delivery
// into a Message and calls Handle, using Handle's error return to decide whether to ack or
// nack/redeliver the delivery.
type Store struct {
	client      hippocampusClient
	transformer Transformer
	callTimeout time.Duration

	// batchUnsupported latches when the service answers StoreMemories with Unimplemented, which is
	// how a build predating that RPC presents. A Store is shared by an adapter's goroutines, hence
	// the atomic.
	batchUnsupported atomic.Bool

	// broker names which adapter this Store serves, and is the one attribute that distinguishes the
	// four bridges' metrics when several ship to the same collector.
	broker string
}

// NewStore builds a Store from a Hippocampus client, a Transformer, and a per-message call timeout
// (<= 0 means no per-call bound beyond the caller's context). The broker name is stamped on every
// metric this Store records; an empty one reports "unknown" rather than an empty label, which is
// harder to spot in a query.
func NewStore(client hippocampusClient, transformer Transformer, callTimeout time.Duration, broker string) *Store {
	if broker == "" {
		broker = "unknown"
	}

	return &Store{
		client:      client,
		transformer: transformer,
		callTimeout: callTimeout,
		broker:      broker,
	}
}

// Transformer returns the Transformer this Store was built with.
//
// It exists for an adapter with a SECOND source of messages - one that does not arrive over the
// broker - so it can map them through the very same instance rather than a separately-configured
// one that is merely meant to match. The Bluesky adapter's curated-feed mode is the case: a post
// read over HTTP must be filtered, bounded and clamped exactly as one read off the firehose, and
// sharing the instance is what makes that true by construction instead of by review.
func (s *Store) Transformer() Transformer {
	return s.transformer
}

// Handle transforms one message and stores every memory it yields. It returns an error only when a
// delivery could not be durably handled - a Transformer failure or a store transport error - so the
// caller can nack/redeliver; a memory dropped for significance below the service's threshold
// (StoreMemoryResponse.Rejected) is a successful outcome, logged at debug and not an error. A
// Transformer that yields no memories is a successful no-op (the message is intentionally dropped).
func (s *Store) Handle(ctx context.Context, msg Message) error {
	log.Trace("Store.Handle()")

	return s.handle(ctx, msg, nil)
}

// HandleReopening is Handle for a caller that can recreate an event the store has consolidated: a
// memory refused with FailedPrecondition for naming an event the store no longer holds is retried
// once, after reopen has recreated that event.
//
// The retry has to happen in here rather than around a second Handle. The message's outcome is
// recorded once its memories are settled, and a caller that retried the whole message counted the
// refusal it then recovered from as a failed message. On the Bluesky demo that was ~16% of
// messages, every one of them stored, and HippocampusBridgeWriteFailing firing critical on it.
func (s *Store) HandleReopening(ctx context.Context, msg Message, reopen func(ctx context.Context, eventId string) error) error {
	log.Trace("Store.HandleReopening()")

	return s.handle(ctx, msg, reopen)
}

// handle is Handle and HandleReopening; a nil reopen never retries.
func (s *Store) handle(ctx context.Context, msg Message, reopen func(ctx context.Context, eventId string) error) error {
	start := time.Now()

	mems, err := s.transformer.Transform(msg)
	if err != nil {
		s.record(ctx, OutcomeFailed, start)

		return fmt.Errorf("transforming message on subject %q: %w", msg.Subject, err)
	}

	// A Transformer yielding nothing filtered the message deliberately, which is a different thing
	// from one that failed and a different thing again from one the service declined - hence three
	// non-failure outcomes rather than a success bool. See the outcome constants.
	if len(mems) == 0 {
		s.record(ctx, OutcomeFiltered, start)

		return nil
	}

	// The message's outcome is the WORST of its memories': a message yielding three memories of
	// which one failed has not been durably handled, and the adapter is about to redeliver it. See
	// worstOutcome for how the three non-failures rank against each other.
	outcome := OutcomeStored

	for i, v := range mems {
		if v == nil {
			continue
		}

		stored, err := s.store(ctx, v)

		// The store consolidated the event this memory names after the caller last saw it. One
		// reopen and one retry; a second refusal means something other than that race, and fails
		// the message like any other error.
		if err != nil && reopen != nil && status.Code(err) == codes.FailedPrecondition && v.GetEventId() != "" {
			if reopenErr := reopen(ctx, v.GetEventId()); reopenErr != nil {
				s.record(ctx, OutcomeFailed, start)

				return fmt.Errorf("reopening event %q for memory %d of %d from subject %q: %w", v.GetEventId(), i+1, len(mems), msg.Subject, reopenErr)
			}

			stored, err = s.store(ctx, v)
		}

		if err != nil {
			// A memory the store already holds is DURABLY HANDLED, which is what every adapter here
			// needs it to mean: they all ack after the write, so a redelivery re-presents a message
			// that was already stored, and an id derived from the upstream record (the Bluesky
			// bridge's at:// URI) makes that a duplicate rather than a second copy. Returning it as
			// an error told the adapter to redeliver a frame that can never store, which on the
			// Bluesky demo became a permanent wedge: retry, drop the connection, resume from the
			// same cursor, be handed the same record, forever. Every other write path in this
			// package (storeEach, StoreMemories, EnsureEvent) had always read it this way.
			if status.Code(err) == codes.AlreadyExists {
				s.recordExisting(ctx)

				outcome = worstOutcome(outcome, OutcomeExists)

				continue
			}

			s.record(ctx, OutcomeFailed, start)

			return fmt.Errorf("storing memory %d of %d from subject %q: %w", i+1, len(mems), msg.Subject, err)
		}

		if !stored {
			outcome = worstOutcome(outcome, OutcomeRejected)
		}
	}

	s.record(ctx, outcome, start)

	return nil
}

// worstOutcome picks the more notable of two non-failure message outcomes, so a message yielding
// several memories reports the one an operator would want to see rather than whichever came last.
//
// Stored is the baseline; "exists" beats it because nothing was written; "rejected" beats both
// because the service actively declined a memory, which is the decay model doing something rather
// than the bridge repeating itself. Failure never reaches here - it returns from Handle.
func worstOutcome(current string, next string) string {
	if outcomeRank[next] > outcomeRank[current] {
		return next
	}

	return current
}

// outcomeRank is package-level rather than built per call: this runs once per memory on a stream
// that can carry hundreds of messages a second.
var outcomeRank = map[string]int{
	OutcomeStored:   0,
	OutcomeExists:   1,
	OutcomeRejected: 2,
}

// recordExisting counts one memory the store already held.
func (s *Store) recordExisting(ctx context.Context) {
	tel.memories.Add(ctx, 1, observability.WithGroup(
		attribute.String(attrBroker, s.broker),
		attribute.String(attrOutcome, OutcomeExists),
	))
}

// RecordOversized counts one message the adapter's broker client refused for exceeding its packet
// size cap. It records no duration: the message was never read, let alone handled.
func (s *Store) RecordOversized(ctx context.Context) {
	tel.messages.Add(ctx, 1, observability.WithGroup(
		attribute.String(attrBroker, s.broker),
		attribute.String(attrOutcome, OutcomeOversized),
	))
}

// record reports one message's outcome and how long handling it took.
func (s *Store) record(ctx context.Context, outcome string, start time.Time) {
	attrs := observability.WithGroup(
		attribute.String(attrBroker, s.broker),
		attribute.String(attrOutcome, outcome),
	)

	tel.messages.Add(ctx, 1, attrs)
	tel.storeDuration.Record(ctx, time.Since(start).Seconds(), attrs)
}

// store issues one StoreMemory RPC, bounding it by callTimeout when configured. The bool reports
// whether the memory was RETAINED: false means the service declined it for insignificance, which is
// a success for the caller (nothing to redeliver) but a different outcome to report.
func (s *Store) store(ctx context.Context, mem *contract.Memory) (bool, error) {
	if s.callTimeout > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, s.callTimeout)
		defer cancel()
	}

	resp, err := s.client.StoreMemory(ctx, mem)
	if err != nil {
		return false, err
	}

	attrs := observability.WithGroup(attribute.String(attrBroker, s.broker))

	if resp.GetRejected() {
		log.WithFields(log.Fields{
			"significance": mem.GetSignificance(),
			"group":        mem.GetGroup(),
		}).
			Debug("memory dropped below minimum significance")

		tel.memories.Add(ctx, 1, observability.WithGroup(
			attribute.String(attrBroker, s.broker),
			attribute.String(attrOutcome, OutcomeRejected),
		))

		return false, nil
	}

	log.WithFields(log.Fields{
		"id":    resp.GetId(),
		"group": mem.GetGroup(),
	}).
		Trace("stored memory")

	tel.memories.Add(ctx, 1, observability.WithGroup(
		attribute.String(attrBroker, s.broker),
		attribute.String(attrOutcome, OutcomeStored),
	))

	// Mirrors the service's own memory.body_bytes, so a bridge's write-size distribution can be
	// compared with what the store ended up holding.
	tel.bodyBytes.Record(ctx, int64(len(mem.GetBody())), attrs)

	return true, nil
}
