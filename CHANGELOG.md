# Changelog

All notable changes to this project are documented here. Format loosely
follows [Keep a Changelog](https://keepachangelog.com/en/1.0.0/).

## Unreleased

## v0.2.6 - 2026-12-29

### Added
- `GET /api/stats` reports the storage limits too: `quota_bytes` with a
  `--quota`, and `downloads_max_bytes` / `sstate_max_bytes` with a
  `max-size-downloads` / `max-size-sstate` policy, so scripts can tell how
  full the cache is without parsing its command line.
- The dashboard's storage ring shows how full the cache is: with a `--quota`
  the whole ring is the quota, downloads filling it clockwise from the top,
  sstate the other way round, and the free space in grey between them,
  labelled with its size like the other two. A
  `max-size-downloads` or `max-size-sstate` limit is drawn as an arc outside
  the ring over the part that kind may keep, with a mark where it ends.

### Fixed
- Uploads work in a deep build directory. When `${TMPDIR}/yocache-upload.sock`
  was over 107 bytes, which bitbake-setup's nested layout makes easy, the
  uploader didn't start and the build ran on sharing nothing, with one
  warning lost among the task lines. Such a path is now reached through
  `/proc/self/fd`, or failing that by changing into its directory, as
  bitbake does for its own hash equivalence socket. If neither works, a
  boxed warning says nothing will be uploaded, and it is repeated when the
  build ends.

## v0.2.5 - 2026-12-25

### Highlights
- New `--evict` policies limit downloads or sstate by age or by size, so
  unused downloads no longer pile up at the expense of sstate.
- The server no longer starts with `--evict` policies that can never take
  effect, such as any without a `--quota`.

### Added
- `--build-stats-ttl` accepts days and weeks (`30d`, `4w`) and ISO 8601
  durations (`P30D`, `P6M`), next to `720h` as before. A negative duration,
  which deleted all statistics, is now refused.
- `--evict lru-downloads` evicts only source downloads, as `lru-sstate` does
  for sstate.
- `--evict max-age:180d` evicts only what nobody has requested for that long,
  and `max-age-sstate` and `max-age-downloads` do so for one kind. Put before
  another policy, it clears out unused artifacts first. Nothing is evicted
  for its age while the quota has room. Takes `180d`, `26w`, `720h` or ISO
  8601 (`P180D`, `P6M`).
- `--evict max-size-downloads:50GiB` (or `:50%` of the quota) evicts
  downloads only while they take up more than that, and `max-size-sstate`
  does the same for sstate. For example, `--evict max-size-downloads:50%
  --evict weighted-lru-sstate` stops downloads that are never evicted from
  squeezing out sstate. The limit applies only once the quota is full, and
  can't be above the quota.

### Changed
- The server refuses to start with `--evict` policies that can't work as
  listed: any policy without a `--quota`, one that never runs because an
  earlier policy already covers the same artifacts, a size or age limit
  placed after a policy it was meant to run before, or size limits for
  downloads and sstate that add up to less than the quota. The first two
  were silently accepted until now, so check your configuration before upgrading:
  `--evict lru --evict lru-sstate`, for example, has to become `--evict
  lru-sstate --evict lru`.

### Fixed
- Eviction gives up when it can't delete any of the files it picked, e.g.
  because of wrong permissions on the data directory. It used to retry them
  forever, hanging the upload, keeping a CPU core busy and flooding the log.
  The upload is now refused with `500 Internal Server Error`, as this is a
  fault on the server; `507 Insufficient Storage` still means the quota is
  full.

## v0.2.4 - 2026-12-21

### Fixed
- Builds with bitbake `master` (2.21.0, the development version for Yocto 6.2
  garburn) from commit `0b059b6aa` (December 2026) onwards no longer fail on
  every `git://`, `gitsm://` and `hg://` source with "Variable
  BB_GENERATE_MIRROR_TARBALLS should hold a boolean value". Nothing changes
  for bitbake 2.20 (Yocto 6.1 blacksail) and older.

## v0.2.3 - 2026-12-19

### Added
- `YOCACHE_HASHEQUIV_TCP_PORT` (default `6767`) lets the layer target a
  non-default port for the server's raw-TCP hash-equivalence listener when a
  port-remapping proxy sits between the build and the server. Only applies
  pre-scarthgap, where bitbake falls back to the TCP listener; on scarthgap
  and newer the WebSocket URL carries the port from `YOCACHE_URL` itself.

## v0.2.2 - 2026-12-15

### Highlights
- `--evict weighted-lru-sstate` keeps what is expensive to rebuild: in a
  replay of six months of real traffic, 100 GiB with it lost less rebuild
  time than 400 GiB with `lru-sstate`.
- Builds work through a reverse proxy that asks for a password (`~/.netrc`)
  or a client certificate (mTLS), with a private CA, and with anonymous
  read-only access next to authenticated uploads.

### Added
- The layer reports what a cache miss on each sstate object would cost to
  rebuild: the task's own time plus every non-sstate task in its recipe that
  it depends on (fetch, configure, compile, install, ...), each counted in
  full. Older servers ignore it.
- `--evict weighted-lru-sstate`: evicts sstate ranked by idle time × size ÷
  rebuild cost, so large objects that are cheap to rebuild go before small
  ones that took an hour. Objects from layers that don't report a rebuild
  cost are priced at what their build spent on the whole recipe. In a
  replay of six months of a real cache's traffic, it lost less rebuild time
  with 100 GiB than `lru-sstate` did with 400 GiB.
- Builds can reach YoCache through a reverse proxy that asks for a password
  or a client certificate. The layer's own requests (uploads, the batched
  sstate check, the end-of-build summary) and hash equivalence now use the
  `~/.netrc` entry for the server's host, as bitbake's fetcher does, or
  `user:password` in `YOCACHE_URL`. The new `YOCACHE_CA_BUNDLE`,
  `YOCACHE_CLIENT_CERT` and `YOCACHE_CLIENT_KEY` set a private CA and a
  client certificate (mTLS) for all of them, `wget` included. With a
  password in `YOCACHE_URL`, or with `YOCACHE_CA_BUNDLE` or
  `YOCACHE_CLIENT_CERT`, `YOCACHE_SSTATE_FETCHER` is now on by default, since
  bitbake's own sstate check can't use them. See "Behind a reverse proxy" on
  the website for nginx examples, including anonymous read-only access next
  to authenticated uploads.

