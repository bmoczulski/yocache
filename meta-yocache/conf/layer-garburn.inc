# yocache build-side integration layer: settings for garburn (6.2) and later.
# conf/layer.conf picks this file or layer-pre-garburn.inc.
#
# Bitbake reworked layer.conf for garburn ("cooker: Change layer.conf
# handling to new approach"), in a way that isn't backward compatible:
#
# - LAYERNAME is required; it replaces BBFILE_COLLECTIONS as the layer's id
#   and is the prefix of its fragment names (yocache/client). Kept "yocache",
#   the old collection name, so fragment names stay the same across releases.
# - OE-core is now "oe-core", not "core".
# - BBFILE_COLLECTIONS/PATTERN/PRIORITY are gone and only warn; BBPATH and
#   BBFILES are built by bitbake from LAYERDEPENDS (BBPATH gets every layer
#   dir, so classes/yocache.bbclass is still found).
# - layer.conf is parsed on its own and any other variable it sets is
#   dropped with a warning, so YOCACHE_LAYER_LIBDIR can't be set here; the
#   bbclass defaults it from LAYERDIR_yocache, which bitbake sets globally.

LAYERNAME = "yocache"
LAYERVERSION = "1"
LAYERDEPENDS = "oe-core"
LAYERSERIES_COMPAT = "garburn"
