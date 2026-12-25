package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
)

func testUploader(t *testing.T, kind string) *blobUploader {
	t.Helper()
	return testUploaderWithQuota(t, kind, 0)
}

func testUploaderWithQuota(t *testing.T, kind string, limit int64) *blobUploader {
	t.Helper()
	qt := &quotaTracker{limit: limit}
	u, err := newBlobUploader(t.TempDir(), kind, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, qt, nil, nil)
	if err != nil {
		t.Fatalf("newBlobUploader: %v", err)
	}
	return u
}

// putReq builds a PUT request with If-None-Match: * already set.
func putReq(t *testing.T, kind, name, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/"+kind+"/"+name, strings.NewReader(body))
	req.ContentLength = int64(len(body))
	req.Header.Set("If-None-Match", "*")
	return req
}

func TestSafeBlobName(t *testing.T) {
	cases := map[string]bool{
		"git2_example.tar.gz":                    true, // flat download
		"66/b6/sstate:v86d:x-poky-linux:h_t.zst": true, // nested sstate, colons and all
		"66/b6/sstate:v86d:h_t.tar.zst.siginfo":  true, // sidecar: mid-name dots are fine
		"66/b6/sstate:v86d:h_t.tar.zst.sig":      true, // sidecar (signed sstate)
		"":                                       false,
		"/etc/passwd":                            false, // leading slash -> empty first segment
		"../escape":                              false, // ".." segment
		"66/../../etc/pwn":                       false, // traversal mid-path
		"a//b":                                   false, // empty middle segment
		"trailing/":                              false, // empty last segment
		".hidden":                                false, // dotfile (staging-invariant)
		"66/.staging.token":                      false, // dotfile segment
	}
	for name, want := range cases {
		if got := safeBlobName(name); got != want {
			t.Errorf("safeBlobName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestBlobPutGetRoundTrip(t *testing.T) {
	u := testUploader(t, "sstate")
	// A real nested sstate name: <aa>/<bb>/sstate:<spec>:<unihash>_<task>.tar.zst.
	name := "66/b6/sstate:v86d:qemux86_64-poky-linux:0.1.10:r0:qemux86_64:14:" +
		"66b661d93ad58574c83267db8b48d961effd62348a49dbad3da33ee8378b983e_deploy_source_date_epoch.tar.zst"
	body := "BLOBDATA"

	put := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		u.put(rec, putReq(t, "sstate", name, body))
		return rec
	}
	if rec := put(); rec.Code != http.StatusCreated {
		t.Fatalf("put status = %d, want 201", rec.Code)
	}
	// Re-upload of the same name is rejected: server already has the blob.
	if rec := put(); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("re-put status = %d, want 412", rec.Code)
	}

	// GET returns the bytes.
	rec := httptest.NewRecorder()
	u.serveBlob(rec, httptest.NewRequest(http.MethodGet, "/sstate/"+name, nil), name, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != body {
		t.Errorf("get body = %q, want %q", got, body)
	}

	// HEAD returns headers but no body (bitbake HEADs before fetching).
	rec = httptest.NewRecorder()
	u.serveBlob(rec, httptest.NewRequest(http.MethodHead, "/sstate/"+name, nil), name, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("head status = %d, want 200", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("head body = %q, want empty", rec.Body.String())
	}

	// A path that was never uploaded is a miss -> 404 (void fallback).
	rec = httptest.NewRecorder()
	u.serveBlob(rec, httptest.NewRequest(http.MethodGet, "/sstate/66/b6/absent.tar.zst", nil), "66/b6/absent.tar.zst", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get miss status = %d, want 404", rec.Code)
	}
}

func TestPutRejectsTraversal(t *testing.T) {
	u := testUploader(t, "sstate")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/sstate/placeholder", strings.NewReader("evil"))
	// Set the path directly to a traversal that an encoded "%2f" would smuggle
	// past ServeMux's path cleaning — safeBlobName is the backstop.
	req.URL.Path = "/sstate/../../../etc/pwn"
	u.put(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal put status = %d, want 400", rec.Code)
	}
}

// TestPutRequiresIfNoneMatch verifies that a PUT without the If-None-Match
// header is rejected with 428 Precondition Required (RFC 6585 §3).
func TestPutRequiresIfNoneMatch(t *testing.T) {
	u := testUploader(t, "downloads")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/downloads/blob.tar.gz", strings.NewReader("data"))
	req.ContentLength = 4
	// Deliberately omit If-None-Match.
	u.put(rec, req)
	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("status = %d, want 428", rec.Code)
	}
}

// TestPutIfNoneMatchExistingBlob verifies that uploading a name that already
// exists returns 412 Precondition Failed and leaves the stored blob untouched.
func TestPutIfNoneMatchExistingBlob(t *testing.T) {
	u := testUploader(t, "sstate")
	name := "ab/cd/sstate:quilt-native:x86_64:1.0:r0:x86_64:14:abcd_do_compile.tar.zst"
	original := "original content"

	rec := httptest.NewRecorder()
	u.put(rec, putReq(t, "sstate", name, original))
	if rec.Code != http.StatusCreated {
		t.Fatalf("initial put status = %d, want 201", rec.Code)
	}

	// Second PUT of the same bytes must be rejected with 412 (already have it).
	// Use identical content so the size matches and we get 412, not 409 —
	// the conflict path (size mismatch) is covered by TestPutConflictSizeMismatch.
	rec = httptest.NewRecorder()
	u.put(rec, putReq(t, "sstate", name, original))
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("re-put status = %d, want 412", rec.Code)
	}

	// The stored blob must be unchanged.
	got, err := os.ReadFile(filepath.Join(u.dir, name))
	if err != nil {
		t.Fatalf("reading stored blob: %v", err)
	}
	if string(got) != original {
		t.Errorf("stored blob = %q, want %q", got, original)
	}
}

// TestPutConflictSizeMismatch verifies that a PUT whose Content-Length differs
// from a stored blob of the same name returns 409 Conflict for plain downloads
// (content-addressed by URL, so a size mismatch is a real conflict).
func TestPutConflictSizeMismatch(t *testing.T) {
	u := testUploader(t, "downloads")
	name := "busybox-1.36.1.tar.bz2" // plain download, not a git mirror tarball
	original := "original content"

	rec := httptest.NewRecorder()
	u.put(rec, putReq(t, "downloads", name, original))
	if rec.Code != http.StatusCreated {
		t.Fatalf("initial put status = %d, want 201", rec.Code)
	}

	// Re-upload with a different Content-Length must be flagged as a conflict.
	rec = httptest.NewRecorder()
	u.put(rec, putReq(t, "downloads", name, "different — longer content"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflict put status = %d, want 409", rec.Code)
	}

	// The stored blob must be unchanged.
	got, err := os.ReadFile(filepath.Join(u.dir, name))
	if err != nil {
		t.Fatalf("reading stored blob: %v", err)
	}
	if string(got) != original {
		t.Errorf("stored blob = %q, want %q (conflict must not overwrite)", got, original)
	}
}

// TestPutSstateSizeMismatchSkips verifies that an sstate upload whose name
// already exists on disk with a different size is skipped (412), not
// rejected as a conflict (409): the name encodes the unihash, which
// bitbake's hash-equivalence protocol already declared interchangeable
// across whichever build produced it.
func TestPutSstateSizeMismatchSkips(t *testing.T) {
	u := testUploader(t, "sstate")
	name := "sstate:foo:core2-64:1.0:r0::9:deadbeef_package.tar.zst.siginfo"
	original := "original siginfo from the first build"

	rec := httptest.NewRecorder()
	u.put(rec, putReq(t, "sstate", name, original))
	if rec.Code != http.StatusCreated {
		t.Fatalf("initial put status = %d, want 201", rec.Code)
	}

	// A redirected build's own siginfo, same name, different size.
	rec = httptest.NewRecorder()
	u.put(rec, putReq(t, "sstate", name, "a differently sized siginfo from a redirected build"))
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("size-mismatch put status = %d, want 412", rec.Code)
	}

	got, err := os.ReadFile(filepath.Join(u.dir, name))
	if err != nil {
		t.Fatalf("reading stored blob: %v", err)
	}
	if string(got) != original {
		t.Errorf("stored blob = %q, want %q (skip must not overwrite)", got, original)
	}
}

// TestPutGrowingVCSTarballLargerReplaces verifies that VCS mirror tarballs
// whose names do not encode a revision (git2_*, gitshallow_*, hg_*, repo_*)
// accept a larger upload and replace the stored snapshot.
func TestPutGrowingVCSTarballLargerReplaces(t *testing.T) {
	names := []string{
		"git2_github.com.poky.tar.gz",
		"gitshallow_github.com.poky.tar.gz",
		"hg_mymodule_hg.example.com_.repos.project.tar.gz",
		"repo_android.googlesource.com.platform.manifest_default.xml_main.tar.gz",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			u := testUploader(t, "downloads")
			older := "older and shorter"
			newer := "newer and definitely longer content"

			rec := httptest.NewRecorder()
			u.put(rec, putReq(t, "downloads", name, older))
			if rec.Code != http.StatusCreated {
				t.Fatalf("initial put status = %d, want 201", rec.Code)
			}

			rec = httptest.NewRecorder()
			u.put(rec, putReq(t, "downloads", name, newer))
			if rec.Code != http.StatusCreated {
				t.Fatalf("larger re-put status = %d, want 201", rec.Code)
			}

			got, err := os.ReadFile(filepath.Join(u.dir, name))
			if err != nil {
				t.Fatalf("reading stored blob: %v", err)
			}
			if string(got) != newer {
				t.Errorf("stored blob = %q, want newer content %q", got, newer)
			}
		})
	}
}

