// Command ggcache-bench benchmarks and certifies a ggcache cluster over TCP
// or in-memory bufconn, covering throughput, p50/p95/p99/p999 tail latency,
// mTLS + quorum writes, large-dataset GC soak stability, live node crash
// failover, and Zipf policy hit rates.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/1055373165/ggcache/internal/eviction"
	"github.com/1055373165/ggcache/internal/server"
	"github.com/1055373165/ggcache/internal/storage"
	"github.com/1055373165/ggcache/pkg/client"
	"github.com/1055373165/ggcache/pkg/discovery"
	"github.com/1055373165/ggcache/pkg/tlsutil"
)

type benchConfig struct {
	peers           string
	etcdEndpoints   string
	serviceName     string
	spawn           int
	transport       string
	policy          string
	backend         string
	maxBytes        int64
	rf              int
	writeQuorum     int
	connsPerPeer    int
	workload        string
	dist            string
	keys            int
	valSize         int
	batch           int
	concurrency     int
	duration        time.Duration
	comparePolicies bool
	certify         bool
	mtls            bool
	chaosKillAfter  time.Duration
	tlsCert         string
	tlsKey          string
	tlsCA           string
	tlsServerName   string
}

type benchResult struct {
	policy  string
	ops     int64
	errs    int64
	hits    int64
	misses  int64
	elapsed time.Duration
	p50     time.Duration
	p95     time.Duration
	p99     time.Duration
	p999    time.Duration
}

func (r benchResult) qps() float64 {
	if r.elapsed <= 0 {
		return 0
	}
	return float64(r.ops) / r.elapsed.Seconds()
}

func (r benchResult) hitRate() float64 {
	total := r.hits + r.misses
	if total == 0 {
		return 0
	}
	return float64(r.hits) * 100 / float64(total)
}

func (r benchResult) errRate() float64 {
	if r.ops == 0 {
		return 0
	}
	return float64(r.errs) * 100 / float64(r.ops)
}

type clusterEnv struct {
	disc      discovery.Discovery
	dialOpts  []grpc.DialOption
	clientTLS tlsutil.Config
	killNode  func(idx int)
	cleanup   func()
}

