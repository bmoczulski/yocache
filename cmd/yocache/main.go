// Command yocache is a smart, writable cache server for Yocto/bitbake build
// farms (DL mirror + sstate cache, with mDNS discovery and federation planned).
//
// This is the bare-minimum skeleton: it serves a health endpoint and shuts
// down cleanly on SIGINT/SIGTERM. Real functionality is layered on from here.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/klauspost/compress/gzhttp"
)

// buildReport mirrors the JSON shape yocache.bbclass used to POST here, one
// report per event (BuildStarted/BuildCompleted/MetadataEvent), not an
// end-of-build aggregate — every report carried the event name plus a
// stringified dump of the raw bitbake event. The bbclass no longer sends
// this (see the handler comment below); kept in case it's reinstated.
//
// Type and Metadata are only populated for bb.event.MetadataEvent. Metadata
// is left raw because its shape depends on the MetadataEvent subtype:
// MissedSstate carries {"missed": [...], "found": [...]}, others carry
// whatever they carry.
type buildReport struct {
	Event     string  `json:"event"`
	TS        float64 `json:"ts"`
	BuildName string  `json:"build_name"`
	Machine   string  `json:"machine"`
	Distro    string  `json:"distro"`

	// Provenance — best-effort identity gathered out-of-band by the bbclass so
	// builds can be grouped by user/machine even under a shared-uid kas
	// container, where USER/uid/pid all collapse. Any field may be empty; none
	// is sufficient alone, combined they're compelling. See
	// notes/build-identity.md.
	Hostname     string `json:"hostname"`
	IP           string `json:"ip"`
	MachineID    string `json:"machine_id"`
	GitUserName  string `json:"git_user_name"`
	GitUserEmail string `json:"git_user_email"`
	User         string `json:"user"`

	// Raw so any payload shape decodes (the bbclass sends an object here); we
	// don't inspect it yet.
	Dump json.RawMessage `json:"dump"`

	Type     string          `json:"type"`
	Metadata json.RawMessage `json:"metadata"`
}

// sstateMeta is the metadata payload of a MissedSstate MetadataEvent. Each
// entry is [fn, task, hash, sstatefile]; we only count them for now.
type sstateMeta struct {
	Missed [][]any `json:"missed"`
	Found  [][]any `json:"found"`
}

