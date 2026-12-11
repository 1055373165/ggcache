// Package config defines configuration for a ggcache server node.
package config

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/1055373165/ggcache/internal/eviction"
	"github.com/1055373165/ggcache/internal/storage"
	"github.com/1055373165/ggcache/pkg/tlsutil"
)

// Config is the top-level YAML configuration for a ggcache node.
type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Cache     CacheConfig     `yaml:"cache"`
	Cluster   ClusterConfig   `yaml:"cluster"`
	Discovery DiscoveryConfig `yaml:"discovery"`
	Metrics   MetricsConfig   `yaml:"metrics"`
	Pprof     PprofConfig     `yaml:"pprof"`
	LogLevel  string          `yaml:"log_level"`
}

// ServerConfig controls network binding and inbound TLS.
type ServerConfig struct {
	Addr          string         `yaml:"addr"`
	AdvertiseAddr string         `yaml:"advertise_addr"`
	TLS           tlsutil.Config `yaml:"tls"`
}

// CacheConfig controls local storage backend, capacity, eviction, and limits.
type CacheConfig struct {
	Backend         string        `yaml:"backend"` // "standard" or "arena"
	Policy          string        `yaml:"policy"`
	MaxBytes        int64         `yaml:"max_bytes"`
	Shards          int           `yaml:"shards"`
	CleanupInterval time.Duration `yaml:"cleanup_interval"`
	TombstoneTTL    time.Duration `yaml:"tombstone_ttl"`
	MaxKeyBytes     int           `yaml:"max_key_bytes"`
	MaxValueBytes   int           `yaml:"max_value_bytes"`
	MaxBatchKeys    int           `yaml:"max_batch_keys"`
}

// ClusterConfig controls consistent hashing, replication, and peer TLS.
type ClusterConfig struct {
	VirtualNodes      int            `yaml:"virtual_nodes"`
	ConnsPerPeer      int            `yaml:"conns_per_peer"`
	ReplicationFactor int            `yaml:"replication_factor"`
	WriteQuorum       int            `yaml:"write_quorum"`
	SyncReplication   bool           `yaml:"sync_replication"`
	ReadRepair        bool           `yaml:"read_repair"`
	PeerTimeout       time.Duration  `yaml:"peer_timeout"`
	PeerTLS           tlsutil.Config `yaml:"peer_tls"`
}

// DiscoveryConfig selects either "etcd" or "static" peer discovery.
type DiscoveryConfig struct {
	Type        string        `yaml:"type"` // "etcd" or "static"
	ServiceName string        `yaml:"service_name"`
	Endpoints   []string      `yaml:"endpoints"`
	LeaseTTL    time.Duration `yaml:"lease_ttl"`
	StaticPeers []string      `yaml:"static_peers"`
}

// MetricsConfig controls the optional Prometheus scrape endpoint.
type MetricsConfig struct {
	Addr string `yaml:"addr"`
}

// PprofConfig controls the optional pprof debug endpoint.
type PprofConfig struct {
	Addr string `yaml:"addr"`
}

// Default returns a Config with sensible production defaults.
func Default() Config {
	return Config{
		Server: ServerConfig{
			Addr: ":9001",
		},
		Cache: CacheConfig{
			Backend:         string(storage.BackendStandard),
			Policy:          string(eviction.ARC),
			MaxBytes:        64 << 20, // 64 MiB
			Shards:          64,
			CleanupInterval: 30 * time.Second,
			TombstoneTTL:    5 * time.Minute,
			MaxKeyBytes:     1024,    // 1 KiB
			MaxValueBytes:   4 << 20, // 4 MiB
			MaxBatchKeys:    1000,
		},
		Cluster: ClusterConfig{
			VirtualNodes:      128,
			ConnsPerPeer:      4,
			ReplicationFactor: 2,
			WriteQuorum:       1,
			SyncReplication:   true,
			ReadRepair:        true,
			PeerTimeout:       2 * time.Second,
		},
		Discovery: DiscoveryConfig{
			Type:        "static",
			ServiceName: "ggcache",
			LeaseTTL:    5 * time.Second,
		},
		LogLevel: "info",
	}
}

// Load reads a YAML file on top of Default(). If path is empty, Default() is returned.
func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("config: read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("config: parse %s: %w", path, err)
	}
	return cfg, nil
}