// TestPutGrowingVCSTarballSmallerConflicts verifies that a growing-VCS tarball
// that is smaller than the stored one returns 409: a shrinking repo is
// suspicious (force-push / history rewrite) and must not replace a more
// complete snapshot.
func TestPutGrowingVCSTarballSmallerConflicts(t *testing.T) {
	u := testUploader(t, "downloads")
	name := "git2_github.com.poky.tar.gz"
	larger := "a longer blob that was stored first"

	rec := httptest.NewRecorder()
	u.put(rec, putReq(t, "downloads", name, larger))
	if rec.Code != http.StatusCreated {
		t.Fatalf("initial put status = %d, want 201", rec.Code)
	}

	rec = httptest.NewRecorder()
	u.put(rec, putReq(t, "downloads", name, "short"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("smaller re-put status = %d, want 409", rec.Code)
	}

	got, err := os.ReadFile(filepath.Join(u.dir, name))
	if err != nil {
		t.Fatalf("reading stored blob: %v", err)
	}
	if string(got) != larger {
		t.Errorf("stored blob = %q, want original larger content", got)
	}
}

// TestPutContentAddressedVCSTarballConflicts verifies that VCS tarballs whose
// names embed a revision (svn, perforce, clearcase) are treated as
// content-addressed and any size mismatch is still a 409 Conflict.
func TestPutContentAddressedVCSTarballConflicts(t *testing.T) {
	// These filenames mirror the real bitbake output patterns. The revision
	// is part of the name, so same-name + different-size = genuine conflict.
	names := []string{
		"busybox_git.buildroot.net_git_busybox.git_abc1234_0.tar.gz", // svn pattern
		"depot.example.com_.tools_mymod_12345.tar.gz",                // perforce pattern
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			u := testUploader(t, "downloads")
			original := "original content"

			rec := httptest.NewRecorder()
			u.put(rec, putReq(t, "downloads", name, original))
			if rec.Code != http.StatusCreated {
				t.Fatalf("initial put status = %d, want 201", rec.Code)
			}

			rec = httptest.NewRecorder()
			u.put(rec, putReq(t, "downloads", name, "different — longer content"))
			if rec.Code != http.StatusConflict {
				t.Fatalf("re-put status = %d, want 409", rec.Code)
			}
		})
	}
}

