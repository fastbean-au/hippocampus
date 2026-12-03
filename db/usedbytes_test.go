package db

import (
	"context"
	"strings"
	"testing"

	"github.com/fastbean-au/hippocampus/types"
)

// TestUsedBytesIsTheLiveRowEstimateOnEveryDialect holds UsedBytes to one definition on every
// driver: each memory's stored body and metadata, a fixed allowance per memory, event and link, and
// the content index's share. It is written from the inputs rather than from usedBytesLiveRows, so a
// dialect that measured its pages instead - as SQLite did until TODO-3 item 213 - reads differently
// for the same data and fails here.
//
// The forgotten log is written to on the way, by the eviction, and so is checked to stay outside
// the figure by construction rather than by a subtraction.
func TestUsedBytesIsTheLiveRowEstimateOnEveryDialect(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	database := newTestDB(t)

	if _, err := database.CreateEvent(ctx, types.Event{Id: "e1", Name: "sized", Description: "an event", TimeStart: 100, Significance: 50}); err != nil {
		t.Fatalf("CreateEvent: %s", err)
	}

	memories := []types.Memory{
		{Id: "m1", TimeStamp: 100, Significance: 1, Body: strings.Repeat("a", 1000)},
		{Id: "m2", TimeStamp: 100, Significance: 5, EventId: "e1", Body: strings.Repeat("b", 3000)},
		{Id: "m3", TimeStamp: 100, Significance: 9, Body: "tagged", Metadata: map[string]string{"kind": "note"}},
	}

	for _, memory := range memories {
		if _, err := database.CreateMemory(ctx, memory); err != nil {
			t.Fatalf("CreateMemory(%s): %s", memory.Id, err)
		}
	}

	if err := database.LinkMemories(ctx, "m2", []types.Link{{Id: "m3", Significance: 1}}); err != nil {
		t.Fatalf("LinkMemories: %s", err)
	}

	var metadataBytes int64

	if err := database.queryRow(ctx, `SELECT SUM(`+database.metadataBytesExpr("")+`) FROM memories`).Scan(&metadataBytes); err != nil {
		t.Fatalf("measuring metadata: %s", err)
	}

	used, err := database.UsedBytes(ctx)
	if err != nil {
		t.Fatalf("UsedBytes: %s", err)
	}

	bodies := int64(1000 + 3000 + len("tagged"))
	want := database.memoriesFootprint(3, bodies+metadataBytes, bodies) +
		database.rowsFootprint(1, int64(len("sized")+len("an event"))) +
		database.rowsFootprint(1, 0)

	if used != want {
		t.Fatalf("UsedBytes = %d, want %d: the same data must read the same way on every driver", used, want)
	}

	// Rank by significance so a one-byte target evicts exactly m1, which carries no link.
	server := &decisionServer{value: func(candidate MemoryConsolidationCandidate) float64 {
		return float64(candidate.MemorySignificance)
	}}

	evicted, err := database.EvictMemories(ctx, server, EvictionTarget{Bytes: 1})
	if err != nil {
		t.Fatalf("EvictMemories: %s", err)
	}

	if evicted.Memories != 1 {
		t.Fatalf("evicted %d memories, want 1", evicted.Memories)
	}

	remaining, err := database.UsedBytes(ctx)
	if err != nil {
		t.Fatalf("UsedBytes after eviction: %s", err)
	}

	// The complement: what eviction estimates it freed is exactly what the next reading lost, the
	// forgotten log's new row notwithstanding.
	if remaining != used-evicted.Bytes {
		t.Errorf("UsedBytes after eviction = %d, want %d (%d - %d freed)", remaining, used-evicted.Bytes, used, evicted.Bytes)
	}
}
