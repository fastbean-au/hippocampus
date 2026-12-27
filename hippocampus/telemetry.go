package hippocampus

import (
	log "github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/fastbean-au/hippocampus/observability"
)

const scopeName = "github.com/fastbean-au/hippocampus/hippocampus"

// tel bundles the tracer and instruments used throughout the service. It is built from the global
// OTEL providers, which delegate to the real providers installed in main when observability is
// enabled and remain no-ops otherwise, so instrumented code paths are always safe to run
// (including from tests that construct a Server directly).
var tel = newTelemetry()

type telemetry struct {
	tracer trace.Tracer

	memoriesStored       metric.Int64Counter
	memoriesRejected     metric.Int64Counter
	memoriesRecalled     metric.Int64Counter
	memoriesDeleted      metric.Int64Counter
	memoriesConsolidated metric.Int64Counter
	memoriesEvicted      metric.Int64Counter
	memoriesExpired      metric.Int64Counter
	memoriesSearched     metric.Int64Counter
	memoryBodyBytes      metric.Int64Histogram
	bytesEvicted         metric.Int64Counter
	externalBytesEvicted metric.Int64Counter

	eventsStored       metric.Int64Counter
	eventsRejected     metric.Int64Counter
	eventsDeleted      metric.Int64Counter
	eventsMerged       metric.Int64Counter
	eventsConsolidated metric.Int64Counter
	eventsEvicted      metric.Int64Counter

	sleeps           metric.Int64Counter
	sleepDuration    metric.Float64Histogram
	capacityPressure metric.Float64Gauge
	usedBytes        metric.Int64Gauge

	// scheduledExportLastSuccess and scheduledExportInterval are published together so a staleness
	// alert can compare the age of the last good backup with how often one is meant to happen,
	// without an interval hard-coded in the rule (TODO-3 item 158).
	scheduledExportLastSuccess metric.Int64Gauge
	scheduledExportInterval    metric.Int64Gauge
	capacityBytes              metric.Int64Gauge
	memoriesRetained           metric.Int64Gauge
	retainedBytes              metric.Int64Gauge
	purges                     metric.Int64Counter

	// The external capacity axis (consolidation.capacityExternalBytes): the payload the store's
	// memories point at in other systems, the target it is held under, and what retention is
	// holding onto out there. Published only when that capacity is configured - the sum is not
	// otherwise measured, and a flat zero would read as an axis that is keeping up rather than one
	// nobody asked for.
	externalBytes         metric.Int64Gauge
	capacityExternalBytes metric.Int64Gauge
	retainedExternalBytes metric.Int64Gauge

	tombstones        metric.Int64Gauge
	tombstonesDeleted metric.Int64Counter

	significanceLevels       metric.Int64Gauge
	significanceLevelsReaped metric.Int64Counter

	ancillaryBytes           metric.Int64Gauge
	ancillaryStructuralBytes metric.Int64Gauge

	// What the counted tables really occupy, against what the store's own accounting believes they
	// occupy. Published on the drivers that can answer cheaply and on no others, so a flat zero
	// never reads as a store holding no disk. See hippocampus/footprint.go.
	diskBytes    metric.Int64Gauge
	indexBytes   metric.Int64Gauge
	indexEntries metric.Int64Gauge

	// The rebuilds that return that space, under storage.indexRebuild.enabled. See
	// hippocampus/index_rebuild.go.
	indexRebuilds              metric.Int64Counter
	indexRebuildReclaimedBytes metric.Int64Counter

	searchOutboxDepth     metric.Int64Gauge
	searchOutboxApplied   metric.Int64Counter
	searchOutboxAbandoned metric.Int64Counter
	staleDocumentsRemoved metric.Int64Counter
	documentsHealed       metric.Int64Counter

	forgettingStalls   metric.Int64Counter
	callbackQueueDepth metric.Int64Gauge
	callbacksDelivered metric.Int64Counter
	callbacksAbandoned metric.Int64Counter
	callbackDuration   metric.Float64Histogram

	// The Watch RPC's subscribers, and the events offered to one whose buffer was full.
	watchSubscribers metric.Int64Gauge
	watchDropped     metric.Int64Counter
	watchReplayed    metric.Int64Counter
	watchGapsPassed  metric.Int64Counter

	summarisationCandidates metric.Int64Gauge
	memoriesSummarised      metric.Int64Counter
	summariesCreated        metric.Int64Counter
	summarisations          metric.Int64Counter

	exports         metric.Int64Counter
	imports         metric.Int64Counter
	transfers       metric.Int64Counter
	recordsExported metric.Int64Counter
	recordsImported metric.Int64Counter
	recordsCleared  metric.Int64Counter
}