// TestPutInterruptedDiscardsPartial verifies that a client disconnecting
// mid-upload leaves no staging dotfile and no partial blob committed.
func TestPutInterruptedDiscardsPartial(t *testing.T) {
	u := testUploader(t, "downloads")
	name := "big.tar.gz"

	// A reader that delivers a few bytes then returns an error, simulating a
	// dropped connection.
	body := io.MultiReader(
		strings.NewReader("partial"),
		iotest.ErrReader(errors.New("connection reset by peer")),
	)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/downloads/"+name, body)
	req.Header.Set("If-None-Match", "*")
	req.ContentLength = 1024 // promise more bytes than we'll deliver
	u.put(rec, req)

	if rec.Code == http.StatusCreated {
		t.Fatal("interrupted upload must not return 201")
	}

	// Walk the whole store: no dotfile staging remnant should remain.
	err := filepath.WalkDir(u.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), ".") {
			t.Errorf("staging file not cleaned up: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking store: %v", err)
	}

	// The final blob must not have been committed.
	if _, err := os.Stat(filepath.Join(u.dir, name)); err == nil {
		t.Error("partial blob must not be committed to the store")
	}
}

// --- quotaTracker unit tests ---

func TestQuotaUnlimited(t *testing.T) {
	q := &quotaTracker{limit: 0}
	for range 3 {
		if !q.reserve(1 << 30) {
			t.Fatal("unlimited quota must always reserve")
		}
	}
}