### Fixed
- A private CA set with `SSL_CERT_FILE` now works for mirror downloads too:
  the layer passes it to `wget`, which ignores the variable when built with
  GnuTLS (Debian, Ubuntu), so every download used to fail.
- An IPv6 address in `YOCACHE_URL` gave a broken `BB_HASHSERVE` on releases
  before Scarthgap (raw-TCP hash equivalence).
- When the server refuses every upload (wrong or missing credentials, a
  read-only port, a TLS error), the build says so once as a warning instead
  of a note per object.

## v0.2.1 - 2026-12-11

### Fixed
- `gitsm://` sources: the mirror tarballs of git submodules (nested ones
  too) are now uploaded along with the parent repository's, so a later
  build with an empty `DL_DIR` gets them from yocache instead of upstream.
  With `BB_FETCH_PREMIRRORONLY = "1"`, recipes such as `p11-kit` now fetch
  completely from yocache up to Scarthgap; from Wrynose on, bitbake itself
  refuses to fetch any gitsm:// submodule from a premirror in that mode
  (bitbake commit 1b1321f2b6), so those builds still fail there.

## v0.2.0 - 2026-12-09

### Highlights
- Prometheus metrics at `/metrics`, with a ready-made Grafana dashboard.
- Batched sstate existence check, on by default: the setscene check of
  `bitbake -n world` takes 0.11 s instead of 51 s.