func newTelemetry() *telemetry {
	meter := otel.Meter(scopeName)

	return &telemetry{
		tracer: otel.Tracer(scopeName),

		memoriesStored:       newInt64Counter(meter, "hippocampus.memories.stored", "Number of memories accepted and stored."),
		memoriesRejected:     newInt64Counter(meter, "hippocampus.memories.rejected", "Number of memories rejected at storage time."),
		memoriesRecalled:     newInt64Counter(meter, "hippocampus.memories.recalled", "Number of memories recalled (and thereby reinforced)."),
		memoriesDeleted:      newInt64Counter(meter, "hippocampus.memories.deleted", "Number of memories explicitly deleted via RPC."),
		memoriesConsolidated: newInt64Counter(meter, "hippocampus.memories.consolidated", "Number of memories forgotten by the sleep cycle."),
		memoriesEvicted:      newInt64Counter(meter, "hippocampus.memories.evicted", "Number of memories evicted to meet the capacity target."),
		memoriesExpired:      newInt64Counter(meter, "hippocampus.memories.expired", "Number of memories forgotten for being older than consolidation.maximumRetentionInDays."),
		memoriesSearched:     newInt64Counter(meter, "hippocampus.memories.searched", "Number of memories returned by content search, by whether the search reinforced them."),
		memoryBodyBytes:      newInt64Histogram(meter, "hippocampus.memory.body_bytes", "", "Size in bytes of each memory body accepted and stored."),
		bytesEvicted:         newInt64Counter(meter, "hippocampus.bytes.evicted", "Estimated bytes reclaimed by capacity eviction."),
		externalBytesEvicted: newInt64Counter(meter, "hippocampus.external_bytes.evicted", "External payload bytes released by capacity eviction - what the far system may delete, not what this store reclaimed."),

		eventsStored:       newInt64Counter(meter, "hippocampus.events.stored", "Number of events accepted and stored."),
		eventsRejected:     newInt64Counter(meter, "hippocampus.events.rejected", "Number of events rejected at storage time."),
		eventsDeleted:      newInt64Counter(meter, "hippocampus.events.deleted", "Number of events explicitly deleted via RPC."),
		eventsMerged:       newInt64Counter(meter, "hippocampus.events.merged", "Number of event merges performed."),
		eventsConsolidated: newInt64Counter(meter, "hippocampus.events.consolidated", "Number of events forgotten by the sleep cycle."),
		eventsEvicted:      newInt64Counter(meter, "hippocampus.events.evicted", "Number of events deleted because eviction removed their last memory."),

		sleeps:           newInt64Counter(meter, "hippocampus.sleeps", "Number of sleep cycles run."),
		sleepDuration:    newFloat64Histogram(meter, "hippocampus.sleep.duration", "s", "Duration of a full sleep cycle in seconds.", observability.CycleBuckets()),
		capacityPressure: newFloat64Gauge(meter, "hippocampus.capacity_pressure", "Deletion-threshold multiplier derived from store utilisation, recalculated each sleep cycle."),
		usedBytes:        newInt64Gauge(meter, "hippocampus.used_bytes", "What the byte capacity target counts: the live-row estimate of the memories, events, links and content index, measured each sleep cycle in every forgetting mode. See docs/consolidation.md, \"What counts toward capacityBytes\"."),

		scheduledExportLastSuccess: newInt64Gauge(meter, "hippocampus.export.scheduled.last_success", "Unix seconds of the last scheduled export that completed, published only while scheduled exports are configured."),
		scheduledExportInterval:    newInt64Gauge(meter, "hippocampus.export.scheduled.interval", "The configured interval between scheduled exports, in seconds, so an alert can judge staleness without hard-coding it."),
		capacityBytes:              newInt64Gauge(meter, "hippocampus.capacity_bytes", "The configured byte capacity target, exported alongside used_bytes so a dashboard need not hard-code the limit."),
		memoriesRetained:           newInt64Gauge(meter, "hippocampus.memories.retained", "Memories inside the minimum retention window, and so exempt from both consolidation and eviction."),
		retainedBytes:              newInt64Gauge(meter, "hippocampus.retained_bytes", "Stored bytes held by the minimum retention window. Approaching capacity_bytes means the capacity target has become unreachable, since retention overrides it."),

		externalBytes:         newInt64Gauge(meter, "hippocampus.external_bytes", "Total size of the payloads the store's memories point at in other systems, measured each sleep cycle when an external capacity target is set."),
		capacityExternalBytes: newInt64Gauge(meter, "hippocampus.capacity_external_bytes", "The configured external byte capacity target, exported alongside external_bytes so a dashboard need not hard-code the limit."),
		retainedExternalBytes: newInt64Gauge(meter, "hippocampus.retained_external_bytes", "External payload bytes held by the minimum retention window. Approaching capacity_external_bytes means the external target has become unreachable, since retention overrides it."),
		purges:                newInt64Counter(meter, "hippocampus.purges", "Number of purges performed."),

		// The forgotten log's own size and turnover. What was forgotten and by which rule is
		// already reported by memories.consolidated and memories.evicted; these two answer the
		// question the log itself raises - is it growing without bound, and is anything trimming it.
		tombstones:        newInt64Gauge(meter, "hippocampus.tombstones", "Records held by the forgotten log, measured each sleep cycle while it is enabled."),
		tombstonesDeleted: newInt64Counter(meter, "hippocampus.tombstones.deleted", "Forgotten-log records removed, by whether the removal was a manual request or the configured caps."),

		// The significance registry's size and turnover. It is published whether or not the reap is
		// enabled, because a registry nothing reaps is precisely the one worth watching: it gains a
		// row per distinct significance value ever written and, before item 128, lost one only to a
		// Purge - so it grows with the store's history rather than its contents.
		significanceLevels:       newInt64Gauge(meter, "hippocampus.significance_levels", "Distinct significance values the registry holds, measured each sleep cycle."),
		significanceLevelsReaped: newInt64Counter(meter, "hippocampus.significance_levels.reaped", "Registry levels removed after carrying nothing for longer than the configured retention."),

		// The storage used_bytes deliberately does not count. Published per table (component) and
		// only for the ones the deployment has enabled, so a flat zero never reads as a queue that
		// is keeping up; sum over the components for the figure to add to capacity_bytes when
		// sizing a disk. See hippocampus/ancillary.go.
		ancillaryBytes: newInt64Gauge(meter, "hippocampus.ancillary_bytes", "Estimated bytes held by the tables outside the byte capacity target - the forgotten log, the search outbox and the callback queue - measured each sleep cycle. On the embedded driver this is growth in the store's own file that capacity pressure will never reflect."),

		// The same tables' structural size - what their rows and indexes would occupy compacted -
		// so the gap between it and ancillary_bytes can be read off two series with one label set.
		// The gap is space the engine holds and is not using: a search outbox of ten live rows in
		// 833 MB, on the demo. HippocampusAncillaryStorageBloated reads the pair.
		ancillaryStructuralBytes: newInt64Gauge(meter, "hippocampus.ancillary_structural_bytes", "Structural bytes of the tables outside the byte capacity target - what their rows and indexes occupy compacted - measured each sleep cycle. ancillary_bytes above it is space the engine holds and is not using."),

		// The other direction, and the one nothing else in this service can see. used_bytes is a
		// live-row estimate on the server drivers and must stay one - eviction driven by a file-size
		// measure would chase a figure that never drops after a delete - so read disk_bytes against
		// it rather than instead of it: the RATIO is the finding. A store that forgets is a store
		// whose indexes bloat, because a B-tree page emptied by a delete is marked reusable and
		// never repacked, and index_bytes divided by index_entries is what says which index to
		// reindex. Published only where the driver can answer from its catalogue.
		diskBytes:                  newInt64Gauge(meter, "hippocampus.disk_bytes", "What the storage engine says the tables inside the byte capacity target really occupy, space it has not reclaimed included, measured each sleep cycle. Read against used_bytes, which is the estimate eviction acts on."),
		indexBytes:                 newInt64Gauge(meter, "hippocampus.index_bytes", "Bytes one index over a counted table really occupies, by table and index. Grows with what the store has forgotten rather than with what it holds, since nothing repacks a B-tree page a delete emptied."),
		indexRebuilds:              newInt64Counter(meter, "hippocampus.index_rebuilds", "Online rebuilds of an index found mostly empty pages, by table and outcome (rebuilt or failed). Only under storage.indexRebuild.enabled, on PostgreSQL."),
		indexRebuildReclaimedBytes: newInt64Counter(meter, "hippocampus.index_rebuild_reclaimed_bytes", "Bytes the index rebuilds returned to the disk, by table: each index's size before its rebuild less its size after."),
		indexEntries:               newInt64Gauge(meter, "hippocampus.index_entries", "Entries one index over a counted table holds, from the catalogue's own estimate. Divide index_bytes by this: the widest key in this store is an id and seven numbers, so an entry costing a kilobyte is air."),

		// The search index's delete queue. Depth is the one to alert on: it is the backpressure the
		// outbox exists to make visible, since the failure it replaced - an index operation dropped
		// at a full in-memory queue - had no signal at all. Abandoned is depth's escalation, meaning
		// the caps have started discarding deletions the index never took, leaving the difference
		// for the reconciliation sweep to find.
		searchOutboxDepth:     newInt64Gauge(meter, "hippocampus.search.outbox_depth", "Index deletions recorded but not yet applied to the search index. Sustained growth means the index is not keeping up, or is unreachable."),
		searchOutboxApplied:   newInt64Counter(meter, "hippocampus.search.outbox.applied", "Index deletions drained from the outbox and accepted by the search index."),
		searchOutboxAbandoned: newInt64Counter(meter, "hippocampus.search.outbox.abandoned", "Queued index deletions discarded by the outbox caps before the index accepted them, leaving them to the reconciliation sweep."),
		staleDocumentsRemoved: newInt64Counter(meter, "hippocampus.search.stale_documents_removed", "Search-index documents removed by the reconciliation sweep because the primary store no longer holds the memory."),

		// The forward direction's counterpart, and the one number that says how much the apply queue
		// is actually losing. It only became measurable when the sweep started asking the index what
		// it held: while every memory was re-indexed on every pass, a document that had gone missing
		// and one that was already there were written identically.
		documentsHealed: newInt64Counter(meter, "hippocampus.search.documents_healed", "Search-index documents written by the reconciliation sweep because the index did not hold a memory the primary store does. Sustained non-zero means index operations are being lost between the store and the cluster."),

		// The outbound callback queue. Depth answers the question the delivered counter cannot: a
		// receiver that is refusing everything still produces delivery attempts, so a failure rate
		// says something is wrong while depth says how far behind it has fallen. Abandoned is
		// depth's escalation, and it is worse than the search outbox's namesake - there is no sweep
		// behind this queue, so an abandoned delivery is a notification nobody will ever get.
		// The valve, and the one instrument in this file that reports the store NOT doing its job.
		// A stalled cycle publishes zero consolidated and zero evicted, which is exactly what a quiet
		// store publishes, so nothing else here can distinguish the two.
		forgettingStalls: newInt64Counter(meter, "hippocampus.forgetting.stalls", "Sleep cycles whose decay passes were held off rather than run. Non-zero means the store has stopped forgetting and is growing past its capacity target."),

		callbackQueueDepth: newInt64Gauge(meter, "hippocampus.callbacks.queue_depth", "Callback deliveries recorded but not yet accepted by the receiver. Sustained growth means the receiver is failing or unreachable."),
		callbacksDelivered: newInt64Counter(meter, "hippocampus.callbacks.delivered", "Callback delivery attempts, by kind and outcome."),
		callbacksAbandoned: newInt64Counter(meter, "hippocampus.callbacks.abandoned", "Queued callbacks discarded by the queue caps, or because their payload could not be decoded, before the receiver accepted them. Unlike a dropped index deletion, nothing recovers these."),
		callbackDuration:   newFloat64Histogram(meter, "hippocampus.callbacks.delivery.duration", "s", "Duration of one callback delivery attempt in seconds.", observability.LatencyBuckets()),

		watchSubscribers: newInt64Gauge(meter, "hippocampus.watch.subscribers", "Watch streams open on this instance."),
		watchDropped:     newInt64Counter(meter, "hippocampus.watch.dropped", "Watch events dropped because a watcher was not reading fast enough. Each watcher is told how many it missed."),
		watchReplayed:    newInt64Counter(meter, "hippocampus.watch.replayed", "Change log rows read again for a Watch stream that resumed or fell behind."),
		watchGapsPassed:  newInt64Counter(meter, "hippocampus.watch.gaps_passed", "Gaps in the change log's sequence the reader stopped waiting on, taken to be rolled-back writes."),

		summarisationCandidates: newInt64Gauge(meter, "hippocampus.summarisation_candidates", "Number of events identified as summarisation candidates by the most recent sleep cycle."),
		memoriesSummarised:      newInt64Counter(meter, "hippocampus.memories.summarised", "Number of memories replaced by a summary memory (ReplaceMemoriesWithSummary or SummariseMemories)."),
		summariesCreated:        newInt64Counter(meter, "hippocampus.summaries.created", "Number of summary memories created (ReplaceMemoriesWithSummary or SummariseMemories)."),
		summarisations:          newInt64Counter(meter, "hippocampus.summarisations", "Number of embedded-LLM summarisation calls, by success."),

		exports:         newInt64Counter(meter, "hippocampus.exports", "Number of Export runs, by success."),
		imports:         newInt64Counter(meter, "hippocampus.imports", "Number of Import runs, by success."),
		transfers:       newInt64Counter(meter, "hippocampus.transfers", "Number of Transfer runs, by success."),
		recordsExported: newInt64Counter(meter, "hippocampus.records.exported", "Number of events and memories written to archives or transferred, by kind."),
		recordsImported: newInt64Counter(meter, "hippocampus.records.imported", "Number of events and memories ingested by Import/ImportBatch, by kind."),
		recordsCleared:  newInt64Counter(meter, "hippocampus.records.cleared", "Number of events and memories deleted by manifest-scoped clears, by kind."),
	}
}

