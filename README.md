<div align="center">

# ggcache

**High-performance, pure-gRPC distributed KV cache in Go — with lock-free topology routing, zero-GC arena storage, multi-replica LWW replication, and pluggable eviction**

[![Go Version](https://img.shields.io/badge/Go-1.23%2B-00ADD8?logo=go)](https://go.dev/)
[![CI](https://github.com/1055373165/ggcache/actions/workflows/ci.yml/badge.svg)](https://github.com/1055373165/ggcache/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/1055373165/ggcache)](https://goreportcard.com/report/github.com/1055373165/ggcache)
[![Protocol: gRPC](https://img.shields.io/badge/Protocol-gRPC%20%2F%20HTTP2-244c5a?logo=grpc)](api/ggcache/v1/ggcache.proto)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

[Overview](#overview) · [Features](#features) · [Architecture](#architecture) · [Quick Start](#quick-start) · [Go Client SDK](#go-client-sdk) · [Benchmarks](#benchmarks) · [Configuration](#configuration) · [Observability](#observability)

<br/>

![ggcache Architecture](docs/architecture.png)

</div>

---

## Overview

`ggcache` is a peer-to-peer distributed in-memory key-value cache built from the ground up on **gRPC** and **Go**. Every node in the cluster is symmetric (no master/worker bottleneck): peers form a consistent hash ring via pluggable service discovery (`etcd v3` or static peer lists), replicate writes across multiple owners using monotonic **Last-Write-Wins (LWW)** versioning and tombstones, and serve both a topology-aware **Smart Go SDK** and transparent server-side request forwarding.

### Why `ggcache`?

- **Zero-hop routing + zero-downtime failover**: `pkg/client` syncs the hash ring locally, maintains a lock-free pool of persistent HTTP/2 connections per peer (`ConnsPerPeer=4`), routes directly to the primary owner, and fails over to replicas transparently (`0.0000%` error rate across `323,719` ops during a live node crash).
- **Choice of storage engine (`standard` vs `arena`)**: Use `standard` for O(1) byte-weighted **ARC / LRU / LFU / FIFO** eviction with lock-free batched read promotions, or switch to `-backend=arena` for a zero-pointer byte ring buffer that cuts GC-scanned heap objects by ~145x and sustains **190.9k req/s** (`p99 = 1.02 ms`) on 3 nodes.
- **Production-ready primitives out of the box**: `BatchGet` replica failover, configurable `WriteQuorum`, version-preserving `ReadRepair` (`PeerService.Fetch`), TLS / mutual-TLS (`mTLS`), key/value/batch boundary guards, Prometheus + Grafana provisioning, and `pprof`.

---

## Features

- **Transport & Security**
  - Pure gRPC (`CacheService` + `PeerService`) with tuned HTTP/2 flow-control windows (`1 MiB` stream / `4 MiB` conn), `NumStreamWorkers`, keepalive, gRPC Health Checking, and server reflection.
  - Lock-free `atomic.Pointer[topology]` snapshot with multi-connection round-robin pooling (`ConnsPerPeer = 4` by default).
  - Full **TLS & mTLS** support across client-to-node and node-to-node (`PeerTLS`) channels via [`pkg/tlsutil`](pkg/tlsutil/tlsutil.go).
- **Replication & Consistency**
  - Configurable `ReplicationFactor` (`R` distinct clockwise owners on the `xxhash64` consistent hash ring).
  - Monotonic nanosecond LWW versioning with tombstone propagation (`tombstone_ttl`) so stale writes cannot resurrect deleted keys.
  - Configurable `WriteQuorum` (enforces synchronous replica `Apply` acks when `> 1`) and version-preserving `ReadRepair` (`PeerService.Fetch` on replica read miss).
- **Storage Engines & Eviction**
  - **64-shard `standard` engine**: `sync.RWMutex` read path + 64-slot `atomic.Pointer` lock-free batched promotion buffer; pluggable O(1) byte-weighted **ARC**, **LRU**, **LFU**, and **FIFO** policies.
  - **64-shard `arena` engine (`-backend=arena`)**: Pre-allocated `[]byte` ring buffer + `map[uint64]uint32` index (zero Go pointers, GC `noscan`) with both lazy and active TTL expiration.
  - Configurable safety bounds: `max_key_bytes` (`1 KiB`), `max_value_bytes` (`4 MiB`), and `max_batch_keys` (`1000`).
- **Pluggable Discovery & Observability**
  - [`pkg/discovery.Discovery`](pkg/discovery/discovery.go) interface with **etcd v3** (5s lease keepalive, immediate revoke on graceful shutdown, prefix watch) and **static** peer lists for local dev and tests.
  - Pre-resolved Prometheus counters/histograms, live `storeCollector` (including ARC `T1`/`T2`/`B1`/`B2`/`p` gauges), pre-provisioned Grafana dashboard, and optional `pprof`.

---

## Architecture

`ggcache` separates cluster membership (`pkg/discovery`), ring & connection management (`internal/cluster`), RPC routing/replication (`internal/server`), and sharded local storage (`internal/storage` + `internal/eviction`) behind clean interfaces.

<details>
<summary>View component interaction diagram (Mermaid)</summary>

```mermaid
flowchart LR
    subgraph Clients
        SDK["Smart Client SDK<br/>lock-free ring · 4-conn pool · failover"]
        CLI["ggcache-cli / ggcache-bench"]
    end

    subgraph Cluster["ggcache P2P Cluster (gRPC + optional mTLS)"]
        N1["Node 1 :9001<br/>Sharded Store (Standard / Arena)"]
        N2["Node 2 :9002<br/>Sharded Store"]
        N3["Node 3 :9003<br/>Sharded Store"]
        N1 <-->|"Forward & PeerService (Apply / Fetch)"| N2
        N2 <-->|"Forward & PeerService (Apply / Fetch)"| N3
        N1 <-->|"Forward & PeerService (Apply / Fetch)"| N3
    end

    DISC[("Discovery<br/>etcd v3 / Static")]
    PROM["Prometheus :9090"]
    GRAF["Grafana :3000"]

    SDK -->|"direct to primary / replica failover"| Cluster
    CLI --> Cluster
    SDK -.->|"Watch"| DISC
    Cluster <-->|"Register / Watch"| DISC
    PROM -->|"scrape /metrics"| Cluster
    GRAF --> PROM
```

</details>

| Component | Package / File | Responsibility |
|---|---|---|
| Protobuf / gRPC IDL | [`api/ggcache/v1/ggcache.proto`](api/ggcache/v1/ggcache.proto) | Defines `CacheService` (`Get`, `BatchGet`, `Set`, `Delete`) and `PeerService` (`Apply`, `Fetch`) |
| Consistent Hash Ring | [`internal/ring/ring.go`](internal/ring/ring.go) | Immutable `xxhash64` ring (128 vnodes/node) with zero-alloc `IsOwner` fast path |
| Cluster Manager | [`internal/cluster/manager.go`](internal/cluster/manager.go) | Lock-free `topology` snapshot and round-robin multi-connection peer pools |
| gRPC Node Server | [`internal/server/server.go`](internal/server/server.go) | Request validation, forwarding (`x-ggcache-forwarded`), quorum replication, read repair |
| Sharded KV Store | [`internal/storage/store.go`](internal/storage/store.go) · [`arena.go`](internal/storage/arena.go) | `RWMutex` + batched promotion standard store and zero-pointer `arena` ring buffer |
| Eviction Policies | [`internal/eviction/eviction.go`](internal/eviction/eviction.go) | O(1) byte-weighted `arc`, `lru`, `lfu`, and `fifo` implementations |
| Smart Client SDK | [`pkg/client/client.go`](pkg/client/client.go) | Primary fast-path routing, parallel `BatchGet`, automatic replica failover |
| Service Discovery | [`pkg/discovery/discovery.go`](pkg/discovery/discovery.go) | `Discovery` interface with `etcd` v3 and `static` backends |
| TLS / mTLS Helpers | [`pkg/tlsutil/tlsutil.go`](pkg/tlsutil/tlsutil.go) | Server and client TLS/mTLS `TransportCredentials` builders |
| Instrumentation | [`internal/metrics/metrics.go`](internal/metrics/metrics.go) | Pre-resolved Prometheus collectors + live store/ARC scraper |

---

## Quick Start

### Option 1: Docker Compose (etcd + 3 nodes + Prometheus + Grafana)

```bash
git clone https://github.com/1055373165/ggcache.git
cd ggcache
make docker-up
```

| Service | Address |
|---|---|
| `ggcache` nodes (gRPC) | `localhost:9001`, `localhost:9002`, `localhost:9003` |
| Prometheus | `http://localhost:9090` |
| Grafana (`admin` / `admin`) | `http://localhost:3000` |
| `pprof` | `http://localhost:6060..6062/debug/pprof/` |

Tear down the stack with `make docker-down`.

### Option 2: Local Static Cluster (zero external dependencies)

```bash
make build

./bin/ggcache -addr=:9001 -advertise=127.0.0.1:9001 -peers=127.0.0.1:9001,127.0.0.1:9002 -metrics-addr=:2112 &
./bin/ggcache -addr=:9002 -advertise=127.0.0.1:9002 -peers=127.0.0.1:9001,127.0.0.1:9002 -metrics-addr=:2113 &

# Read, write, batch-read, and delete via ggcache-cli
./bin/ggcache-cli -peers=127.0.0.1:9001,127.0.0.1:9002 set -ttl=1m user:1 alice
./bin/ggcache-cli -peers=127.0.0.1:9001,127.0.0.1:9002 get user:1
./bin/ggcache-cli -peers=127.0.0.1:9001,127.0.0.1:9002 mget user:1 user:2
./bin/ggcache-cli -peers=127.0.0.1:9001,127.0.0.1:9002 del user:1
```

---

## Go Client SDK

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/1055373165/ggcache/pkg/client"
	"github.com/1055373165/ggcache/pkg/discovery"
)

func main() {
	ctx := context.Background()

	disc, err := discovery.NewEtcd(discovery.EtcdConfig{
		Endpoints:   []string{"127.0.0.1:2379"},
		ServiceName: "ggcache",
	})
	if err != nil {
		log.Fatal(err)
	}
	defer disc.Close()

	cli, err := client.New(ctx, client.Options{
		Discovery:         disc,
		ReplicationFactor: 2,
		ConnsPerPeer:      4,
		RequestTimeout:    2 * time.Second,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer cli.Close()

	if err := cli.Set(ctx, "session:42", []byte("active"), 5*time.Minute); err != nil {
		log.Fatal(err)
	}

	val, found, err := cli.Get(ctx, "session:42")
	fmt.Println(string(val), found, err)

	batch, err := cli.BatchGet(ctx, []string{"session:42", "session:99"})
	fmt.Println(len(batch), err)

	if err := cli.Delete(ctx, "session:42"); err != nil {
		log.Fatal(err)
	}
}
```

---

## Benchmarks

Full 5-suite certification report generated by `./bin/ggcache-bench -certify` on **Apple M3 Pro (12 cores, Go 1.23.3, real loopback TCP, 3 nodes, `RF=2`, `ConnsPerPeer=4`)** — see [`docs/benchmarks.md`](docs/benchmarks.md) for full soak windows and methodology.

| Suite / Workload | Configuration | Throughput | Hit / Error Rate | p50 | p99 | p999 |
|---|---|---:|---:|---:|---:|---:|
| `get` (Zipf, `c=64`) | `arena` | **190,911 req/s** | 100% hit / 0% err | 293 µs | 1.02 ms | 2.03 ms |
| `get` (Zipf, `c=64`) | `standard` / `arc` | **110,960 req/s** | 100% hit / 0% err | 394 µs | 3.46 ms | 8.56 ms |
| `batchget` (×16, `c=64`) | `standard` / `arc` | **36,038 req/s** (576,614 keys/s) | 100% hit / 0% err | 1.33 ms | 6.00 ms | 22.50 ms |
| `mixed` (80/20, `c=64`) | `standard` / `arc` | **125,034 req/s** | 100% hit / 0% err | 392 µs | 2.60 ms | 3.70 ms |
| `get` (mTLS + `WriteQuorum=2`) | `standard` / `arc` | **167,767 req/s** | 0% err | 300 µs | 2.07 ms | 3.49 ms |
| `mixed` (mTLS + `WriteQuorum=2`) | `standard` / `arc` | **123,000 req/s** | 0% err | 403 µs | 2.61 ms | 3.61 ms |
| 300k-key soak (90/10, 15 s) | `arena` (256 MiB/node) | **166.8k–169.2k req/s** | 0% err | — | 1.08–1.11 ms | 1.76–2.18 ms |
| Chaos live node crash (5 s) | 3→2 nodes, `RF=2`, `c=32` | **64,742 req/s** | **0.0000% err** (`323,719` ops) | 285 µs | 3.16 ms | — |

**Constrained-memory Zipf policy comparison** (195 KiB/node budget, ~25% of 5,000-key working set, `readthrough`, `c=32`):

`fifo` **82.51%** (`69.3k req/s`) → `lru` **87.27%** (`92.2k req/s`) → `arc` **89.93%** (`104.3k req/s`) → `lfu` **91.68%** (`107.0k req/s`).

Reproduce locally:

```bash
make build
./bin/ggcache-bench -certify
```

---

## Configuration

See [`configs/config.example.yaml`](configs/config.example.yaml) for the complete YAML schema. Every option can be overridden via CLI flags (`-config`, `-addr`, `-advertise`, `-backend`, `-policy`, `-max-bytes`, `-replication-factor`, `-conns-per-peer`, `-write-quorum`, `-read-repair`, `-discovery`, `-etcd-endpoints`, `-peers`, `-tls-cert`, `-tls-key`, `-tls-ca`, `-metrics-addr`, `-pprof-addr`, `-log-level`).

| Backend / Policy | Complexity | Notes |
|---|---|---|
| `standard` + `arc` (default) | O(1) | Byte-weighted Adaptive Replacement Cache balancing recency (`T1`/`B1`) and frequency (`T2`/`B2`) |
| `standard` + `lru` | O(1) | Least Recently Used via intrusive doubly linked list + batched lock-free read promotions |
| `standard` + `lfu` | O(1) | Least Frequently Used via frequency buckets with LRU tie-breaking |
| `standard` + `fifo` | O(1) | First-In, First-Out insertion order |
| `arena` | O(1) | Zero-pointer ring-buffer byte slab + `map[uint64]uint32` index for minimal GC pause |

---

## Observability

When `-metrics-addr` is enabled, each node exposes Prometheus metrics at `/metrics`:

- **RPCs & Latency**: `ggcache_requests_total{node,op,status}`, `ggcache_request_duration_seconds{node,op}`
- **Cache & Eviction**: `ggcache_hits_total{node}`, `ggcache_misses_total{node}`, `ggcache_evictions_total{node}`, `ggcache_items{node}`, `ggcache_size_bytes{node}`
- **Cluster & Replication**: `ggcache_peers{node}`, `ggcache_forwards_total{node,op}`, `ggcache_replications_total{node,status}`, `ggcache_read_repairs_total{node}`
- **ARC Internals**: `ggcache_arc_{t1,t2,b1,b2}_items{node}`, `ggcache_arc_target_p_bytes{node}`

Grafana (`http://localhost:3000` in Docker Compose) automatically provisions [`deploy/grafana/provisioning/dashboards/ggcache.json`](deploy/grafana/provisioning/dashboards/ggcache.json). Enabling `-pprof-addr` exposes Go runtime profiles under `/debug/pprof/`.

---

## Project Layout

```text
.
├── api/ggcache/v1/          # Protobuf schema & generated gRPC stubs (CacheService, PeerService)
├── cmd/
│   ├── ggcache/             # Cache node binary
│   ├── ggcache-cli/         # Command-line client
│   └── ggcache-bench/       # Multi-node TCP/bufconn certification benchmark tool
├── configs/                 # Example YAML configuration
├── deploy/                  # Prometheus & Grafana provisioning
├── docs/
│   ├── architecture.png     # System architecture diagram
│   └── benchmarks.md        # Full 5-suite benchmark certification report
├── internal/
│   ├── cluster/             # Lock-free atomic topology & multi-connection gRPC pool
│   ├── config/              # YAML config loader
│   ├── eviction/            # Intrusive O(1) LRU, LFU, FIFO, and ARC policies
│   ├── metrics/             # Pre-resolved Prometheus collectors
│   ├── ring/                # Immutable lock-free consistent hash ring (xxhash64)
│   ├── server/              # gRPC server, forwarding, quorum replication, read repair
│   └── storage/             # Sharded KV store (standard + zero-pointer arena backends)
├── pkg/
│   ├── client/              # Topology-aware smart Go SDK with replica failover
│   ├── discovery/           # Discovery interface + etcd v3 & static implementations
│   └── tlsutil/             # TLS / mTLS transport credential helpers
├── Dockerfile · docker-compose.yml · Makefile · buf.yaml · .golangci.yml
```

---

## Development & Contributing

```bash
make build   # build ggcache, ggcache-cli, and ggcache-bench into bin/
make test    # go test -race -count=1 ./...
make bench   # storage & eviction microbenchmarks
make lint    # go vet ./... + golangci-lint run
make proto   # buf lint + buf generate
```

Contributions are welcome:

1. Fork the repository and create a feature branch (`git checkout -b feat/my-change`).
2. Follow [Conventional Commits](https://www.conventionalcommits.org/) (`feat:`, `fix:`, `perf:`, `docs:`).
3. Ensure `go test -race -count=1 ./...`, `go vet ./...`, `golangci-lint run`, and `buf lint` pass before opening a Pull Request.

---

## License

Licensed under the [MIT License](LICENSE).
