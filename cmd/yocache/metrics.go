package main

import (
	"context"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// metrics is yocache's Prometheus instrumentation, served at GET /metrics.
//
// Nothing here is called from inside a request handler. Each metric family is
// fed from a point every relevant request already passes through:
//
//   - HTTP request metrics: middleware around the whole handler chain
//     (instrumentHTTP).
//   - Artifact and hash-equivalence domain counters: the ledgers. Every
//     artifact.* / quota.* / hash.* entry passes through Ledger.record, which
//     hands its typed details to observeLedger as well, so the JSONL logs and
//     the counters are two sinks of one event and cannot drift apart.
//   - Store size gauges: read from the inventory DB at scrape time
//     (inventoryCollector), the same numbers /api/stats serves, so no counter
//     is kept by hand.
//   - Hash-equivalence latency: the existing per-command sample point in
//     hashEquiv's dispatch (observeHashEquiv).
//
// Labels are kept to small fixed sets (kind, route, method, code, command,
// policy). Per-recipe, per-machine and per-build detail belongs in the JSONL
// ledger and access log, not here: Prometheus aggregates over time, while the
// logs keep every single event.
//
// A nil *metrics is a no-op, like a nil *Ledger, so tests and callers that
// don't care about metrics can leave it unset.
type metrics struct {
	reg *prometheus.Registry

	httpRequests  *prometheus.CounterVec
	httpDuration  *prometheus.HistogramVec
	httpRespSize  *prometheus.HistogramVec
	httpInFlight  prometheus.Gauge
	fetched       *prometheus.CounterVec
	missed        *prometheus.CounterVec
	added         *prometheus.CounterVec
	addedBytes    *prometheus.CounterVec
	evicted       *prometheus.CounterVec
	quotaExceeded *prometheus.CounterVec
	heqSet        *prometheus.CounterVec
	heqDuration   *prometheus.HistogramVec
}

// histogramOpts gives every histogram both classic buckets (understood by any
// Prometheus) and a native-histogram schema, which Prometheus 3 picks up
// when it scrapes over protobuf.
func histogramOpts(name, help string, buckets []float64) prometheus.HistogramOpts {
	return prometheus.HistogramOpts{
		Name:                           name,
		Help:                           help,
		Buckets:                        buckets,
		NativeHistogramBucketFactor:    1.1,
		NativeHistogramMaxBucketNumber: 160,
	}
}

func newMetrics(ver versionInfo) *metrics {
	reg := prometheus.NewRegistry()
	f := func(c prometheus.Collector) { reg.MustRegister(c) }

	m := &metrics{
		reg: reg,
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "yocache_http_requests_total",
			Help: "HTTP requests handled, by route pattern, method and status code.",
		}, []string{"route", "method", "code"}),
		httpDuration: prometheus.NewHistogramVec(histogramOpts(
			"yocache_http_request_duration_seconds",
			"Time to serve an HTTP request, until the last response byte is written.",
			prometheus.DefBuckets,
		), []string{"route", "method", "code"}),
		httpRespSize: prometheus.NewHistogramVec(histogramOpts(
			"yocache_http_response_size_bytes",
			"HTTP response body sizes.",
			prometheus.ExponentialBuckets(1024, 4, 12), // 1 KiB .. 4 GiB
		), []string{"route", "method", "code"}),
		httpInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "yocache_http_requests_in_flight",
			Help: "HTTP requests being served right now.",
		}),
		fetched: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "yocache_artifacts_fetched_total",
			Help: "Cache hits: stored blobs found by a GET, a HEAD or the batched existence check.",
		}, []string{"kind"}),
		missed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "yocache_artifacts_missed_total",
			Help: "Cache misses: GET or HEAD lookups for a blob that isn't stored.",
		}, []string{"kind"}),
		added: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "yocache_artifacts_added_total",
			Help: "Blobs stored by a PUT upload.",
		}, []string{"kind"}),
		addedBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "yocache_artifacts_added_bytes_total",
			Help: "Bytes stored by PUT uploads.",
		}, []string{"kind"}),
		evicted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "yocache_artifacts_evicted_total",
			Help: "Blobs removed by an eviction policy.",
		}, []string{"kind", "policy"}),
		quotaExceeded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "yocache_quota_exceeded_total",
			Help: "Uploads rejected because they would exceed the storage quota.",
		}, []string{"kind"}),
		heqSet: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "yocache_hashequiv_unihashes_set_total",
			Help: "Unihashes the hash-equivalence server assigned to a taskhash.",
		}, []string{"method"}),
		heqDuration: prometheus.NewHistogramVec(histogramOpts(
			"yocache_hashequiv_request_duration_seconds",
			"Hash-equivalence request handling time, by protocol command; streams are sampled per line.",
			prometheus.ExponentialBuckets(0.0001, 4, 10), // 100 µs .. ~26 s
		), []string{"command"}),
	}

	f(collectors.NewGoCollector())
	f(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	buildInfo := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "yocache_build_info",
		Help: "Always 1; labels carry the running yocache build.",
	}, []string{"version", "revision"})
	buildInfo.WithLabelValues(ver.Version, ver.Revision).Set(1)
	f(buildInfo)
	for _, c := range []prometheus.Collector{
		m.httpRequests, m.httpDuration, m.httpRespSize, m.httpInFlight,
		m.fetched, m.missed, m.added, m.addedBytes, m.evicted, m.quotaExceeded,
		m.heqSet, m.heqDuration,
	} {
		f(c)
	}
	return m
}

