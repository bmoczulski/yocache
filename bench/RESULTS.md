# Benchmark results

Curated, quotable numbers. Each section names the commands that produced it
(see [README.md](README.md)); raw per-run data stayed in
`bench/results/<run>/` on the machine that ran it.

## 2026-11-27: setscene check and server hit path (baseline for NFRs)

### Environment

| | |
|---|---|
| Host | AMD Ryzen AI 7 PRO 350 (16 cores), 54 GiB RAM, Linux 6.17, ext4; client and server on one machine, loopback |
| Build | Yocto 6.0 "Wrynose": bitbake `yocto-6.0-4-g0415a0065`, OE-core `080e184ad9`; kas image 5.2; `core-image-minimal`, `qemux86-64`, distro `poky` |
| Check size | 2045 setscene tasks: 2041 found on the mirror, 4 missed |
| Data | yocache data dir with 1204 downloads (10.1 GB) and ~7800 sstate objects (~5.6 GB), 15 GiB quota, `--evict lru-sstate` |
| Servers | **old** = commit `c6c2085`; **new** = `c6c2085` + background hit bookkeeping (`cmd/yocache/access_recorder.go`) + `POST /api/sstate/exists`, uncommitted at the time |
| bench/ | uncommitted at the time (first version of these scripts) |

Medians of 3 runs unless stated; bitbake numbers measured against the
**new** server.

### bitbake's setscene check, 16 threads (BB_NUMBER_THREADS default here)

`VARIANTS="baseline b c b+c sslcache nocheck" RUNS=3 THREADS=16 bench/sstate-check/run.sh`

| variant | check (median) | min – max | vs baseline | requests to server |
|---|---:|---:|---:|---|
| baseline: stock `sstate_checkhashes` + Wget | **7.125 s** | 6.917 – 7.832 s | | 2049 HEAD |
| b: `YOCACHE_SSTATE_FETCHER` (lean per-object HEAD) | **1.862 s** | 1.837 – 2.183 s | −74 % | 2045 HEAD |
| c: `YOCACHE_BATCH_HASHCHECK` (one batched request) | **0.055 s** | 0.054 – 0.057 s | −99.2 % | 1 POST + 8 HEAD |
| b + c | **0.037 s** | 0.034 – 0.038 s | −99.5 % | 1 POST + 4 HEAD |
| diagnostic: baseline, SSL context cached | 4.623 s | 4.551 – 4.674 s | −35 % | 2049 HEAD |
| diagnostic: baseline, no HTTP at all | 1.426 s | 1.420 – 1.546 s | −80 % | none |

Every variant reported the same `Sstate summary` (Wanted 2045 Local 0
Mirrors 2041 Missed 4), except `nocheck`, which stubs the check to "found".
Per object, stock bitbake spends ~3.5 ms: ~1.2 ms creating an SSL context
(`ssl.create_default_context()`, rebuilt per check even for http://), ~1.6 ms
in the rest of its urllib request path, ~0.7 ms in fetcher setup (the
`nocheck` floor); the server's share is ~0.1 ms.

Real (non-dry) `core-image-minimal` builds from empty build dirs with b and
with c each matched the baseline exactly: 3835 tasks attempted, 3821 not
rerun, all succeeded, same sstate and yocache summaries.

### Thread scaling (2 runs each)

`VARIANTS="baseline b" RUNS=2 THREADS="1 4 16 64" bench/sstate-check/run.sh`

| BB_NUMBER_THREADS | baseline | b |
|---:|---:|---:|
| 1 | 12.026 s | 1.502 s |
| 4 | 6.950 s | 1.764 s |
| 16 | 7.438 s | 1.947 s |
| 64 | 7.659 s | 2.034 s |

Stock bitbake stops scaling at 4 threads; b is fastest single-threaded, since
what remains of it is Python work serialised by the GIL.

### Server: one check's lookups replayed (k6, 2045 HEADs per replay)

`DATA_DIR=… SERVER_ARGS="--hashequiv-addr= --evict lru-sstate --quota 15GiB" VUS="1 4 16 64" RUNS=3 bench/server/ab.sh old=… new=…`

| clients | old req/s | old p99 | new req/s | new p99 |
|---:|---:|---:|---:|---:|
| 1 | 2 974 | 0.860 ms | 8 623 | 0.192 ms |
| 4 | 2 592 | 10.366 ms | 23 201 | 0.392 ms |
| 16 | 3 003 | 56.756 ms | 38 143 | 1.093 ms |
| 64 | 3 100 | 182.723 ms | 43 242 | 6.576 ms |

Old: throughput flat at ~3 000/s whatever the concurrency (every hit made two
SQLite write transactions in the request; SQLite has one writer). New:
throughput grows with concurrency, 12.7× at 16 clients.

### Server: sustained hit load, no-loss check (k6, 64 clients, 60 s)

`… AB_STEPS=sustained SUSTAINED_VUS=64 DURATION=60s bench/server/ab.sh old=… new=…`

| server | req/s | p99 | failed | hits sent → recorded (`fetch_count`) |
|---|---:|---:|---:|---|
| old | 4 272 | 182.091 ms | 0 | 256 325 → 256 325 |
| new | 71 412 | 3.945 ms | 0 | 4 276 416 → 4 276 416 (lost 0) |

Single runs. "Recorded" is read from the database after a flush, proving the
background bookkeeping loses nothing at this rate.

### Production-size check: `bitbake -n world` (8 672 objects)

`TARGET=world VARIANTS="baseline b c" RUNS=3 THREADS=16 bench/sstate-check/run.sh`

Server: **new** as above; the two chunked-c rows used its next build, which
also answers oversized batches with 413 and advertises its limit
(`X-Yocache-Batch-Max-Paths: 65536`) — uncommitted at the time.

oe-core + meta-poky world: 8672 setscene tasks, of which 1759 were on the
mirror and 6913 missed (never built against this cache). Real production
builds checked by the team want ~3 000 and ~9 000 objects.

| variant | check (median) | min – max | vs baseline | requests to server |
|---|---:|---:|---:|---|
| baseline | **51.463 s** | 49.602 – 52.459 s | | 15 585 HEAD (2 per miss) |
| b | **10.927 s** | 10.493 – 10.962 s | −79 % | 8 672 HEAD |
| c, chunked (4000 paths/request) | **0.110 s** | 0.109 – 0.111 s | −99.8 % | 3 POST, 0 HEAD |
| c, chunked, behind nginx with `client_max_body_size 256k` | **0.115 s** | 0.108 – 0.132 s | −99.8 % | 9 POST + 2 refused (413) per run, 0 HEAD |

Behind the limited proxy ([limited-proxy.sh](server/limited-proxy.sh) `start
256k`; `YOCACHE_URL` pointing at it), each check started at 4000 paths, got
413 at 4000 and 2000, settled at 1000 and finished without falling back to
per-object checks; the adaptation costs ~5 ms. An earlier c, which handed the
objects yocache reported missing back to the stock function (which then asked
yocache again, per object), took 44.9 s here: the reason c now switches
yocache's mirror off for the next function.

c on `core-image-minimal` after that change: **0.025 s** median (0.023 –
0.026 s, 3 runs, 0 HEAD), down from 0.055 s (its 4 misses no longer go out as
HEADs).

The single batched request, by hand: [make-exists-demo.sh](server/make-exists-demo.sh)
writes a self-contained curl script for a build's lookups; for the world
check, 8672 paths in one 1.36 MB request answered in 41–56 ms.

### Not yet measured

- A real network between client and server (loopback here).
- `stress.sh` (open-model ramp and spike) with these scripts; an earlier ad-hoc
  run against the old server is not comparable.
