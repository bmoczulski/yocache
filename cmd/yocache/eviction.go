package main

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"time"
)

// EvictionPolicy frees disk space on demand. A policy removes blobs according
// to its own ordering (LRU, LFU, manual, …) and reports how many bytes it
// actually freed. Freed may be less than needed when the store is nearly empty.
type EvictionPolicy interface {
	Name() string
	Evict(needed int64) (freed int64, err error)
}

// EvictionManager chains one or more EvictionPolicy implementations. TryFree
// walks the chain until freed >= needed or all policies are exhausted.
// A nil manager or one with no policies is a safe no-op.
type EvictionManager struct {
	policies []EvictionPolicy
	log      *slog.Logger
}

// TryFree attempts to free at least needed bytes. It calls each policy in
// order, stopping as soon as the cumulative freed bytes reaches needed.
// Returns total freed bytes (may be less than needed if the store is too empty)
// and any errors collected from the policies. Policy errors are non-fatal: the
// chain continues past a failing policy so partial eviction is still attempted.
func (m *EvictionManager) TryFree(needed int64) (int64, error) {
	if m == nil || len(m.policies) == 0 {
		return 0, nil
	}
	var total int64
	var errs []error
	for _, p := range m.policies {
		if total >= needed {
			break
		}
		freed, err := p.Evict(needed - total)
		if err != nil {
			m.log.Warn("eviction policy error", "policy", p.Name(), "err", err)
			errs = append(errs, err)
		}
		total += freed
	}
	return total, errors.Join(errs...)
}

// LRUPolicy evicts the least-recently-accessed blobs first. It uses
// blobInventory as the source of truth for ordering and removes blobs from
// disk, the quota counter, and the inventory atomically per group (see
// blobGroup) — never per individual file, so an sstate archive and its
// .siginfo/.sig sidecars always leave together.
//
// Every --evict policy is this one with some fields set (see
// parseEvictionPolicy): weighted-lru-sstate changes the order, max-age* and
// max-size-* stop before the store is empty.
//
// If kind is set, eviction is scoped to that store kind only (e.g. "sstate")
// — blobs of other kinds are never considered, evicted, or touched. This
// backs the "lru-sstate" policy: sstate accumulates stale, no-longer-needed
// entries as a project evolves and should be trimmed first, while downloads
// are a flatter, saturating cost that's worth preserving longer.
//
// hashEquiv is nil-safe: when set, a fully-evicted sstate group also updates
// the hash-equiv entries of its unihash (see hashEquivStore.EvictUnihash):
// each taskhash moves to an equivalent unihash that still has its archive, or
// is forgotten if there is none, so a hash-equiv answer never outlives the
// blob it points at.
type LRUPolicy struct {
	inventory *blobInventory
	stores    map[string]string // kind → abs root dir
	quota     *quotaTracker
	ledger    *Ledger
	hashEquiv *hashEquivStore
	log       *slog.Logger
	kind      string // empty = all kinds
	// weighted ranks groups by idle time × size / rebuild cost instead of
	// idle time alone (see WeightedGroupCandidatesByKind): big groups that
	// are cheap to rebuild go first. Needs kind, as only sstate has a
	// rebuild cost.
	weighted bool
	// maxAge, if set, limits eviction to groups nobody has accessed for
	// this long.
	maxAge *timeSpan
	// maxSize, if positive, limits eviction to what kind takes up beyond
	// this many bytes. Needs kind.
	maxSize int64
}

func (p *LRUPolicy) Name() string {
	name := "lru"
	switch {
	case p.weighted:
		name = "weighted-lru"
	case p.maxAge != nil:
		name = "max-age"
	case p.maxSize > 0:
		name = "max-size"
	}
	if p.kind == "" {
		return name
	}
	return name + "-" + p.kind
}

