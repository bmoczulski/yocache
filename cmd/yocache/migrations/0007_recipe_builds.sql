-- +goose Up
-- pn: the recipe an sstate blob belongs to, from its file name
-- ("<aa>/<bb>/sstate:<PN>:…"). NULL for downloads.
ALTER TABLE blobs ADD COLUMN pn TEXT;
UPDATE blobs
SET pn = json_extract('["' || replace(path, ':', '","') || '"]', '$[1]')
WHERE kind = 'sstate' AND path LIKE '%sstate:%';
CREATE INDEX IF NOT EXISTS blobs_by_recipe_build ON blobs (pn, buildname);

-- How long one build spent on one recipe: the sum of build_ms over the
-- recipe's sstate archives that build uploaded. Rebuild cost estimate for
-- blobs whose layer doesn't report rebuild_ms. Kept as its own running
-- total, not summed from blobs at eviction time: that sum would shrink as
-- the recipe's other archives get evicted.
CREATE TABLE IF NOT EXISTS recipe_builds (
	pn        TEXT    NOT NULL,
	buildname TEXT    NOT NULL,
	build_ms  INTEGER NOT NULL,
	PRIMARY KEY (pn, buildname)
);
-- Archives only: a .siginfo/.sig sidecar carries its archive's build_ms too.
INSERT INTO recipe_builds (pn, buildname, build_ms)
SELECT pn, buildname, SUM(build_ms) FROM blobs
WHERE kind = 'sstate' AND pn IS NOT NULL AND buildname IS NOT NULL
  AND build_ms IS NOT NULL
  AND path NOT LIKE '%.siginfo' AND path NOT LIKE '%.sig'
GROUP BY pn, buildname;

-- +goose Down
DROP TABLE IF EXISTS recipe_builds;
DROP INDEX IF EXISTS blobs_by_recipe_build;
ALTER TABLE blobs DROP COLUMN pn;
