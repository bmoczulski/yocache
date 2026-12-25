package main

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// blobInventory tracks per-blob metadata (size, add time, last-access time) in
// the shared operational SQLite database. It is the data source for eviction
// policies: LRU queries LRUCandidates ordered by accessed_at ascending.
//
// The *sql.DB is owned by main; this type has no lifecycle responsibility.
type blobInventory struct {
	db *sql.DB
}

func openBlobInventory(db *sql.DB) *blobInventory {
	return &blobInventory{db: db}
}

// blobRecord is a row returned by LRUCandidates.
type blobRecord struct {
	Kind string
	Path string
	Size int64
}

// Upsert records a blob after a successful PUT. For new blobs both added_at and
// accessed_at are set to now. For replacements (e.g. a growing VCS tarball) size
// and accessed_at are updated but added_at is preserved — it marks when this URL
// was first seen, which eviction bookkeeping may use later.
//
// buildname and buildMS attribute the blob to the build that produced it and
// how long (in milliseconds) that build's task took to produce it (empty
// buildname and negative buildMS mean "not provided" and are stored as NULL)
// — buildMS is only ever sent for sstate uploads. Milliseconds, not whole
// seconds: a fast (sub-second) task would otherwise truncate to 0, and
// summing many already-zeroed per-task values later would undercount even
// the aggregate.
//
// rebuildMS is what a miss on this blob would cost to rebuild (the client's
// YOCACHE_REBUILD_MS, sstate only), negative when not provided. Unlike
// buildMS it is not a share of the recipe's time: two siblings that both
// need do_compile each carry its full cost, so it must never be summed.
func (b *blobInventory) Upsert(kind, path string, size int64, buildname string, buildMS, rebuildMS int64) error {
	now := time.Now().Unix()
	var bn sql.NullString
	if buildname != "" {
		bn = sql.NullString{String: buildname, Valid: true}
	}
	var bs sql.NullInt64
	if buildMS >= 0 {
		bs = sql.NullInt64{Int64: buildMS, Valid: true}
	}
	var rb sql.NullInt64
	if rebuildMS >= 0 {
		rb = sql.NullInt64{Int64: rebuildMS, Valid: true}
	}
	pn := blobPN(kind, path)

	tx, err := b.db.Begin()
	if err != nil {
		return fmt.Errorf("inventory upsert %s/%s: begin: %w", kind, path, err)
	}
	defer tx.Rollback() // no-op after Commit

	var existed bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM blobs WHERE kind = ? AND path = ?)`,
		kind, path).Scan(&existed); err != nil {
		return fmt.Errorf("inventory upsert %s/%s: %w", kind, path, err)
	}
	if _, err := tx.Exec(`
		INSERT INTO blobs (kind, path, size, added_at, accessed_at, buildname, build_ms, rebuild_ms, checksum, pn)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (kind, path) DO UPDATE SET
			size        = excluded.size,
			accessed_at = excluded.accessed_at,
			buildname   = excluded.buildname,
			build_ms    = excluded.build_ms,
			rebuild_ms  = excluded.rebuild_ms,
			checksum    = excluded.checksum,
			pn          = excluded.pn`,
		kind, path, size, now, now, bn, bs, rb, groupChecksum(kind, path), pn,
	); err != nil {
		return fmt.Errorf("inventory upsert %s/%s: %w", kind, path, err)
	}
	// Credit the recipe's running total once per archive: not for a sidecar,
	// which repeats its archive's build_ms, and not for a path stored again.
	if !existed && pn.Valid && bn.Valid && bs.Valid && !isSstateSidecar(path) {
		if _, err := tx.Exec(`
			INSERT INTO recipe_builds (pn, buildname, build_ms) VALUES (?, ?, ?)
			ON CONFLICT (pn, buildname) DO UPDATE SET build_ms = build_ms + excluded.build_ms`,
			pn, bn, bs); err != nil {
			return fmt.Errorf("inventory upsert %s/%s: recipe total: %w", kind, path, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("inventory upsert %s/%s: commit: %w", kind, path, err)
	}
	return nil
}

// blobPN is sstatePN(path) for sstate blobs, NULL otherwise.
func blobPN(kind, path string) sql.NullString {
	if kind != "sstate" {
		return sql.NullString{}
	}
	if pn := sstatePN(path); pn != "" {
		return sql.NullString{String: pn, Valid: true}
	}
	return sql.NullString{}
}

func isSstateSidecar(path string) bool {
	return strings.HasSuffix(path, ".siginfo") || strings.HasSuffix(path, ".sig")
}

// PruneRecipeBuilds deletes recipe totals that no stored blob refers to any
// more, which is every total once its build's archives are all evicted.
func (b *blobInventory) PruneRecipeBuilds() (int64, error) {
	res, err := b.db.Exec(`
		DELETE FROM recipe_builds WHERE NOT EXISTS (
			SELECT 1 FROM blobs b
			WHERE b.pn = recipe_builds.pn AND b.buildname = recipe_builds.buildname)`)
	if err != nil {
		return 0, fmt.Errorf("inventory prune recipe builds: %w", err)
	}
	return res.RowsAffected()
}

// groupChecksum returns the group key a blob shares with its siblings:
// sstateChecksum(path) for sstate — the same content hash a task's archive
// and its .siginfo/.sig sidecars all carry — or NULL for downloads, which
// have no siblings to group with.
func groupChecksum(kind, path string) sql.NullString {
	if kind != "sstate" {
		return sql.NullString{}
	}
	if c := sstateChecksum(path); c != "" {
		return sql.NullString{String: c, Valid: true}
	}
	return sql.NullString{}
}

// applyAccessBatch writes a merged batch of cache hits (see accessBatch) in
// one transaction: it bumps each blob's accessed_at (for LRU eviction) and
// attributes each fetch to the requesting build in build_downloads.
//
// accessed_at only ever moves forward (max), since a batch may land after a
// PUT has already set a newer time. For build_downloads, bytes adds up what
// each fetch actually sent (a resumed download is its first part plus the
// rest), while ms is kept from the first insert only, so a build re-fetching
// an artifact (its .siginfo sidecar, a retry) doesn't double-count "time
// saved"; fetch_count adds up every fetch. ms is the build_ms recorded when
// the blob was uploaded (sstate only), looked up inside the INSERT rather
// than per hit.
func (b *blobInventory) applyAccessBatch(batch *accessBatch) error {
	if batch.empty() {
		return nil
	}
	touches, downloads, dlOrder := batch.touches, batch.downloads, batch.dlOrder
	tx, err := b.db.Begin()
	if err != nil {
		return fmt.Errorf("inventory access batch: begin: %w", err)
	}
	defer tx.Rollback() // no-op after Commit

	touch, err := tx.Prepare(`UPDATE blobs SET accessed_at = max(accessed_at, ?) WHERE kind = ? AND path = ?`)
	if err != nil {
		return fmt.Errorf("inventory access batch: prepare touch: %w", err)
	}
	defer touch.Close()
	for k, at := range touches {
		if _, err := touch.Exec(at, k.kind, k.path); err != nil {
			return fmt.Errorf("inventory access batch: touch %s/%s: %w", k.kind, k.path, err)
		}
	}

	if len(dlOrder) > 0 {
		record, err := tx.Prepare(`
			INSERT INTO build_downloads (buildname, kind, artifact_key, bytes, ms, fetch_count, first_seen, last_seen)
			VALUES (?, ?, ?, ?, COALESCE((SELECT build_ms FROM blobs WHERE kind = ? AND path = ?), 0), ?, ?, ?)
			ON CONFLICT (buildname, kind, artifact_key) DO UPDATE SET
				bytes       = bytes + excluded.bytes,
				fetch_count = fetch_count + excluded.fetch_count,
				last_seen   = max(last_seen, excluded.last_seen)`)
		if err != nil {
			return fmt.Errorf("inventory access batch: prepare build download: %w", err)
		}
		defer record.Close()
		for _, dk := range dlOrder {
			row := downloads[dk]
			if _, err := record.Exec(dk.build, dk.kind, dk.artifact, row.bytes,
				dk.kind, row.path, row.count, row.first, row.last); err != nil {
				return fmt.Errorf("inventory access batch: build download %s/%s/%s: %w", dk.build, dk.kind, dk.artifact, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("inventory access batch: commit: %w", err)
	}
	return nil
}

// Remove deletes a blob's inventory record after it has been evicted from disk.
func (b *blobInventory) Remove(kind, path string) error {
	_, err := b.db.Exec(
		`DELETE FROM blobs WHERE kind = ? AND path = ?`,
		kind, path,
	)
	if err != nil {
		return fmt.Errorf("inventory remove %s/%s: %w", kind, path, err)
	}
	return nil
}

// LRUCandidates returns up to limit blobs ordered by accessed_at ascending
// (least-recently accessed first) — the eviction order for an LRU policy.
func (b *blobInventory) LRUCandidates(limit int) ([]blobRecord, error) {
	rows, err := b.db.Query(
		`SELECT kind, path, size FROM blobs ORDER BY accessed_at ASC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("inventory lru candidates: %w", err)
	}
	defer rows.Close()
	return scanBlobRecords(rows)
}

