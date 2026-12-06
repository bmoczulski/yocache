package main

import (
	"context"
	"net/http"
)

// readOnlyCtxKey marks a request that arrived on the read-only listener
// (--readonly-addr); see readOnlyGate.
type readOnlyCtxKey struct{}

// readOnlyGate guards the read-only listener: it lets through only requests
// that change nothing on the server and marks them, so a handler with a
// read-only variant (the /hashequiv WebSocket) can pick it. GET and HEAD
// pass, and so does the one POST that only reads, the batched sstate
// existence check; any other request is refused with 405. A refusal is
// logged at debug level only: a build pointed here without
// YOCACHE_SKIP_UPLOAD_TYPES = "all" would log one per artifact.
func readOnlyGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet, r.Method == http.MethodHead:
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sstate/exists":
		default:
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "read-only listener", http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), readOnlyCtxKey{}, true)))
	})
}

// isReadOnly reports whether r passed through readOnlyGate.
func isReadOnly(r *http.Request) bool {
	ro, _ := r.Context().Value(readOnlyCtxKey{}).(bool)
	return ro
}