func TestQuotaReserveFitsExactly(t *testing.T) {
	q := &quotaTracker{limit: 100}
	if !q.reserve(100) {
		t.Fatal("reserve exactly at limit should succeed")
	}
	if got := q.Used(); got != 100 {
		t.Errorf("used = %d, want 100", got)
	}
}

func TestQuotaReserveExceedsLimit(t *testing.T) {
	q := &quotaTracker{limit: 100}
	if q.reserve(101) {
		t.Fatal("reserve over limit must fail")
	}
	if got := q.Used(); got != 0 {
		t.Errorf("used = %d after failed reserve, want 0", got)
	}
}

func TestQuotaReservePartialThenFull(t *testing.T) {
	q := &quotaTracker{limit: 10}
	q.reserve(7)
	// 7 used, 3 remaining — 4 bytes should be refused
	if q.reserve(4) {
		t.Error("reserve that would exceed limit must fail")
	}
	if got := q.Used(); got != 7 {
		t.Errorf("used = %d, want 7 (failed reserve must not change counter)", got)
	}
}

func TestQuotaReleaseRestoresSpace(t *testing.T) {
	q := &quotaTracker{limit: 10}
	q.reserve(10)
	q.release(10)
	if got := q.Used(); got != 0 {
		t.Errorf("used = %d after release, want 0", got)
	}
	if !q.reserve(10) {
		t.Error("quota should be fully available after release")
	}
}

func TestQuotaSeed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "blob"), []byte("1234567890"), 0o644); err != nil {
		t.Fatal(err)
	}
	q := &quotaTracker{limit: 100}
	q.seed(dir)
	if got := q.Used(); got != 10 {
		t.Errorf("seeded used = %d, want 10", got)
	}
}

func TestQuotaSeedExcludesDotfiles(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "blob"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(dir, ".staging.tmp"), []byte("partial"), 0o644)
	q := &quotaTracker{limit: 100}
	q.seed(dir)
	if got := q.Used(); got != 5 {
		t.Errorf("seeded used = %d, want 5 (dotfiles excluded)", got)
	}
}

// --- PUT integration tests ---

func TestPutRequiresContentLength(t *testing.T) {
	u := testUploader(t, "downloads")
	req := httptest.NewRequest(http.MethodPut, "/downloads/blob.tar.gz", strings.NewReader("data"))
	req.Header.Set("If-None-Match", "*")
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	u.put(rec, req)
	if rec.Code != http.StatusLengthRequired {
		t.Fatalf("status = %d, want 411", rec.Code)
	}
}

