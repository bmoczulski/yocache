---
title: FAQ
description: Answers on Yocto release compatibility, sstate and downloads storage, hash equivalence, and how YoCache's cache eviction and quotas work.
---

## Which Yocto releases does it work with?

The `meta-yocache` layer declares compatibility with every release from
**dunfell** through **garburn** (dunfell, gatesgarth, hardknott, honister,
kirkstone, langdale, mickledore, nanbield, scarthgap, styhead, walnascar,
whinlatter, wrynose, blacksail, and garburn, still in development on OE-core
master). Dunfell, kirkstone, scarthgap, wrynose and
garburn are build-tested end-to-end; the releases in between share the same
code paths as one of those, so they're covered too. The hash-equivalence integration is
enabled automatically and works on every supported release: bitbake's
WebSocket transport requires **scarthgap or newer**
(`ws://yourcache.local:6768/hashequiv`), and older releases — whose
hash-equivalence client has no `ws://` support — use the server's raw-TCP
listener instead (`yourcache.local:6767`, on by default; change the port
with
[`YOCACHE_HASHEQUIV_TCP_PORT`](../client-configuration/#yocache_hashequiv_tcp_port)
when a proxy remaps it). See
[Client configuration](../client-configuration/) if you need to override
`BB_HASHSERVE` yourself.

## Can a cache problem break my build?

No — that's a design rule, not an accident. A cache miss means bitbake falls
back to upstream sources and local building, exactly as without YoCache. And
if the server is unreachable or an upload fails, the build carries on and you
get at most a warning. YoCache only ever makes builds faster, never redder.

## What happens when the disk fills up?

Give the server a `--quota` (say, `500GiB`) and an eviction policy
(`--evict lru`), and it frees space on demand by dropping the artifacts
nobody has touched for the longest time. The cache stays within budget
without anyone cleaning it manually.

To keep source downloads and evict only sstate, use `--evict lru-sstate` or
`--evict weighted-lru-sstate` instead. See [Eviction
policies](../eviction-policies/) for all the options and how to combine them.

## One recipe produces broken sstate — do I have to flush the whole cache?

No. Start the server with `--block-recipe <name>` and the cache refuses to
store or serve that recipe's sstate while everything else keeps flowing.
Repeat the flag for multiple recipes.

## Is it safe to point many machines at one server?

Yes — that's the intended setup. Uploads are written atomically, so a reader
never sees a half-uploaded artifact, and concurrent uploads of the same
artifact resolve cleanly.

## Does it work with signed sstate?

Yes, with bitbake's own GPG signing and nothing to configure on the YoCache
side: signatures are uploaded, stored and evicted together with their
archives, and verifying builds check them as usual. Let only the signing
build write to the cache and give everyone else the read-only port; see
[Signed sstate](../signed-sstate/).

## Can I require a password or a client certificate?

Yes, with a reverse proxy in front of YoCache: the server itself checks
neither. The layer does the client side for every request a build makes,
hash equivalence included: a password from `~/.netrc` (or `YOCACHE_URL`), a
private CA, and a client certificate for mTLS. To let everyone read but only
some builds write, have the proxy send the others to the read-only port. The
one exception is raw-TCP hash equivalence on releases before Scarthgap, which
can't authenticate. See [Behind a reverse
proxy](../reverse-proxy/#authentication).

## Do I need a database or other services?

No. The server is one static binary; its operational state lives in a single
SQLite file it manages itself. There is nothing else to install, and moving
the cache to another machine is a matter of copying a directory.
