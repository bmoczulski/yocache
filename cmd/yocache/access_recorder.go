package main

import (
	"log/slog"
	"sync/atomic"
	"time"
)

// accessRecorder takes the inventory bookkeeping of a cache hit (bump the
// blob's accessed_at for LRU, attribute the fetch to the requesting build) off
// the request path.
//
// Doing it inline cost two SQLite write transactions and a read per hit, and
// SQLite allows one writer at a time: concurrent hits queued on its lock, so
// throughput stayed flat however many clients asked, and under heavy load a
// HEAD could wait seconds in SQLite's busy handler with the CPU idle. Now a hit
// only does a non-blocking channel send.
//
// Two goroutines do the rest. The aggregator merges events into an
// accessBatch, keyed by blob and by (build, artifact), which costs a map
// update per event, never a DB call. The flusher writes one merged batch per
// transaction. Batches are handed over on an unbuffered channel only while the
// flusher is idle, so a slow transaction never stops intake: the aggregator
// keeps merging into the next batch meanwhile. DB work therefore scales with
// the number of distinct blobs hit per interval, not with the hit rate.
//
// The price is a short delay (about flushInterval) before accessed_at and the
// build_downloads rows reflect a hit. Eviction tolerates that. Build stats
// don't have to: buildStatsHandler calls Flush first, so a build's summary
// always includes all of its own fetches.
//
// A nil *accessRecorder records nothing, like a nil *Ledger.
type accessRecorder struct {
	inv       *blobInventory
	log       *slog.Logger
	ch        chan accessEvent
	flushes   chan chan struct{}
	toFlusher chan *accessBatch
	done      chan struct{}
	closed    atomic.Bool
	dropped   atomic.Int64

	flushInterval time.Duration
	flushAt       int // distinct keys that trigger a write before the interval ends
	maxKeys       int // distinct keys held at most while the flusher lags; beyond, events drop
}

// accessEvent is one hit to record. buildName empty means "touch only": the
// request carried no build identity, or was a probe (HEAD, batched existence
// check) or a GET that sent no body, so there is nothing to attribute.
type accessEvent struct {
	kind, path, buildName string
	size                  int64 // body bytes actually sent to the build
	at                    int64 // Unix seconds, taken when the hit was served
}

const (
	accessQueueSize     = 1 << 16 // events in flight between handlers and the aggregator
	accessFlushInterval = 200 * time.Millisecond
	accessFlushAt       = 1 << 14
	accessMaxKeys       = 1 << 20 // ~100+ MB worst case; only reached if the DB stalls for long
)

func newAccessRecorder(inv *blobInventory, log *slog.Logger) *accessRecorder {
	r := &accessRecorder{
		inv:           inv,
		log:           log,
		ch:            make(chan accessEvent, accessQueueSize),
		flushes:       make(chan chan struct{}),
		toFlusher:     make(chan *accessBatch),
		done:          make(chan struct{}),
		flushInterval: accessFlushInterval,
		flushAt:       accessFlushAt,
		maxKeys:       accessMaxKeys,
	}
	flusherDone := make(chan struct{})
	go r.flusher(flusherDone)
	go r.aggregate(flusherDone)
	return r
}

// Record queues ev and returns immediately. If the queue is full the event is
// dropped (with a rate-limited warning) rather than making a request wait:
// losing an accessed_at bump or a build-stats row is better than stalling a
// build.
func (r *accessRecorder) Record(ev accessEvent) {
	if r == nil || r.closed.Load() {
		return
	}
	select {
	case r.ch <- ev:
	default:
		r.drop()
	}
}

// drop counts a lost event, warning on the first and every 1000th after so an
// overload shows up in the log without flooding it.
func (r *accessRecorder) drop() {
	if n := r.dropped.Add(1); n == 1 || n%1000 == 0 {
		r.log.Warn("access recorder: overloaded, events dropped", "dropped_total", n)
	}
}

// Flush returns once every event recorded before the call is in the DB.
func (r *accessRecorder) Flush() {
	if r == nil || r.closed.Load() {
		return
	}
	ack := make(chan struct{})
	select {
	case r.flushes <- ack:
		<-ack
	case <-r.done:
	}
}

