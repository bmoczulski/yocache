package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadOnlyGate(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		pass         bool
	}{
		{http.MethodGet, "/sstate/aa/bb/sstate:x.tar.zst", true},
		{http.MethodHead, "/downloads/foo.tar.gz", true},
		{http.MethodGet, "/hashequiv", true},
		{http.MethodPost, "/api/v1/sstate/exists", true},
		{http.MethodPut, "/sstate/aa/bb/sstate:x.tar.zst", false},
		{http.MethodPut, "/downloads/foo.tar.gz", false},
		{http.MethodPost, "/api/build-report", false},
		{http.MethodPost, "/api/v1/sstate/exists/extra", false},
		{http.MethodDelete, "/sstate/aa/bb/sstate:x.tar.zst", false},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			var reached, marked bool
			h := readOnlyGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached, marked = true, isReadOnly(r)
			}))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader("body")))
			if reached != tc.pass {
				t.Fatalf("handler reached = %v, want %v", reached, tc.pass)
			}
			if tc.pass {
				if !marked {
					t.Error("request passed without the read-only mark")
				}
				return
			}
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("status = %d, want 405", rec.Code)
			}
			if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
				t.Errorf("Allow = %q, want \"GET, HEAD\"", got)
			}
		})
	}
}

func TestIsReadOnlyUnmarked(t *testing.T) {
	if isReadOnly(httptest.NewRequest(http.MethodGet, "/", nil)) {
		t.Error("a request that skipped the gate reads as read-only")
	}
}

func TestOptionalAddr(t *testing.T) {
	for in, want := range map[string]string{
		"":      "",
		"off":   "",
		"OFF":   "",
		"no":    "",
		"No":    "",
		":6769": ":6769",
		"none":  "none",
	} {
		if got := optionalAddr(in); got != want {
			t.Errorf("optionalAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