- Read-only listeners (`:6769`, `:6766`) for builds that must not write to
  the cache. Two more ports are now open by default.
- `bitbake-setup` support through a `yocache/client` fragment.
- Yocto Garburn (6.2) compatibility, Whinlatter retrofitted too.
- HEAD/GET served ~12x faster; the end-of-build summary counts only bytes
  actually sent, not probes.

### Added
- Prometheus metrics at `GET /metrics`, for Grafana: cache hits, misses,
  uploads and evictions per store, store sizes and quota use, HTTP request
  rate and latency, hash-equivalence latency per command, plus Go runtime and
  process metrics. `--metrics=false` (`YOCACHE_METRICS=false`) turns it off.
  A ready-made Grafana dashboard to import is on the new "Metrics and
  Grafana" docs page.
- Hash equivalence's `get-stats` figures on `/metrics` too, as
  `yocache_hashequiv_stats_*` (request count, total, mean, standard
  deviation and slowest request time since start), so Prometheus gets what
  `bitbake-hashclient stats` shows without a protocol client. The Grafana
  dashboard plots them in a new "Request time since start" panel.
- `POST /api/v1/sstate/exists` answers, in one request, which of many sstate
  objects the server has; each is recorded as a HEAD would be. The first
  versioned API: new endpoints go under `/api/v1/`.
- The layer asks YoCache about all of a build's sstate objects in a few
  batched requests instead of one HEAD each; `YOCACHE_BATCH_HASHCHECK = "0"`
  turns it off. The setscene check of `bitbake -n world` (8672 objects) took
  0.11 s instead of 51 s. Requests are split into chunks that adapt to a
  proxy's body-size limit; any failure falls back to the per-object check.
- Experimental, off by default: `YOCACHE_SSTATE_FETCHER = "1"` makes
  bitbake's per-object sstate check against YoCache cheaper (persistent
  connections, no SSL setup per object): 51 s → 11 s for the same check.
- Read-only listeners, on by default: `--readonly-addr` (`:6769`, HTTP and
  hash equivalence over WebSocket) and `--readonly-hashequiv-addr` (`:6766`,
  raw-TCP hash equivalence). They serve everything the normal ports do but
  refuse uploads and store no hash-equivalence reports, so builds that must
  not change the cache can be given a port that enforces it. Set either to
  `off` to turn it off. Note that two more ports are now open by default.
- `--hashequiv-addr` (and the new read-only listener flags) accept `off` or
  `no` to turn the listener off, besides `""`, which is easy to lose in a
  shell, a unit file or a Compose environment.
- `meta-yocache` declares `whinlatter` (Yocto 5.3) in
  `LAYERSERIES_COMPAT_yocache`, the release it skipped between walnascar and
  wrynose, and the first with `bitbake-setup`.
- `meta-yocache` is compatible with garburn (Yocto 6.2, in development on
  OE-core master).
- A `yocache/client` configuration fragment, and docs for adding YoCache to
  a `bitbake-setup` configuration template.

### Changed
- Accelerate HEAD/GET responses by storing access timestamps in batches in a
  dedicated background thread (at most 200 ms delay): a build's sstate check
  replayed as 2045 HEADs from 16 parallel clients went from ~3000 to ~38000
  requests/s (p99 57 → 1.1 ms).
- HEAD requests and batched existence-check hits are logged as
  `artifact.probed` in the access log and no longer count as a build's
  downloads in the end-of-build summary: builds probe many objects they
  never fetch. They still keep the object from being evicted.
- The end-of-build summary counts the bytes actually sent: the requested
  ranges of a partial download, and nothing for a 304, a 416 or a transfer
  cut short. A download resumed in parts adds up.

### Fixed
- Builds no longer warn "No bb files in default matched
  BBFILE_PATTERN_yocache": the layer has no recipes, and now says so.

## v0.1.17 - 2026-11-26

