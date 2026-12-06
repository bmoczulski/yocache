package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSstateExistsHandler(t *testing.T) {
	inv, db := newTestInventory(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	rec := newAccessRecorder(inv, log)
	defer rec.Close()
	u := testUploader(t, "sstate")
	u.inventory, u.access = inv, rec
	if res := httptest.NewRecorder(); true {
		u.put(res, putReq(t, "sstate", testSstateArchive, "12345"))
		if res.Code != http.StatusCreated {
			t.Fatalf("put = %d", res.Code)
		}
	}
	blocked := newRecipeBlockList([]string{"bad"}).blocked
	body := `{"machine":"m","buildname":"b1","paths":["` + testSstateArchive + `","37/00/sstate:foo::1:r0::14:absent_patch.tar.zst","../etc/passwd","37/00/sstate:bad::1:r0::14:x_patch.tar.zst"]}`

	ask := func(enabled bool) []bool {
		res := httptest.NewRecorder()
		sstateExistsHandler(u, blocked, enabled, log)(res, httptest.NewRequest(http.MethodPost, "/api/v1/sstate/exists", strings.NewReader(body)))
		var got sstateExistsResponse
		if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %q: %v", res.Body.String(), err)
		}
		return got.Exists
	}
	if got := ask(true); len(got) != 4 || !got[0] || got[1] || got[2] || got[3] {
		t.Errorf("exists = %v, want [true false false false]", got)
	}
	if got := ask(false); len(got) != 4 || got[0] {
		t.Errorf("exists with blobs disabled = %v, want all false", got)
	}
	// Too many paths, or too big a body: 413, with the limit advertised.
	for name, b := range map[string]string{
		"paths": `{"paths":[` + strings.Repeat(`"x",`, sstateExistsMaxPaths) + `"x"]}`,
		"body":  `{"paths":["` + strings.Repeat("x", sstateExistsMaxBody) + `"]}`,
	} {
		res := httptest.NewRecorder()
		sstateExistsHandler(u, blocked, true, log)(res, httptest.NewRequest(http.MethodPost, "/api/v1/sstate/exists", strings.NewReader(b)))
		if res.Code != http.StatusRequestEntityTooLarge || res.Header().Get(sstateExistsMaxPathsHeader) == "" {
			t.Errorf("%s: status %d, header %q; want 413 with the limit advertised", name, res.Code, res.Header().Get(sstateExistsMaxPathsHeader))
		}
	}

	// Hits are probes, like a HEAD: they bump accessed_at but aren't credited
	// to the build until it GETs the object.
	if _, err := db.Exec(`UPDATE blobs SET accessed_at = 1 WHERE path = ?`, testSstateArchive); err != nil {
		t.Fatal(err)
	}
	ask(true)
	rec.Flush()
	if _, _, count, _, _, ok := queryBuildDownload(t, db, "b1", "sstate", sstateChecksum(testSstateArchive)); ok {
		t.Errorf("build_downloads row with count %d, want none for a probe", count)
	}
	if _, _, at, _ := queryBlobRow(t, db, "sstate", testSstateArchive); at <= 1 {
		t.Errorf("accessed_at = %d, want bumped by the probe", at)
	}
}
