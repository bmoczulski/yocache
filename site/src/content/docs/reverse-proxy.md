---
title: Behind a reverse proxy (HTTPS)
description: Serve YoCache over HTTPS, or run several instances under one hostname, behind nginx, with the settings that sstate uploads and hash equivalence over WebSocket need.
---

YoCache itself speaks plain HTTP. To serve it over HTTPS, or to run several
instances under one hostname (`https://cache.example.com/ci/`,
`https://cache.example.com/dev/`), put a reverse proxy in front of it.
Everything a build does goes through the one HTTP port, 6768: downloads,
sstate, uploads, the dashboard, and hash equivalence over WebSocket. So one
proxy rule per instance covers it all.

## nginx example

Two instances under prefixes on one HTTPS hostname, nothing served at the
root. The site itself, as `conf.d/cache.example.com.conf`:

```nginx
map $http_upgrade $connection_upgrade { default upgrade; '' ''; }

server {
    listen 443 ssl;
    server_name cache.example.com;
    ssl_certificate     /etc/ssl/cache.example.com.pem;
    ssl_certificate_key /etc/ssl/cache.example.com.key;

    client_max_body_size 0;      # sstate archives can be hundreds of MB
    proxy_read_timeout   1h;     # hash-equivalence WebSockets idle between tasks

    location /ci/  { include snippets/proxy-params.conf; proxy_pass http://yocache-ci:6768/; }
    location /dev/ { include snippets/proxy-params.conf; proxy_pass http://yocache-dev:6768/; }
    location /     { return 404; }
}
```

and the proxy settings every instance's `location` includes, as
`snippets/proxy-params.conf`:

```nginx
proxy_http_version 1.1;                           # needed for WebSocket
proxy_set_header Upgrade    $http_upgrade;        # pass the WebSocket upgrade
proxy_set_header Connection $connection_upgrade;
proxy_set_header Host $host;
proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;  # see below
proxy_request_buffering off;                      # stream uploads through
```

For a single instance on its own hostname, use `location / { … }` with the
same settings.

### Complete example with Docker Compose

Both instances and nginx in one Compose project, with the two nginx files
above next to it:

```
.
├── compose.yaml
├── cache.example.com.conf
├── proxy-params.conf
└── certs/
    ├── cache.example.com.pem
    └── cache.example.com.key
```

```yaml
services:
  yocache-ci:
    image: ghcr.io/bmoczulski/yocache:latest
    restart: unless-stopped
    environment:
      YOCACHE_HASHEQUIV_ADDR: ""            # raw TCP can't go through the proxy
      YOCACHE_TRUSTED_PROXY: 172.30.0.10    # nginx, below
    volumes:
      - yocache-ci-data:/var/lib/yocache
    networks: [yocache]

  yocache-dev:
    image: ghcr.io/bmoczulski/yocache:latest
    restart: unless-stopped
    environment:
      YOCACHE_HASHEQUIV_ADDR: ""
      YOCACHE_TRUSTED_PROXY: 172.30.0.10
    volumes:
      - yocache-dev-data:/var/lib/yocache
    networks: [yocache]

  nginx:
    image: nginx:1.27-alpine
    restart: unless-stopped
    depends_on: [yocache-ci, yocache-dev]
    ports:
      - "443:443"
    volumes:
      - ./cache.example.com.conf:/etc/nginx/conf.d/cache.example.com.conf:ro
      - ./proxy-params.conf:/etc/nginx/snippets/proxy-params.conf:ro
      - ./certs:/etc/ssl:ro
    networks:
      yocache:
        ipv4_address: 172.30.0.10           # fixed, so YoCache can trust it

networks:
  yocache:
    ipam:
      config:
        - subnet: 172.30.0.0/24

volumes:
  yocache-ci-data:
  yocache-dev-data:
```

The YoCache containers publish no ports, so builders can only reach them
through nginx. The service names `yocache-ci` and `yocache-dev` are the
hostnames the nginx snippet proxies to.

The fixed subnet is there so `YOCACHE_TRUSTED_PROXY` can name nginx's
address. Pick one that's free on the Docker host: VPN clients and company
networks often claim parts of `172.16.0.0/12` or `10.0.0.0/8`, and a clash
makes the published port silently unreachable from the host.

### Why each setting matters

- **`client_max_body_size 0`**: nginx's default limit is 1 MB, and it rejects
  anything larger with `413` before YoCache sees it. Without this line, every
  sstate archive over 1 MB fails to upload.
- **`proxy_http_version 1.1` and the `Upgrade`/`Connection` headers**: hash
  equivalence runs over a WebSocket at `/hashequiv`, which starts as an HTTP
  upgrade request. nginx doesn't forward the upgrade by default. YoCache then
  answers `426 Upgrade Required` and the build runs without hash
  equivalence.