// handler serves the registry in the Prometheus exposition format.
func (m *metrics) handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

// register adds another collector to the registry, e.g. inventoryCollector,
// which needs stores that are built after newMetrics.
func (m *metrics) register(c prometheus.Collector) {
	if m == nil {
		return
	}
	m.reg.MustRegister(c)
}

type routeCtxKey struct{}

// instrumentHTTP wraps next, the whole handler chain, with request count,
// duration, response size and in-flight metrics.
//
// The route label is the pattern mux would route r to, looked up through
// mux.Handler rather than read from r.Pattern after the fact: the request mux
// sees is a copy made further down the chain (withForwardedClient), so the
// pattern it sets is never visible out here. Using the pattern, never the raw
// path, keeps the label to the handful of routes registered in main.
//
// WebSocket upgrades (/hashequiv) are passed through untouched: their
// "request" lasts the whole connection, which would only skew the duration
// histogram. yocache_hashequiv_request_duration_seconds times their commands.
func (m *metrics) instrumentHTTP(mux *http.ServeMux, next http.Handler) http.Handler {
	if m == nil {
		return next
	}
	route := promhttp.WithLabelFromCtx("route", func(ctx context.Context) string {
		s, _ := ctx.Value(routeCtxKey{}).(string)
		return s
	})
	instrumented := promhttp.InstrumentHandlerInFlight(m.httpInFlight,
		promhttp.InstrumentHandlerCounter(m.httpRequests,
			promhttp.InstrumentHandlerDuration(m.httpDuration,
				promhttp.InstrumentHandlerResponseSize(m.httpRespSize, next, route),
				route),
			route))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			next.ServeHTTP(w, r)
			return
		}
		_, pattern := mux.Handler(r)
		if pattern == "" {
			pattern = "unmatched"
		}
		instrumented.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), routeCtxKey{}, pattern)))
	})
}

// observeLedger turns one ledger entry's details into counter increments. It
// is the ledgerObserver the ledgers are given in main; see Ledger.record.
func (m *metrics) observeLedger(details any) {
	if m == nil {
		return
	}
	switch d := details.(type) {
	case artifactFetchedDetails:
		m.fetched.WithLabelValues(d.Kind).Inc()
	case artifactProbedDetails:
		// Still a hit for the hit ratio: misses count probes too.
		m.fetched.WithLabelValues(d.Kind).Inc()
	case artifactMissedDetails:
		m.missed.WithLabelValues(d.Kind).Inc()
	case artifactAddedDetails:
		m.added.WithLabelValues(d.Kind).Inc()
		m.addedBytes.WithLabelValues(d.Kind).Add(float64(d.Size))
	case artifactEvictedDetails:
		m.evicted.WithLabelValues(d.Kind, d.Policy).Inc()
	case quotaExceededDetails:
		m.quotaExceeded.WithLabelValues(d.Kind).Inc()
	case hashEquivSetDetails:
		m.heqSet.WithLabelValues(d.Method).Inc()
	}
}

// observeHashEquiv records one hash-equivalence request sample.
func (m *metrics) observeHashEquiv(command string, seconds float64) {
	if m == nil {
		return
	}
	m.heqDuration.WithLabelValues(command).Observe(seconds)
}

// inventoryCollector reports store sizes, read from the inventory DB on every
// scrape through computeCacheStats, the same query behind /api/stats and the
// dashboard. Nothing is counted incrementally, so the gauges can't drift from
// the DB across uploads, evictions or restarts.
type inventoryCollector struct {
	inv    *blobInventory
	hstore *hashEquivStore
	quota  *quotaTracker

	files, bytes, recipes, heqEntries, quotaLimit, quotaUsed *prometheus.Desc
}