func TestPutQuotaExceeded(t *testing.T) {
	u := testUploaderWithQuota(t, "downloads", 4)
	rec := httptest.NewRecorder()
	u.put(rec, putReq(t, "downloads", "big.tar.gz", "12345")) // 5 bytes > 4 limit
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("status = %d, want 507", rec.Code)
	}
	if got := u.quota.Used(); got != 0 {
		t.Errorf("used = %d after rejected upload, want 0", got)
	}
}

func TestPutQuotaExceededLedgerEntry(t *testing.T) {
	ledgerPath := filepath.Join(t.TempDir(), "ledger.jsonl")
	ledger, err := openLedger(ledgerPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("openLedger: %v", err)
	}

	qt := &quotaTracker{limit: 4}
	u, err := newBlobUploader(t.TempDir(), "downloads",
		slog.New(slog.NewTextHandler(io.Discard, nil)), ledger, nil, qt, nil, nil)
	if err != nil {
		t.Fatalf("newBlobUploader: %v", err)
	}

	rec := httptest.NewRecorder()
	u.put(rec, putReq(t, "downloads", "big.tar.gz", "12345")) // 5 bytes > 4 limit
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("status = %d, want 507", rec.Code)
	}

	ledger.Close()

	f, err := os.Open(ledgerPath)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer f.Close()

	var entry struct {
		Type    string `json:"type"`
		Details struct {
			Kind          string `json:"kind"`
			Path          string `json:"path"`
			LimitBytes    int64  `json:"limit_bytes"`
			IncomingBytes int64  `json:"incoming_bytes"`
		} `json:"details"`
	}
	found := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if err := json.Unmarshal(sc.Bytes(), &entry); err != nil {
			t.Fatalf("unmarshal ledger line: %v", err)
		}
		if entry.Type == "quota.exceeded" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no quota.exceeded entry in ledger")
	}
	if entry.Details.Kind != "downloads" {
		t.Errorf("kind = %q, want %q", entry.Details.Kind, "downloads")
	}
	if entry.Details.Path != "big.tar.gz" {
		t.Errorf("path = %q, want %q", entry.Details.Path, "big.tar.gz")
	}
	if entry.Details.LimitBytes != 4 {
		t.Errorf("limit_bytes = %d, want 4", entry.Details.LimitBytes)
	}
	if entry.Details.IncomingBytes != 5 {
		t.Errorf("incoming_bytes = %d, want 5", entry.Details.IncomingBytes)
	}
}

func TestPutQuotaFitsUpdatesCounter(t *testing.T) {
	u := testUploaderWithQuota(t, "downloads", 10)
	rec := httptest.NewRecorder()
	u.put(rec, putReq(t, "downloads", "small.tar.gz", "hello")) // 5 bytes
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
	if got := u.quota.Used(); got != 5 {
		t.Errorf("used = %d after upload, want 5", got)
	}
}

func TestPutQuotaReleasedOnInterrupt(t *testing.T) {
	u := testUploaderWithQuota(t, "downloads", 1024)
	body := io.MultiReader(
		strings.NewReader("partial"),
		iotest.ErrReader(errors.New("connection reset by peer")),
	)
	req := httptest.NewRequest(http.MethodPut, "/downloads/big.tar.gz", body)
	req.Header.Set("If-None-Match", "*")
	req.ContentLength = 512
	rec := httptest.NewRecorder()
	u.put(rec, req)
	if rec.Code == http.StatusCreated {
		t.Fatal("interrupted upload must not return 201")
	}
	if got := u.quota.Used(); got != 0 {
		t.Errorf("used = %d after interrupted upload, want 0 (quota must be released)", got)
	}
}

