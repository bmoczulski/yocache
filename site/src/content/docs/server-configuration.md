---
title: Server configuration
description: Command-line flags for the YoCache sstate and downloads cache server — storage quota, eviction policy, hash-equivalence ports, and more.
---

The server needs no configuration file — everything is a command-line flag,
and every flag has a sensible default:

```sh
./yocache --addr :6768 --quota 500GiB --evict lru
```

Every flag can also be set via a `YOCACHE_<FLAG>` environment variable
instead — handy for Docker and systemd, where env vars are the natural way
to configure a container or unit. A CLI flag always wins over its env var,
which wins over the compiled-in default.

<table class="cfg-table">
<thead>
<tr><th>Flag</th><th>What it does</th></tr>
</thead>
<tbody>
<tr>
<td class="cfg-key">

### `--addr`

- env `YOCACHE_ADDR`
- default `:6768`

</td>
<td>

Address the HTTP server listens on.

</td>
</tr>
<tr>
<td class="cfg-key">

### `--hashequiv-addr`

- env `YOCACHE_HASHEQUIV_ADDR`
- default `:6767`

</td>
<td>

Address of a second, dedicated raw-TCP hash-equivalence listener, for
pre-Scarthgap bitbake (Dunfell and earlier), whose hash-equivalence client
has no `ws://` support.

On by default; set to `off`, `no` or `""` to disable it.

</td>
</tr>
<tr>
<td class="cfg-key">

### `--readonly-addr`

- env `YOCACHE_READONLY_ADDR`
- default `:6769`

</td>
<td>

