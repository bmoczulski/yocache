package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"time"
)

// Ledger is an append-only JSONL audit log of important server-side state
// changes — what the server did to its own stored state.
//
// One JSON object per line; parseable with jq or DuckDB's read_ndjson(). New
// entry types are added by defining a new details struct and a new Record*
// method — no schema migration, no format change.
//
// A dedicated drain goroutine owns the file descriptor; handler goroutines
// send pre-marshaled lines to a buffered channel and return immediately.
// The channel absorbs bursts without blocking callers; if it is full the entry
// is dropped with a warning rather than stalling a build request.
// flock is not needed: yocache is a single binary; all writers share the same
// process. If multi-server federation ever needs a shared ledger, the right
// path is SQLite (already planned for inventory state), not flock over JSONL.
type Ledger struct {
	ch   chan []byte
	done chan struct{}
	f    *os.File
	log  *slog.Logger
	obs  ledgerObserver
}

// ledgerObserver is told about every entry a Ledger records, with its typed
// details struct, whether or not the entry makes it to the file. It is how
// /metrics counts artifact and hash-equivalence events without a second call
// next to every Record* call (see metrics.observeLedger).
type ledgerObserver interface {
	observeLedger(details any)
}

// observeWith makes o see every entry recorded from now on. Call before the
// server starts handling requests.
func (l *Ledger) observeWith(o ledgerObserver) {
	if l != nil {
		l.obs = o
	}
}

// ledgerEntry is the on-wire shape of every ledger line.
type ledgerEntry struct {
	Ts      time.Time       `json:"ts"`
	Type    string          `json:"type"`
	BuildID string          `json:"build_id,omitempty"`
	Details json.RawMessage `json:"details,omitempty"`
}

// openLedger opens (or creates) the JSONL ledger file at path. The file is
// opened for append so existing history is never overwritten on restart.
func openLedger(path string, log *slog.Logger) (*Ledger, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	l := &Ledger{
		ch:   make(chan []byte, 4096),
		done: make(chan struct{}),
		f:    f,
		log:  log,
	}
	go l.drain()
	return l, nil
}

// drain is the sole writer to the file. It runs until ch is closed, then
// closes done so Close can unblock and shut down cleanly.
func (l *Ledger) drain() {
	defer close(l.done)
	for b := range l.ch {
		if _, err := l.f.Write(b); err != nil {
			l.log.Warn("ledger: write failed", "err", err)
		}
	}
}

// Close signals drain to stop, waits for it to flush all buffered entries,
// then closes the file. Must be called only after all Record* callers have
// returned (i.e. after the HTTP server has shut down).
func (l *Ledger) Close() error {
	close(l.ch)
	<-l.done
	return l.f.Close()
}

// write marshals entry to JSON and enqueues it for the drain goroutine.
// Errors are logged as warnings — a ledger failure must never stall or break
// a build request. If the channel is full the entry is dropped.
// A nil receiver is a no-op so callers can pass nil for optional ledgers (e.g. tests).
func (l *Ledger) write(entry ledgerEntry) {
	if l == nil {
		return
	}
	b, err := json.Marshal(entry)
	if err != nil {
		l.log.Warn("ledger: marshal failed", "type", entry.Type, "err", err)
		return
	}
	b = append(b, '\n')
	select {
	case l.ch <- b:
	default:
		l.log.Warn("ledger: channel full, entry dropped", "type", entry.Type)
	}
}

// marshalDetails is a helper that marshals a details value and returns a
// RawMessage. On failure it returns nil and logs — the entry is still written
// (without details) rather than dropped.
func (l *Ledger) marshalDetails(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		l.log.Warn("ledger: details marshal failed", "err", err)
		return nil
	}
	return b
}

// record is the single path every Record* method takes: it tells the
// observer, if any, then writes the entry.
func (l *Ledger) record(typ, buildID string, details any) {
	if l == nil {
		return
	}
	if l.obs != nil {
		l.obs.observeLedger(details)
	}
	l.write(ledgerEntry{
		Ts:      time.Now().UTC(),
		Type:    typ,
		BuildID: buildID,
		Details: l.marshalDetails(details),
	})
}

// --- Entry types ---

// artifactAddedDetails is the details payload for artifact.added.
type artifactAddedDetails struct {
	Kind      string `json:"kind"`                 // "sstate" or "downloads"
	Path      string `json:"path"`                 // relative path inside the store
	Size      int64  `json:"size"`                 // bytes written
	Machine   string `json:"machine,omitempty"`    // X-BitBake-var-MACHINE from the PUT request
	Distro    string `json:"distro,omitempty"`     // X-BitBake-var-DISTRO from the PUT request
	BuildName string `json:"build_name,omitempty"` // X-BitBake-var-BUILDNAME from the PUT request
}

