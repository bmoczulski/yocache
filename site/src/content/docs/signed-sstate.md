---
title: Signed sstate
description: Use OE-core's GPG-signed sstate with YoCache — which builds sign, which verify, the recommended read-only/writable split, and the settings for each side.
---

OE-core can sign sstate with GPG, so a build only reuses archives signed by
a key it trusts and rebuilds everything else. YoCache works with this as is,
with nothing to configure on its side: a signing build uploads each
archive's `.sig` signature along with the archive, the server stores and
evicts them together, and verifying builds fetch and check them like any
other sstate mirror's.

## How it works

- A **signing build** creates a detached GPG signature next to every sstate
  archive it produces: `<archive>.tar.zst.sig`.
- A **verifying build** fetches the archive and its `.sig`, and checks the
  signature against the keys in `SSTATE_VALID_SIGS`. If the signature is
  missing, bad, or from a key not on the list, bitbake warns ("Cannot verify
  signature on sstate package …") and runs the task itself. A rejected
  archive never fails the build.
- YoCache doesn't verify signatures. It stores and serves them, and keeps
  each `.sig` with its archive: the two are evicted together.

## Recommended setup: one signer writes, everyone else reads

In practice signed sstate means "only trust what our build server produced":
one CI that holds the private key, and every other build verifying against
its public key. Give that setup the same shape on the cache:

- the **signing CI** uses the writable port, `6768`;
- **every other build** uses the
  [read-only port](../server-configuration/#read-only-listeners), `6769`.

This matters because the cache keeps the first upload of each sstate object
and never replaces it. If an unsigned build (or anyone else who can upload)
gets an object in first, the signer's copy of it is never stored, and
verifying builds rebuild that object every time. With only the signer
writing, every archive in the cache is the signer's own and carries its
signature. It also means no other machine can plant an archive in the cache.

## The signing CI

On the CI that feeds the cache, with the private key in its keyring:

```
YOCACHE_URL = "http://yourcache.local:6768"

SSTATE_SIG_KEY = "<long key ID>"
SSTATE_SIG_PASSPHRASE = "<passphrase>"
SSTATE_VERIFY_SIG = "1"
SSTATE_VALID_SIGS = "<long key ID>"
GPG_PATH = "/path/to/gnupg-home"
```

- From **scarthgap** on, bitbake only signs when `SSTATE_VERIFY_SIG = "1"`
  is set as well as the key: a build that sets only `SSTATE_SIG_KEY`
  publishes unsigned sstate, without a warning. This is deliberate in OE-core:
  a build that signs its output also has to verify what it reuses.
- Keep the passphrase out of shared config, e.g. in a file only the CI user
  can read (see the Yocto
  [Security Manual](https://docs.yoctoproject.org/security-manual/sstate-signing.html)).

## Verifying builds

On developer machines and other CI, with only the public key in their
keyring:

```
YOCACHE_URL = "http://yourcache.local:6769"
YOCACHE_SKIP_UPLOAD_TYPES = "all"

SSTATE_VERIFY_SIG = "1"
SSTATE_VALID_SIGS = "<long key ID>"
GPG_PATH = "/path/to/gnupg-home"
```

On releases **before scarthgap**, whose hash-equivalence client uses the raw
TCP listener, also point it at the read-only one:

```
BB_HASHSERVE = "yourcache.local:6766"
```

## Key IDs

`SSTATE_VALID_SIGS` takes **long key IDs**: the last 16 hex digits of the
key's fingerprint, as `gpg --list-keys --keyid-format long` shows them. A
full 40-digit fingerprint never matches. List several IDs, space-separated,
to accept more than one key, e.g. while rotating keys. Left empty, any valid
signature from any key in the keyring is accepted.

## Things to know

- **The sstate summary counts rejected archives as found.** bitbake decides
  what's available before it checks any signature, so a line like
  `Sstate summary: … Mirrors 7 Missed 0` can be followed by "Cannot verify
  signature" warnings and rebuilds for some of those 7.
- **Mixing signed and unsigned uploads in one cache works badly.** Because
  the first upload wins, an object an unsigned build uploaded first stays
  unsigned. Today the signer's later `.sig` can also end up stored next to
  that other build's archive, where it never verifies. Verifying builds
  then rebuild that object, without errors, until it's evicted. The
  read-only/writable split above avoids this.
