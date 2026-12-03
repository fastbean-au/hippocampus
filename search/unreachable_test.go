package search

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// switchableCluster is a stand-in OpenSearch that can be taken down and brought back without
// changing the address the client was built with. While down, every connection is dialled to a
// port nothing listens on, so the client sees the same dial error a stopped cluster produces; while
// up, it is dialled to an httptest server answering the handful of requests the index makes.
type switchableCluster struct {
	down atomic.Bool

	// vectorField decides whether the index's mapping carries the k-NN field, so the same harness
	// can stand in for a vector index and for one that predates semantic search.
	vectorField bool

	// mappingFails makes the mapping read answer 500, so the index can exist with its vector state
	// still unknown.
	mappingFails atomic.Bool

	server *httptest.Server
	closed string
}

func newSwitchableCluster(t *testing.T, vectorField bool) *switchableCluster {
	t.Helper()

	// A port that was listening and no longer is: dialling it is refused, as a stopped cluster is.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %s", err)
	}

	closed := listener.Addr().String()
	_ = listener.Close()

	c := &switchableCluster{vectorField: vectorField, closed: closed}
	c.server = httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.server.Close)

	c.down.Store(true)

	return c
}

// serve answers the requests ensureIndex, checkVectorField and Search make, and nothing else.
func (c *switchableCluster) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch {

	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/_mapping") && c.mappingFails.Load():
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"type":"simulated","reason":"simulated"},"status":500}`))

	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/_mapping"):
		properties := `"body":{"type":"text"}`
		if c.vectorField {
			properties += `,"vector":{"type":"knn_vector","dimension":8}`
		}

		_, _ = w.Write([]byte(`{"test-index":{"mappings":{"properties":{` + properties + `}}}}`))

	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_search"):
		_, _ = w.Write([]byte(`{"took":1,"timed_out":false,` +
			`"_shards":{"total":1,"successful":1,"skipped":0,"failed":0},` +
			`"hits":{"total":{"value":1,"relation":"eq"},"max_score":1.0,` +
			`"hits":[{"_index":"test-index","_id":"m1","_score":1.0}]}}`))

	default:
		_, _ = w.Write([]byte(`{"acknowledged":true}`))

	}
}

// transport dials whichever of the two addresses the cluster's state calls for.
func (c *switchableCluster) transport() *http.Transport {
	dialer := &net.Dialer{Timeout: time.Second}

	// No keep-alives: a pooled connection to the live server would outlast the switch to down,
	// where a cluster really stopping closes its connections.
	return &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			if c.down.Load() {
				return dialer.DialContext(ctx, network, c.closed)
			}

			return dialer.DialContext(ctx, network, c.server.Listener.Addr().String())
		},
	}
}

func newSwitchableIndex(t *testing.T, cluster *switchableCluster) *OpenSearch {
	t.Helper()

	idx, err := NewOpenSearch(Config{
		Addresses:       []string{"http://opensearch.test:9200"},
		Index:           "test-index",
		QueueSize:       16,
		VectorDimension: 8,
		Transport:       cluster.transport(),
	})
	if err != nil {
		t.Fatalf("NewOpenSearch: %s", err)
	}

	t.Cleanup(func() { _ = idx.Close() })

	return idx
}

// TestOpenSearch_UnreachableClusterIsUnavailable is TODO-3 item 212. A service that starts while its
// cluster is down has never read the index's mapping, so it does not know whether the vector field
// is there. That is not the same as knowing it is absent: reporting it as absent refused every
// semantic search with advice to rebuild the index, which does nothing while the cluster is down and
// is a needless full rebuild once it is back. Both kinds of search must instead say the index could
// not be reached.
func TestOpenSearch_UnreachableClusterIsUnavailable(t *testing.T) {
	cluster := newSwitchableCluster(t, true)
	idx := newSwitchableIndex(t, cluster)

	if !idx.SupportsVectors() {
		t.Error("SupportsVectors() = false before the mapping was ever read; an unknown field is not an absent one")
	}

	ctx := context.Background()

	if _, err := idx.Search(ctx, Query{Text: "hello", Limit: 10}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("keyword search against a stopped cluster = %v, want ErrUnavailable", err)
	}

	_, err := idx.Search(ctx, Query{Vector: []float32{0.1}, Limit: 10})
	if errors.Is(err, ErrSemanticUnavailable) {
		t.Errorf("vector search against a stopped cluster reported the field missing: %v", err)
	}

	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("vector search against a stopped cluster = %v, want ErrUnavailable", err)
	}
}

// TestOpenSearch_SearchRechecksTheIndexOnceTheClusterReturns: before item 212 only a write re-read the
// mapping, so a read-mostly instance kept refusing semantic search until the hourly reconcile
// happened to write something. A search must re-check the index itself.
func TestOpenSearch_SearchRechecksTheIndexOnceTheClusterReturns(t *testing.T) {
	cluster := newSwitchableCluster(t, true)
	idx := newSwitchableIndex(t, cluster)

	cluster.down.Store(false)

	hits, err := idx.Search(context.Background(), Query{Vector: []float32{0.1}, Limit: 10})
	if err != nil {
		t.Fatalf("vector search once the cluster is back, with no write in between: %s", err)
	}

	if len(hits) != 1 || hits[0].Id != "m1" {
		t.Errorf("got hits %v, want m1", hits)
	}

	if !idx.SupportsVectors() {
		t.Error("SupportsVectors() = false after the mapping was read and carries the field")
	}
}

// TestOpenSearch_AnAbsentVectorFieldIsStillRefused keeps the case the reindex advice is for: once the
// mapping has been read and lacks the field, semantic search is refused, and SupportsVectors says so
// - which is also what stops the write path embedding bodies for an index that cannot hold them.
func TestOpenSearch_AnAbsentVectorFieldIsStillRefused(t *testing.T) {
	cluster := newSwitchableCluster(t, false)
	idx := newSwitchableIndex(t, cluster)

	cluster.down.Store(false)

	if _, err := idx.Search(context.Background(), Query{Vector: []float32{0.1}, Limit: 10}); !errors.Is(err, ErrSemanticUnavailable) {
		t.Errorf("vector search on an index without the field = %v, want ErrSemanticUnavailable", err)
	}

	if idx.SupportsVectors() {
		t.Error("SupportsVectors() = true for an index whose mapping was read and lacks the field")
	}
}

// TestOpenSearch_AnIndexWithoutTheFieldIsNotSentVectors: because unknown now counts as able, the
// write path embeds before the mapping is known, and a document can reach an index that turns out
// to lack the k-NN field. The mapping is dynamic, so writing the vector would add a plain float
// field no query can use; apply must drop it instead.
func TestOpenSearch_AnIndexWithoutTheFieldIsNotSentVectors(t *testing.T) {
	transport := &fakeTransport{}
	idx := newTestOpenSearch(t, transport, 16)
	defer func() { _ = idx.Close() }()

	idx.vectorState.Store(vectorAbsent)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := idx.apply(ctx, op{kind: opIndex, doc: Doc{Id: "m1", Body: "x", Vector: []float32{0.1, 0.2}}}); err != nil {
		t.Fatalf("apply: %s", err)
	}

	for _, r := range transport.recorded() {
		if r.method != http.MethodPut || !strings.Contains(r.path, "/_doc/") {
			continue
		}

		if strings.Contains(r.body, `"vector"`) {
			t.Errorf("the document written to an index without the field carried a vector: %s", r.body)
		}

		return
	}

	t.Fatal("no document write was recorded")
}

// TestOpenSearch_AnUnreadMappingIsReadAgainByAVectorQuery covers the index existing while its vector
// state is still unknown, because the mapping read failed. A vector query must read it again rather
// than refuse: a failure is still not an answer, so it is neither reported as a missing field nor,
// once the cluster has gone, as anything but unreachable - and once the read succeeds, it searches.
func TestOpenSearch_AnUnreadMappingIsReadAgainByAVectorQuery(t *testing.T) {
	cluster := newSwitchableCluster(t, true)
	cluster.down.Store(false)
	cluster.mappingFails.Store(true)

	idx := newSwitchableIndex(t, cluster)

	if !idx.indexReady.Load() || idx.vectorState.Load() != vectorUnknown {
		t.Fatalf("setup: want the index ready with its vector state unknown, got ready=%v state=%d",
			idx.indexReady.Load(), idx.vectorState.Load())
	}

	ctx := context.Background()
	vectorQuery := Query{Vector: []float32{0.1}, Limit: 10}

	_, err := idx.Search(ctx, vectorQuery)
	if err == nil || errors.Is(err, ErrSemanticUnavailable) || errors.Is(err, ErrUnavailable) {
		t.Errorf("vector search with an unreadable mapping = %v, want the read failure itself", err)
	}

	cluster.down.Store(true)

	if _, err := idx.Search(ctx, vectorQuery); !errors.Is(err, ErrUnavailable) {
		t.Errorf("vector search with the cluster gone = %v, want ErrUnavailable", err)
	}

	cluster.down.Store(false)
	cluster.mappingFails.Store(false)

	if _, err := idx.Search(ctx, vectorQuery); err != nil {
		t.Errorf("vector search once the mapping can be read: %s", err)
	}
}

// TestOpenSearch_AnIndexThatCannotBeBootstrappedIsStillSearched: a search used to go straight to the
// cluster. Now it first tries to bootstrap an index that is not ready, but a failure there other
// than an unreachable cluster (a credential allowed to search but not to put a mapping, say) must
// not cost the search it would have served.
func TestOpenSearch_AnIndexThatCannotBeBootstrappedIsStillSearched(t *testing.T) {
	transport := &fakeTransport{respond: func(req *http.Request) (int, error) {
		if req.Method == http.MethodHead {
			return http.StatusForbidden, nil
		}

		return 0, nil
	}}

	idx := newTestOpenSearch(t, transport, 16)
	defer func() { _ = idx.Close() }()

	if _, err := idx.Search(context.Background(), Query{Text: "hello", Limit: 10}); err != nil {
		t.Errorf("keyword search behind a failing index bootstrap: %s", err)
	}

	searched := false

	for _, r := range transport.recorded() {
		if r.method == http.MethodPost && strings.HasSuffix(r.path, "/_search") {
			searched = true
		}
	}

	if !searched {
		t.Error("the search never reached the cluster")
	}
}