func TestPutQuotaConcurrentExclusion(t *testing.T) {
	// Two concurrent uploads of 6 bytes each against a 10-byte quota — exactly
	// one must succeed. The CAS loop in reserve() ensures they can't both pass.
	const payload = "123456" // 6 bytes
	qt := &quotaTracker{limit: 10}

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		codes []int
	)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Each goroutine gets its own store dir so they don't collide on
			// the filename; the shared quota is the only contention point.
			u, err := newBlobUploader(
				t.TempDir(), "downloads",
				slog.New(slog.NewTextHandler(io.Discard, nil)),
				nil, nil, qt, nil, nil,
			)
			if err != nil {
				t.Errorf("newBlobUploader: %v", err)
				return
			}
			rec := httptest.NewRecorder()
			u.put(rec, putReq(t, "downloads", "blob.tar.gz", payload))
			mu.Lock()
			codes = append(codes, rec.Code)
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	created := 0
	for _, code := range codes {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusInsufficientStorage:
			// expected for the loser
		default:
			t.Errorf("unexpected status %d (want 201 or 507)", code)
		}
	}
	if created != 1 {
		t.Errorf("exactly 1 upload should succeed, got %d; codes: %v", created, codes)
	}
	if got := qt.Used(); got != int64(len(payload)) {
		t.Errorf("used = %d after concurrent uploads, want %d", got, len(payload))
	}
}

// gatedReader wraps r and calls gate() exactly once on the first Read, then
// forwards subsequent reads unmodified. Used to hold a request body inside the
// handler at a chosen point so a second goroutine can be lined up against it.
type gatedReader struct {
	r    io.Reader
	gate func()
	once sync.Once
}

func (g *gatedReader) Read(p []byte) (int, error) {
	g.once.Do(g.gate)
	return g.r.Read(p)
}

// TestPutConcurrentSameNamePublishesOnce verifies that two clients uploading
// the same blob at the same moment leave the quota counter in agreement with
// what actually landed on disk. Without atomic create-if-not-exists at publish
// time, both requests stat "empty", both reserve ContentLength bytes, and both
// rename — one file on disk but the counter reads 2×payload, silently shrinking
// effective quota for every subsequent upload.
//
// The gated reader blocks each request's body Read on entry, so both goroutines
// have already stat'd before either can proceed to publish. That makes the race
// deterministic instead of timing-dependent.
func TestPutConcurrentSameNamePublishesOnce(t *testing.T) {
	u := testUploaderWithQuota(t, "downloads", 1024)
	name := "blob.tar.gz"
	payload := "hello"

	started := make(chan struct{}, 2)
	release := make(chan struct{})

	newReq := func() *http.Request {
		body := &gatedReader{
			r: strings.NewReader(payload),
			gate: func() {
				started <- struct{}{}
				<-release
			},
		}
		req := httptest.NewRequest(http.MethodPut, "/downloads/"+name, body)
		req.Header.Set("If-None-Match", "*")
		req.ContentLength = int64(len(payload))
		return req
	}

	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			u.put(rec, newReq())
			codes[i] = rec.Code
		}(i)
	}
	<-started
	<-started
	close(release)
	wg.Wait()

	entries, err := os.ReadDir(u.dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	var blobs int
	var onDisk int64
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue // staging subtree
		}
		fi, err := e.Info()
		if err != nil {
			t.Fatalf("stat %s: %v", e.Name(), err)
		}
		blobs++
		onDisk += fi.Size()
	}
	if blobs != 1 {
		t.Errorf("blobs on disk = %d, want 1; codes=%v", blobs, codes)
	}
	if onDisk != int64(len(payload)) {
		t.Errorf("on-disk bytes = %d, want %d", onDisk, len(payload))
	}
	if got := u.quota.Used(); got != onDisk {
		t.Errorf("quota.Used() = %d, want %d (must match on-disk size, not sum of racers' reservations); codes=%v",
			got, onDisk, codes)
	}
}