// LRUCandidatesByKind is LRUCandidates restricted to a single store kind — the
// eviction order for a kind-scoped LRU policy (e.g. lru-sstate), which must
// never surface or touch blobs of other kinds.
func (b *blobInventory) LRUCandidatesByKind(kind string, limit int) ([]blobRecord, error) {
	rows, err := b.db.Query(
		`SELECT kind, path, size FROM blobs WHERE kind = ? ORDER BY accessed_at ASC LIMIT ?`,
		kind, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("inventory lru candidates by kind: %w", err)
	}
	defer rows.Close()
	return scanBlobRecords(rows)
}

// blobGroup is a set of blob rows that must be evicted together: for sstate,
// every file sharing a content checksum (a task's archive plus its
// .siginfo/.sig sidecars); for downloads (no checksum), a singleton of just
// itself. Evicting only part of a group would either strand a sidecar with
// no archive behind it, or — worse — drop the equivalence entry for an
// archive that's still perfectly cached, just because its colder sidecar
// happened to be the one picked by plain per-row LRU.
type blobGroup struct {
	Kind    string
	Members []blobRecord
	Size    int64
}

// LRUGroupCandidates is LRUCandidates, but each result is a whole eviction
// group rather than a single row. Groups are ordered by the *most* recently
// accessed member, so a rarely-touched sidecar never drags a still-hot
// archive out of the cache early.
func (b *blobInventory) LRUGroupCandidates(limit int) ([]blobGroup, error) {
	return b.IdleGroupCandidates("", math.MaxInt64, limit)
}

