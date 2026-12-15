---
title: Client configuration
description: BitBake variables in meta-yocache that control how your Yocto build uploads to and fetches from the shared sstate and downloads cache.
---

Everything on the build side is a bitbake variable, set in
`local.conf`/`site.conf` (or a kas `local_conf_header`) next to the
`INHERIT += "yocache"` line (or the `yocache/client` fragment) — see [Getting started](../getting-started/) for
the full setup snippet. Only `YOCACHE_URL` is normally needed; the rest are
opt-outs and tuning knobs with working defaults.

| Variable | Default | What it does |
| --- | --- | --- |
| `YOCACHE_URL` | `http://localhost:6768` | Where your YoCache server lives. The layer wires bitbake's download and sstate mirrors to it and enables automatic uploads. May be `https://` and include a path, e.g. `https://proxy.example.com/cache1` for a server behind a reverse proxy. For a proxy that asks for a password, put it in `~/.netrc` rather than in this URL, see [Behind a reverse proxy](../reverse-proxy/#authentication). |
| `BB_HASHSERVE` | derived from `YOCACHE_URL` | The layer points bitbake's hash-equivalence at YoCache automatically: `ws://<host>/hashequiv` on Yocto ≥ Scarthgap (`wss://` for an `https://` `YOCACHE_URL`, keeping its path, e.g. `wss://proxy.example.com/cache1/hashequiv`), or the raw-TCP listener (`<host>:6767`) on older releases whose bitbake has no `ws://` client. Set it yourself in `local.conf`/`site.conf` to override (e.g. to use a different hash-equivalence server than your YoCache server). The derived URL never carries a password: when the proxy asks for one, the layer sends it, and `YOCACHE_CA_BUNDLE`/`YOCACHE_CLIENT_CERT`, along with bitbake's connection. |
| `SSTATE_HASHEQUIV_REPORT_TASKDATA` | `"0"` (bitbake's own default) | A bitbake/OE-core variable, not one yocache defines — but YoCache now stores and returns what it carries. Set to `"1"` in `local.conf`/`site.conf` to have each hash-equivalence report include `PN`, `PV`, `PR`, the task name, and a full per-file content-hash manifest (`outhash_siginfo`), which YoCache keeps alongside the taskhash/unihash and serves back from `get-outhash`. Off by default: the manifest can be large (bitbake writes one entry per file in the task's output tree) and OE-core's own docs flag it as potentially sensitive on a shared server. |
| `YOCACHE_SKIP_FETCH_TYPES` | *(empty)* | Artifact types **not** to fetch from the cache: `sstate`, `downloads`, or `all`. With `all` the build never reads from YoCache but still uploads — a populate-only mode. |
| `YOCACHE_SKIP_UPLOAD_TYPES` | *(empty)* | Artifact types **not** to upload: `sstate`, `downloads`, or `all`. With `all` the build only consumes the cache, never feeds it. |
| `YOCACHE_BLOCK_RECIPES` | *(empty)* | Space-separated recipe names never uploaded from this build — the client-side counterpart of the server's `--block-recipe`. Propagates downstream: a recipe that transitively `DEPENDS` on a blocked recipe is skipped too (logged as `depends on blocked recipe(s): ...`), since its own sstate can inherit a blocked recipe's non-determinism even when its taskhash doesn't show it. |
| `YOCACHE_UPLOAD_THREADS` | `4` | How many artifacts are uploaded in parallel. |
| `YOCACHE_BATCH_HASHCHECK` | `"1"` | Asks YoCache which of the build's sstate objects it has in a few batched requests, instead of bitbake's one HEAD per object at the start of every build ("Checking sstate mirror object availability"): for ~9000 objects that check drops from ~50 s to ~0.1 s. Objects YoCache lacks are still checked locally and against your other `SSTATE_MIRRORS`; if the batched request fails, or the server is too old to answer it, the build falls back to the normal per-object check. `"0"` turns it off. |
| `YOCACHE_BATCH_CHUNK` | `4000` | Object names per batched request to start with (`YOCACHE_BATCH_HASHCHECK`). Smaller requests are sent automatically when a proxy refuses the size (413), so this rarely needs setting. |
| `YOCACHE_CA_BUNDLE` | *(empty)* | CA certificate(s) to trust for an `https://` `YOCACHE_URL`: a PEM file, or a directory of hashed certificates. Added to the system store (or to `SSL_CERT_FILE`/`SSL_CERT_DIR`, also honored), not used instead of it. Covers the layer's own requests, bitbake's downloads (passed to wget) and hash equivalence. |
| `YOCACHE_CLIENT_CERT` | *(empty)* | Client certificate (PEM) for a proxy that requires one (mTLS). Sent by the layer's own requests, wget, and hash equivalence, only to a server that asks for it. |
| `YOCACHE_CLIENT_KEY` | *(empty)* | The private key for `YOCACHE_CLIENT_CERT`, if it isn't in the same PEM file. |
| `YOCACHE_SSTATE_FETCHER` | `"0"`, or `"1"` (see right) | **Experimental.** `"1"` makes bitbake's per-object sstate check against YoCache cheaper (persistent connections, no SSL setup per object): about 4–5× faster, still one request per object. On by default when `YOCACHE_URL` contains a password, or is `https://` with `YOCACHE_CA_BUNDLE` or `YOCACHE_CLIENT_CERT` set: bitbake's own check can't use those, and every sstate object would then be rebuilt instead of fetched. |
| `YOCACHE_UPLOAD_LOG_LEVEL` | `quiet` | `quiet` only logs upload failures/conflicts; `verbose` also logs a NOTE for every successful PUT and every skip (server already has it) — one line per artifact, handy for devel but noisy on routine builds. |

## Common setups

**A CI node that warms the cache but must not depend on it:**

```
YOCACHE_SKIP_FETCH_TYPES = "all"
```

**A developer machine that consumes the cache without contributing** (say,
on a slow uplink):

```
YOCACHE_SKIP_UPLOAD_TYPES = "all"
```

**A machine the server must not take writes from**, through the server's
[read-only port](../server-configuration/#read-only-listeners):

```
YOCACHE_URL = "http://yourcache.local:6769"
YOCACHE_SKIP_UPLOAD_TYPES = "all"
```

The server refuses uploads and stores no hash-equivalence reports from this
port, whatever the client sets; `YOCACHE_SKIP_UPLOAD_TYPES` only keeps the
build from trying.

For the server-side flags, see
[Server configuration](../server-configuration/).