// TestPutSstateConcurrentSizeMismatchSkips is TestPutConcurrentSameNamePublishesOnce's
// counterpart for two racers with genuinely different payload sizes (two
// hash-equiv-redirected builds publishing under the same unihash at once):
// the loser must see 412, not 409, and the winner's bytes must be the ones
// left on disk.
func TestPutSstateConcurrentSizeMismatchSkips(t *testing.T) {
	u := testUploaderWithQuota(t, "sstate", 1024)
	name := "sstate:foo:core2-64:1.0:r0::9:deadbeef_package.tar.zst.siginfo"
	payloads := []string{"short one", "a rather longer payload from the other build"}

	started := make(chan struct{}, 2)
	release := make(chan struct{})

	newReq := func(payload string) *http.Request {
		body := &gatedReader{
			r: strings.NewReader(payload),
			gate: func() {
				started <- struct{}{}
				<-release
			},
		}
		req := httptest.NewRequest(http.MethodPut, "/sstate/"+name, body)
		req.Header.Set("If-None-Match", "*")
		req.ContentLength = int64(len(payload))
		return req
	}

	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			u.put(rec, newReq(payloads[i]))
			codes[i] = rec.Code
		}(i)
	}
	<-started
	<-started
	close(release)
	wg.Wait()

	var created, skipped int
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusPreconditionFailed:
			skipped++
		}
	}
	if created != 1 || skipped != 1 {
		t.Fatalf("codes = %v, want exactly one 201 and one 412", codes)
	}

	got, err := os.ReadFile(filepath.Join(u.dir, name))
	if err != nil {
		t.Fatalf("reading stored blob: %v", err)
	}
	winner := payloads[0]
	if codes[1] == http.StatusCreated {
		winner = payloads[1]
	}
	if string(got) != winner {
		t.Errorf("stored blob = %q, want winner's payload %q", got, winner)
	}
}