// RecordArtifactAdded records that a blob was successfully stored (after a PUT
// committed). size is the number of bytes written to disk. machine, distro, and
// buildName are extracted from X-BitBake-var-* request headers when present.
func (l *Ledger) RecordArtifactAdded(kind, path string, size int64, buildID, machine, distro, buildName string) {
	l.record("artifact.added", buildID, artifactAddedDetails{
		Kind: kind, Path: path, Size: size,
		Machine: machine, Distro: distro, BuildName: buildName,
	})
}

// artifactFetchedDetails is the details payload for artifact.fetched.
type artifactFetchedDetails struct {
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	Machine   string `json:"machine,omitempty"`    // from identity path prefix, if present
	BuildName string `json:"build_name,omitempty"` // from identity path prefix, if present
}

// RecordArtifactFetched records that a stored blob was served to a client (a
// cache hit on GET). machine and buildName are parsed from the identity path
// prefix when the request used a prefixed URL; empty otherwise.
func (l *Ledger) RecordArtifactFetched(kind, path, buildID, machine, buildName string) {
	l.record("artifact.fetched", buildID, artifactFetchedDetails{Kind: kind, Path: path, Machine: machine, BuildName: buildName})
}

// artifactProbedDetails is the details payload for artifact.probed.
type artifactProbedDetails struct {
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	Machine   string `json:"machine,omitempty"`    // from identity path prefix or batch request
	BuildName string `json:"build_name,omitempty"` // from identity path prefix or batch request
}

// RecordArtifactProbed records that a client asked whether a stored blob
// exists without downloading it: a cache hit on HEAD, or on the batched
// existence check. Builds probe far more objects than they end up fetching.
func (l *Ledger) RecordArtifactProbed(kind, path, buildID, machine, buildName string) {
	l.record("artifact.probed", buildID, artifactProbedDetails{Kind: kind, Path: path, Machine: machine, BuildName: buildName})
}

// artifactMissedDetails is the details payload for artifact.missed.
type artifactMissedDetails struct {
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	Machine   string `json:"machine,omitempty"`    // from identity path prefix, if present
	BuildName string `json:"build_name,omitempty"` // from identity path prefix, if present
}

// RecordArtifactMissed records that a lookup found no stored blob (a cache
// miss on GET/HEAD — bitbake will fall back to the upstream mirror). machine
// and buildName are parsed from the identity path prefix when the request used
// a prefixed URL; empty otherwise.
func (l *Ledger) RecordArtifactMissed(kind, path, buildID, machine, buildName string) {
	l.record("artifact.missed", buildID, artifactMissedDetails{Kind: kind, Path: path, Machine: machine, BuildName: buildName})
}

// quotaExceededDetails is the details payload for quota.exceeded.
type quotaExceededDetails struct {
	Kind          string `json:"kind"`           // "sstate" or "downloads"
	Path          string `json:"path"`           // artifact name that was rejected
	LimitBytes    int64  `json:"limit_bytes"`    // configured quota
	UsedBytes     int64  `json:"used_bytes"`     // bytes in use at rejection time
	IncomingBytes int64  `json:"incoming_bytes"` // size of the rejected upload
}

// RecordQuotaExceeded records that a PUT was rejected because the storage
// quota would have been exceeded (507 Insufficient Storage).
func (l *Ledger) RecordQuotaExceeded(kind, path string, limit, used, incoming int64) {
	l.record("quota.exceeded", "", quotaExceededDetails{
		Kind: kind, Path: path,
		LimitBytes: limit, UsedBytes: used, IncomingBytes: incoming,
	})
}

// artifactEvictedDetails is the details payload for artifact.evicted.
// Not yet called — defined here as the extension point for eviction policy.
type artifactEvictedDetails struct {
	Kind       string `json:"kind"`
	Path       string `json:"path"`
	Policy     string `json:"policy"`                // e.g. "lru", "lfu", "manual"
	EvictedFor string `json:"evicted_for,omitempty"` // artifact that triggered the eviction
}

// RecordArtifactEvicted records that a blob was removed by an eviction policy.
// Called by future eviction logic; not wired up yet.
func (l *Ledger) RecordArtifactEvicted(kind, path, policy, evictedFor string) {
	l.record("artifact.evicted", "", artifactEvictedDetails{
		Kind: kind, Path: path, Policy: policy, EvictedFor: evictedFor,
	})
}

// hashEquivSetDetails is the details payload for hash.equiv_set.
type hashEquivSetDetails struct {
	Method   string `json:"method"`
	Taskhash string `json:"taskhash"`
	Unihash  string `json:"unihash"`
}

// RecordHashEquivSet records that the server assigned a new unihash for a
// (method, taskhash) pair (first-write-wins).
func (l *Ledger) RecordHashEquivSet(method, taskhash, unihash, buildID string) {
	l.record("hash.equiv_set", buildID, hashEquivSetDetails{
		Method: method, Taskhash: taskhash, Unihash: unihash,
	})
}
