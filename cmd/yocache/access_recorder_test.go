package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const testSstateArchive = "37/00/sstate:foo::1:r0::14:37001365f620ee00a3177d608f4c5a428edd973c714942c7fea891040660ba34_patch.tar.zst"

func queryBuildDownload(t *testing.T, db *sql.DB, build, kind, artifact string) (bytes, ms, count, first, last int64, found bool) {
	t.Helper()
	err := db.QueryRow(
		`SELECT bytes, ms, fetch_count, first_seen, last_seen FROM build_downloads
		 WHERE buildname = ? AND kind = ? AND artifact_key = ?`, build, kind, artifact,
	).Scan(&bytes, &ms, &count, &first, &last)
	if err == sql.ErrNoRows {
		return 0, 0, 0, 0, 0, false
	}
	if err != nil {
		t.Fatalf("queryBuildDownload: %v", err)
	}
	return bytes, ms, count, first, last, true
}

func batchOf(events ...accessEvent) *accessBatch {
	b := newAccessBatch()
	for _, ev := range events {
		b.add(ev)
	}
	return b
}

// accessed_at only moves forward, and a blob hit several times in one batch
// ends up at its latest hit.
func TestApplyAccessBatchTouch(t *testing.T) {
	inv, db := newTestInventory(t)
	insertBlobAt(t, db, "downloads", "a.tar.gz", 512, 1000)
	insertBlobAt(t, db, "downloads", "b.tar.gz", 512, 5000)

	err := inv.applyAccessBatch(batchOf(
		accessEvent{kind: "downloads", path: "a.tar.gz", at: 2000},
		accessEvent{kind: "downloads", path: "a.tar.gz", at: 3000},
		accessEvent{kind: "downloads", path: "a.tar.gz", at: 2500},
		accessEvent{kind: "downloads", path: "b.tar.gz", at: 4000}, // older than stored: must not go back
		accessEvent{kind: "downloads", path: "unknown.tar.gz", at: 4000},
	))
	if err != nil {
		t.Fatalf("applyAccessBatch: %v", err)
	}
	if _, _, got, _ := queryBlobRow(t, db, "downloads", "a.tar.gz"); got != 3000 {
		t.Errorf("a accessed_at = %d, want 3000", got)
	}
	if _, _, got, _ := queryBlobRow(t, db, "downloads", "b.tar.gz"); got != 5000 {
		t.Errorf("b accessed_at = %d, want 5000 (never backwards)", got)
	}
}

// An archive and its sidecar fetched by one build collapse into one
// build_downloads row; bytes sums what every fetch sent, ms comes from the
// first hit, fetch_count sums every fetch, also across batches.
func TestApplyAccessBatchBuildDownloads(t *testing.T) {
	inv, db := newTestInventory(t)
	if err := inv.Upsert("sstate", testSstateArchive, 100, "producer", 4200, -1); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := inv.Upsert("sstate", testSstateArchive+".siginfo", 7, "producer", -1, -1); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	key := sstateChecksum(testSstateArchive)

	batch := []accessEvent{
		{kind: "sstate", path: testSstateArchive, buildName: "b1", size: 100, at: 10},
		{kind: "sstate", path: testSstateArchive + ".siginfo", buildName: "b1", size: 7, at: 12},
		{kind: "sstate", path: testSstateArchive, buildName: "b1", size: 100, at: 11},
		{kind: "sstate", path: testSstateArchive, size: 100, at: 13}, // no build: touch only
		{kind: "downloads", path: "x.tar.gz", buildName: "b1", size: 50, at: 10},
	}
	if err := inv.applyAccessBatch(batchOf(batch...)); err != nil {
		t.Fatalf("applyAccessBatch: %v", err)
	}
	bytes, ms, count, first, last, ok := queryBuildDownload(t, db, "b1", "sstate", key)
	if !ok || bytes != 207 || ms != 4200 || count != 3 || first != 10 || last != 12 {
		t.Errorf("sstate row = bytes %d ms %d count %d first %d last %d found %v, want 207 4200 3 10 12 true",
			bytes, ms, count, first, last, ok)
	}
	if bytes, ms, count, _, _, ok := queryBuildDownload(t, db, "b1", "downloads", "x.tar.gz"); !ok || bytes != 50 || ms != 0 || count != 1 {
		t.Errorf("downloads row = bytes %d ms %d count %d found %v, want 50 0 1 true", bytes, ms, count, ok)
	}

	// A later batch adds to bytes and fetch_count but keeps ms and first_seen.
	if err := inv.applyAccessBatch(batchOf(
		accessEvent{kind: "sstate", path: testSstateArchive + ".siginfo", buildName: "b1", size: 7, at: 20},
	)); err != nil {
		t.Fatalf("applyAccessBatch: %v", err)
	}
	bytes, ms, count, first, last, _ = queryBuildDownload(t, db, "b1", "sstate", key)
	if bytes != 214 || ms != 4200 || count != 4 || first != 10 || last != 20 {
		t.Errorf("after 2nd batch = bytes %d ms %d count %d first %d last %d, want 214 4200 4 10 20",
			bytes, ms, count, first, last)
	}
}