### Added
- The uninative shim (`x86_64-nativesdk-libc-*.tar.xz`) is cached too, so a
  new build directory no longer downloads it from yoctoproject.org.
- `--hash-equivalence on|off|only` (`YOCACHE_HASH_EQUIVALENCE`): `on`
  (default) ties hash equivalence to the sstate stored on this server, `off`
  turns it off, `only` serves hash equivalence alone, for sstate kept
  elsewhere.
- Hash equivalence stores the details bitbake sends with each report
  (`owner`, plus `PN`, `task`, `outhash_siginfo`, … with
  `SSTATE_HASHEQUIV_REPORT_TASKDATA = "1"`) and returns them from
  `get-outhash`.
- Evicting an sstate archive moves its hash-equivalence entries to an
  equivalent archive that is still cached, instead of dropping them.
- The dashboard has a hash-equivalence panel: stored unihashes, how many
  taskhashes resolved to an equivalent one, and the request count and
  latency from `get-stats`.

### Changed
- Hash equivalence moved to bitbake's `outhashes_v2` layout, keeping every
  taskhash that reported an output, not just the first. Migrated
  automatically at startup; downgrading is supported.

### Fixed
- Uploaded source downloads are served back: bitbake looked them up under
  the upstream path (`gnu/tar/…`) while they were stored flat, so every one
  missed. Downloads already cached start hitting without migration.
- No more sstate re-check avalanche: hash equivalence no longer answers with
  a unihash whose sstate archive is missing. Each such answer made bitbake
  re-check the sstate mirror for everything downstream of that task (another
  "Checking sstate mirror object availability" pass after each recipe), only
  to rebuild it all anyway. Such entries are also removed at startup.
- `get-outhash` answers with the unihash currently in effect, as bitbake's
  own server does.

## v0.1.16 - 2026-11-10

### Added
- `meta-yocache` declares `blacksail` (Yocto 6.1) in
  `LAYERSERIES_COMPAT_yocache`. OE-core master also reports `blacksail`
  until it moves to the next codename, so master builds parse again too.

## v0.1.15 - 2026-10-28

### Added
- `--trusted-proxy` server flag (`YOCACHE_TRUSTED_PROXY`): behind those
  reverse proxies, log lines name the client from `X-Forwarded-For` instead
  of the proxy's address.
- Docs: running YoCache behind a reverse proxy with HTTPS, with a tested
  nginx configuration and how to use a private CA.

### Fixed
- The default `BB_HASHSERVE` now follows `YOCACHE_URL`'s scheme and path:
  `https://proxy/cache1` gives `wss://proxy/cache1/hashequiv`. It used to be
  `ws://proxy/hashequiv`, plain text and outside the prefix, so hash
  equivalence behind an HTTPS proxy needed `BB_HASHSERVE` set by hand.
- Uploads now keep a path prefix in `YOCACHE_URL` (e.g.
  `https://proxy/cache1`). They used to go to the proxy's root, so a build
  behind a prefix-stripping reverse proxy uploaded nothing.
- The dashboard now works behind a reverse proxy that strips a path prefix
  (e.g. `https://proxy/cache1/` forwarded as `/`): the root redirect, asset
  links, and API calls are all relative, so they keep the prefix instead of
  pointing at `/ui/` on the proxy's root.
- Hash-equivalence `get-stats` no longer counts the time spent sending a
  command's reply, matching BitBake's server, so a slow client connection no
  longer inflates the reported request times.

## v0.1.14 - 2026-10-28

### Added
- Hash-equivalence `get-stats` support over WebSocket and raw TCP, returning
  BitBake-compatible server-wide request counts and timing statistics.

## v0.1.13 - 2026-09-29

### Added
- `yocache.bbclass` now defaults `BB_HASHSERVE` itself (`ws://` on Yocto >=
  Scarthgap, else the raw-TCP fallback) instead of requiring it to be
  hand-copied into `local.conf`/`site.conf`. A weak default (`??=`), so it
  never overrides an explicit `BB_HASHSERVE` set anywhere.

