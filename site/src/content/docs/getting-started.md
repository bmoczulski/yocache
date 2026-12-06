---
title: Getting started
description: Deploy a writable sstate and downloads cache server and enable it in your Yocto/BitBake build in a few minutes.
---

YoCache has two halves that you set up once:

- the **server** — a single static binary that stores and serves your shared
  sstate cache and source downloads;
- the **`meta-yocache` layer** — enables your bitbake builds to use the cache
  and upload new artifacts to it automatically.

## Deploy the server

Download a pre-built binary for your platform from the
[Releases](https://github.com/bmoczulski/yocache/releases) page and run it:

```sh
./yocache
```

By default it listens on port `6768` and stores artifacts under `var/` in the
current directory — see [Server configuration](../server-configuration/) for
the flags that change this.

Prefer a container? See [Running with Docker](../docker/) for `docker run`,
`podman run`, and Docker Compose examples.

Quick check once it's running:

```sh
curl http://yourcache.local:6768/healthz
```

Or open [http://yourcache.local:6768/](http://yourcache.local:6768/) in a
browser — the server ships with an embedded dashboard at `/ui/` (root
redirects there) showing what the cache holds. No extra setup needed.

## Enable it in your build

### With kas

Add YoCache to your kasfile's `repos:` section:

```yaml
repos:
  yocache:
    url: https://github.com/bmoczulski/yocache.git
    branch: main
    layers:
      meta-yocache:

local_conf_header:
  yocache: |
    YOCACHE_URL = "http://yourcache.local:6768"

    # The juice!
    INHERIT += "yocache"
```

Hash-equivalence is on by default too, once `yocache` is inherited: the layer
points `BB_HASHSERVE` at the same server (`ws://` on Yocto >= Scarthgap, the
raw-TCP listener on older releases) unless you set `BB_HASHSERVE` yourself.

### With bitbake-setup

[bitbake-setup](https://docs.yoctoproject.org/bitbake/dev/bitbake-user-manual/bitbake-user-manual-environment-setup.html)
(whinlatter and newer) creates a build setup from a configuration template.
Add YoCache to your template, for example your own copy of upstream's
`poky-wrynose.conf.json`. It takes three additions: the repository under
`sources`, the layer under `bb-layers`, and the `yocache/client` fragment under
`oe-fragments`, which inherits the `yocache` class:

```json
"sources": {
    "yocache": {
        "git-remote": {
            "uri": "https://github.com/bmoczulski/yocache.git",
            "branch": "main",
            "rev": "main"
        }
    }
},
"bitbake-setup": {
    "configurations": [
    {
        "bb-layers": ["openembedded-core/meta", "meta-yocto/meta-yocto-bsp",
                      "meta-yocto/meta-poky", "yocache/meta-yocache"],
        "oe-fragments": ["yocache/client"]
    }
    ]
}
```

Merge these into the existing `sources`, `bb-layers` and configuration
entries rather than replacing them. `"rev": "main"` moves to the latest
YoCache on every `bitbake-setup update`; set it to a release tag (see
[Releases](https://github.com/bmoczulski/yocache/releases)) to pin one.

Then point the build at your server in the top directory's `site.conf`, which
every setup in that directory shares and `bitbake-setup update` leaves alone:

```
YOCACHE_URL = "http://yourcache.local:6768"
```

Create a new setup with `bitbake-setup init /path/to/your.conf.json`. For a
setup already made from that template file, edit the template and run
`bitbake-setup update`; it shows the added layer and fragment and asks before
applying them. A setup made from a registry name has no template file of
yours to edit: copy that template, add YoCache, and `init` a new setup in the
same top directory, which reuses its downloads and sstate.

**For a quick test only:** you can add the layer and fragment to an existing
setup by hand (`bitbake-layers add-layer` and
`bitbake-config-build enable-fragment yocache/client`, with `YOCACHE_URL` in
`site.conf`), but this is temporary: the next `bitbake-setup update` that
applies changes rebuilds the configuration from the template and YoCache is
gone. Add it to the template to keep it.

### By hand (`bblayers.conf` and `local.conf`)

```sh
git clone https://github.com/bmoczulski/yocache.git
```

In `bblayers.conf`:

```
BBLAYERS += "/path/to/yocache/meta-yocache"
```

Then add the same configuration lines as in the kas snippet above to your
`local.conf` or `site.conf`.

## Build your Yocto image

That's it — run your bitbake build as usual. The first build populates the cache as it goes;
every subsequent build, on any machine pointed at the same server, fetches
what's already there and uploads whatever it had to build or download fresh.

If the cache doesn't have something, nothing changes for you: bitbake simply
falls back to the upstream sources and builds locally, exactly as it would
without YoCache.