// Hits served through blobUploader reach the DB once flushed, and the build
// stats endpoint flushes by itself, so a build's summary is never short.
func TestAccessRecorderFlushAndBuildStats(t *testing.T) {
	inv, db := newTestInventory(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	rec := newAccessRecorder(inv, log)
	defer rec.Close()

	u := testUploader(t, "downloads")
	u.inventory, u.access = inv, rec
	put := httptest.NewRecorder()
	u.put(put, putReq(t, "downloads", "a.tar.gz", "12345"))
	if put.Code != http.StatusCreated {
		t.Fatalf("put status = %d", put.Code)
	}
	if _, err := db.Exec(`UPDATE blobs SET accessed_at = 1 WHERE path = 'a.tar.gz'`); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		u.serveBlob(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/downloads/a.tar.gz", nil),
			"a.tar.gz", "m", "build-1")
	}
	// A HEAD is a probe: it bumps accessed_at but isn't credited to the build.
	u.serveBlob(httptest.NewRecorder(), httptest.NewRequest(http.MethodHead, "/downloads/a.tar.gz", nil),
		"a.tar.gz", "m", "build-1")

	res := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/build-stats/build-1", nil)
	req.SetPathValue("buildname", "build-1")
	buildStatsHandler(inv, rec, log)(res, req)
	var got buildStats
	if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v (%s)", err, res.Body.String())
	}
	if got.Downloads.Downloads.Count != 1 || got.Downloads.Downloads.Bytes != 15 {
		t.Errorf("build stats downloads = %+v, want 1 file / 15 bytes", got.Downloads.Downloads)
	}
	if _, _, count, _, _, _ := queryBuildDownload(t, db, "build-1", "downloads", "a.tar.gz"); count != 3 {
		t.Errorf("fetch_count = %d, want 3", count)
	}
	if _, _, at, _ := queryBlobRow(t, db, "downloads", "a.tar.gz"); at <= 1 {
		t.Errorf("accessed_at = %d, want bumped", at)
	}
}