func main() {
	var cfg benchConfig
	flag.StringVar(&cfg.peers, "peers", "", "comma-separated static peer addresses")
	flag.StringVar(&cfg.etcdEndpoints, "etcd-endpoints", "", "comma-separated etcd endpoints")
	flag.StringVar(&cfg.serviceName, "service-name", "ggcache", "etcd service prefix")
	flag.IntVar(&cfg.spawn, "spawn", 3, "spawn N local nodes when -peers and -etcd-endpoints are empty")
	flag.StringVar(&cfg.transport, "transport", "tcp", "spawned cluster transport: tcp | bufconn")
	flag.StringVar(&cfg.policy, "policy", "arc", "eviction policy: lru | lfu | fifo | arc")
	flag.StringVar(&cfg.backend, "backend", "standard", "storage backend: standard | arena")
	flag.Int64Var(&cfg.maxBytes, "max-bytes", 64<<20, "per-node cache memory budget in bytes")
	flag.IntVar(&cfg.rf, "replication-factor", 2, "replication factor")
	flag.IntVar(&cfg.writeQuorum, "write-quorum", 1, "write quorum (1 = primary ack, >1 = sync replica acks)")
	flag.IntVar(&cfg.connsPerPeer, "conns-per-peer", 4, "gRPC connections per peer")
	flag.StringVar(&cfg.workload, "workload", "mixed", "workload: get | set | mixed | readthrough | batchget | chaos")
	flag.StringVar(&cfg.dist, "dist", "zipf", "key distribution: uniform | zipf")
	flag.IntVar(&cfg.keys, "keys", 10000, "number of distinct keys")
	flag.IntVar(&cfg.valSize, "val-size", 128, "value size in bytes")
	flag.IntVar(&cfg.batch, "batch", 16, "keys per batchget request")
	flag.IntVar(&cfg.concurrency, "c", 32, "number of concurrent worker goroutines")
	flag.DurationVar(&cfg.duration, "duration", 5*time.Second, "benchmark duration per run")
	flag.BoolVar(&cfg.comparePolicies, "compare-policies", false, "run constrained-memory Zipf comparison across lru, lfu, fifo, arc")
	flag.BoolVar(&cfg.certify, "certify", false, "run the full 5-suite production certification benchmark")
	flag.BoolVar(&cfg.mtls, "mtls", false, "enable ephemeral self-signed mTLS for spawned cluster")
	flag.DurationVar(&cfg.chaosKillAfter, "chaos-kill-after", 0, "hard-kill node 0 after this duration into the run")
	flag.StringVar(&cfg.tlsCert, "tls-cert", "", "client TLS certificate file")
	flag.StringVar(&cfg.tlsKey, "tls-key", "", "client TLS private key file")
	flag.StringVar(&cfg.tlsCA, "tls-ca", "", "CA certificate file")
	flag.StringVar(&cfg.tlsServerName, "tls-server-name", "", "override TLS server name")
	flag.Parse()

	if cfg.certify {
		if err := runCertify(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "\nCERTIFICATION FAILED: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("\nALL CERTIFICATION GATES PASSED")
		return
	}

	if cfg.comparePolicies {
		if _, err := runPolicyComparison(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "comparison failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	res, err := runOnce(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "benchmark failed: %v\n", err)
		os.Exit(1)
	}
	printSingleResult(cfg, res)
}

func runCertify(base benchConfig) error {
	fmt.Printf("=== ggcache Production Benchmark Certification ===\n")
	fmt.Printf("Host: %s/%s (%d CPUs), Go %s, Transport: %s, ConnsPerPeer: %d\n\n",
		runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.Version(), base.transport, base.connsPerPeer)

	// Suite 1: Peak Throughput & Tail Latency
	fmt.Println("## Suite 1: Peak Throughput & Tail Latency (3 nodes, RF=2, 10k keys, 128B, Zipf, c=64, 4s)")
	fmt.Println("| Workload | Backend / Policy | QPS | Hit Rate | p50 | p99 | p999 | Errors |")
	fmt.Println("|---|---|---:|---:|---:|---:|---:|---:|")

	suite1 := []struct {
		workload string
		backend  string
		policy   string
	}{
		{"get", "standard", "arc"},
		{"get", "arena", "arc"},
		{"batchget", "standard", "arc"},
		{"mixed", "standard", "arc"},
	}
	for _, tc := range suite1 {
		c := base
		c.spawn = 3
		c.rf = 2
		c.writeQuorum = 1
		c.keys = 10000
		c.valSize = 128
		c.batch = 16
		c.concurrency = 64
		c.duration = 4 * time.Second
		c.dist = "zipf"
		c.workload = tc.workload
		c.backend = tc.backend
		c.policy = tc.policy

		res, err := runOnce(c)
		if err != nil {
			return fmt.Errorf("suite 1 (%s/%s): %w", tc.workload, tc.backend, err)
		}
		if res.errs > 0 {
			return fmt.Errorf("suite 1 (%s/%s): expected 0 errors, got %d", tc.workload, tc.backend, res.errs)
		}
		label := fmt.Sprintf("%s / %s", tc.backend, tc.policy)
		if tc.backend == "arena" {
			label = "arena"
		}
		wLabel := tc.workload
		if tc.workload == "batchget" {
			wLabel = fmt.Sprintf("batchget (×16, %.0f keys/s)", res.qps()*16)
		}
		fmt.Printf("| `%s` | %s | %.0f | %.2f%% | %s | %s | %s | %d |\n",
			wLabel, label, res.qps(), res.hitRate(),
			res.p50.Round(time.Microsecond), res.p99.Round(time.Microsecond), res.p999.Round(time.Microsecond), res.errs)
	}

	// Suite 2: Security & Quorum Overhead (mTLS + WriteQuorum=2)
	fmt.Println("\n## Suite 2: mTLS + Sync WriteQuorum=2 Overhead (3 nodes, RF=2, c=64, 4s)")
	fmt.Println("| Workload | Mode | QPS | p50 | p99 | p999 | Errors |")
	fmt.Println("|---|---|---:|---:|---:|---:|---:|")

	for _, wl := range []string{"get", "mixed"} {
		c := base
		c.spawn = 3
		c.rf = 2
		c.writeQuorum = 2
		c.mtls = true
		c.keys = 10000
		c.valSize = 128
		c.concurrency = 64
		c.duration = 4 * time.Second
		c.dist = "zipf"
		c.workload = wl
		c.backend = "standard"
		c.policy = "arc"

		res, err := runOnce(c)
		if err != nil {
			return fmt.Errorf("suite 2 (%s mTLS): %w", wl, err)
		}
		if res.errs > 0 {
			return fmt.Errorf("suite 2 (%s mTLS): expected 0 errors, got %d", wl, res.errs)
		}
		fmt.Printf("| `%s` | mTLS + Quorum=2 | %.0f | %s | %s | %s | %d |\n",
			wl, res.qps(), res.p50.Round(time.Microsecond), res.p99.Round(time.Microsecond), res.p999.Round(time.Microsecond), res.errs)
	}

	// Suite 3: Large-Dataset Memory & GC Stability Soak Test (300k keys × 256B, RF=2 -> ~600k entries)
	fmt.Println("\n## Suite 3: Large-Dataset Soak & GC Stability (300k keys × 256B, RF=2, 90/10 mixed, c=64, 3×5s windows)")
	for _, be := range []string{"standard", "arena"} {
		if err := runSoakSuite(base, be); err != nil {
			return fmt.Errorf("suite 3 (%s): %w", be, err)
		}
	}

	// Suite 4: Chaos / Live Node Crash Failover Under Load
	fmt.Println("\n## Suite 4: Live Node Crash & Automatic Replica Failover (3 nodes, RF=2, c=32)")
	if err := runChaosSuite(base); err != nil {
		return fmt.Errorf("suite 4 (chaos): %w", err)
	}

	// Suite 5: Constrained-Memory Zipf Eviction Policy Comparison
	fmt.Println("\n## Suite 5: Constrained-Memory Zipf Policy Comparison (5,000 keys, ~25% memory, readthrough)")
	polCfg := base
	polCfg.spawn = 3
	polCfg.rf = 2
	polCfg.keys = 5000
	polCfg.valSize = 128
	polCfg.concurrency = 32
	polCfg.duration = 4 * time.Second
	results, err := runPolicyComparison(polCfg)
	if err != nil {
		return fmt.Errorf("suite 5 (policies): %w", err)
	}
	if results["arc"].hitRate() <= results["fifo"].hitRate() ||
		results["lfu"].hitRate() <= results["lru"].hitRate() {
		return fmt.Errorf("suite 5 policy gate failed: fifo=%.2f%% lru=%.2f%% arc=%.2f%% lfu=%.2f%%",
			results["fifo"].hitRate(), results["lru"].hitRate(), results["arc"].hitRate(), results["lfu"].hitRate())
	}
	return nil
}

func runSoakSuite(base benchConfig, backend string) error {
	c := base
	c.spawn = 3
	c.rf = 2
	c.writeQuorum = 1
	c.backend = backend
	c.policy = "arc"
	c.maxBytes = 256 << 20
	c.keys = 300_000
	c.valSize = 256
	c.concurrency = 64
	c.dist = "zipf"
	c.workload = "mixed90"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	env, err := openClusterEnv(ctx, c)
	if err != nil {
		return err
	}
	defer env.cleanup()

	cli, err := client.New(ctx, client.Options{
		Discovery:         env.disc,
		ReplicationFactor: c.rf,
		ConnsPerPeer:      c.connsPerPeer,
		RequestTimeout:    5 * time.Second,
		TLS:               env.clientTLS,
		DialOptions:       env.dialOpts,
	})
	if err != nil {
		return err
	}
	defer func() { _ = cli.Close() }()

	keys, payload := buildDataset(c.keys, c.valSize)
	tPre := time.Now()
	if err := preload(ctx, cli, keys, payload); err != nil {
		return fmt.Errorf("preload 300k keys: %w", err)
	}
	fmt.Printf("\n### Backend: `%s` (preloaded %d keys in %s)\n", backend, c.keys, time.Since(tPre).Round(time.Millisecond))
	fmt.Println("| Window | QPS | p99 | p999 | HeapInuse (MiB) | HeapObjects | NumGC | PauseTotal (ms) | Errors |")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|---:|---:|")

	for w := range 3 {
		runtime.GC()
		var mBefore, mAfter runtime.MemStats
		runtime.ReadMemStats(&mBefore)

		c.duration = 5 * time.Second
		res, err := runWorkload(ctx, cli, c, keys, payload)
		if err != nil {
			return err
		}
		if res.errs > 0 {
			return fmt.Errorf("soak window %d had %d errors", w+1, res.errs)
		}

		runtime.ReadMemStats(&mAfter)
		deltaPauseMs := float64(mAfter.PauseTotalNs-mBefore.PauseTotalNs) / 1e6
		deltaGC := mAfter.NumGC - mBefore.NumGC
		heapMiB := float64(mAfter.HeapInuse) / (1 << 20)

		fmt.Printf("| %ds–%ds | %.0f | %s | %s | %.1f | %d | %d | %.2f | %d |\n",
			w*5, (w+1)*5, res.qps(),
			res.p99.Round(time.Microsecond), res.p999.Round(time.Microsecond),
			heapMiB, mAfter.HeapObjects, deltaGC, deltaPauseMs, res.errs)
	}
	return nil
}

func runChaosSuite(base benchConfig) error {
	c := base
	c.spawn = 3
	c.rf = 2
	c.writeQuorum = 1
	c.backend = "standard"
	c.policy = "arc"
	c.keys = 10000
	c.valSize = 128
	c.concurrency = 32
	c.dist = "zipf"
	c.workload = "chaos"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	env, err := openClusterEnv(ctx, c)
	if err != nil {
		return err
	}
	defer env.cleanup()

	cli, err := client.New(ctx, client.Options{
		Discovery:         env.disc,
		ReplicationFactor: c.rf,
		ConnsPerPeer:      c.connsPerPeer,
		RequestTimeout:    3 * time.Second,
		TLS:               env.clientTLS,
		DialOptions:       env.dialOpts,
	})
	if err != nil {
		return err
	}
	defer func() { _ = cli.Close() }()

	keys, payload := buildDataset(c.keys, c.valSize)
	if err := preload(ctx, cli, keys, payload); err != nil {
		return err
	}

	c.duration = 3 * time.Second
	pre, err := runWorkload(ctx, cli, c, keys, payload)
	if err != nil {
		return err
	}

	// Hard-kill Node 1 mid-flight during a 5s sustained workload window.
	go func() {
		time.Sleep(300 * time.Millisecond)
		env.killNode(0)
	}()

	c.duration = 5 * time.Second
	during, err := runWorkload(ctx, cli, c, keys, payload)
	if err != nil {
		return err
	}

	fmt.Println("| Phase | QPS | Ops | Errors | Error Rate | p50 | p99 |")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|")
	fmt.Printf("| Pre-crash (3 healthy nodes) | %.0f | %d | %d | %.4f%% | %s | %s |\n",
		pre.qps(), pre.ops, pre.errs, pre.errRate(),
		pre.p50.Round(time.Microsecond), pre.p99.Round(time.Microsecond))
	fmt.Printf("| Node 1 hard-kill + failover (5s) | %.0f | %d | %d | %.4f%% | %s | %s |\n",
		during.qps(), during.ops, during.errs, during.errRate(),
		during.p50.Round(time.Microsecond), during.p99.Round(time.Microsecond))

	if during.errRate() > 0.1 {
		return fmt.Errorf("chaos error rate %.4f%% exceeds 0.1%% gate", during.errRate())
	}
	return nil
}

func runPolicyComparison(cfg benchConfig) (map[string]benchResult, error) {
	if cfg.peers != "" || cfg.etcdEndpoints != "" {
		return nil, errors.New("-compare-policies requires spawning a local cluster (omit -peers and -etcd-endpoints)")
	}
	// Constrain per-node budget to ~25% of the replicated working set so eviction is active.
	entryBytes := int64(cfg.valSize + 112)
	nodes := max(cfg.spawn, 1)
	rf := min(max(cfg.rf, 1), nodes)
	constrained := max((int64(cfg.keys)*entryBytes*int64(rf))/int64(nodes)/4, 128<<10)

	cfg.maxBytes = constrained
	cfg.dist = "zipf"
	cfg.workload = "readthrough"

	fmt.Printf("Comparing policies under constrained memory (%d KiB/node, %d nodes, RF=%d, %d keys, Zipf s=1.1, %s)\n\n",
		constrained>>10, nodes, rf, cfg.keys, cfg.duration)
	fmt.Println("| Policy | QPS | Hit Rate | p50 | p99 | Errors |")
	fmt.Println("|---|---:|---:|---:|---:|---:|")

	out := make(map[string]benchResult, 4)
	for _, pol := range []string{"fifo", "lru", "arc", "lfu"} {
		c := cfg
		c.policy = pol
		res, err := runOnce(c)
		if err != nil {
			return nil, fmt.Errorf("policy %s failed: %w", pol, err)
		}
		if res.errs > 0 {
			return nil, fmt.Errorf("policy %s had %d errors", pol, res.errs)
		}
		out[pol] = res
		fmt.Printf("| `%s` | %.0f | %.2f%% | %s | %s | %d |\n",
			res.policy, res.qps(), res.hitRate(),
			res.p50.Round(time.Microsecond), res.p99.Round(time.Microsecond), res.errs)
	}
	return out, nil
}

func runOnce(cfg benchConfig) (benchResult, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	env, err := openClusterEnv(ctx, cfg)
	if err != nil {
		return benchResult{}, err
	}
	defer env.cleanup()

	cli, err := client.New(ctx, client.Options{
		Discovery:         env.disc,
		ReplicationFactor: cfg.rf,
		ConnsPerPeer:      cfg.connsPerPeer,
		RequestTimeout:    5 * time.Second,
		TLS:               env.clientTLS,
		DialOptions:       env.dialOpts,
	})
	if err != nil {
		return benchResult{}, fmt.Errorf("create client: %w", err)
	}
	defer func() { _ = cli.Close() }()

	keys, payload := buildDataset(cfg.keys, cfg.valSize)
	if cfg.workload != "set" && cfg.workload != "readthrough" {
		if err := preload(ctx, cli, keys, payload); err != nil {
			return benchResult{}, fmt.Errorf("preload: %w", err)
		}
	}

	if cfg.chaosKillAfter > 0 && env.killNode != nil {
		go func() {
			timer := time.NewTimer(cfg.chaosKillAfter)
			defer timer.Stop()
			select {
			case <-timer.C:
				env.killNode(0)
			case <-ctx.Done():
			}
		}()
	}

	return runWorkload(ctx, cli, cfg, keys, payload)
}

func runWorkload(ctx context.Context, cli *client.Client, cfg benchConfig, keys []string, payload []byte) (benchResult, error) {
	var (
		ops    atomic.Int64
		errs   atomic.Int64
		hits   atomic.Int64
		misses atomic.Int64
	)

	workerLats := make([][]time.Duration, cfg.concurrency)
	runCtx, stopRun := context.WithTimeout(ctx, cfg.duration)
	defer stopRun()

	var wg sync.WaitGroup
	start := time.Now()
	for w := range cfg.concurrency {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(id+1)*0x9e3779b97f4a7c15, uint64(time.Now().UnixNano())))
			var zipf *rand.Zipf
			if cfg.dist == "zipf" && cfg.keys > 1 {
				zipf = rand.NewZipf(rng, 1.1, 1.0, uint64(cfg.keys-1))
			}
			pickKey := func() string {
				if zipf != nil {
					return keys[zipf.Uint64()]
				}
				return keys[rng.IntN(len(keys))]
			}

			lats := make([]time.Duration, 0, 4096)
			for runCtx.Err() == nil {
				t0 := time.Now()
				var opErr error
				switch cfg.workload {
				case "get":
					_, found, err := cli.Get(runCtx, pickKey())
					opErr = err
					if err == nil {
						if found {
							hits.Add(1)
						} else {
							misses.Add(1)
						}
					}
				case "set":
					opErr = cli.Set(runCtx, pickKey(), payload, 0)
				case "mixed", "mixed90":
					threshold := 8
					if cfg.workload == "mixed90" {
						threshold = 9
					}
					if rng.IntN(10) < threshold {
						_, found, err := cli.Get(runCtx, pickKey())
						opErr = err
						if err == nil {
							if found {
								hits.Add(1)
							} else {
								misses.Add(1)
							}
						}
					} else {
						opErr = cli.Set(runCtx, pickKey(), payload, 0)
					}
				case "readthrough":
					k := pickKey()
					_, found, err := cli.Get(runCtx, k)
					opErr = err
					if err == nil {
						if found {
							hits.Add(1)
						} else {
							misses.Add(1)
							opErr = cli.Set(runCtx, k, payload, 0)
						}
					}
				case "batchget":
					batchKeys := pickDistinctKeys(pickKey, cfg.batch, len(keys))
					vals, err := cli.BatchGet(runCtx, batchKeys)
					opErr = err
					if err == nil {
						h := int64(len(vals))
						hits.Add(h)
						misses.Add(int64(len(batchKeys)) - h)
					}
				case "chaos":
					if rng.IntN(10) < 8 {
						_, found, err := cli.Get(runCtx, pickKey())
						opErr = err
						if err == nil && found {
							hits.Add(1)
						}
					} else {
						batchKeys := pickDistinctKeys(pickKey, 8, len(keys))
						vals, err := cli.BatchGet(runCtx, batchKeys)
						opErr = err
						if err == nil {
							hits.Add(int64(len(vals)))
						}
					}
				default:
					opErr = fmt.Errorf("unknown workload %q", cfg.workload)
				}

				if runCtx.Err() != nil && isDeadlineErr(opErr) {
					break
				}
				lats = append(lats, time.Since(t0))
				ops.Add(1)
				if opErr != nil {
					errs.Add(1)
				}
			}
			workerLats[id] = lats
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)

	allLats := make([]time.Duration, 0, ops.Load())
	for _, s := range workerLats {
		allLats = append(allLats, s...)
	}
	slices.Sort(allLats)

	return benchResult{
		policy:  cfg.policy,
		ops:     ops.Load(),
		errs:    errs.Load(),
		hits:    hits.Load(),
		misses:  misses.Load(),
		elapsed: elapsed,
		p50:     percentile(allLats, 0.50),
		p95:     percentile(allLats, 0.95),
		p99:     percentile(allLats, 0.99),
		p999:    percentile(allLats, 0.999),
	}, nil
}