func newInt64Counter(meter metric.Meter, name string, description string) metric.Int64Counter {
	c, err := meter.Int64Counter(name, metric.WithDescription(description))
	if err != nil {
		log.Errorf("failed to create counter '%s': %s", name, err.Error())
	}

	return c
}

func newInt64Histogram(meter metric.Meter, name string, unit string, description string) metric.Int64Histogram {
	h, err := meter.Int64Histogram(name, metric.WithUnit(unit), metric.WithDescription(description))
	if err != nil {
		log.Errorf("failed to create histogram '%s': %s", name, err.Error())
	}

	return h
}

func newFloat64Histogram(meter metric.Meter, name string, unit string, description string, options ...metric.Float64HistogramOption) metric.Float64Histogram {
	options = append([]metric.Float64HistogramOption{metric.WithUnit(unit), metric.WithDescription(description)}, options...)

	h, err := meter.Float64Histogram(name, options...)
	if err != nil {
		log.Errorf("failed to create histogram '%s': %s", name, err.Error())
	}

	return h
}

func newInt64Gauge(meter metric.Meter, name string, description string) metric.Int64Gauge {
	g, err := meter.Int64Gauge(name, metric.WithDescription(description))
	if err != nil {
		log.Errorf("failed to create gauge '%s': %s", name, err.Error())
	}

	return g
}

func newFloat64Gauge(meter metric.Meter, name string, description string) metric.Float64Gauge {
	g, err := meter.Float64Gauge(name, metric.WithDescription(description))
	if err != nil {
		log.Errorf("failed to create gauge '%s': %s", name, err.Error())
	}

	return g
}
