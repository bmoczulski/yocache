-- +goose Up
-- What a cache miss on this sstate object costs to rebuild, in milliseconds,
-- as the client measured it (YOCACHE_REBUILD_MS): the task plus every
-- non-sstate task of its recipe that it depends on. NULL when the client
-- doesn't send it (an older layer, or downloads).
ALTER TABLE blobs ADD COLUMN rebuild_ms INTEGER;

-- +goose Down
ALTER TABLE blobs DROP COLUMN rebuild_ms;
