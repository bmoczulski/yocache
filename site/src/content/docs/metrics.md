---
title: Metrics and Grafana
description: Scrape YoCache's Prometheus metrics — cache hit ratio, uploads, storage, hash-equivalence latency — and import the ready-made Grafana dashboard.
---

`GET /metrics` serves metrics in the Prometheus format, on the same port as
everything else, so Prometheus (or Grafana Alloy, or any OpenMetrics-capable
agent) can scrape it and Grafana can chart it. It's on by default; start the
server with `--metrics=false` (`YOCACHE_METRICS=false`) to turn it off.

```yaml
scrape_configs:
  - job_name: yocache
    static_configs:
      - targets: ["yourcache.local:6768"]
```

## Grafana dashboard

A ready-made dashboard covers hit ratio, cache traffic, uploads, storage,
hash equivalence, HTTP and the server process. To import it:

1. Download [`yocache-dashboard.json`](/grafana/yocache-dashboard.json)
   (it is also in the repository, under
   [`grafana/`](https://github.com/bmoczulski/yocache/tree/main/grafana)).
2. In Grafana, go to **Dashboards → New → Import**, upload the file (or
   paste its contents) and click **Import**.

It asks for nothing on import: pick the Prometheus data source and the
YoCache instance(s) from the selectors at the top of the dashboard. Tested
with Grafana 13.

## Metric reference

| Metric | Labels | What it counts |
|---|---|---|
| `yocache_artifacts_fetched_total` | `kind` | Cache hits: stored blobs found by a GET, a HEAD or the batched existence check. |
| `yocache_artifacts_missed_total` | `kind` | Cache misses: lookups for a blob that isn't stored. |
| `yocache_artifacts_added_total`, `yocache_artifacts_added_bytes_total` | `kind` | Uploads stored, and their bytes. |
| `yocache_artifacts_evicted_total` | `kind`, `policy` | Blobs removed by eviction. |
| `yocache_quota_exceeded_total` | `kind` | Uploads rejected for lack of quota. |
| `yocache_store_files`, `yocache_store_bytes` | `kind` | What's stored now (the numbers `/api/stats` serves). |
| `yocache_sstate_recipes` | | Distinct sstate objects stored. |
| `yocache_quota_limit_bytes`, `yocache_quota_used_bytes` | | Configured quota (0 = unlimited) and current use. |
| `yocache_hashequiv_entries` | `table` | Rows in the hash-equivalence store. |
| `yocache_hashequiv_unihashes_set_total` | `method` | Unihashes assigned to a taskhash. |
| `yocache_hashequiv_request_duration_seconds` | `command` | Hash-equivalence request latency (histogram). |
| `yocache_hashequiv_stats_requests_total`, `yocache_hashequiv_stats_time_seconds_total`, `yocache_hashequiv_stats_average_seconds`, `yocache_hashequiv_stats_stdev_seconds`, `yocache_hashequiv_stats_max_time_seconds` | | The figures bitbake's `get-stats` command answers (what `bitbake-hashclient stats` shows), since the server started. The first two duplicate the histogram's `_count` and `_sum` summed over commands; the standard deviation and slowest request are only here. |
| `yocache_http_requests_total`, `yocache_http_request_duration_seconds`, `yocache_http_response_size_bytes` | `route`, `method`, `code` | HTTP traffic; `route` is the endpoint pattern, so every blob request falls under `/`. |
| `yocache_http_requests_in_flight` | | HTTP requests being served right now. |
| `yocache_build_info` | `version`, `revision` | Always 1; tells you which build is running. |

`kind` is `sstate` or `downloads`. Go runtime (`go_*`) and process
(`process_*`) metrics come along too. Histograms are exposed both with
classic buckets and as native histograms, which Prometheus 3 uses when it
scrapes over protobuf.

The cache hit ratio over the last hour, per store:

```text
sum by (kind) (rate(yocache_artifacts_fetched_total[1h]))
  / (sum by (kind) (rate(yocache_artifacts_fetched_total[1h]))
   + sum by (kind) (rate(yocache_artifacts_missed_total[1h])))
```

Metrics show trends over time, and they don't break things down by recipe,
machine or build. For that level of detail, query the ledger and access log
in `--data-dir` (`yocache.ledger.jsonl`, `yocache.access.jsonl`) instead:
they keep every single event.

