package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/dustin/go-humanize"
)

// CategoryStats returns the file count and cumulative size in bytes for all
// inventory-tracked blobs of the given kind ("downloads" or "sstate").
func (b *blobInventory) CategoryStats(kind string) (files, sizeBytes int64, err error) {
	err = b.db.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(size), 0) FROM blobs WHERE kind = ?`, kind,
	).Scan(&files, &sizeBytes)
	if err != nil {
		return 0, 0, fmt.Errorf("inventory category stats %s: %w", kind, err)
	}
	return files, sizeBytes, nil
}

// SstateStats returns sstate's file count, cumulative size in bytes, and the
// deduplicated recipe count: a cached task output is stored as a .tar.zst plus
// a .siginfo sidecar that share the same checksum (see blobs.checksum, backed
// by sstateChecksum), so they count as one recipe rather than two files.
func (b *blobInventory) SstateStats() (files, recipes, sizeBytes int64, err error) {
	err = b.db.QueryRow(
		`SELECT COUNT(*), COUNT(DISTINCT checksum), COALESCE(SUM(size), 0) FROM blobs WHERE kind = 'sstate'`,
	).Scan(&files, &recipes, &sizeBytes)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("inventory sstate stats: %w", err)
	}
	return files, recipes, sizeBytes, nil
}

// sstateChecksum extracts the content-hash field from a stored sstate blob
// path, e.g. "37/00/sstate:ninja-native::1.13.2:r0::14:37001365…ba34_patch.tar.zst.siginfo"
// -> "37001365…ba34". Computed once at write time into blobs.checksum (see
// groupChecksum in blob_inventory.go) — it's both the dedup key SstateStats
// uses to count a task's .tar.zst and its .siginfo sidecar as a single
// recipe, and the group key eviction uses to evict them together.
func sstateChecksum(path string) string {
	base := filepath.Base(path)
	if i := strings.LastIndex(base, ":"); i != -1 {
		base = base[i+1:]
	}
	if i := strings.IndexByte(base, '_'); i != -1 {
		base = base[:i]
	}
	return base
}

// BuildUploadStats returns one build's own upload footprint: how many
// artifacts it contributed (deduplicating sstate's pkg+.siginfo(+.sig)
// sidecars by content hash, the same way SstateStats does for the global
// count), their cumulative size, and — sstate only — the total build time
// invested in milliseconds (each distinct hash's build_ms counted once, not
// once per sidecar file). Milliseconds, not seconds: summed here before any
// rounding, so fast (sub-second) tasks don't get truncated to 0 and vanish
// from the aggregate — computeBuildStats converts to whole seconds once, at
// the very end, for display.
func (b *blobInventory) BuildUploadStats(buildname string) (dlFiles, dlBytes, ssFiles, ssRecipes, ssBytes, ssMS int64, err error) {
	dlFiles, dlBytes, err = b.buildUploadCategoryStats(buildname, "downloads")
	if err != nil {
		return 0, 0, 0, 0, 0, 0, err
	}

	err = b.db.QueryRow(`
		SELECT COUNT(*), COUNT(DISTINCT checksum), COALESCE(SUM(size), 0)
		FROM blobs WHERE kind = 'sstate' AND buildname = ?`, buildname,
	).Scan(&ssFiles, &ssRecipes, &ssBytes)
	if err != nil {
		return 0, 0, 0, 0, 0, 0, fmt.Errorf("inventory build upload stats %s: %w", buildname, err)
	}

	// build_ms is set once per checksum (the archive's own upload), and NULL
	// on sidecars — MAX per checksum group picks it up regardless of which
	// member carries it, then the outer SUM counts each checksum once.
	err = b.db.QueryRow(`
		SELECT COALESCE(SUM(build_ms), 0) FROM (
			SELECT MAX(build_ms) AS build_ms
			FROM blobs WHERE kind = 'sstate' AND buildname = ?
			GROUP BY checksum
		)`, buildname,
	).Scan(&ssMS)
	if err != nil {
		return 0, 0, 0, 0, 0, 0, fmt.Errorf("inventory build upload stats %s ms: %w", buildname, err)
	}

	return dlFiles, dlBytes, ssFiles, ssRecipes, ssBytes, ssMS, nil
}

func (b *blobInventory) buildUploadCategoryStats(buildname, kind string) (files, sizeBytes int64, err error) {
	err = b.db.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(size), 0) FROM blobs WHERE kind = ? AND buildname = ?`, kind, buildname,
	).Scan(&files, &sizeBytes)
	if err != nil {
		return 0, 0, fmt.Errorf("inventory build upload category stats %s/%s: %w", kind, buildname, err)
	}
	return files, sizeBytes, nil
}