// Close writes what is still queued; afterwards Record and Flush are no-ops.
func TestAccessRecorderCloseDrains(t *testing.T) {
	inv, db := newTestInventory(t)
	insertBlobAt(t, db, "downloads", "a.tar.gz", 1, 1)
	rec := newAccessRecorder(inv, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec.Record(accessEvent{kind: "downloads", path: "a.tar.gz", at: 99})
	rec.Close()
	if _, _, at, _ := queryBlobRow(t, db, "downloads", "a.tar.gz"); at != 99 {
		t.Errorf("accessed_at = %d, want 99 after Close", at)
	}
	rec.Record(accessEvent{kind: "downloads", path: "a.tar.gz", at: 100})
	rec.Flush()
	rec.Close()
}

// While a write is stuck behind SQLite's lock, intake keeps going: events
// merge into the next batch instead of piling up in the queue, so even more
// events than the queue holds arrive without a single drop.
func TestAccessRecorderKeepsMergingWhileDBLocked(t *testing.T) {
	inv, db := newTestInventory(t)
	insertBlobAt(t, db, "downloads", "a.tar.gz", 1, 1)
	rec := newAccessRecorder(inv, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer rec.Close()

	// Hold the write lock from another connection, as a long eviction would.
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	rec.Record(accessEvent{kind: "downloads", path: "a.tar.gz", buildName: "b", size: 1, at: 10})
	time.Sleep(2 * rec.flushInterval) // the flusher is now blocked on the lock

	const n = accessQueueSize + accessQueueSize/2
	start := time.Now()
	for i := range n {
		rec.Record(accessEvent{kind: "downloads", path: "a.tar.gz", buildName: "b", size: 1, at: 11})
		if i%500 == 499 {
			time.Sleep(10 * time.Millisecond) // ~50k events/s, a realistic heavy load
		}
	}
	t.Logf("recorded %d events in %v with the DB locked", n, time.Since(start))
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	rec.Flush()
	if d := rec.dropped.Load(); d != 0 {
		t.Errorf("dropped = %d, want 0", d)
	}
	if _, _, count, _, _, _ := queryBuildDownload(t, db, "b", "downloads", "a.tar.gz"); count != n+1 {
		t.Errorf("fetch_count = %d, want %d", count, n+1)
	}
}

// A nil recorder is a no-op, like a nil Ledger.
func TestAccessRecorderNil(t *testing.T) {
	var rec *accessRecorder
	rec.Record(accessEvent{})
	rec.Flush()
	rec.Close()
}

// A build is credited with the body bytes actually sent: the requested
// ranges of a 206, nothing for a 304 or a 416, though each still bumps
// accessed_at as interest in the blob.
func TestServeBlobCreditsBytesSent(t *testing.T) {
	inv, db := newTestInventory(t)
	rec := newAccessRecorder(inv, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer rec.Close()
	u := testUploader(t, "downloads")
	u.inventory, u.access = inv, rec
	if put := httptest.NewRecorder(); true {
		u.put(put, putReq(t, "downloads", "a.tar.gz", "0123456789"))
		if put.Code != http.StatusCreated {
			t.Fatalf("put status = %d", put.Code)
		}
	}
	get := func(build string, hdr map[string]string) int {
		req := httptest.NewRequest(http.MethodGet, "/downloads/a.tar.gz", nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res := httptest.NewRecorder()
		u.serveBlob(res, req, "a.tar.gz", "m", build)
		return res.Code
	}
	for _, c := range []struct {
		build string
		hdr   map[string]string
		code  int
		bytes int64
		found bool
	}{
		{"single-range", map[string]string{"Range": "bytes=2-5"}, http.StatusPartialContent, 4, true},
		{"multi-range", map[string]string{"Range": "bytes=0-0,7-9"}, http.StatusPartialContent, 4, true},
		{"not-modified", map[string]string{"If-Modified-Since": time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)}, http.StatusNotModified, 0, false},
		{"unsatisfiable", map[string]string{"Range": "bytes=10-"}, http.StatusRequestedRangeNotSatisfiable, 0, false},
	} {
		if _, err := db.Exec(`UPDATE blobs SET accessed_at = 1 WHERE path = 'a.tar.gz'`); err != nil {
			t.Fatal(err)
		}
		if code := get(c.build, c.hdr); code != c.code {
			t.Fatalf("%s: status = %d, want %d", c.build, code, c.code)
		}
		rec.Flush()
		if bytes, _, _, _, _, ok := queryBuildDownload(t, db, c.build, "downloads", "a.tar.gz"); ok != c.found || bytes != c.bytes {
			t.Errorf("%s: credited %d bytes (row %v), want %d (row %v)", c.build, bytes, ok, c.bytes, c.found)
		}
		if _, _, at, _ := queryBlobRow(t, db, "downloads", "a.tar.gz"); at <= 1 {
			t.Errorf("%s: accessed_at = %d, want bumped", c.build, at)
		}
	}
}