func newInventoryCollector(inv *blobInventory, hstore *hashEquivStore, quota *quotaTracker) *inventoryCollector {
	return &inventoryCollector{
		inv: inv, hstore: hstore, quota: quota,
		files: prometheus.NewDesc("yocache_store_files",
			"Blobs currently stored.", []string{"kind"}, nil),
		bytes: prometheus.NewDesc("yocache_store_bytes",
			"Bytes currently stored.", []string{"kind"}, nil),
		recipes: prometheus.NewDesc("yocache_sstate_recipes",
			"Distinct sstate objects stored (an archive and its sidecars count once).", nil, nil),
		heqEntries: prometheus.NewDesc("yocache_hashequiv_entries",
			"Rows in the hash-equivalence store.", []string{"table"}, nil),
		quotaLimit: prometheus.NewDesc("yocache_quota_limit_bytes",
			"Configured storage quota; 0 means unlimited.", nil, nil),
		quotaUsed: prometheus.NewDesc("yocache_quota_used_bytes",
			"Bytes counted against the storage quota.", nil, nil),
	}
}

func (c *inventoryCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.files, c.bytes, c.recipes, c.heqEntries, c.quotaLimit, c.quotaUsed} {
		ch <- d
	}
}

func (c *inventoryCollector) Collect(ch chan<- prometheus.Metric) {
	gauge := func(d *prometheus.Desc, v int64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, float64(v), labels...)
	}
	gauge(c.quotaLimit, c.quota.limit)
	gauge(c.quotaUsed, c.quota.Used())

	s, err := computeCacheStats(c.inv, c.hstore)
	if err != nil {
		// Fails the scrape visibly (promhttp reports it) instead of exposing
		// zeros that would read as an emptied cache.
		ch <- prometheus.NewInvalidMetric(c.files, err)
		return
	}
	gauge(c.files, s.DownloadsFiles, "downloads")
	gauge(c.files, s.SstateFiles, "sstate")
	gauge(c.bytes, s.DownloadsBytes, "downloads")
	gauge(c.bytes, s.SstateBytes, "sstate")
	gauge(c.recipes, s.SstateRecipes)
	gauge(c.heqEntries, s.HashEquivTaskHashes, "taskhashes")
	gauge(c.heqEntries, s.HashEquivUnihashes, "unihashes")
	gauge(c.heqEntries, s.HashEquivOuthashes, "outhashes")
}

// hashEquivStatsCollector exposes what the hash-equivalence get-stats command
// answers (hashequiv_stats.go), read at scrape time, so Prometheus gets the
// same numbers as bitbake-hashclient stats without a protocol client. Count
// and total time duplicate yocache_hashequiv_request_duration_seconds' _count
// and _sum (summed over commands); max and stdev are only here. All five
// cover the whole uptime, as get-stats does: there is no reset-stats.
type hashEquivStatsCollector struct {
	stats                        *hashEquivRequestStats
	num, total, maxT, avg, stdev *prometheus.Desc
}

func newHashEquivStatsCollector(stats *hashEquivRequestStats) *hashEquivStatsCollector {
	desc := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc("yocache_hashequiv_stats_"+name, help+" (as get-stats reports it).", nil, nil)
	}
	return &hashEquivStatsCollector{
		stats: stats,
		num:   desc("requests_total", "Hash-equivalence requests handled"),
		total: desc("time_seconds_total", "Total time spent handling hash-equivalence requests"),
		maxT:  desc("max_time_seconds", "Longest hash-equivalence request since start"),
		avg:   desc("average_seconds", "Mean hash-equivalence request time since start"),
		stdev: desc("stdev_seconds", "Sample standard deviation of hash-equivalence request time since start"),
	}
}

func (c *hashEquivStatsCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.num, c.total, c.maxT, c.avg, c.stdev} {
		ch <- d
	}
}

func (c *hashEquivStatsCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.stats.snapshot()
	ch <- prometheus.MustNewConstMetric(c.num, prometheus.CounterValue, float64(s.Num))
	ch <- prometheus.MustNewConstMetric(c.total, prometheus.CounterValue, s.TotalTime)
	ch <- prometheus.MustNewConstMetric(c.maxT, prometheus.GaugeValue, s.MaxTime)
	ch <- prometheus.MustNewConstMetric(c.avg, prometheus.GaugeValue, s.Average)
	ch <- prometheus.MustNewConstMetric(c.stdev, prometheus.GaugeValue, s.Stdev)
}
