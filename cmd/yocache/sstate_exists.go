package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// sstateExistsRequest is the body of POST /api/v1/sstate/exists: the sstate
// object names (paths under the sstate store, as a mirror URL's PATH) a build
// wants to know about, plus the build identity a HEAD would carry in its
// /machine/<m>/buildname/<b>/ URL prefix.
type sstateExistsRequest struct {
	Machine   string   `json:"machine,omitempty"`
	BuildName string   `json:"buildname,omitempty"`
	Paths     []string `json:"paths"`
}

// sstateExistsResponse answers with one bool per requested path, in order.
type sstateExistsResponse struct {
	Exists []bool `json:"exists"`
}

// Limits on one request. Clients split bigger checks into chunks: the path
// limit is advertised in sstateExistsMaxPathsHeader on every answer (413
// included) so a client can size its chunks without guessing. The body limit
// only backs it up against absurdly long paths; at ~156 bytes a path, the
// path limit is reached first. Both bound the memory one request may take.
const (
	sstateExistsMaxPaths       = 1 << 16
	sstateExistsMaxBody        = 32 << 20
	sstateExistsMaxPathsHeader = "X-Yocache-Batch-Max-Paths"
)

// sstateExistsHandler answers, in one round trip, which of many sstate
// objects are stored: what bitbake's setscene check otherwise asks with one
// HEAD per object. Each path is recorded exactly as a HEAD would be (access
// log hit/miss, accessed_at bump, attribution to the build), so metrics, LRU
// order and the end-of-build summary don't depend on which way a build asked.
//
// enabled false (--hash-equivalence only) answers every path as absent, the
// way the blob routes 404 in that mode.
func sstateExistsHandler(u *blobUploader, blocked func(kind, name string) bool, enabled bool, log *slog.Logger) http.HandlerFunc {
	maxPaths := strconv.Itoa(sstateExistsMaxPaths)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(sstateExistsMaxPathsHeader, maxPaths)
		var req sstateExistsRequest
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, sstateExistsMaxBody)).Decode(&req)
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig):
			http.Error(w, "request body too large; split the paths into chunks of at most "+maxPaths, http.StatusRequestEntityTooLarge)
			return
		case err != nil:
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		case len(req.Paths) > sstateExistsMaxPaths:
			http.Error(w, "too many paths; at most "+maxPaths+" per request", http.StatusRequestEntityTooLarge)
			return
		}
		resp := sstateExistsResponse{Exists: make([]bool, len(req.Paths))}
		hits := 0
		if enabled {
			now := time.Now().Unix()
			for i, name := range req.Paths {
				if !safeBlobName(name) || blocked("sstate", name) {
					u.accessLog.RecordArtifactMissed(u.kind, name, "", req.Machine, req.BuildName)
					continue
				}
				fi, err := os.Stat(filepath.Join(u.dir, name))
				if err != nil || !fi.Mode().IsRegular() {
					u.accessLog.RecordArtifactMissed(u.kind, name, "", req.Machine, req.BuildName)
					continue
				}
				resp.Exists[i] = true
				hits++
				// A probe, like a HEAD: interest for eviction, not credited to
				// the build until it GETs the object.
				u.accessLog.RecordArtifactProbed(u.kind, name, "", req.Machine, req.BuildName)
				u.access.Record(accessEvent{kind: u.kind, path: name, at: now})
			}
		}
		// One line per batch rather than per object: a build checks thousands.
		log.Info("sstate exists batch", "paths", len(req.Paths), "hits", hits,
			"machine", req.Machine, "build_name", req.BuildName, "remote", r.RemoteAddr)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}
}