- **`proxy_read_timeout`**: nginx closes a WebSocket that has been idle for
  60 seconds by default. bitbake reconnects, so builds keep working, but they
  log `Error talking to server: Connection closed` each time.
- **`proxy_request_buffering off`**: streams uploads to YoCache instead of
  writing each archive to the proxy's disk first.
- **Trailing slashes** on both `location /ci/` and `proxy_pass …:6768/`: this
  is what strips the prefix, so YoCache receives `/sstate/…`, not
  `/ci/sstate/…`. nginx also redirects a bare `/ci` to `/ci/` on its own.
  The [dashboard](../server-configuration/#web-dashboard) works under a
  prefix as is.

## Client configuration

Point `YOCACHE_URL` at the proxy, prefix included:

```
YOCACHE_URL = "https://cache.example.com/ci"
```

Mirrors, uploads, the end-of-build summary and hash equivalence all follow
it. The layer derives `BB_HASHSERVE = "wss://cache.example.com/ci/hashequiv"`
itself.

### Releases before Scarthgap

On releases before Scarthgap, bitbake's hash-equivalence client can't speak
WebSocket, and the layer falls back to YoCache's raw-TCP listener on port
6767. That isn't HTTP, so it can't go through the proxy's `location` rules,
but nginx's `stream` module can relay it as plain TCP:

```nginx
stream {
    server {
        listen 6767;
        proxy_pass yocache-ci:6767;
        proxy_timeout 1h;
    }
}
```

The `stream` block goes at the top level of `nginx.conf`, next to `http`, not
inside it.
On these releases the layer defaults `BB_HASHSERVE` to `YOCACHE_URL`'s
hostname with port 6767, so a relay on that port needs no client setting;
on any other port, set
[`YOCACHE_HASHEQUIV_TCP_PORT`](../client-configuration/#yocache_hashequiv_tcp_port)
to it. The relay has three limits: bitbake's raw-TCP client has no TLS, so the
connection stays unencrypted; TCP has no paths to route by, so each instance
needs its own port; and YoCache's logs show the relay's address, not that of
the machine running bitbake.

## Client addresses in logs

Behind a proxy, every request reaches YoCache from the proxy's address, so
that's what its log lines show (`remote=…`). To have them name the builder
instead, forward the client address (the `X-Forwarded-For` line in the
snippet above) and tell YoCache which proxies to believe:

```sh
yocache --trusted-proxy 10.0.0.5     # or YOCACHE_TRUSTED_PROXY=10.0.0.5
```

YoCache reads `X-Forwarded-For` only on connections from a trusted proxy,
and takes the last address in it that isn't one of your trusted proxies. A
client can't fake its address by sending the header itself: directly, the
header is ignored, and through the proxy, anything the client put in front
is skipped.

## Private or self-signed certificates

If the proxy's certificate isn't from a public CA, the build host has to
trust your CA. Either:

- **Add the CA to the build host's system trust store**
  (`update-ca-certificates` on Debian and Ubuntu), or to the image if you
  build in a container such as kas-container. Every tool a build uses reads
  the system store, so nothing else is needed.
- **Or point the layer at it**, in `local.conf`:
  ```
  YOCACHE_CA_BUNDLE = "/path/to/ca.pem"
  ```
  The layer trusts it, on top of the system store, for its own requests
  (uploads, the batched sstate check, the end-of-build summary), passes it
  to `wget` for mirror downloads, and gives it to bitbake's
  hash-equivalence client.

`SSL_CERT_FILE` and `SSL_CERT_DIR` are honored as well, as bitbake honors
them: from `local.conf`, or from the environment when let through with
`BB_ENV_PASSTHROUGH_ADDITIONS`. Unlike `YOCACHE_CA_BUNDLE` they replace the
system store, so point them at a full bundle. `wget` built with GnuTLS, as
on Debian and Ubuntu, ignores `SSL_CERT_FILE`; the layer passes it on as
`--ca-certificate` for an `https://` `YOCACHE_URL`.

If you make your own CA, give its certificate the `basicConstraints = CA:TRUE`
and `keyUsage = keyCertSign` extensions. Python 3.13 and later reject a CA
certificate without them.

## Authentication

The proxy can ask builders for a password (HTTP Basic) or a client
certificate (mTLS) before it lets them through, on everything or only on
some paths. YoCache itself doesn't check either; it only sees what the proxy
lets through. Digest authentication isn't supported: Python's side of
bitbake only sends Basic. Over HTTPS, Basic is just as safe.

### Passwords in `~/.netrc`

Put the credentials in `~/.netrc` on the build host, readable only by you
(`chmod 600`):

```
machine cache.example.com login builder password s3cret
```

That one entry covers everything a build sends: bitbake's mirror downloads
(`wget` reads `.netrc` itself) and sstate checks, and the layer's uploads,
batched sstate check, end-of-build summary and hash-equivalence connection.
Python refuses a `~/.netrc` that others can read, while `wget` doesn't, so
with the wrong permissions downloads work but uploads fail. In
kas-container, set `NETRC_FILE` to the file's path before running it.

The password stays out of bitbake's configuration, so no log of the build
contains it.

### Passwords in `YOCACHE_URL`

Or put them in the URL, in `local.conf`:

```
YOCACHE_URL = "https://builder:s3cret@cache.example.com"
```

This covers the same requests as a `.netrc` entry. bitbake's own per-object
sstate check can't use a password in the URL, so the layer checks sstate
with its own fetcher instead (`YOCACHE_SSTATE_FETCHER` is on by default
then).

The password becomes part of bitbake's configuration, though. The layer
never shows it in its own messages, and keeps it out of the
`BB_HASHSERVE` it derives, but bitbake shows it as it would for any mirror
URL with a password in it: in the debug lines of fetch and setscene task
logs (mirror URLs, the `wget` command line) and in its event log under
`tmp/log/eventlog/`.

If that's acceptable where you build, say because only the people who
already know the password can read those logs, this is the simplest way to
set things up: one line in `local.conf`, and nothing to provision on each
build host. Where build logs travel further, to a CI dashboard, an artifact
store or a bug report, `.netrc` is the safer choice.

### Client certificates (mTLS)

```
YOCACHE_CLIENT_CERT = "/path/to/client.pem"
YOCACHE_CLIENT_KEY  = "/path/to/client.key"   # unless it's in client.pem
```

The certificate goes with the layer's own requests, `wget`'s downloads and
the hash-equivalence connection, and only to a server that asks for one.

### Anonymous reads, authenticated writes

A proxy can't tell a hash-equivalence read from a write: both travel inside
one WebSocket. So rather than rules per request, let the proxy decide who
the builder is, and send anonymous ones to YoCache's [read-only
port](../server-configuration/#read-only-listeners) (6769). YoCache then
refuses their uploads, and answers their hash-equivalence reports without
storing them.

By path, with a password for writers:

```nginx
location /rw/ {
    auth_basic           "YoCache";
    auth_basic_user_file /etc/nginx/yocache.htpasswd;
    include snippets/proxy-params.conf;
    proxy_pass http://yocache:6768/;
}
location /ro/ {
    include snippets/proxy-params.conf;
    proxy_pass http://yocache:6769/;
}
```

Writers use `YOCACHE_URL = "https://cache.example.com/rw"` with a `.netrc`
entry; everyone else uses `https://cache.example.com/ro`.

Or on one URL, by client certificate:

```nginx
upstream yocache_rw { server yocache:6768; }
upstream yocache_ro { server yocache:6769; }
map $ssl_client_verify $yocache_upstream {
    SUCCESS yocache_rw;
    default yocache_ro;
}
server {
    # ... listen, ssl_certificate as above
    ssl_client_certificate /etc/ssl/builders-ca.pem;
    ssl_verify_client      optional;
    location / {
        include snippets/proxy-params.conf;
        proxy_pass http://$yocache_upstream;
    }
}
```

The `upstream` blocks matter: `proxy_pass` with a variable looks the name up
at request time, which works for an `upstream` name but needs a `resolver`
for a host name. A builder without a certificate gets one warning per build
that its uploads are refused, and otherwise builds as usual.

## Known limitations

- **Raw-TCP hash equivalence doesn't go through the HTTPS proxy.** Releases
  before Scarthgap can't use the WebSocket endpoint and need YoCache's raw-TCP
  listener instead. An nginx `stream` relay can carry it (see [Releases
  before Scarthgap](#releases-before-scarthgap)), but only unencrypted, on its
  own port per instance, and with the relay's address in YoCache's logs.
- **Raw-TCP hash equivalence can't authenticate.** On releases before
  Scarthgap, bitbake's raw-TCP client sends neither a password nor a client
  certificate. Restrict that port by network instead, or point those builders
  at YoCache's read-only raw-TCP port (6766).
- **Duplicate uploads still send their data.** The uploader asks with
  `Expect: 100-continue`, so that YoCache can refuse an object it already has
  before the body is sent. nginx answers `100 Continue` itself, so behind it
  the whole archive is sent before YoCache gets to refuse it. Uploads stay
  correct; they just cost more bandwidth when several builders upload the
  same objects.
