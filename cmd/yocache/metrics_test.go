package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Uploads, hits and misses reach the counters through the ledgers alone:
// blobUploader has no metrics dependency of its own.
func TestMetricsFromLedgerEvents(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	ledger, err := openLedger(filepath.Join(dir, "ledger.jsonl"), log)
	if err != nil {
		t.Fatalf("openLedger: %v", err)
	}
	defer ledger.Close()
	access, err := openLedger(filepath.Join(dir, "access.jsonl"), log)
	if err != nil {
		t.Fatalf("openLedger: %v", err)
	}
	defer access.Close()

	m := newMetrics(versionInfo{Version: "test"})
	ledger.observeWith(m)
	access.observeWith(m)

	u, err := newBlobUploader(t.TempDir(), "downloads", log, ledger, access, &quotaTracker{}, nil, nil)
	if err != nil {
		t.Fatalf("newBlobUploader: %v", err)
	}

	rec := httptest.NewRecorder()
	u.put(rec, putReq(t, "downloads", "a.tar.gz", "12345"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("put status = %d, want 201", rec.Code)
	}
	for _, name := range []string{"a.tar.gz", "a.tar.gz", "absent.tar.gz"} {
		u.serveBlob(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/downloads/"+name, nil), name, "", "")
	}

	for _, c := range []struct {
		name string
		got  float64
		want float64
	}{
		{"added", testutil.ToFloat64(m.added.WithLabelValues("downloads")), 1},
		{"added_bytes", testutil.ToFloat64(m.addedBytes.WithLabelValues("downloads")), 5},
		{"fetched", testutil.ToFloat64(m.fetched.WithLabelValues("downloads")), 2},
		{"missed", testutil.ToFloat64(m.missed.WithLabelValues("downloads")), 1},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

// The store gauges are whatever computeCacheStats says at scrape time.
func TestInventoryCollector(t *testing.T) {
	inv, db := newTestInventory(t)
	insertBlobAt(t, db, "downloads", "a.tar.gz", 100, 1)
	insertBlobAt(t, db, "sstate",
		"37/00/sstate:foo::1:r0::14:37001365f620ee00a3177d608f4c5a428edd973c714942c7fea891040660ba34_patch.tar.zst",
		10, 2)
	hstore := &hashEquivStore{db: db}
	qt := &quotaTracker{limit: 1000}
	qt.used.Store(110)

	want := `
# HELP yocache_quota_limit_bytes Configured storage quota; 0 means unlimited.
# TYPE yocache_quota_limit_bytes gauge
yocache_quota_limit_bytes 1000
# HELP yocache_quota_used_bytes Bytes counted against the storage quota.
# TYPE yocache_quota_used_bytes gauge
yocache_quota_used_bytes 110
# HELP yocache_sstate_recipes Distinct sstate objects stored (an archive and its sidecars count once).
# TYPE yocache_sstate_recipes gauge
yocache_sstate_recipes 1
# HELP yocache_store_bytes Bytes currently stored.
# TYPE yocache_store_bytes gauge
yocache_store_bytes{kind="downloads"} 100
yocache_store_bytes{kind="sstate"} 10
# HELP yocache_store_files Blobs currently stored.
# TYPE yocache_store_files gauge
yocache_store_files{kind="downloads"} 1
yocache_store_files{kind="sstate"} 1
`
	err := testutil.CollectAndCompare(newInventoryCollector(inv, hstore, qt), strings.NewReader(want),
		"yocache_quota_limit_bytes", "yocache_quota_used_bytes", "yocache_sstate_recipes",
		"yocache_store_bytes", "yocache_store_files")
	if err != nil {
		t.Error(err)
	}
}

// The route label is the mux pattern, so every blob path shares one series.
func TestInstrumentHTTPRouteLabel(t *testing.T) {
	m := newMetrics(versionInfo{Version: "test"})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	h := m.instrumentHTTP(mux, mux)

	for _, p := range []string{"/healthz", "/sstate/a/b/c", "/downloads/x.tar.gz"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}

	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("GET /healthz", "get", "200")); got != 1 {
		t.Errorf("healthz requests = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("/", "get", "404")); got != 2 {
		t.Errorf("catch-all requests = %v, want 2", got)
	}
	if n := testutil.CollectAndCount(m.httpRequests); n != 2 {
		t.Errorf("request series = %d, want 2", n)
	}
}

// A nil *metrics leaves the handler chain untouched and ignores samples.
func TestNilMetrics(t *testing.T) {
	var m *metrics
	next := http.NotFoundHandler()
	if h := m.instrumentHTTP(http.NewServeMux(), next); h == nil {
		t.Fatal("instrumentHTTP returned nil")
	}
	m.observeLedger(artifactFetchedDetails{Kind: "sstate"})
	m.observeHashEquiv("get", 1)
	m.register(nil)
}

// The get-stats collector serves the shared request stats as they are at
// scrape time.
func TestHashEquivStatsCollector(t *testing.T) {
	stats := &hashEquivRequestStats{}
	c := newHashEquivStatsCollector(stats)
	for _, d := range []float64{0.5, 1.5} {
		stats.add(d)
	}
	want := `
# HELP yocache_hashequiv_stats_average_seconds Mean hash-equivalence request time since start (as get-stats reports it).
# TYPE yocache_hashequiv_stats_average_seconds gauge
yocache_hashequiv_stats_average_seconds 1
# HELP yocache_hashequiv_stats_max_time_seconds Longest hash-equivalence request since start (as get-stats reports it).
# TYPE yocache_hashequiv_stats_max_time_seconds gauge
yocache_hashequiv_stats_max_time_seconds 1.5
# HELP yocache_hashequiv_stats_requests_total Hash-equivalence requests handled (as get-stats reports it).
# TYPE yocache_hashequiv_stats_requests_total counter
yocache_hashequiv_stats_requests_total 2
# HELP yocache_hashequiv_stats_stdev_seconds Sample standard deviation of hash-equivalence request time since start (as get-stats reports it).
# TYPE yocache_hashequiv_stats_stdev_seconds gauge
yocache_hashequiv_stats_stdev_seconds 0.7071067811865476
# HELP yocache_hashequiv_stats_time_seconds_total Total time spent handling hash-equivalence requests (as get-stats reports it).
# TYPE yocache_hashequiv_stats_time_seconds_total counter
yocache_hashequiv_stats_time_seconds_total 2
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}