// Close writes whatever is still queued and stops both goroutines. Call it
// only after the HTTP server has shut down, so no Record can race with it.
func (r *accessRecorder) Close() {
	if r == nil || !r.closed.CompareAndSwap(false, true) {
		return
	}
	close(r.ch)
	<-r.done
}

// aggregate merges incoming events into the current batch and hands it to the
// flusher when it is due (interval elapsed, size threshold reached, or a
// Flush is waiting) and the flusher is free.
func (r *accessRecorder) aggregate(flusherDone <-chan struct{}) {
	defer close(r.done)
	ticker := time.NewTicker(r.flushInterval)
	defer ticker.Stop()

	cur := newAccessBatch()
	due := false
	add := func(ev accessEvent) {
		if cur.size() >= r.maxKeys {
			r.drop()
			return
		}
		cur.add(ev)
		if cur.size() >= r.flushAt {
			due = true
		}
	}
	for {
		// A nil channel blocks forever in select, so the hand-off case is
		// only live while there is something due to write.
		var out chan<- *accessBatch
		if due && (!cur.empty() || len(cur.acks) > 0) {
			out = r.toFlusher
		}
		select {
		case ev, ok := <-r.ch:
			if !ok {
				r.toFlusher <- cur // final batch, even if empty: it may carry acks
				close(r.toFlusher)
				<-flusherDone
				return
			}
			add(ev)
		case <-ticker.C:
			due = due || !cur.empty()
		case ack := <-r.flushes:
			// Take in everything already queued, so the ack covers it.
			for drained := false; !drained; {
				select {
				case ev, ok := <-r.ch:
					if !ok {
						drained = true // Close is under way; the final batch covers it
						break
					}
					add(ev)
				default:
					drained = true
				}
			}
			cur.acks = append(cur.acks, ack)
			due = true
		case out <- cur:
			cur = newAccessBatch()
			due = false
		}
	}
}

// flusher writes batches one at a time, in order, then releases any Flush
// waiting on them: since batches never overtake each other, an ack means
// every earlier event is written too.
func (r *accessRecorder) flusher(done chan<- struct{}) {
	defer close(done)
	for b := range r.toFlusher {
		if err := r.inv.applyAccessBatch(b); err != nil {
			r.log.Warn("access recorder: batch write failed", "keys", b.size(), "err", err)
		}
		for _, ack := range b.acks {
			close(ack)
		}
	}
}

// accessBatch is a set of hits merged by key: one accessed_at per blob (the
// latest), one build_downloads row per (build, kind, artifact) with its fetch
// count and the bytes and path of its first hit.
type accessBatch struct {
	touches   map[blobKey]int64
	downloads map[dlKey]*dlRow
	dlOrder   []dlKey // insertion order, so writes are deterministic
	acks      []chan struct{}
}

type blobKey struct{ kind, path string }
type dlKey struct{ build, kind, artifact string }
type dlRow struct {
	path        string // first hit's path, for the build_ms lookup
	bytes       int64
	count       int64
	first, last int64
}

func newAccessBatch() *accessBatch {
	return &accessBatch{touches: make(map[blobKey]int64), downloads: make(map[dlKey]*dlRow)}
}

func (b *accessBatch) add(ev accessEvent) {
	k := blobKey{ev.kind, ev.path}
	b.touches[k] = max(b.touches[k], ev.at)
	if ev.buildName == "" {
		return
	}
	artifact := ev.path
	if ev.kind == "sstate" {
		artifact = sstateChecksum(ev.path)
	}
	dk := dlKey{ev.buildName, ev.kind, artifact}
	row, ok := b.downloads[dk]
	if !ok {
		row = &dlRow{path: ev.path, first: ev.at, last: ev.at}
		b.downloads[dk] = row
		b.dlOrder = append(b.dlOrder, dk)
	}
	row.bytes += ev.size
	row.count++
	row.first = min(row.first, ev.at)
	row.last = max(row.last, ev.at)
}

// size is the number of rows the batch will write.
func (b *accessBatch) size() int { return len(b.touches) + len(b.downloads) }

func (b *accessBatch) empty() bool { return b.size() == 0 }