// LRUGroupCandidatesByKind is LRUGroupCandidates restricted to a single store
// kind — the eviction order for a kind-scoped LRU policy (e.g. lru-sstate).
func (b *blobInventory) LRUGroupCandidatesByKind(kind string, limit int) ([]blobGroup, error) {
	return b.IdleGroupCandidates(kind, math.MaxInt64, limit)
}

// IdleGroupCandidates returns groups in LRU order, only those whose every
// member was last accessed before cutoff (Unix seconds). An empty kind means
// all kinds.
func (b *blobInventory) IdleGroupCandidates(kind string, cutoff int64, limit int) ([]blobGroup, error) {
	rows, err := b.db.Query(`
		SELECT b.kind, b.path, b.size, g.group_key
		FROM blobs b
		JOIN (
			SELECT kind, COALESCE(checksum, path) AS group_key, MAX(accessed_at) AS eff
			FROM blobs
			WHERE ? = '' OR kind = ?
			GROUP BY kind, group_key
			HAVING eff < ?
			ORDER BY eff ASC
			LIMIT ?
		) g ON b.kind = g.kind AND COALESCE(b.checksum, b.path) = g.group_key
		ORDER BY g.eff ASC, g.group_key`,
		kind, kind, cutoff, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("inventory lru group candidates: %w", err)
	}
	defer rows.Close()
	return scanBlobGroups(rows)
}