func main() {
	addr := flag.String("addr", ":6768", "address the HTTP server listens on")
	hashEquivTCPAddr := flag.String("hashequiv-addr", ":6767", "address the raw-TCP OEHASHEQUIV listener binds; empty, off or no disables it")
	readOnlyHashEquivTCPAddr := flag.String("readonly-hashequiv-addr", ":6766", "address of a second raw-TCP OEHASHEQUIV listener that refuses hash-equivalence reports; empty, off or no disables it")
	readOnlyAddr := flag.String("readonly-addr", ":6769", "address of a second HTTP listener that refuses every write (uploads, hash-equivalence reports); empty, off or no disables it")
	hashEquivMode := flag.String("hash-equivalence", "on", "hash-equivalence `mode`: on (only advertise unihashes whose sstate archive is stored here), off (no hash-equivalence listeners), only (hash equivalence without checking archives; all blob requests are refused)")
	dataDir := flag.String("data-dir", "var", "root directory for all persistent state: operational database, blob stores, and audit logs")
	quotaStr := flag.String("quota", "0", "total storage quota for all blob stores (e.g. 500MiB, 10GB); 0 means unlimited")
	metricsOn := flag.Bool("metrics", true, "serve Prometheus metrics at GET /metrics")
	buildStatsTTL := timeSpan{rest: 30 * day, text: "30d"}
	flag.Var(&buildStatsTTL, "build-stats-ttl", "how long to retain per-build download stats before garbage collection, as a `duration` (e.g. 30d, 720h or P30D)")
	var evictPolicies []string
	flag.Func("evict", "eviction `policy` to enable (lru, lru-sstate, weighted-lru-sstate); repeat to chain policies in order", func(v string) error {
		evictPolicies = append(evictPolicies, v)
		return nil
	})
	var blockListRecipes []string
	flag.Func("block-recipe", "recipe `name` to block from all cache operations (GET/PUT/HEAD); repeat to add more", func(v string) error {
		blockListRecipes = append(blockListRecipes, v)
		return nil
	})
	var trusted trustedProxies
	flag.Func("trusted-proxy", "`CIDR` or address of a reverse proxy whose X-Forwarded-For header names the real client; repeat to add more", trusted.add)
	if err := applyEnvDefaults(flag.CommandLine); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	flag.Parse()

	for _, a := range []*string{hashEquivTCPAddr, readOnlyAddr, readOnlyHashEquivTCPAddr} {
		*a = optionalAddr(*a)
	}

	quotaUint, err := humanize.ParseBytes(*quotaStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --quota value %q: %v\n", *quotaStr, err)
		os.Exit(1)
	}
	quotaBytes := int64(quotaUint)

	switch *hashEquivMode {
	case "on", "off", "only":
	default:
		fmt.Fprintf(os.Stderr, "invalid --hash-equivalence value %q: want on, off or only\n", *hashEquivMode)
		os.Exit(1)
	}
	// "on" ties hash equivalence to this server's own sstate store. "only" is
	// for a deployment whose sstate lives elsewhere (a shared SSTATE_DIR,
	// another mirror), so archive presence here says nothing about an entry.
	requireSstate := *hashEquivMode == "on"

	blockList := newRecipeBlockList(blockListRecipes)

	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if len(blockList) > 0 {
		log.Info("recipe block list active", "recipes", blockListRecipes)
	}

	// Created early so background goroutines (the build-stats GC ticker) and
	// the HTTP server's own shutdown handling below can share one lifecycle.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// All persistent state (db, blob stores, audit logs) nests under one root
	// so the default "var/" path works out of the box.
	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		log.Error("cannot create data directory", "dir", *dataDir, "err", err)
		os.Exit(1)
	}
	dbPath := filepath.Join(*dataDir, "yocache.db")
	downloadsDir := filepath.Join(*dataDir, "downloads")
	sstateDir := filepath.Join(*dataDir, "sstate")
	ledgerPath := filepath.Join(*dataDir, "yocache.ledger.jsonl")
	accessLogPath := filepath.Join(*dataDir, "yocache.access.jsonl")

	db, err := openOperationalDB(dbPath)
	if err != nil {
		log.Error("cannot open operational db", "path", dbPath, "err", err)
		os.Exit(1)
	}
	defer db.Close()
	if err := migrateDB(db); err != nil {
		log.Error("cannot migrate operational db", "path", dbPath, "err", err)
		os.Exit(1)
	}
	log.Info("operational db ready", "path", dbPath)
	store := &hashEquivStore{db: db, requireSstate: requireSstate}
	inv := openBlobInventory(db)

	ledger, err := openLedger(ledgerPath, log)
	if err != nil {
		log.Error("cannot open ledger", "path", ledgerPath, "err", err)
		os.Exit(1)
	}
	defer ledger.Close()
	log.Info("ledger ready", "path", ledgerPath)

	accessLog, err := openLedger(accessLogPath, log)
	if err != nil {
		log.Error("cannot open access log", "path", accessLogPath, "err", err)
		os.Exit(1)
	}
	defer accessLog.Close()
	log.Info("access log ready", "path", accessLogPath)

	// Cache-hit bookkeeping (accessed_at, per-build download stats) is written
	// in batches off the request path; see access_recorder.go. Deferred after
	// the logs so it closes first: main returns only once the HTTP server has
	// shut down, so nothing can record after this flushes.
	access := newAccessRecorder(inv, log)
	defer access.Close()

	// Blob stores for the two writable path spaces (DL mirror + sstate). Each
	// creates its dir and wipes the .uploads staging subtree left by an earlier
	// run; see upload.go for the staging scheme. A bad path is fatal — upload to
	// that space would be permanently broken.
	qt := &quotaTracker{limit: quotaBytes}
	downloads, err := newBlobUploader(downloadsDir, "downloads", log, ledger, accessLog, qt, inv, nil)
	if err != nil {
		log.Error("cannot init downloads store", "err", err)
		os.Exit(1)
	}
	sstate, err := newBlobUploader(sstateDir, "sstate", log, ledger, accessLog, qt, inv, nil)
	if err != nil {
		log.Error("cannot init sstate store", "err", err)
		os.Exit(1)
	}
	downloads.access, sstate.access = access, access
	qt.seed(downloadsDir, sstateDir)
	if qt.limit > 0 {
		log.Info("storage quota active",
			"limit_bytes", qt.limit, "limit", humanize.Bytes(uint64(qt.limit)),
			"used_bytes", qt.Used(), "used", humanize.Bytes(uint64(qt.Used())))
	} else {
		log.Info("storage quota disabled (unlimited)")
	}

	// Seed the inventory with blobs already on disk that have no DB record yet
	// (pre-existing before this tracking existed, or added out-of-band) so both
	// eviction ordering and the startup stats summary below reflect reality.
	stores := map[string]string{"downloads": downloadsDir, "sstate": sstateDir}
	if err := inv.Retrofit(stores); err != nil {
		log.Error("inventory retrofit failed", "err", err)
		os.Exit(1)
	}
	log.Info("inventory retrofit complete")

	// The opposite direction: drop rows for blobs deleted out-of-band while
	// the server wasn't running to see it (eviction's own cleanup only prunes
	// a stale row if it happens to visit that blob under quota pressure).
	// Unlike Retrofit this doesn't affect qt.seed above (already disk-truth),
	// only /api/stats and LRU candidate accuracy.
	removed, err := inv.Reconcile(stores)
	if err != nil {
		log.Error("inventory reconcile failed", "err", err)
		os.Exit(1)
	}
	log.Info("inventory reconcile complete", "removed", removed)

	// With the inventory now matching disk, drop hash-equivalence entries
	// whose archive is gone so they stop accumulating (lookups already skip
	// them).
	if requireSstate {
		heUni, heOut, err := store.PruneUnbacked()
		if err != nil {
			log.Error("hashequiv prune failed", "err", err)
			os.Exit(1)
		}
		log.Info("hashequiv prune complete", "unihashes_removed", heUni, "outhashes_removed", heOut)
	}

	// Build the eviction manager from --evict flags.
	var policies []EvictionPolicy
	for _, name := range evictPolicies {
		switch name {
		case "lru":
			policies = append(policies, &LRUPolicy{
				inventory: inv,
				stores:    stores,
				quota:     qt,
				ledger:    ledger,
				hashEquiv: store,
				log:       log,
			})
		case "lru-sstate":
			policies = append(policies, &LRUPolicy{
				inventory: inv,
				stores:    map[string]string{"sstate": sstateDir},
				quota:     qt,
				ledger:    ledger,
				hashEquiv: store,
				log:       log,
				kind:      "sstate",
			})
		case "weighted-lru-sstate":
			policies = append(policies, &LRUPolicy{
				inventory: inv,
				stores:    map[string]string{"sstate": sstateDir},
				quota:     qt,
				ledger:    ledger,
				hashEquiv: store,
				log:       log,
				kind:      "sstate",
				weighted:  true,
			})
		default:
			log.Error("unknown eviction policy", "policy", name)
			os.Exit(1)
		}
	}
	var evMgr *EvictionManager
	if len(policies) > 0 {
		evMgr = &EvictionManager{policies: policies, log: log}
		log.Info("eviction enabled", "policies", evictPolicies)
	}

	// Wire the eviction manager into the uploaders now that it's built.
	downloads.eviction = evMgr
	sstate.eviction = evMgr

	if err := logStartupStats(log, inv, store); err != nil {
		log.Error("startup stats failed", "err", err)
	}

	// build_downloads accumulates one row per (buildname, kind, artifact) ever
	// fetched and is never rewritten in place, so it needs its own retention
	// sweep — blobs on disk already have their own lifecycle via --evict.
	// Runs once now, then daily for as long as the server runs. Tied to the
	// same ctx as the HTTP server's shutdown signal, and bgTasks.Wait() below
	// blocks until it has actually exited — no goroutine left running past
	// main() returning.
	var bgTasks sync.WaitGroup
	gcBuildStats := func() {
		n, err := inv.GCBuildDownloads(buildStatsTTL)
		if err != nil {
			log.Warn("build-stats gc failed", "err", err)
		} else if n > 0 {
			log.Info("build-stats gc", "deleted_rows", n, "ttl", buildStatsTTL.String())
		}
		// recipe_builds has no TTL of its own: a total lives as long as
		// any blob of its recipe and build does.
		if n, err := inv.PruneRecipeBuilds(); err != nil {
			log.Warn("recipe-builds prune failed", "err", err)
		} else if n > 0 {
			log.Info("recipe-builds prune", "deleted_rows", n)
		}
	}
	gcBuildStats()
	bgTasks.Add(1)
	go func() {
		defer bgTasks.Done()
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				gcBuildStats()
			}
		}
	}()

	ver := buildVersionInfo()
	log.Info("yocache version", "version", ver.Version, "revision", ver.Revision, "modified", ver.Modified)

	// Prometheus metrics; see metrics.go for where each family comes from.
	// Wired into the ledgers here, before any request can record an entry.
	var met *metrics
	if *metricsOn {
		met = newMetrics(ver)
		ledger.observeWith(met)
		accessLog.observeWith(met)
		met.register(newInventoryCollector(inv, store, qt))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})
	mux.HandleFunc("GET /version", versionHandler(ver))
	mux.HandleFunc("GET /api/stats", statsHandler(inv, store, log))
	mux.HandleFunc("GET /api/build-stats/{buildname}", buildStatsHandler(inv, access, log))
	// Batched sstate existence check for yocache.bbclass's YOCACHE_BATCH_HASHCHECK
	// (one request instead of one HEAD per object). Experimental.
	mux.HandleFunc("POST /api/v1/sstate/exists", sstateExistsHandler(sstate, blockList.blocked, *hashEquivMode != "only", log))
	if met != nil {
		mux.Handle("GET /metrics", met.handler())
	}

	// Hash-equivalence server. Spoken over WebSocket on this same port — point
	// a build at it with BB_HASHSERVE = "ws://host:6768/hashequiv" — and,
	// below, over raw TCP on --hashequiv-addr for pre-Scarthgap bitbake, which
	// has no ws:// client. See hashequiv.go for the protocol and the (thin,
	// in-memory) store.
	log.Info("hash equivalence", "mode", *hashEquivMode)
	he := newHashEquiv(store, log, ledger)
	he.metrics = met
	met.register(newHashEquivStatsCollector(he.stats))
	heRO := he.readOnly()
	if *hashEquivMode != "off" {
		mux.HandleFunc("/hashequiv", func(w http.ResponseWriter, r *http.Request) {
			if isReadOnly(r) {
				heRO.handle(w, r)
				return
			}
			he.handle(w, r)
		})
	}

	// Build telemetry sink. Nothing on the client side calls this anymore —
	// yocache.bbclass dropped its per-event report/POST (it never persisted
	// anything and the events fed it are gone). Kept for a possible future
	// reinstatement; still just decodes and logs, no persistence.
	mux.HandleFunc("POST /api/build-report", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			log.Warn("build report: read failed", "err", err, "remote", r.RemoteAddr)
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		var rep buildReport
		if err := json.Unmarshal(body, &rep); err != nil {
			log.Warn("build report: bad json", "err", err, "remote", r.RemoteAddr)
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}

		attrs := []any{
			"event", rep.Event,
			"build_name", rep.BuildName,
			"machine", rep.Machine,
			"distro", rep.Distro,
			"hostname", rep.Hostname,
			"ip", rep.IP,
			"user", rep.User,
		}
		// Provenance that's often absent (shared-uid container, no git config,
		// no host machine-id mounted) — only log what's present, to keep the
		// line readable. See notes/build-identity.md.
		if rep.MachineID != "" {
			attrs = append(attrs, "machine_id", rep.MachineID)
		}
		if rep.GitUserName != "" {
			attrs = append(attrs, "git_user_name", rep.GitUserName)
		}
		if rep.GitUserEmail != "" {
			attrs = append(attrs, "git_user_email", rep.GitUserEmail)
		}
		if rep.Type != "" {
			attrs = append(attrs, "type", rep.Type)
		}
		// Only MissedSstate carries the missed/found shape; for other
		// MetadataEvents the unmarshal just yields zero counts, which we skip.
		if len(rep.Metadata) > 0 {
			var s sstateMeta
			if err := json.Unmarshal(rep.Metadata, &s); err != nil {
				log.Warn("build report: bad metadata", "err", err, "type", rep.Type, "remote", r.RemoteAddr)
			} else if len(s.Missed) > 0 || len(s.Found) > 0 {
				attrs = append(attrs, "missed", len(s.Missed), "found", len(s.Found))
			}
		}
		attrs = append(attrs, "remote", r.RemoteAddr)
		log.Info("build report", attrs...)
		w.WriteHeader(http.StatusNoContent)
	})

	// Web dashboard. `GET /{$}` matches only bare "/", so it doesn't shadow the
	// blob catch-all below (which still fields /sstate/*, /downloads/*,
	// /machine/*/...). See cmd/yocache/web.go for the embed and StripPrefix.
	mux.HandleFunc("GET /{$}", redirectToUI)
	mux.HandleFunc("GET /ui", redirectToUI)
	mux.Handle("GET /ui/", webUIHandler())

	// Blob spaces: all methods handled in one place.
	//
	// GET / HEAD: both direct (/sstate/<blob>) and identity-prefixed
	// (/machine/<m>/buildname/<b>/sstate/<blob>) URLs are accepted so the access
	// log captures whatever context the bbclass embedded in the mirror URL.
	// http.ServeContent (called inside serveBlob) handles HEAD correctly —
	// headers only, no body.
	//
	// PUT: uploader.py always sends direct /sstate/<blob> paths (identity travels
	// in X-BitBake-var-* headers); parseIdentityPath handles it correctly
	// (empty identity map, kind and blob extracted as normal).
	//
	// Serving a stored object is unconditionally correct. The sstate "claim vs
	// available" gating from notes/sstate-upload-hook.md lives on the hashequiv
	// side (don't advertise a unihash until its object has landed), not here.
	blobStores := map[string]*blobUploader{"sstate": sstate, "downloads": downloads}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		identity, kind, blobName, ok := parseIdentityPath(r.URL.Path)
		if ok && *hashEquivMode == "only" {
			// No blob service in this mode. A plain 404 reads as a cache miss
			// to bitbake's mirror fetches; not logged per request, since a
			// misconfigured build would send one for every artifact.
			http.NotFound(w, r)
			return
		}
		if ok && blockList.blocked(kind, blobName) {
			log.Warn("blocked recipe",
				"kind", kind, "name", blobName, "method", r.Method, "remote", r.RemoteAddr)
			http.Error(w, "recipe blocked", http.StatusForbidden)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			if !ok {
				log.Info("unmatched request",
					"method", r.Method, "path", r.URL.Path,
					"query", r.URL.RawQuery, "ua", r.UserAgent(), "remote", r.RemoteAddr,
				)
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			blobStores[kind].serveBlob(w, r, blobName, identity["machine"], identity["buildname"])
		case http.MethodPut:
			if !ok {
				log.Info("unmatched request",
					"method", r.Method, "path", r.URL.Path, "remote", r.RemoteAddr,
				)
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			blobStores[kind].put(w, r)
		default:
			if ok {
				log.Warn("method not allowed",
					"method", r.Method, "path", r.URL.Path, "remote", r.RemoteAddr,
				)
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			} else {
				log.Info("unmatched request",
					"method", r.Method, "path", r.URL.Path,
					"query", r.URL.RawQuery, "ua", r.UserAgent(), "remote", r.RemoteAddr,
				)
				http.Error(w, "not found", http.StatusNotFound)
			}
		}
	})

	// Response compression, allowlisted by Content-Type. Blobs (sstate
	// tarballs, downloads mirrors, siginfo sidecars) are served as
	// application/octet-stream by upload.go and are skipped — they're
	// already compressed and burning CPU to re-compress them would only
	// waste round-trip time. The SPA assets and JSON responses do
	// benefit: the ~1 MB dashboard bundle drops to ~360 KB on the wire.
	gzWrap, err := gzhttp.NewWrapper(
		gzhttp.ContentTypes([]string{
			"text/html",
			"text/css",
			"text/javascript",        // Go's mime table (RFC 9239) and modern servers
			"application/javascript", // legacy alias — belt-and-braces
			"application/json",
			"image/svg+xml",
		}),
		gzhttp.MinSize(1024),
	)
	if err != nil {
		log.Error("gzhttp wrapper init", "err", err)
		os.Exit(1)
	}
	if len(trusted) > 0 {
		log.Info("trusting X-Forwarded-For from reverse proxies", "proxies", fmt.Sprint(trusted))
	}
	newServer := func(addr string, h http.Handler) *http.Server {
		compressed := met.instrumentHTTP(mux, withForwardedClient(trusted, gzWrap(h)))
		return &http.Server{
			Addr: addr,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Server", "yocache/"+ver.Version)
				compressed.ServeHTTP(w, r)
			}),
			ReadHeaderTimeout: 10 * time.Second,
		}
	}

	// Run the listeners in the background so main can wait on a shutdown signal.
	errCh := make(chan error, 4)
	servers := []*http.Server{newServer(*addr, mux)}
	if *readOnlyAddr != "" {
		servers = append(servers, newServer(*readOnlyAddr, readOnlyGate(mux)))
	}
	for i, srv := range servers {
		msg := "yocache listening"
		if i > 0 {
			msg = "yocache read-only listening"
		}
		go func() {
			log.Info(msg, "addr", srv.Addr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	// Raw-TCP OEHASHEQUIV listeners, for pre-Scarthgap bitbake (see
	// hashequiv_tcp.go), read-write and read-only. Opt out of either with an
	// empty --hashequiv-addr / --readonly-hashequiv-addr.
	var heTCPs []*heqTCPServer
	for _, l := range []struct {
		addr, msg string
		h         *hashEquiv
	}{
		{*hashEquivTCPAddr, "hashequiv TCP listening", he},
		{*readOnlyHashEquivTCPAddr, "hashequiv read-only TCP listening", heRO},
	} {
		if l.addr == "" || *hashEquivMode == "off" {
			continue
		}
		ln, err := net.Listen("tcp", l.addr)
		if err != nil {
			log.Error("cannot start hashequiv TCP listener", "addr", l.addr, "err", err)
			os.Exit(1)
		}
		heTCP := newHeqTCPServer(ln, l.h, log)
		heTCPs = append(heTCPs, heTCP)
		go func() {
			log.Info(l.msg, "addr", l.addr)
			if err := heTCP.serve(); err != nil {
				errCh <- err
			}
		}()
	}

	select {
	case err := <-errCh:
		log.Error("server failed", "err", err)
		os.Exit(1)
	case <-ctx.Done():
		log.Info("shutdown signal received, draining connections")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Error("graceful shutdown failed", "addr", srv.Addr, "err", err)
			os.Exit(1)
		}
	}
	for _, heTCP := range heTCPs {
		heTCP.shutdown(15 * time.Second)
	}
	bgTasks.Wait()
	log.Info("shutdown complete")
}