func TestParseIdentityPath(t *testing.T) {
	cases := []struct {
		path      string
		wantOK    bool
		wantKind  string
		wantBlob  string
		wantIdent map[string]string
	}{
		// no identity prefix — direct /sstate/ and /downloads/ forms
		{"/sstate/foo.tar.zst", true, "sstate", "foo.tar.zst", map[string]string{}},
		{"/downloads/bar.tar.gz", true, "downloads", "bar.tar.gz", map[string]string{}},
		// nested blob path (sstate layout: hash[:2]/hash[2:4]/file)
		{"/sstate/14/ae/foo.tar.zst", true, "sstate", "14/ae/foo.tar.zst", map[string]string{}},
		// single identity key before kind
		{"/machine/qemux86-64/sstate/foo.tar.zst", true, "sstate", "foo.tar.zst", map[string]string{"machine": "qemux86-64"}},
		// two identity keys before kind
		{"/machine/qemux86-64/buildname/20260523/sstate/14/ae/foo.tar.zst", true, "sstate", "14/ae/foo.tar.zst", map[string]string{"machine": "qemux86-64", "buildname": "20260523"}},
		// downloads with prefix
		{"/machine/qemux86-64/downloads/bar.tar.gz", true, "downloads", "bar.tar.gz", map[string]string{"machine": "qemux86-64"}},
		// odd-length prefix (key without value before kind) — malformed
		{"/machine/sstate/foo.tar.zst", false, "", "", nil},
		// no kind sentinel at all
		{"/foo/bar", false, "", "", nil},
		// missing blob name after kind
		{"/sstate/", false, "", "", nil},
		{"/machine/qemux86-64/sstate/", false, "", "", nil},
	}
	for _, c := range cases {
		identity, kind, blob, ok := parseIdentityPath(c.path)
		if ok != c.wantOK {
			t.Errorf("parseIdentityPath(%q): ok=%v, want %v", c.path, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if kind != c.wantKind {
			t.Errorf("parseIdentityPath(%q): kind=%q, want %q", c.path, kind, c.wantKind)
		}
		if blob != c.wantBlob {
			t.Errorf("parseIdentityPath(%q): blob=%q, want %q", c.path, blob, c.wantBlob)
		}
		for k, v := range c.wantIdent {
			if got := identity[k]; got != v {
				t.Errorf("parseIdentityPath(%q): identity[%q]=%q, want %q", c.path, k, got, v)
			}
		}
		if len(identity) != len(c.wantIdent) {
			t.Errorf("parseIdentityPath(%q): identity has %d keys, want %d", c.path, len(identity), len(c.wantIdent))
		}
	}
}

// TestPutStoresRebuildCost checks YOCACHE_REBUILD_MS lands in the inventory,
// and that an upload without it (an older layer) or with a bad value is still
// accepted, storing NULL: the blob itself is fine either way.
func TestPutStoresRebuildCost(t *testing.T) {
	inv, db := newTestInventory(t)
	qt := &quotaTracker{}
	u, err := newBlobUploader(t.TempDir(), "sstate", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, qt, inv, nil)
	if err != nil {
		t.Fatalf("newBlobUploader: %v", err)
	}
	for _, tc := range []struct {
		name, header string
		want         sql.NullInt64
	}{
		{"aa/bb/sstate:a::1:r0::14:aaaa_populate_sysroot.tar.zst", "3456", sql.NullInt64{Int64: 3456, Valid: true}},
		{"aa/bb/sstate:b::1:r0::14:bbbb_populate_sysroot.tar.zst", "", sql.NullInt64{}},
		{"aa/bb/sstate:c::1:r0::14:cccc_populate_sysroot.tar.zst", "soon", sql.NullInt64{}},
		{"aa/bb/sstate:d::1:r0::14:dddd_populate_sysroot.tar.zst", "-5", sql.NullInt64{}},
	} {
		req := putReq(t, "sstate", tc.name, "BLOB")
		if tc.header != "" {
			req.Header.Set("X-BitBake-var-YOCACHE_REBUILD_MS", tc.header)
		}
		rec := httptest.NewRecorder()
		u.put(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s: put status = %d, want 201", tc.header, rec.Code)
		}
		var got sql.NullInt64
		if err := db.QueryRow(`SELECT rebuild_ms FROM blobs WHERE kind = 'sstate' AND path = ?`, tc.name).Scan(&got); err != nil {
			t.Fatalf("%s: query: %v", tc.header, err)
		}
		if got != tc.want {
			t.Errorf("header %q: rebuild_ms = %+v, want %+v", tc.header, got, tc.want)
		}
	}
}

// Failing to delete what should be evicted is a fault on the server (500),
// unlike having nothing left to evict (507).
func TestPutStatusWhenEvictionFails(t *testing.T) {
	for _, c := range []struct {
		name             string
		stuck, deletable int64 // bytes in the store, of a quota of 200
		want             int
	}{
		{"nothing can be deleted", 200, 0, http.StatusInternalServerError},
		{"too little can be deleted", 150, 50, http.StatusInternalServerError},
		{"enough can be deleted", 100, 100, http.StatusCreated},
		{"nothing to evict", 0, 0, http.StatusInsufficientStorage},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := testUploaderWithQuota(t, "downloads", 200)
			u.quota.used.Store(200)
			inv, db := newTestInventory(t)
			if c.stuck > 0 {
				// A non-empty directory can't be removed, not even by root.
				writeTestBlob(t, filepath.Join(u.dir, "stuck"), "f", nil)
				insertBlobAt(t, db, "downloads", "stuck", c.stuck, 1)
			}
			if c.deletable > 0 {
				writeTestBlob(t, u.dir, "deletable", make([]byte, c.deletable))
				insertBlobAt(t, db, "downloads", "deletable", c.deletable, 2)
			}
			u.eviction = &EvictionManager{log: u.log, policies: []EvictionPolicy{
				&LRUPolicy{inventory: inv, stores: map[string]string{"downloads": u.dir}, quota: u.quota, log: u.log},
			}}

			rec := httptest.NewRecorder()
			u.put(rec, putReq(t, "downloads", "new.tgz", strings.Repeat("x", 100)))
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d", rec.Code, c.want)
			}
		})
	}
}
