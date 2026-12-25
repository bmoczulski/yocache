---
title: Eviction policies
description: Choose what the YoCache sstate and downloads cache drops when its quota is full — LRU, cost-weighted, by age or by size — and combine policies into a chain.
---

A cache with a [`--quota`](../server-configuration/#--quota) needs a rule for
what to drop when it's full. That's what
[`--evict`](../server-configuration/#--evict) sets:

```sh
./yocache --quota 500GiB --evict lru-sstate
```

Nothing is evicted while there is room. Only when an upload doesn't fit in
the quota does the server evict, and only as much as that upload needs.
Without `--evict`, uploads are refused once the quota is reached. The
server refuses to start with `--evict` but no `--quota`, as nothing would
ever be evicted.

## Which one should I use?

| You want to | Use |
| --- | --- |
| keep every download, evict only sstate | `weighted-lru-sstate` |
| the same, but evict downloads rather than refuse uploads when no sstate is left | `weighted-lru-sstate,lru` |
| keep downloads from squeezing out sstate | `max-size-downloads:50%,weighted-lru-sstate` |
| drop downloads nobody uses any more first | `max-age-downloads:180d,max-size-downloads:50%,weighted-lru-sstate` |
| treat everything alike | `lru` |

These are values for the `YOCACHE_EVICT` environment variable. On the command
line, repeat the flag instead:

```sh
./yocache --quota 500GiB --evict max-size-downloads:50% --evict weighted-lru-sstate
```

## All policies

Where it makes sense, a policy can be limited to one kind of artifact with
`-sstate` or `-downloads`:

| Policy | sstate only | Downloads only | Evicts |
| --- | --- | --- | --- |
| `lru` | `lru-sstate` | `lru-downloads` | what has been unused longest |
| | `weighted-lru-sstate` | | what has been unused long, is big, and is quick to rebuild |
| `max-age:180d` | `max-age-sstate:180d` | `max-age-downloads:180d` | only what has been unused for that long |
| | `max-size-sstate:50%` | `max-size-downloads:50%` | only while that kind takes up more than the limit |

"Unused" means that no build has requested the artifact. A download can look
unused while builds still depend on it, because they get everything from
sstate or already have the file in their own `DL_DIR`.

### `lru`

Evicts the least-recently-used artifacts first, until the upload fits.

### `weighted-lru-sstate`

Like `lru-sstate`, but weighs how long an object has been unused against its
size and what it costs to rebuild:

> idle time × size ÷ rebuild time

The highest value goes first, so large objects that are quick to rebuild go
before small ones that took an hour. Since idle time keeps growing, nothing
is kept forever.

The layer reports the rebuild time for each object. For objects from older
layers it is estimated from the time the build spent on the whole recipe.

There is no such policy for downloads: the time to fetch a file again depends
mostly on its size, so the result would be close to `lru-downloads`.

### `max-age`

Evicts only artifacts that have been unused for the given time, longest
unused first. Old artifacts stay as long as there is room.

The time can be written as:

- days, weeks, or hours and smaller units: `180d`, `26w`, `720h`, `1w2d`. Here
  `m` means minutes.
- an [ISO 8601 duration](https://en.wikipedia.org/wiki/ISO_8601#Durations):
  `P180D`, `P26W`, `PT720H`. Months and years are calendar units: `P6M` goes
  back to the same day six months ago. Use a dot as the decimal sign.

### `max-size`

Evicts the least-recently-used artifacts of one kind, but only while that
kind takes up more than the limit. The limit is a size, like `50GiB`, or a
share of `--quota`, like `50%`. It can't be larger than the quota.

It is not a separate quota: while the cache has room, either kind can grow
past its limit. The space is taken back once it's needed. To limit the cache
as a whole, use `--quota`.

A limit for one kind doesn't restrict the other. With
`max-size-downloads:30%`, sstate can still take more than 70% if downloads
take less than 30%.

You can also limit both. The limits are applied separately, so together they
can add up to more than the quota, or more than 100%. The overlap is space
that either kind can use:

> `max-size-downloads:70%,max-size-sstate:60%,lru`

Here downloads can keep up to 70% and sstate up to 60%, depending on what your
builds use. End such a chain with a policy without a limit, like `lru`. The
quota can be full while both kinds are within their limits, and without `lru`
new uploads would then be refused.

The two limits can't add up to less than the quota, as the rest of it would
be of no use. The server refuses to start in that case.

## Chaining policies

Policies run in the order you list them. The first one frees as much of the
missing space as it can; the next one runs only if that wasn't enough. So put
the policies with a limit (`max-age`, `max-size`) first, and the ones that go
on until nothing is left (`lru`, `weighted-lru-sstate`) last.

For example, `max-age-downloads:180d,max-size-downloads:50%,weighted-lru-sstate`
evicts, in this order:

1. downloads unused for 180 days
2. the least-recently-used downloads, while downloads take up more than half
   of the quota
3. sstate, by weight

The order matters, and the server refuses to start if a policy can't work
where you put it:

- In `lru,weighted-lru-sstate`, the second policy would never run, because
  `lru` covers everything.
- In `weighted-lru-sstate,max-size-downloads:50%`, the limit would apply only
  once all sstate is gone. Put `max-size-downloads:50%` first.

## Keeping every download

sstate can always be rebuilt, but an upstream source may disappear, and you
may need the exact sources to reproduce an old release or for regulatory
compliance. To never evict a download, use only policies ending in `-sstate`.

If downloads then fill the quota and there is no sstate left to evict, new
uploads are refused. Builds carry on, but new artifacts, sources included,
aren't cached, so watch the disk usage.

YoCache stores what builds upload, but doesn't record which release needs
which source. If you have to be able to produce the sources of a release,
archive them separately as well.

## What is evicted together

An sstate task's archive and its `.siginfo`/`.sig` sidecars are always
evicted together. Evicting them also updates hash equivalence: tasks that
used the archive are moved to an equivalent one that's still cached (one with
the same output), or forgotten if there is none. There is no need for a
separate garbage collection, unlike with bitbake's own hash-equivalence
server.

To see what is being evicted, use the `yocache_artifacts_evicted_total`
[metric](../metrics/), which is broken down by policy, or the
`artifact.evicted` entries in `yocache.ledger.jsonl`.