### Fixed
- Startup now removes inventory rows whose backing file was deleted
  out-of-band (e.g. manually, or lost storage) — previously only the reverse
  (a file with no DB row) was reconciled at startup, so a missing file kept
  inflating `/api/stats` and the startup cache-inventory line indefinitely.
- Web dashboard (`/ui/`) now shows the YoCache favicon (light/dark variants,
  matching the docs site) instead of the browser's default blank tab icon.

## v0.1.12 - 2026-09-16

### Added
- `YOCACHE_UPLOAD_LOG_LEVEL` bitbake variable to control per-artifact upload
  logging. Defaults to `quiet` (only failures/conflicts are logged); `verbose`
  restores the previous behavior of a NOTE line for every successful or
  skipped PUT.
- Web dashboard header now shows the YoCache brand mark and links to
  [yocache.dev](https://yocache.dev).

### Fixed
- sstate uploads that land under a unihash another build already populated
  (a genuine hash-equivalence redirection) no longer 409-conflict on a size
  mismatch — they're skipped, since that identity was already declared
  interchangeable by bitbake itself.

## v0.1.11 - 2026-08-14

### Fixed
- Two clients uploading the same blob at the same moment no longer
  double-count against the quota; the storage limit stays accurate under
  concurrent pushes.

### Changed
- `README.md` is now aimed at people deploying and using YoCache rather than
  developing it: what it is, a three-step quick start covering both the
  container and the binary, and links into [yocache.dev](https://yocache.dev).
  Building from source, the devcontainer setup, editor configuration and the
  project conventions move to a new `CONTRIBUTING.md`, which GitHub surfaces
  in its own repository tab and sidebar entry.

### Added
- Web dashboard served by the yocache binary at `/ui/` (root `/`
  redirects there). Shows storage totals for downloads, sstate, and
  hash-equivalence, with a pie chart of blob-store byte share. Fully
  self-contained — no external hosting needed, no runtime dependency on
  Node; the SPA is compiled at build time and embedded via `//go:embed`.
  Assets go gzip-compressed on the wire — mainly for the UI, but JSON
  API responses benefit too.
- The Docker Hub repository page is now populated automatically. A new
  `Docker Hub description` workflow renders it from the documentation site,
  so nothing on it is maintained twice: the container instructions come from
  `site/src/content/docs/docker.md`, and the full settings table is lifted
  from `site/src/content/docs/server-configuration.md` and reshaped to lead
  with the environment variable, since nobody reading a registry page can
  pass a CLI flag. Registry-only framing lives in `.github/registry/`, and
  the result is PATCHed to Docker Hub whenever any of those change. Relative
  links are rewritten to absolute `yocache.dev` URLs; the render fails rather
  than publishing a link that would 404 off-site, or a settings table whose
  columns have moved.
- Container images now carry the standard OCI metadata labels
  (`title`, `url`, `documentation`, `source`, `licenses`, plus `version`,
  `revision`, `created` and `description` stamped at release time).
  `image.source` is what links the image to this repository on GHCR, which is
  how that package page picks up a README — GHCR has no per-package README,
  it renders the linked repository's. `image.description` is taken from the
  same `.github/registry/short-description.txt` as the Docker Hub short
  description, so the two registries can't disagree.

## v0.1.10 - 2026-08-08

### Changed
- Documentation site moves from `bmoczulski.github.io/yocache` to
  [yocache.dev](https://yocache.dev). Old GitHub Pages URLs redirect
  automatically.

### Added
- `YOCACHE_BLOCK_RECIPES` now propagates downstream: a recipe that
  transitively `DEPENDS` on a blocked recipe is skipped too, using
  `BB_TASKDEPDATA` (bitbake's own recursive per-task dependency closure) to
  find it — no separate graph walk needed. A blocked recipe's own build
  output can be non-deterministic in ways its taskhash never reflects, so a
  downstream consumer's sstate can silently inherit that same problem even
  though its own taskhash looks stable across machines. Both the directly
  blocked recipe and any downstream recipe skipped because of it now log a
  `bb.warn` (previously `bb.note` for the direct case) naming the
  responsible upstream recipe(s).

## v0.1.9 - 2026-07-19

### Removed
- `yocache.bbclass` no longer POSTs a per-event build report to the server,
  nor logs it locally — the server never persisted any of it (every payload
  was decoded and discarded), so it was pure overhead: hundreds to thousands
  of synchronous requests per build for no benefit. `INHERIT += "toaster"` and
  `INHERIT += "buildhistory"` are also dropped from the recommended setup,
  since their only purpose here was unlocking two of the now-removed events
  (`MissedSstate`, `TaskArtifacts`). Removed variables: `YOCACHE_SKIP_POST`,
  `YOCACHE_REPORT_ENDPOINT`, `YOCACHE_LOG`, `YOCACHE_LOG_LIMIT`,
  `YOCACHE_EVENTS`, `YOCACHE_METADATA_TYPES`. The server's
  `POST /api/build-report` endpoint stays, unused, for a possible future
  reinstatement with a real consumer. Mirror wiring and artifact upload are
  unaffected.
- `YOCACHE_SKIP_UPLOAD`, the blanket dry-run flag, is gone — it was fully
  redundant with `YOCACHE_SKIP_UPLOAD_TYPES = "all"`, which already produces
  the same "log what would be uploaded, send nothing" behavior.

### Added
- Hash-equivalence now dedups across different taskhashes that produce the
  same task output (cross-output equivalence): a `report` whose outhash
  matches an earlier taskhash's outhash unifies onto that taskhash's unihash,
  mirroring bitbake's own hashserv (`get_equivalent_for_outhash`). Previously
  every taskhash got its own unihash even when two machines' inputs differed
  but their actual output matched, missing sstate reuse bitbake's reference
  server would have found.
- LRU eviction now evicts an sstate task's archive together with its
  `.siginfo`/`.sig` sidecars as one unit, ordered by whichever sibling was
  most recently accessed — a cold sidecar can no longer get evicted alone
  and strand (or orphan) its still-cached archive. Once a group is fully
  evicted, its hash-equivalence entries are deleted too, so a unihash never
  outlives the blob it points at.

## v0.1.8 - 2026-07-18

### Added
- Multi-arch (linux/amd64, linux/arm64) Docker image, built and pushed on
  every release to GHCR (`ghcr.io/bmoczulski/yocache`) and Docker Hub
  (`docker.io/moczulski/yocache`). Runs as a non-root user by default, self-heals
  bind-mount ownership on the data volume when started as root, and honors an
  explicit `--user uid:gid` override.

## v0.1.7 - 2026-07-18

### Added
- Project website under `site/` (Astro + Starlight): landing page plus
  user-facing docs — getting started, why YoCache, server & client
  configuration, FAQ. Published to GitHub Pages on every push to `main` that
  touches `site/`, independent of versioned releases.
- Every server flag can now be set via a `YOCACHE_<FLAG>` environment
  variable (e.g. `YOCACHE_DATA_DIR`, `YOCACHE_ADDR`), with CLI flags still
  taking precedence over env vars over compiled-in defaults — the config
  path Docker and systemd deployments expect.
- `--hashequiv-addr` (default `:6767`, on by default) opens a second,
  dedicated raw-TCP listener speaking bitbake's legacy OEHASHEQUIV wire
  protocol directly (no WebSocket), for pre-Scarthgap bitbake (Dunfell and
  earlier) whose hash-equivalence client can't speak `ws://`. Point
  `BB_HASHSERVE` at `host:6767` to use it instead of
  `ws://host:6768/hashequiv`; pass `--hashequiv-addr ""` to disable it.
- `GET /api/stats` (and the startup "cache inventory" log line) now report
  hash-equivalence store size: `hashequiv_taskhashes` (recorded
  taskhash->unihash mappings), `hashequiv_unihashes` (distinct unihashes,
  the dedup signal), and `hashequiv_outhashes` (recorded outhash records).
- `meta-yocache` now declares every Yocto release from `dunfell` through
  `wrynose` in `LAYERSERIES_COMPAT_yocache`, closing the gap between the
  previously-declared dunfell/kirkstone/wrynose.

### Changed
- **Breaking:** the five path flags (`--db`, `--downloads`, `--sstate`,
  `--ledger`, `--access-log`) are replaced by a single `--data-dir` (default
  `var`, same on-disk layout underneath: `yocache.db`, `downloads/`, `sstate/`,
  `yocache.ledger.jsonl`, `yocache.access.jsonl`). Anything passing the old
  flags needs to switch to `--data-dir` pointing at one root — this also
  clears the way for a single Docker volume mount instead of five.

## v0.1.6 - 2026-07-14

### Fixed
- sstate build-time attribution now credits upstream, non-sstate-cacheable
  tasks (`do_fetch`/`do_unpack`/`do_patch`/`do_configure`/`do_compile`/
  `do_install`) to whichever downstream sstate object also lets bitbake skip
  them, instead of only reporting that object's own (typically sub-second)
  packaging time. Previously a compile-heavy recipe's reported "time saved"
  could be off by orders of magnitude, since `do_compile` itself is never a
  cache-eligible task in a typical build.

## v0.1.5 - 2026-07-13

### Added
- `meta-yocache` now declares `kirkstone` in `LAYERSERIES_COMPAT_yocache`.

## v0.1.4 - 2026-07-13

### Fixed
- Build-end cache-benefit summary line no longer pads in a misleading
  "0 download object(s)" / "saving ~00:00:00" clause for a side (reused or
  contributed) the build never actually touched.

## v0.1.3 - 2026-07-12

### Added
- `GET /api/stats` — JSON cache inventory summary (file counts, deduplicated
  sstate recipe count, cumulative size per category), computed live from the
  inventory DB so it can be polled at will instead of only at startup.
- `GET /api/build-stats/{buildname}` — per-build cache-benefit summary: bytes
  uploaded/downloaded and, for sstate, the build time contributed and saved
  by reusing cache instead of rebuilding. yocache.bbclass now captures each
  sstate task's wall-clock build time and uploads it alongside the artifact,
  and prints a one-line "yocache helped you / you helped your teammates"
  summary at the end of every build.
- `--build-stats-ttl` (default `720h`, ~1 month) controls how long per-build
  download stats are retained before an in-process daily garbage collection
  sweep prunes them.

## v0.1.2 - 2026-07-12

### Fixed
- Release workflow now actually publishes the curated `CHANGELOG.md` section
  as GitHub Release notes. `changelog.disable: true` in `.goreleaser.yaml` was
  skipping the whole changelog/release-notes pipe, so `--release-notes` was
  silently ignored and v0.1.1 shipped with an empty release body.

## v0.1.1 - 2026-07-12

### Fixed
- Release workflow no longer fails GoReleaser's git-dirty-state check by
  writing the generated release notes outside the checked-out repo.

## v0.1.0 - 2026-07-12

### Added
- Single-node blob cache for Yocto sstate and DL-mirror artifacts, with
  crash-safe staged uploads and atomic rename into place.
- Hash-equivalence server speaking bitbake's OEHASHEQUIV protocol over
  WebSocket (`/hashequiv`), SQLite-backed so unihashes survive a restart.
- Quota tracking with pluggable eviction policies (`--evict lru`,
  `--evict lru-sstate`).
- Recipe block list (`--block-recipe`) to reject cache ops for recipes known
  to produce broken sstate.
- Identity-prefixed URLs and a JSONL access log / ledger for build telemetry.