// KindSize returns how many bytes the blobs of one store kind take up.
func (b *blobInventory) KindSize(kind string) (int64, error) {
	var n int64
	if err := b.db.QueryRow(`SELECT COALESCE(SUM(size), 0) FROM blobs WHERE kind = ?`, kind).Scan(&n); err != nil {
		return 0, fmt.Errorf("inventory size of %s: %w", kind, err)
	}
	return n, nil
}

// Rebuild cost bounds for WeightedGroupCandidatesByKind, in milliseconds.
// fallbackRebuildMS prices a group nothing is known about (no rebuild_ms,
// no build_ms: blobs from very old layers, or found on disk at startup)
// like a typical recipe, neither first nor last to go. minRebuildMS keeps a
// near-zero cost from making a group look infinitely cheap to keep.
const (
	fallbackRebuildMS = 60_000
	minRebuildMS      = 1_000
)

// WeightedGroupCandidatesByKind is LRUGroupCandidatesByKind ranked by
// idle time × group size / rebuild cost, highest first: a group goes sooner
// the longer it has sat unused, the more space it takes and the cheaper a
// miss on it would be. With equal sizes and costs this is plain LRU, and
// idle time grows without bound, so nothing is kept forever.
//
// The cost is the client's rebuild_ms if any member has one, else what the
// recipe's build took in total (recipe_builds), else the archive's own
// build_ms, else fallbackRebuildMS. now is passed in so a test can pin it.
func (b *blobInventory) WeightedGroupCandidatesByKind(kind string, now int64, limit int) ([]blobGroup, error) {
	rows, err := b.db.Query(`
		SELECT b.kind, b.path, b.size, g.group_key
		FROM blobs b
		JOIN (
			SELECT bl.kind, COALESCE(bl.checksum, bl.path) AS group_key,
				(max(? - MAX(bl.accessed_at), 0) + 1.0) * SUM(bl.size)
					/ max(COALESCE(MAX(bl.rebuild_ms), MAX(rb.build_ms), MAX(bl.build_ms), ?), ?) AS score
			FROM blobs bl
			LEFT JOIN recipe_builds rb ON rb.pn = bl.pn AND rb.buildname = bl.buildname
			WHERE bl.kind = ?
			GROUP BY bl.kind, group_key
			ORDER BY score DESC, group_key
			LIMIT ?
		) g ON b.kind = g.kind AND COALESCE(b.checksum, b.path) = g.group_key
		ORDER BY g.score DESC, g.group_key`,
		now, fallbackRebuildMS, minRebuildMS, kind, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("inventory weighted group candidates: %w", err)
	}
	defer rows.Close()
	return scanBlobGroups(rows)
}

// scanBlobGroups buckets rows into groups by (kind, group_key), relying on
// both queries' ORDER BY to keep a group's members contiguous.
func scanBlobGroups(rows *sql.Rows) ([]blobGroup, error) {
	var groups []blobGroup
	var lastKey string
	for rows.Next() {
		var r blobRecord
		var groupKey string
		if err := rows.Scan(&r.Kind, &r.Path, &r.Size, &groupKey); err != nil {
			return nil, fmt.Errorf("inventory lru group scan: %w", err)
		}
		if len(groups) == 0 || groups[len(groups)-1].Kind != r.Kind || groupKey != lastKey {
			groups = append(groups, blobGroup{Kind: r.Kind})
			lastKey = groupKey
		}
		last := &groups[len(groups)-1]
		last.Members = append(last.Members, r)
		last.Size += r.Size
	}
	return groups, rows.Err()
}

