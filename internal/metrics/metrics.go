// Package metrics defines Prometheus instrumentation for a ggcache node.
package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/1055373165/ggcache/internal/storage"
)

type opHandles struct {
	ok  prometheus.Counter
	err prometheus.Counter
	dur prometheus.Observer
}

// Metrics holds all Prometheus collectors for a single ggcache node.
type Metrics struct {
	Requests        *prometheus.CounterVec
	RequestDuration *prometheus.HistogramVec
	Hits            prometheus.Counter
	Misses          prometheus.Counter
	Evictions       prometheus.Counter
	Forwards        *prometheus.CounterVec
	Replications    *prometheus.CounterVec
	ReadRepairs     prometheus.Counter
	Peers           prometheus.Gauge

	ops map[string]opHandles
}

// New registers all node metrics against reg and returns the Metrics handle.
// If store is non-nil, a custom collector is also registered to report live
// item counts, byte usage, and ARC internals on every Prometheus scrape.
func New(reg prometheus.Registerer, node string, store *storage.Store) *Metrics {
	if reg == nil {
		reg = prometheus.NewRegistry()
	}
	constLabels := prometheus.Labels{"node": node}

	m := &Metrics{
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "ggcache_requests_total",
			Help:        "Total number of RPC requests processed.",
			ConstLabels: constLabels,
		}, []string{"op", "status"}),
		RequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:        "ggcache_request_duration_seconds",
			Help:        "Latency distribution of RPC requests.",
			Buckets:     prometheus.ExponentialBuckets(0.00005, 2, 16), // 50µs .. ~1.6s
			ConstLabels: constLabels,
		}, []string{"op"}),
		Hits: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        "ggcache_hits_total",
			Help:        "Total number of local cache hits.",
			ConstLabels: constLabels,
		}),
		Misses: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        "ggcache_misses_total",
			Help:        "Total number of local cache misses.",
			ConstLabels: constLabels,
		}),
		Evictions: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        "ggcache_evictions_total",
			Help:        "Total number of cache evictions due to memory budget.",
			ConstLabels: constLabels,
		}),
		Forwards: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "ggcache_forwards_total",
			Help:        "Total number of requests forwarded to a peer node.",
			ConstLabels: constLabels,
		}, []string{"op"}),
		Replications: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "ggcache_replications_total",
			Help:        "Total number of replication writes sent to peers.",
			ConstLabels: constLabels,
		}, []string{"status"}),
		ReadRepairs: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        "ggcache_read_repairs_total",
			Help:        "Total number of stale replica entries repaired during reads.",
			ConstLabels: constLabels,
		}),
		Peers: prometheus.NewGauge(prometheus.GaugeOpts{
			Name:        "ggcache_peers",
			Help:        "Current number of nodes in the cluster ring.",
			ConstLabels: constLabels,
		}),
	}

	reg.MustRegister(
		m.Requests,
		m.RequestDuration,
		m.Hits,
		m.Misses,
		m.Evictions,
		m.Forwards,
		m.Replications,
		m.ReadRepairs,
		m.Peers,
	)

	if store != nil {
		reg.MustRegister(newStoreCollector(node, store))
	}

	knownOps := []string{"get", "batch_get", "set", "delete", "apply", "fetch"}
	m.ops = make(map[string]opHandles, len(knownOps))
	for _, op := range knownOps {
		m.ops[op] = opHandles{
			ok:  m.Requests.WithLabelValues(op, "ok"),
			err: m.Requests.WithLabelValues(op, "error"),
			dur: m.RequestDuration.WithLabelValues(op),
		}
	}

	return m
}

// Observe records request count and duration using pre-resolved metric handles.
func (m *Metrics) Observe(op string, d time.Duration, err error) {
	if h, ok := m.ops[op]; ok {
		if err != nil {
			h.err.Inc()
		} else {
			h.ok.Inc()
		}
		h.dur.Observe(d.Seconds())
		return
	}
	statusLabel := "ok"
	if err != nil {
		statusLabel = "error"
	}
	m.Requests.WithLabelValues(op, statusLabel).Inc()
	m.RequestDuration.WithLabelValues(op).Observe(d.Seconds())
}

type storeCollector struct {
	store     *storage.Store
	items     *prometheus.Desc
	sizeBytes *prometheus.Desc
	arcT1     *prometheus.Desc
	arcT2     *prometheus.Desc
	arcB1     *prometheus.Desc
	arcB2     *prometheus.Desc
	arcP      *prometheus.Desc
}

func newStoreCollector(node string, store *storage.Store) *storeCollector {
	labels := prometheus.Labels{"node": node}
	return &storeCollector{
		store:     store,
		items:     prometheus.NewDesc("ggcache_items", "Current number of entries in local store.", nil, labels),
		sizeBytes: prometheus.NewDesc("ggcache_size_bytes", "Current byte usage of local store.", nil, labels),
		arcT1:     prometheus.NewDesc("ggcache_arc_t1_items", "Number of items in ARC T1 (recent).", nil, labels),
		arcT2:     prometheus.NewDesc("ggcache_arc_t2_items", "Number of items in ARC T2 (frequent).", nil, labels),
		arcB1:     prometheus.NewDesc("ggcache_arc_b1_items", "Number of ghost items in ARC B1.", nil, labels),
		arcB2:     prometheus.NewDesc("ggcache_arc_b2_items", "Number of ghost items in ARC B2.", nil, labels),
		arcP:      prometheus.NewDesc("ggcache_arc_target_p_bytes", "Sum of ARC target T1 byte budgets across shards.", nil, labels),
	}
}

func (c *storeCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.items
	ch <- c.sizeBytes
	ch <- c.arcT1
	ch <- c.arcT2
	ch <- c.arcB1
	ch <- c.arcB2
	ch <- c.arcP
}

func (c *storeCollector) Collect(ch chan<- prometheus.Metric) {
	st := c.store.Stats()
	ch <- prometheus.MustNewConstMetric(c.items, prometheus.GaugeValue, float64(st.Items))
	ch <- prometheus.MustNewConstMetric(c.sizeBytes, prometheus.GaugeValue, float64(st.Bytes))
	if st.ARC != nil {
		ch <- prometheus.MustNewConstMetric(c.arcT1, prometheus.GaugeValue, float64(st.ARC.T1Items))
		ch <- prometheus.MustNewConstMetric(c.arcT2, prometheus.GaugeValue, float64(st.ARC.T2Items))
		ch <- prometheus.MustNewConstMetric(c.arcB1, prometheus.GaugeValue, float64(st.ARC.B1Items))
		ch <- prometheus.MustNewConstMetric(c.arcB2, prometheus.GaugeValue, float64(st.ARC.B2Items))
		ch <- prometheus.MustNewConstMetric(c.arcP, prometheus.GaugeValue, float64(st.ARC.TargetP))
	}
}