// Evict removes the oldest groups (by their most-recently-accessed member)
// until freed >= needed, the store is empty, or only groups that maxAge or
// maxSize protect are left. Blobs in the inventory that no
// longer exist on disk are cleaned up silently — they represent an external
// delete and don't count toward freed (the space was already returned to the
// OS). If it falls short because files could not be deleted, it returns an
// error along with what it did free.
func (p *LRUPolicy) Evict(needed int64) (int64, error) {
	const batchSize = 50
	// Both limits are checked here, on demand: nothing is evicted for its
	// age, or for its kind's size, while the quota still has room.
	cutoff := int64(math.MaxInt64)
	if p.maxAge != nil {
		cutoff = p.maxAge.before(time.Now()).Unix()
	}
	excess := int64(math.MaxInt64)
	if p.maxSize > 0 {
		used, err := p.inventory.KindSize(p.kind)
		if err != nil {
			return 0, fmt.Errorf("lru evict: %w", err)
		}
		excess = used - p.maxSize
	}
	var freed int64
	failed := false
	for freed < needed && excess > 0 {
		var cands []blobGroup
		var err error
		switch {
		case p.weighted:
			cands, err = p.inventory.WeightedGroupCandidatesByKind(p.kind, time.Now().Unix(), batchSize)
		default:
			cands, err = p.inventory.IdleGroupCandidates(p.kind, cutoff, batchSize)
		}
		if err != nil {
			return freed, fmt.Errorf("lru evict: %w", err)
		}
		if len(cands) == 0 {
			break
		}
		progress := false
		for _, g := range cands {
			if freed >= needed || excess <= 0 {
				break
			}
			n, stuck := p.evictGroup(g)
			freed += n
			failed = failed || stuck > 0
			progress = progress || stuck < len(g.Members)
			excess -= g.Size
		}
		if !progress {
			break // the next query would return the same groups again, forever
		}
		if len(cands) < batchSize {
			break // fewer than a full batch → store exhausted
		}
	}
	if freed < needed && failed {
		return freed, errors.New("lru evict: some files could not be deleted")
	}
	return freed, nil
}

// evictGroup removes every member of a group as one unit. Only once every
// member is confirmed gone (removed now, or already gone via an external
// delete) does it release quota, record ledger entries, and — for sstate —
// drop the matching hash-equiv rows: a member stranded by a real removal
// error means the group isn't actually evicted yet, so leaving both the
// quota accounting and the equivalence entry alone is the safe default,
// retried on a future pass.
//
// It returns the bytes freed and how many members are still there, in the
// store or in the inventory.
func (p *LRUPolicy) evictGroup(g blobGroup) (freed int64, stuck int) {
	dir, ok := p.stores[g.Kind]
	if !ok {
		// Stale inventory entries for a store kind we no longer manage.
		for _, m := range g.Members {
			if p.inventory.Remove(m.Kind, m.Path) != nil {
				stuck++
			}
		}
		return 0, stuck
	}

	clear := true
	for _, m := range g.Members {
		full := filepath.Join(dir, m.Path)
		if err := os.Remove(full); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				p.log.Warn("lru evict: remove failed", "path", full, "err", err)
				clear = false
				stuck++
				continue
			}
			// File was deleted externally — clean the stale inventory record
			// but do not count as freed: the OS already reclaimed the space,
			// and we didn't free it in this run.
			if err := p.inventory.Remove(m.Kind, m.Path); err != nil {
				p.log.Warn("lru evict: inventory remove failed", "kind", m.Kind, "path", m.Path, "err", err)
				stuck++
			}
			continue
		}
		if err := p.inventory.Remove(m.Kind, m.Path); err != nil {
			p.log.Warn("lru evict: inventory remove failed", "kind", m.Kind, "path", m.Path, "err", err)
			stuck++
		}
		p.quota.release(m.Size)
		p.ledger.RecordArtifactEvicted(m.Kind, m.Path, p.Name(), "")
		freed += m.Size
	}

	if clear && g.Kind == "sstate" && p.hashEquiv != nil && len(g.Members) > 0 {
		if checksum := sstateChecksum(g.Members[0].Path); checksum != "" {
			promoted, _, _, err := p.hashEquiv.EvictUnihash(checksum)
			if err != nil {
				p.log.Warn("lru evict: hash-equiv cleanup failed", "checksum", checksum, "err", err)
			}
			for _, pr := range promoted {
				p.log.Info("lru evict: hash-equiv entry moved to an equivalent unihash",
					"taskhash", short(pr.Taskhash), "from", short(checksum), "to", short(pr.Unihash))
				p.ledger.RecordHashEquivSet(pr.Method, pr.Taskhash, pr.Unihash, "")
			}
		}
	}

	return freed, stuck
}