Address of a second HTTP listener that serves everything `--addr` does but
refuses every write: uploads and hash-equivalence reports. See [Read-only
listeners](#read-only-listeners).

On by default; set to `off`, `no` or `""` to disable it.

</td>
</tr>
<tr>
<td class="cfg-key">

### `--readonly-hashequiv-addr`

- env `YOCACHE_READONLY_HASHEQUIV_ADDR`
- default `:6766`

</td>
<td>

The read-only counterpart of `--hashequiv-addr`, for pre-Scarthgap bitbake.

On by default (off with `--hash-equivalence off`); set to `off`, `no` or
`""` to disable it.

</td>
</tr>
<tr>
<td class="cfg-key">

### `--hash-equivalence`

- env `YOCACHE_HASH_EQUIVALENCE`
- default `on`

</td>
<td>

- `on`: serve hash equivalence, but only hand out a unihash whose sstate
  archive this server stores, and delete entries whose archive is gone at
  startup. That stops builds from being sent after archives that aren't
  there, which costs a recheck of everything downstream and a rebuild
  anyway.
- `off`: no hash-equivalence listeners at all (neither the WebSocket
  endpoint nor `--hashequiv-addr`). Set `BB_HASHSERVE` on the clients
  yourself, since the layer points it at this server by default.
- `only`: hash equivalence without the archive check, for sstate kept
  somewhere else (a shared `SSTATE_DIR`, another mirror). Every sstate and
  downloads request gets a 404, so set `YOCACHE_SKIP_UPLOAD_TYPES = "all"`
  on the clients to stop them uploading.

</td>
</tr>
<tr>
<td class="cfg-key">

### `--data-dir`

- env `YOCACHE_DATA_DIR`
- default `var`

</td>
<td>

Root directory for all persistent state:

- the operational database (`yocache.db`)
- the blob stores (`downloads/`, `sstate/`)
- the audit logs (`yocache.ledger.jsonl`, `yocache.access.jsonl`)

</td>
</tr>
<tr>
<td class="cfg-key">

### `--quota`

- env `YOCACHE_QUOTA`
- default `0` (unlimited)

</td>
<td>

Total storage cap for all cached artifacts, e.g. `500GiB`. When full,
[eviction](../eviction-policies/) frees space on demand.

</td>
</tr>
<tr>
<td class="cfg-key">

### `--evict`

- env `YOCACHE_EVICT`
- default *(none)*

</td>
<td>

What to evict when the quota is reached:

- `lru`: the least-recently-used artifacts.
- `weighted-lru-sstate`: sstate only; also considers its size and how long it
  takes to rebuild.
- `max-age:180d`: only what has been unused for that long.
- `max-size:50GiB` or `max-size:50%`: only while one kind of artifact takes up
  more than that.

Add `-sstate` or `-downloads` to `lru`, `max-age` or `max-size` to evict only
that kind, e.g. `lru-sstate` or `max-age-downloads:180d`. `max-size` requires
it.

Repeat the flag, or comma-separate the env var, to chain policies: the next
one runs only if the ones before it didn't free enough. The server refuses to
start if a policy can't work in that order, or if there is no `--quota`. See
[Eviction policies](../eviction-policies/) for the details and recommended
combinations.

</td>
</tr>
<tr>
<td class="cfg-key">

### `--block-recipe`

- env `YOCACHE_BLOCK_RECIPE`
- default *(none)*

</td>
<td>

Recipe name whose artifacts the cache should refuse to store or serve — an
escape hatch for a recipe known to produce broken sstate. Never affects
source downloads.

Repeat the flag (or comma-separate the env var) to block more.

</td>
</tr>
<tr>
<td class="cfg-key">

### `--trusted-proxy`

- env `YOCACHE_TRUSTED_PROXY`
- default *(none)*

</td>
<td>

Address or CIDR of a reverse proxy in front of YoCache, e.g. `10.0.0.5` or
`10.0.0.0/24`. For requests from it, the client address in YoCache's log
lines is taken from its `X-Forwarded-For` header rather than being the
proxy's own address. See [Behind a reverse
proxy](../reverse-proxy/#client-addresses-in-logs).

Repeat the flag (or comma-separate the env var) for more. Only list your own
proxies: the header is otherwise ignored, because any client can send it.

</td>
</tr>
<tr>
<td class="cfg-key">

### `--build-stats-ttl`

- env `YOCACHE_BUILD_STATS_TTL`
- default `30d`

</td>
<td>

How long to retain per-build download statistics: `30d`, `4w`, `720h`, or an
ISO 8601 duration like `P30D`.

</td>
</tr>
<tr>
<td class="cfg-key">

### `--metrics`

- env `YOCACHE_METRICS`
- default `true`

</td>
<td>

Serve [Prometheus metrics](../metrics/) at `GET /metrics`. Set to `false` to
turn the endpoint off.

</td>
</tr>
</tbody>
</table>

Both logs are plain JSONL — one JSON object per line — so they're easy to
inspect with `jq` or load into any analytics tool.

## Read-only listeners

The read-only ports let you hand the cache to builds that must never change
it (developer machines, untrusted CI) with a server-side guarantee instead
of a client setting someone can forget. Give those builds the read-only
port and leave the writable one to the machines that feed the cache; use a
firewall or a reverse proxy to keep the two groups apart.

On `--readonly-addr`:

- `GET` and `HEAD` work as usual: sstate, downloads, stats, metrics, the
  dashboard.
- `POST /api/v1/sstate/exists` works too, since it only reads.
- Any other request (uploads, other `POST`s) gets `405 Method Not Allowed`.

Hash equivalence on both read-only ports (the `/hashequiv` WebSocket on
`--readonly-addr`, and `--readonly-hashequiv-addr`) behaves as bitbake's own
hash-equivalence server does when started read-only:

- Lookups work as usual.
- A `report` stores nothing. The answer is the unihash of an earlier task
  with the same output, if this server knows one, or else the build's own
  unihash. Builds still benefit from equivalences the cache already has, and
  log no warning.
- A `report-equiv` closes the connection without an answer. bitbake
  reconnects, retries a few times, and logs a warning, but the build goes
  on. It only sends one when a hash changes mid-build for a task already
  restored from sstate, so this is rare.

Builds pointed at a read-only port should set
`YOCACHE_SKIP_UPLOAD_TYPES = "all"` (see
[Client configuration](../client-configuration/#common-setups)); otherwise
each upload they try fails with a `405` and a note in the build log.

## Health and stats endpoints

`GET /healthz` answers as soon as the server is up, and `GET /api/stats`
returns a JSON summary of what's in the cache — file counts and sizes for
downloads and sstate. Handy for scripting and for confirming the cache is
actually filling up. With a `--quota` it also has `quota_bytes`, and with a
`max-size-downloads` or `max-size-sstate` policy `downloads_max_bytes` or
`sstate_max_bytes`: the limits those sizes count against, in bytes, each
left out when it isn't set.

`POST /api/v1/sstate/exists` takes `{"paths": [...]}` (sstate object names,
as under `/sstate/`; optionally `machine` and `buildname`) and answers
`{"exists": [true, false, ...]}` in the same order. It is the batched check
behind the layer's `YOCACHE_BATCH_HASHCHECK`, and each name is
recorded as a HEAD request would be. At most 65536 names per request; the
limit is in every answer's `X-Yocache-Batch-Max-Paths` header, and a larger
request gets `413`.

### Hash-equivalence request statistics

The hash-equivalence protocol supports BitBake's `get-stats` command on both
the `/hashequiv` WebSocket endpoint and the raw-TCP listener. Sending
`{"get-stats": null}` after the protocol handshake returns a `requests` object
with `num`, `total_time`, `max_time`, `average`, and `stdev` fields. Timing
values are in seconds; `stdev` is the sample standard deviation (zero with
fewer than two samples).

These statistics aggregate completed hash-equivalence requests across all
connections and both transports, including individual stream messages and
their `END` markers. Idle time waiting for requests is excluded, and so is
time spent sending a command's reply (stream lines include it, as in BitBake).
The response does not include the current `get-stats` request, which is
counted once it finishes. Statistics are held in memory and start from zero on
server restart; they are separate from the persistent cache inventory at
`/api/stats`. The `reset-stats` command is not supported. The
[web dashboard](#web-dashboard) shows them too, asking `/hashequiv` itself.

## Prometheus metrics

`GET /metrics` serves Prometheus metrics for Grafana and alerting; see
[Metrics and Grafana](../metrics/) for what's exposed, a scrape config and a
ready-made dashboard.

## Web dashboard

Point a browser at the server (e.g. `http://yourcache.local:6768/`) to
see a live dashboard of the same data, plus a ring chart of the blob
stores and the [hash-equivalence request
statistics](#hash-equivalence-request-statistics). Downloads fill the ring
clockwise from the top and sstate the other way round; with a `--quota`
the whole ring is the quota and the grey part at the bottom is what's
free. A `max-size-downloads` or `max-size-sstate` limit shows as a thin arc
outside the ring, in that kind's colour, over the part it may keep, with a
mark where it ends; where the two arcs overlap, either kind may use the
space. It's a Svelte SPA compiled
into the server binary and available under the `/ui/` path — no separate web
host needed.

![The YoCache dashboard: a ring chart of how the stored bytes split between downloads and sstate with their totals (files and recipes), and a hash-equivalence panel with stored unihashes, request count and average latency.](../../assets/dashboard.png)

The dashboard uses only relative URLs, so it also works behind a reverse
proxy that strips a path prefix — e.g. several instances at
`https://proxy/cache1/`, `https://proxy/cache2/` via Traefik's `stripPrefix`.
Link to the prefix with its trailing slash (`/cache1/`): from a bare
`/cache1` the browser resolves the relative redirect to `/ui/`, outside the
prefix. See [Behind a reverse proxy](../reverse-proxy/) for a complete proxy
setup, HTTPS included.

For the build-side knobs, see
[Client configuration](../client-configuration/).