func scanBlobRecords(rows *sql.Rows) ([]blobRecord, error) {
	var out []blobRecord
	for rows.Next() {
		var r blobRecord
		if err := rows.Scan(&r.Kind, &r.Path, &r.Size); err != nil {
			return nil, fmt.Errorf("inventory lru scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Retrofit seeds the inventory for blobs already on disk that have no DB record
// yet — typically blobs present before this tracking was introduced. Blobs
// already tracked are left untouched so their accurate accessed_at is preserved.
//
// mtime is used for both added_at and accessed_at: a conservative approximation
// when the filesystem atime is unavailable or unreliable (noatime mounts).
func (b *blobInventory) Retrofit(stores map[string]string) error {
	for kind, dir := range stores {
		if err := b.retrofitStore(kind, dir); err != nil {
			return err
		}
	}
	return nil
}

// Reconcile removes inventory rows whose backing file is gone — e.g. deleted
// out-of-band while the server wasn't running to see it via eviction's own
// cleanup (evictGroup only prunes a stale row when it happens to visit that
// blob during an LRU pass, which requires quota pressure and may never
// happen). Unlike eviction, this is plain per-row cleanup, not group-aware:
// it only fixes the inventory (and therefore /api/stats and LRU candidate
// accuracy), so a partially-missing sstate group doesn't need special
// handling here. Complements Retrofit, which adds the opposite direction
// (files present with no DB row). Returns the number of rows removed.
func (b *blobInventory) Reconcile(stores map[string]string) (int64, error) {
	var removed int64
	for kind, dir := range stores {
		n, err := b.reconcileStore(kind, dir)
		removed += n
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// GCBuildDownloads deletes build_downloads rows whose last_seen is older than
// ttl, keeping the table from growing forever. Returns the number of rows
// removed. Uses last_seen rather than first_seen so a long-running build's
// early downloads aren't GC'd out from under it before the build finishes.
func (b *blobInventory) GCBuildDownloads(ttl timeSpan) (int64, error) {
	cutoff := ttl.before(time.Now()).Unix()
	res, err := b.db.Exec(`DELETE FROM build_downloads WHERE last_seen < ?`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("inventory gc build downloads: %w", err)
	}
	return res.RowsAffected()
}

func (b *blobInventory) retrofitStore(kind, dir string) error {
	return filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			return nil
		}
		fi, err := e.Info()
		if err != nil {
			return nil // skip unreadable entry
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return nil
		}
		mtime := fi.ModTime().Unix()
		_, execErr := b.db.Exec(`
			INSERT INTO blobs (kind, path, size, added_at, accessed_at, checksum, pn)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (kind, path) DO NOTHING`,
			kind, rel, fi.Size(), mtime, mtime, groupChecksum(kind, rel), blobPN(kind, rel),
		)
		return execErr
	})
}

// reconcileStore stats every path currently recorded for kind and deletes the
// rows whose file no longer exists. A stat error other than "not exist"
// (permission denied, I/O error, …) is treated as inconclusive and the row is
// left alone rather than guessed away.
func (b *blobInventory) reconcileStore(kind, dir string) (int64, error) {
	rows, err := b.db.Query(`SELECT path FROM blobs WHERE kind = ?`, kind)
	if err != nil {
		return 0, fmt.Errorf("inventory reconcile %s: %w", kind, err)
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return 0, fmt.Errorf("inventory reconcile %s: %w", kind, err)
		}
		paths = append(paths, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("inventory reconcile %s: %w", kind, err)
	}
	rows.Close()

	var removed int64
	for _, p := range paths {
		_, statErr := os.Stat(filepath.Join(dir, p))
		if statErr == nil {
			continue
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if err := b.Remove(kind, p); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}