func pickDistinctKeys(pick func() string, n, totalKeys int) []string {
	seen := make(map[string]struct{}, n)
	out := make([]string, 0, n)
	for len(out) < n && len(seen) < totalKeys {
		k := pick()
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	return out
}

func buildDataset(numKeys, valSize int) ([]string, []byte) {
	keys := make([]string, numKeys)
	for i := range keys {
		keys[i] = fmt.Sprintf("bench:key:%06d", i)
	}
	payload := make([]byte, valSize)
	for i := range payload {
		payload[i] = byte('a' + (i % 26))
	}
	return keys, payload
}

func preload(ctx context.Context, cli *client.Client, keys []string, payload []byte) error {
	var idx atomic.Int64
	var firstErr atomic.Value
	var wg sync.WaitGroup

	const workers = 64
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(idx.Add(1) - 1)
				if i >= len(keys) {
					return
				}
				if err := cli.Set(ctx, keys[i], payload, 0); err != nil {
					firstErr.CompareAndSwap(nil, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if v := firstErr.Load(); v != nil {
		return v.(error)
	}
	return nil
}

func openClusterEnv(ctx context.Context, cfg benchConfig) (*clusterEnv, error) {
	cliTLS := tlsutil.Config{
		CertFile:   cfg.tlsCert,
		KeyFile:    cfg.tlsKey,
		CAFile:     cfg.tlsCA,
		ServerName: cfg.tlsServerName,
	}
	switch {
	case cfg.etcdEndpoints != "":
		disc, err := discovery.NewEtcd(discovery.EtcdConfig{
			Endpoints:   splitCSV(cfg.etcdEndpoints),
			ServiceName: cfg.serviceName,
		})
		if err != nil {
			return nil, err
		}
		return &clusterEnv{
			disc:      disc,
			clientTLS: cliTLS,
			killNode:  func(int) {},
			cleanup:   func() { _ = disc.Close() },
		}, nil

	case cfg.peers != "":
		disc := discovery.NewStatic(splitCSV(cfg.peers)...)
		return &clusterEnv{
			disc:      disc,
			clientTLS: cliTLS,
			killNode:  func(int) {},
			cleanup:   func() { _ = disc.Close() },
		}, nil

	default:
		return spawnLocalCluster(ctx, cfg)
	}
}

func spawnLocalCluster(ctx context.Context, cfg benchConfig) (*clusterEnv, error) {
	backend, err := storage.ParseBackend(cfg.backend)
	if err != nil {
		return nil, err
	}
	policy, err := eviction.ParseKind(cfg.policy)
	if err != nil {
		return nil, err
	}
	quietLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var (
		srvTLS  tlsutil.Config
		cliTLS  tlsutil.Config
		certDir string
	)
	if cfg.mtls {
		certDir, err = os.MkdirTemp("", "ggcache-bench-tls-*")
		if err != nil {
			return nil, err
		}
		ca, sc, sk, cc, ck, err := generateBenchCerts(certDir)
		if err != nil {
			_ = os.RemoveAll(certDir)
			return nil, err
		}
		srvTLS = tlsutil.Config{CertFile: sc, KeyFile: sk, CAFile: ca}
		cliTLS = tlsutil.Config{CertFile: cc, KeyFile: ck, CAFile: ca, ServerName: "ggcache.local"}
	}

	n := max(cfg.spawn, 1)
	addrs := make([]string, n)
	listeners := make([]net.Listener, n)
	var dialOpts []grpc.DialOption

	switch cfg.transport {
	case "tcp":
		for i := range n {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return nil, fmt.Errorf("listen tcp: %w", err)
			}
			listeners[i] = lis
			addrs[i] = lis.Addr().String()
		}
	case "bufconn":
		const bufSize = 1 << 20
		bufListeners := make(map[string]*bufconn.Listener, n)
		for i := range n {
			name := fmt.Sprintf("bench-node-%d", i+1)
			bl := bufconn.Listen(bufSize)
			bufListeners[name] = bl
			listeners[i] = bl
			addrs[i] = "passthrough:///" + name
		}
		dialOpts = []grpc.DialOption{
			grpc.WithContextDialer(func(ctx context.Context, target string) (net.Conn, error) {
				bl := bufListeners[target]
				if bl == nil {
					return nil, fmt.Errorf("unknown bufconn target %q", target)
				}
				return bl.DialContext(ctx)
			}),
		}
		if !cfg.mtls {
			dialOpts = append(dialOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
		}
	default:
		return nil, fmt.Errorf("unknown transport %q (expected tcp or bufconn)", cfg.transport)
	}

	disc := discovery.NewStatic(addrs...)
	cancels := make([]context.CancelFunc, n)
	dones := make([]chan struct{}, n)

	for i := range n {
		srv, err := server.New(server.Config{
			AdvertiseAddr:     addrs[i],
			Backend:           backend,
			MaxBytes:          cfg.maxBytes,
			Policy:            policy,
			Shards:            64,
			VirtualNodes:      128,
			ConnsPerPeer:      cfg.connsPerPeer,
			ReplicationFactor: cfg.rf,
			WriteQuorum:       cfg.writeQuorum,
			SyncReplication:   true,
			ReadRepair:        true,
			PeerTimeout:       3 * time.Second,
			TLS:               srvTLS,
			PeerTLS:           cliTLS,
			Discovery:         disc,
			Registry:          prometheus.NewRegistry(),
			Logger:            quietLogger,
			DialOptions:       dialOpts,
		})
		if err != nil {
			for j := range i {
				cancels[j]()
				<-dones[j]
			}
			if certDir != "" {
				_ = os.RemoveAll(certDir)
			}
			return nil, err
		}
		nctx, ncancel := context.WithCancel(ctx)
		done := make(chan struct{})
		cancels[i] = ncancel
		dones[i] = done
		go func(lis net.Listener) {
			defer close(done)
			_ = srv.Serve(nctx, lis)
		}(listeners[i])
	}

	var killOnce sync.Once
	killNode := func(idx int) {
		if idx < 0 || idx >= n {
			return
		}
		killOnce.Do(func() {
			_ = listeners[idx].Close()
			cancels[idx]()
		})
	}

	cleanup := func() {
		for i := range n {
			cancels[i]()
		}
		for i := range n {
			<-dones[i]
		}
		_ = disc.Close()
		if certDir != "" {
			_ = os.RemoveAll(certDir)
		}
	}
	return &clusterEnv{
		disc:      disc,
		dialOpts:  dialOpts,
		clientTLS: cliTLS,
		killNode:  killNode,
		cleanup:   cleanup,
	}, nil
}

func generateBenchCerts(dir string) (caFile, srvCert, srvKey, cliCert, cliKey string, err error) {
	writePEM := func(name, typ string, der []byte) (string, error) {
		p := filepath.Join(dir, name)
		data := pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
		return p, os.WriteFile(p, data, 0o600)
	}

	caPriv, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		return
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ggcache-bench-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(crand.Reader, caTmpl, caTmpl, &caPriv.PublicKey, caPriv)
	if err != nil {
		return
	}
	caParsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		return
	}
	if caFile, err = writePEM("ca.crt", "CERTIFICATE", caDER); err != nil {
		return
	}

	issue := func(prefix, cn string, serial int64, ext x509.ExtKeyUsage) (string, string, error) {
		priv, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
		if err != nil {
			return "", "", err
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage:  []x509.ExtKeyUsage{ext},
			DNSNames:     []string{"ggcache.local", "localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(crand.Reader, tmpl, caParsed, &priv.PublicKey, caPriv)
		if err != nil {
			return "", "", err
		}
		keyDER, err := x509.MarshalECPrivateKey(priv)
		if err != nil {
			return "", "", err
		}
		cPath, err := writePEM(prefix+".crt", "CERTIFICATE", der)
		if err != nil {
			return "", "", err
		}
		kPath, err := writePEM(prefix+".key", "EC PRIVATE KEY", keyDER)
		return cPath, kPath, err
	}

	if srvCert, srvKey, err = issue("server", "ggcache.local", 2, x509.ExtKeyUsageServerAuth); err != nil {
		return
	}
	cliCert, cliKey, err = issue("client", "ggcache-bench-client", 3, x509.ExtKeyUsageClientAuth)
	return
}

func percentile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * q)
	return sorted[idx]
}

func printSingleResult(cfg benchConfig, r benchResult) {
	fmt.Printf("ggcache-bench (%s, transport=%s, backend=%s, policy=%s, dist=%s, keys=%d, val=%dB, c=%d, rf=%d, conns=%d, quorum=%d)\n",
		cfg.workload, cfg.transport, cfg.backend, cfg.policy, cfg.dist, cfg.keys, cfg.valSize, cfg.concurrency, cfg.rf, cfg.connsPerPeer, cfg.writeQuorum)
	fmt.Printf("  duration:  %s\n", r.elapsed.Round(time.Millisecond))
	fmt.Printf("  ops:       %d (errors: %d)\n", r.ops, r.errs)
	fmt.Printf("  qps:       %.1f req/s\n", r.qps())
	if r.hits+r.misses > 0 {
		fmt.Printf("  hit rate:  %.2f%% (%d hits / %d misses)\n", r.hitRate(), r.hits, r.misses)
	}
	fmt.Printf("  latency:   p50=%s  p95=%s  p99=%s  p999=%s\n",
		r.p50.Round(time.Microsecond),
		r.p95.Round(time.Microsecond),
		r.p99.Round(time.Microsecond),
		r.p999.Round(time.Microsecond),
	)
}

func isDeadlineErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if st, ok := status.FromError(e); ok && (st.Code() == codes.DeadlineExceeded || st.Code() == codes.Canceled) {
			return true
		}
	}
	return false
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}
