---
title: Client configuration
description: BitBake variables in meta-yocache that control how your Yocto build uploads to and fetches from the shared sstate and downloads cache.
---

Everything on the build side is a bitbake variable, set in
`local.conf`/`site.conf` (or a kas `local_conf_header`) next to the
`INHERIT += "yocache"` line (or the `yocache/client` fragment) — see [Getting started](../getting-started/) for
the full setup snippet. Only `YOCACHE_URL` is normally needed; the rest are
opt-outs and tuning knobs with working defaults.

<table class="cfg-table">
<thead>
<tr><th>Variable</th><th>What it does</th></tr>
</thead>
<tbody>
<tr>
<td class="cfg-key">

### `YOCACHE_URL`

- default `http://localhost:6768`

</td>
<td>

Where your YoCache server lives. The layer wires bitbake's download and
sstate mirrors to it and enables automatic uploads.

- May be `https://` and include a path, e.g.
  `https://proxy.example.com/cache1` for a server behind a reverse proxy.
- For a proxy that asks for a password, put it in `~/.netrc` rather than in
  this URL, see [Behind a reverse proxy](../reverse-proxy/#authentication).

</td>
</tr>
<tr>
<td class="cfg-key">

### `BB_HASHSERVE`

- default derived from `YOCACHE_URL`

</td>
<td>

The layer points bitbake's hash-equivalence at YoCache automatically:

- Yocto ≥ Scarthgap: `ws://<host>/hashequiv` (`wss://` for an `https://`
  `YOCACHE_URL`, keeping its path, e.g.
  `wss://proxy.example.com/cache1/hashequiv`).
- Older releases, whose bitbake has no `ws://` client: the raw-TCP listener
  (`<host>:${YOCACHE_HASHEQUIV_TCP_PORT}`).

Set it yourself in `local.conf`/`site.conf` to override, e.g. to use a
different hash-equivalence server than your YoCache server.

The derived URL never carries a password: when the proxy asks for one, the
layer sends it, and `YOCACHE_CA_BUNDLE`/`YOCACHE_CLIENT_CERT`, along with
bitbake's connection.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_HASHEQUIV_TCP_PORT`

- default `6767`

</td>
<td>

External TCP port of the server's raw-TCP hash-equivalence listener, used
only when the derived `BB_HASHSERVE` falls back to TCP (pre-scarthgap bitbake
has no `ws://` client).

Set this when a port-remapping proxy sits between the build and the server:
it can't be worked out from `YOCACHE_URL`, since the TCP listener runs on
a port separate from the HTTP one `YOCACHE_URL` names.

On scarthgap and newer the WebSocket URL already carries the port from
`YOCACHE_URL`, so this variable has no effect.

</td>
</tr>
<tr>
<td class="cfg-key">

### `SSTATE_HASHEQUIV_REPORT_TASKDATA`

- default `"0"` (bitbake's own default)

</td>
<td>

A bitbake/OE-core variable, not one yocache defines — but YoCache now stores
and returns what it carries.

Set to `"1"` to have each hash-equivalence report include `PN`, `PV`, `PR`,
the task name, and a full per-file content-hash manifest
(`outhash_siginfo`), which YoCache keeps alongside the taskhash/unihash and
serves back from `get-outhash`.

Off by default: the manifest can be large (bitbake writes one entry per file
in the task's output tree) and OE-core's own docs flag it as potentially
sensitive on a shared server.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_SKIP_FETCH_TYPES`

- default *(empty)*

</td>
<td>

Artifact types **not** to fetch from the cache: `sstate`, `downloads`, or
`all`. With `all` the build never reads from YoCache but still uploads — a
populate-only mode.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_SKIP_UPLOAD_TYPES`

- default *(empty)*

</td>
<td>

Artifact types **not** to upload: `sstate`, `downloads`, or `all`. With
`all` the build only consumes the cache, never feeds it.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_BLOCK_RECIPES`

- default *(empty)*

</td>
<td>

Space-separated recipe names never uploaded from this build — the
client-side counterpart of the server's `--block-recipe`.

Propagates downstream: a recipe that transitively `DEPENDS` on a blocked
recipe is skipped too (logged as `depends on blocked recipe(s): ...`), since
its own sstate can inherit a blocked recipe's non-determinism even when its
taskhash doesn't show it.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_UPLOAD_THREADS`

- default `4`

</td>
<td>

How many artifacts are uploaded in parallel.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_BATCH_HASHCHECK`

- default `"1"`

</td>
<td>

Asks YoCache which of the build's sstate objects it has in a few batched
requests, instead of bitbake's one HEAD per object at the start of every
build ("Checking sstate mirror object availability"): for ~9000 objects that
check drops from ~50 s to ~0.1 s.

- Objects YoCache lacks are still checked locally and against your other
  `SSTATE_MIRRORS`.
- If the batched request fails, or the server is too old to answer it, the
  build falls back to the normal per-object check.

`"0"` turns it off.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_BATCH_CHUNK`

- default `4000`

</td>
<td>

Object names per batched request to start with (`YOCACHE_BATCH_HASHCHECK`).
Smaller requests are sent automatically when a proxy refuses the size (413),
so this rarely needs setting.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_CA_BUNDLE`

- default *(empty)*

</td>
<td>

CA certificate(s) to trust for an `https://` `YOCACHE_URL`: a PEM file, or a
directory of hashed certificates.

Added to the system store (or to `SSL_CERT_FILE`/`SSL_CERT_DIR`, also
honored), not used instead of it. Covers the layer's own requests, bitbake's
downloads (passed to wget) and hash equivalence.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_CLIENT_CERT`

- default *(empty)*

</td>
<td>

Client certificate (PEM) for a proxy that requires one (mTLS). Sent by the
layer's own requests, wget, and hash equivalence, only to a server that asks
for it.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_CLIENT_KEY`

- default *(empty)*

</td>
<td>

The private key for `YOCACHE_CLIENT_CERT`, if it isn't in the same PEM file.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_SSTATE_FETCHER`

- default off, but on in two setups (see description)

</td>
<td>

**Experimental.** Has YoCache's sstate objects checked by the layer's own
code instead of bitbake's: about 4–5× faster (connections are reused and no
TLS handshake is made per object), but still one request per object. Set to
`"1"` to turn it on, `"0"` to turn it off.

It is on by default in two setups that bitbake's own check cannot handle:

- `YOCACHE_URL` contains a password.
- `YOCACHE_URL` is `https://`, and `YOCACHE_CA_BUNDLE` or
  `YOCACHE_CLIENT_CERT` is set.

bitbake's check can't use any of these, so it would find nothing on the
server, and the build would rebuild every task instead of fetching its
sstate.

</td>
</tr>
<tr>
<td class="cfg-key">

### `YOCACHE_UPLOAD_LOG_LEVEL`

- default `quiet`

</td>
<td>

- `quiet` only logs upload failures/conflicts.
- `verbose` also logs a NOTE for every successful PUT and every skip (server
  already has it) — one line per artifact, handy for devel but noisy on
  routine builds.

</td>
</tr>
</tbody>
</table>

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
