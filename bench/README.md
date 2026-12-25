# Benchmarks

Reproducible performance measurements for yocache. Each script records the
environment it ran in (`env.txt`: CPU, cores, RAM, kernel, repo revision,
bitbake/OE-core revisions, server version) next to its raw results, so a
number can be quoted together with what it was measured on. Curated results
live in [RESULTS.md](RESULTS.md); raw outputs go to `bench/results/`
(git-ignored).

Two things are measured, separately:

- **bitbake's setscene check** ([sstate-check/](sstate-check/)): the
  "Checking sstate mirror object availability" phase at the start of every
  build, which asks the mirror about every sstate object. This is client-side
  time: it is what a developer waits for.
- **the server** ([server/](server/)): what yocache itself sustains for the
  same requests, without bitbake in the way.

## Prerequisites

- The kas test project in [testdata/yocto/](../testdata/yocto/) set up (layers
  checked out under `testdata/yocto/example-project/`), Podman, and the
  `yocache-dev` image (see [AGENTS.md](../AGENTS.md)).
- A yocache server to measure, with a populated data dir. Use a dedicated
  one: the benchmarks add access-log entries, and `stress.sh` with uploads
  enabled writes junk objects.
- `jq`, `sqlite3`, `curl`, `python3` on the host; k6 runs in a container
  (`docker.io/grafana/k6`).
- The target must already be in the cache (run one normal build against the
  server first), or the check measures misses instead of hits.

## bitbake's setscene check: `sstate-check/run.sh`

```sh
YOCACHE_URL=http://localhost:16768 VARIANTS="baseline b c b+c" THREADS=16 RUNS=3 \
  bench/sstate-check/run.sh
```

Each run is a `bitbake -n` (dry run) of `TARGET` in a build dir whose own
SSTATE_DIR stays empty, so every run checks every object against the mirror
(`Local 0` in the summary) and nothing is downloaded. The check itself is
timed inside bitbake by [benchtime.bbclass](sstate-check/benchtime.bbclass),
chained in front of `BB_HASHCHECK_FUNCTION`: `check_s` is the wall time of
that one call. `init_plus_check_s` (from "Initialising tasks..." to the
summary, via [tsrun.py](sstate-check/tsrun.py)) is a cross-check. The
server-side request counts per run come from the server's `/metrics`.

Variants:

| variant    | what runs                                                                 |
|------------|---------------------------------------------------------------------------|
| `baseline` | stock OE-core `sstate_checkhashes`, stock bb.fetch2 Wget                    |
| `b`        | `YOCACHE_SSTATE_FETCHER = "1"`: lean per-object HEAD for the yocache mirror |
| `c`        | `YOCACHE_BATCH_HASHCHECK = "1"`: one `POST /api/v1/sstate/exists` for all      |
| `b+c`      | both                                                                       |
| `sslcache` | baseline with `ssl.create_default_context()` cached ([perfpatch.bbclass](sstate-check/perfpatch.bbclass)) |
| `nocheck`  | baseline with `Wget.checkstatus` stubbed out: no HTTP at all, the floor     |

`sslcache` and `nocheck` are diagnostics, not options: they split the
baseline into what bitbake spends on SSL setup, on its HTTP client, and on
the rest of its per-object work.

## The server: `server/`

First extract the lookups of one check (any `run.sh` run leaves them in the
server's access log):

```sh
bench/server/extract-check-urls.sh <data-dir>/yocache.access.jsonl > bench/server/check-urls.json
```

Replays send them with the identity `machine=bench`, `buildname=bench-replay`,
so they never count towards a real build's statistics.

| script         | measures                                                                 |
|----------------|--------------------------------------------------------------------------|
| `replay.sh`    | one check's lookups, as fast as N closed-model clients allow (`VUS="1 4 16 64"`), like bitbake's thread pool |
| `sustained.sh` | the same lookups cycled for `DURATION` (default 60 s, 64 clients); with `DB=<data-dir>/yocache.db` it proves no hit was lost (hits sent = `fetch_count` recorded) |
| `stress.sh`    | open-model ramp 100 → 1000 req/s, 3000 req/s spike, HEAD/GET of real blobs plus misses; uploads only with `STRESS_UPLOADS=1` |
| `ab.sh`        | runs `replay.sh` + `sustained.sh` against several server binaries in turn, same data and port |
| `limited-proxy.sh` | `start [max-body]` / `stop`: nginx with a small `client_max_body_size` in front of the server, to measure the batched check's chunk adaptation (point `YOCACHE_URL` at it) |
| `make-exists-demo.sh` | writes a self-contained curl script that asks the server about all of one build's sstate objects in one request |

```sh
# A/B two builds of the server (stop whatever listens on the port first):
DATA_DIR=/path/to/data SERVER_ARGS="--hashequiv-addr= --evict lru-sstate --quota 15GiB" \
  bench/server/ab.sh old=/path/to/yocache-old new=/path/to/yocache-new
```

## Quoting numbers

- Quote medians over at least 3 runs, with the `env.txt` facts: client and
  server shared one machine over loopback here, so network latency is absent
  and the numbers are lower bounds for a LAN.
- The check-phase numbers are per target (object count) and per bitbake
  version: the benchmark records both. Re-run on the version a claim is about.
- A changed benchmark invalidates older numbers: record the results again in
  RESULTS.md together with the commit of `bench/` used.