// BuildDownloadStats returns one build's own download footprint, already
// deduplicated at write time by RecordBuildDownload's primary key. ssMS is
// milliseconds, summed before rounding — see BuildUploadStats.
func (b *blobInventory) BuildDownloadStats(buildname string) (dlFiles, dlBytes, ssFiles, ssBytes, ssMS int64, err error) {
	rows, err := b.db.Query(
		`SELECT kind, COUNT(*), COALESCE(SUM(bytes), 0), COALESCE(SUM(ms), 0)
		 FROM build_downloads WHERE buildname = ? GROUP BY kind`, buildname,
	)
	if err != nil {
		return 0, 0, 0, 0, 0, fmt.Errorf("inventory build download stats %s: %w", buildname, err)
	}
	defer rows.Close()

	for rows.Next() {
		var kind string
		var count, bytes, ms int64
		if err := rows.Scan(&kind, &count, &bytes, &ms); err != nil {
			return 0, 0, 0, 0, 0, fmt.Errorf("inventory build download stats %s scan: %w", buildname, err)
		}
		switch kind {
		case "downloads":
			dlFiles, dlBytes = count, bytes
		case "sstate":
			ssFiles, ssBytes, ssMS = count, bytes, ms
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, 0, 0, 0, fmt.Errorf("inventory build download stats %s: %w", buildname, err)
	}
	return dlFiles, dlBytes, ssFiles, ssBytes, ssMS, nil
}

// buildDirectionStats is one direction (uploads or downloads) split by
// category, mirroring cacheStats' downloads/sstate split.
type buildDirectionStats struct {
	Downloads directionCount `json:"downloads"`
	Sstate    directionCount `json:"sstate"`
}

// directionCount is one category's count/bytes/seconds within a build's
// upload or download footprint. Seconds is omitted for the downloads
// category, which has no build-time concept.
type directionCount struct {
	Count   int64 `json:"count"`
	Bytes   int64 `json:"bytes"`
	Seconds int64 `json:"seconds,omitempty"`
}

// buildStats is the JSON shape of GET /api/build-stats/{buildname}.
type buildStats struct {
	BuildName string              `json:"build_name"`
	Uploads   buildDirectionStats `json:"uploads"`
	Downloads buildDirectionStats `json:"downloads"`
}

// computeBuildStats queries the inventory DB live for one build's upload and
// download footprint.
func computeBuildStats(inv *blobInventory, buildname string) (buildStats, error) {
	upDlFiles, upDlBytes, _, upSsRecipes, upSsBytes, upSsMS, err := inv.BuildUploadStats(buildname)
	if err != nil {
		return buildStats{}, err
	}
	dnDlFiles, dnDlBytes, dnSsFiles, dnSsBytes, dnSsMS, err := inv.BuildDownloadStats(buildname)
	if err != nil {
		return buildStats{}, err
	}
	return buildStats{
		BuildName: buildname,
		Uploads: buildDirectionStats{
			Downloads: directionCount{Count: upDlFiles, Bytes: upDlBytes},
			Sstate:    directionCount{Count: upSsRecipes, Bytes: upSsBytes, Seconds: roundMSToSeconds(upSsMS)},
		},
		Downloads: buildDirectionStats{
			Downloads: directionCount{Count: dnDlFiles, Bytes: dnDlBytes},
			Sstate:    directionCount{Count: dnSsFiles, Bytes: dnSsBytes, Seconds: roundMSToSeconds(dnSsMS)},
		},
	}, nil
}

// roundMSToSeconds converts milliseconds to the nearest whole second. Applied
// once, after all per-task millisecond values have already been summed —
// rounding any earlier would let fast (sub-second) tasks vanish from the
// aggregate instead of just from their own individual display.
func roundMSToSeconds(ms int64) int64 {
	return (ms + 500) / 1000
}

// buildStatsHandler serves GET /api/build-stats/{buildname}: one build's own
// upload and download footprint, computed fresh per request. Pending cache-hit
// bookkeeping is flushed first: the bbclass asks at the very end of a build,
// right after its last fetches, which may still be queued in access.
func buildStatsHandler(inv *blobInventory, access *accessRecorder, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		buildname := r.PathValue("buildname")
		if buildname == "" {
			http.Error(w, "buildname required", http.StatusBadRequest)
			return
		}
		access.Flush()
		s, err := computeBuildStats(inv, buildname)
		if err != nil {
			log.Error("build stats handler failed", "err", err, "build_name", buildname, "remote", r.RemoteAddr)
			http.Error(w, "stats unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(s); err != nil {
			log.Error("build stats handler: encode failed", "err", err, "remote", r.RemoteAddr)
		}
	}
}

// cacheStats is the file-count/size summary shared by the startup log line
// and the /api/stats endpoint. Sizes are duplicated as exact bytes and a
// human-readable form so either can be consumed without reformatting.
type cacheStats struct {
	DownloadsFiles int64  `json:"downloads_files"`
	DownloadsBytes int64  `json:"downloads_bytes"`
	DownloadsSize  string `json:"downloads_size,omitempty"`
	SstateFiles    int64  `json:"sstate_files"`
	SstateRecipes  int64  `json:"sstate_recipes"`
	SstateBytes    int64  `json:"sstate_bytes"`
	SstateSize     string `json:"sstate_size,omitempty"`

	// HashEquivTaskHashes is the number of recorded taskhash->unihash
	// mappings; HashEquivUnihashes is how many distinct unihashes those
	// collapse to (the dedup signal); HashEquivOuthashes is the number of
	// recorded outhash records.
	HashEquivTaskHashes int64 `json:"hashequiv_taskhashes"`
	HashEquivUnihashes  int64 `json:"hashequiv_unihashes"`
	HashEquivOuthashes  int64 `json:"hashequiv_outhashes"`

	// The configured limits, so the dashboard can show how full the store
	// is, not just how big; each is left out when it isn't set (--quota 0,
	// no max-size policy for that kind). /metrics has the quota too, but
	// the dashboard reads nothing else.
	storageLimits
}

// storageLimits is what --quota and the max-size-* eviction policies allow,
// in bytes; 0 = no limit.
type storageLimits struct {
	QuotaBytes        int64 `json:"quota_bytes,omitempty"`
	DownloadsMaxBytes int64 `json:"downloads_max_bytes,omitempty"`
	SstateMaxBytes    int64 `json:"sstate_max_bytes,omitempty"`
}

// newStorageLimits collects the limits that apply: a max-size policy's
// limit holds only with a quota, as without one nothing is ever evicted
// (checkEvictionChain refuses that setup anyway).
func newStorageLimits(quota int64, policies []*LRUPolicy) storageLimits {
	if quota <= 0 {
		return storageLimits{}
	}
	maxSize := maxSizeLimits(policies)
	return storageLimits{
		QuotaBytes:        quota,
		DownloadsMaxBytes: maxSize["downloads"],
		SstateMaxBytes:    maxSize["sstate"],
	}
}

// hashEquivStats is the hash-equivalence store's size, as reported by
// hashEquivStore.Stats.
type hashEquivStats struct {
	TaskHashes int64
	Unihashes  int64
	Outhashes  int64
}

// computeCacheStats queries the inventory and hash-equiv DBs live, so it
// reflects uploads, evictions, and hash-equiv reports that happened since
// startup, not just the state at boot.
func computeCacheStats(inv *blobInventory, hstore *hashEquivStore) (cacheStats, error) {
	dlFiles, dlBytes, err := inv.CategoryStats("downloads")
	if err != nil {
		return cacheStats{}, err
	}
	ssFiles, ssRecipes, ssBytes, err := inv.SstateStats()
	if err != nil {
		return cacheStats{}, err
	}
	heStats, err := hstore.Stats()
	if err != nil {
		return cacheStats{}, err
	}
	return cacheStats{
		DownloadsFiles:      dlFiles,
		DownloadsBytes:      dlBytes,
		DownloadsSize:       humanize.Bytes(uint64(dlBytes)),
		SstateFiles:         ssFiles,
		SstateRecipes:       ssRecipes,
		SstateBytes:         ssBytes,
		SstateSize:          humanize.Bytes(uint64(ssBytes)),
		HashEquivTaskHashes: heStats.TaskHashes,
		HashEquivUnihashes:  heStats.Unihashes,
		HashEquivOuthashes:  heStats.Outhashes,
	}, nil
}

// logStartupStats emits a single log line summarizing what's already in the
// blob stores at startup: file counts, the deduplicated sstate recipe count,
// and cumulative size per category (exact bytes plus a human-readable form).
func logStartupStats(log *slog.Logger, inv *blobInventory, hstore *hashEquivStore) error {
	s, err := computeCacheStats(inv, hstore)
	if err != nil {
		return err
	}
	log.Info("cache inventory",
		"downloads_files", s.DownloadsFiles,
		"downloads_bytes", s.DownloadsBytes, "downloads_size", s.DownloadsSize,
		"sstate_files", s.SstateFiles,
		"sstate_recipes", s.SstateRecipes,
		"sstate_bytes", s.SstateBytes, "sstate_size", s.SstateSize,
		"hashequiv_taskhashes", s.HashEquivTaskHashes,
		"hashequiv_unihashes", s.HashEquivUnihashes,
		"hashequiv_outhashes", s.HashEquivOuthashes,
	)
	return nil
}

// statsHandler serves the same summary as logStartupStats as JSON, computed
// fresh per request so it stays current between startups, plus the limits
// (fixed at startup) that the summary is measured against.
func statsHandler(inv *blobInventory, hstore *hashEquivStore, limits storageLimits, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, err := computeCacheStats(inv, hstore)
		if err != nil {
			log.Error("stats handler failed", "err", err, "remote", r.RemoteAddr)
			http.Error(w, "stats unavailable", http.StatusInternalServerError)
			return
		}
		s.storageLimits = limits
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(s); err != nil {
			log.Error("stats handler: encode failed", "err", err, "remote", r.RemoteAddr)
		}
	}
}
