package server_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	ggcachev1 "github.com/1055373165/ggcache/api/ggcache/v1"
	"github.com/1055373165/ggcache/internal/eviction"
	"github.com/1055373165/ggcache/internal/ring"
	"github.com/1055373165/ggcache/internal/server"
	"github.com/1055373165/ggcache/pkg/client"
	"github.com/1055373165/ggcache/pkg/discovery"
	"github.com/1055373165/ggcache/pkg/tlsutil"
)

type testNode struct {
	addr   string
	cancel context.CancelFunc
	done   chan struct{}
	reg    *prometheus.Registry
}

type testCluster struct {
	nodes    []*testNode
	disc     *discovery.Static
	dialOpts []grpc.DialOption
}

func startCluster(t *testing.T, n, replicationFactor int) *testCluster {
	t.Helper()
	return startClusterWith(t, n, false, func(cfg *server.Config) {
		cfg.ReplicationFactor = replicationFactor
	})
}

func startClusterWith(t *testing.T, n int, tlsEnabled bool, customize func(*server.Config)) *testCluster {
	t.Helper()

	const bufSize = 1 << 20
	var (
		mu        sync.RWMutex
		listeners = make(map[string]*bufconn.Listener, n)
		addrs     = make([]string, n)
	)
	for i := range n {
		addr := fmt.Sprintf("passthrough:///node-%d", i+1)
		addrs[i] = addr
		listeners[fmt.Sprintf("node-%d", i+1)] = bufconn.Listen(bufSize)
	}

	dialerOpt := grpc.WithContextDialer(func(ctx context.Context, target string) (net.Conn, error) {
		mu.RLock()
		lis := listeners[target]
		mu.RUnlock()
		if lis == nil {
			return nil, fmt.Errorf("unknown bufconn target %q", target)
		}
		return lis.DialContext(ctx)
	})

	dialOpts := []grpc.DialOption{dialerOpt}
	if !tlsEnabled {
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	disc := discovery.NewStatic(addrs...)
	nodes := make([]*testNode, n)

	for i := range n {
		reg := prometheus.NewRegistry()
		cfg := server.Config{
			AdvertiseAddr:     addrs[i],
			MaxBytes:          16 << 20,
			Policy:            eviction.ARC,
			Shards:            16,
			VirtualNodes:      128,
			ReplicationFactor: 2,
			SyncReplication:   true,
			PeerTimeout:       2 * time.Second,
			Discovery:         disc,
			Registry:          reg,
			DialOptions:       dialOpts,
		}
		if customize != nil {
			customize(&cfg)
		}
		srv, err := server.New(cfg)
		if err != nil {
			t.Fatalf("server.New(%d): %v", i, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		lis := listeners[fmt.Sprintf("node-%d", i+1)]
		go func(lis net.Listener) {
			defer close(done)
			_ = srv.Serve(ctx, lis)
		}(lis)

		nodes[i] = &testNode{addr: addrs[i], cancel: cancel, done: done, reg: reg}
	}

	t.Cleanup(func() {
		for _, nd := range nodes {
			nd.cancel()
		}
		for _, nd := range nodes {
			<-nd.done
		}
	})

	return &testCluster{nodes: nodes, disc: disc, dialOpts: dialOpts}
}

func TestClusterSmartClientCRUDAndBatchGet(t *testing.T) {
	tc := startCluster(t, 3, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cli, err := client.New(ctx, client.Options{
		Discovery:         tc.disc,
		ReplicationFactor: 2,
		DialOptions:       tc.dialOpts,
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	defer func() { _ = cli.Close() }()

	if len(cli.Peers()) != 3 {
		t.Fatalf("Peers() = %v, want 3", cli.Peers())
	}

	// Write 30 keys across the 3 nodes.
	keys := make([]string, 30)
	for i := range keys {
		keys[i] = fmt.Sprintf("item:%02d", i)
		if err := cli.Set(ctx, keys[i], []byte(fmt.Sprintf("val:%02d", i)), 0); err != nil {
			t.Fatalf("Set(%s): %v", keys[i], err)
		}
	}

	// Single Get verification.
	for i, k := range keys {
		val, found, err := cli.Get(ctx, k)
		if err != nil || !found || string(val) != fmt.Sprintf("val:%02d", i) {
			t.Fatalf("Get(%s) = (%q, %v, %v)", k, val, found, err)
		}
	}

	// BatchGet spans all 3 nodes in parallel.
	got, err := cli.BatchGet(ctx, append(keys, "does-not-exist"))
	if err != nil {
		t.Fatalf("BatchGet: %v", err)
	}
	if len(got) != len(keys) {
		t.Fatalf("BatchGet returned %d keys, want %d", len(got), len(keys))
	}

	// TTL expiration.
	if err := cli.Set(ctx, "ephemeral", []byte("soon-gone"), 80*time.Millisecond); err != nil {
		t.Fatalf("Set(ephemeral): %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	if _, found, err := cli.Get(ctx, "ephemeral"); err != nil || found {
		t.Fatalf("expected ephemeral to expire: found=%v err=%v", found, err)
	}

	// Delete propagates to replicas.
	if err := cli.Delete(ctx, keys[0]); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, found, err := cli.Get(ctx, keys[0]); err != nil || found {
		t.Fatalf("expected deleted key to be missing: found=%v err=%v", found, err)
	}

	// Verify Prometheus metrics are exposed cleanly on every node.
	for i, nd := range tc.nodes {
		mfs, err := nd.reg.Gather()
		if err != nil || len(mfs) == 0 {
			t.Fatalf("node %d Gather() = (%d, %v)", i, len(mfs), err)
		}
	}
}

func TestClusterForwardingAndReplicaFailover(t *testing.T) {
	tc := startCluster(t, 3, 2)
	addrs := []string{tc.nodes[0].addr, tc.nodes[1].addr, tc.nodes[2].addr}
	r := ring.New(128, addrs)

	// Pick a key and identify its primary, replica, and non-owner.
	key := "failover:key:alpha"
	owners := r.GetN(key, 2)
	primary := owners[0]
	var nonOwner string
	for _, a := range addrs {
		if a != owners[0] && a != owners[1] {
			nonOwner = a
			break
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Send Set directly to the non-owner node -> must transparently forward to primary & replicate.
	conn, err := grpc.NewClient(nonOwner, tc.dialOpts...)
	if err != nil {
		t.Fatalf("dial non-owner: %v", err)
	}
	defer func() { _ = conn.Close() }()

	rawClient := ggcachev1.NewCacheServiceClient(conn)
	if _, err := rawClient.Set(ctx, &ggcachev1.SetRequest{Key: key, Value: []byte("replicated-value")}); err != nil {
		t.Fatalf("forwarded Set: %v", err)
	}

	// Send Get to the non-owner node -> must transparently forward and return the value.
	resp, err := rawClient.Get(ctx, &ggcachev1.GetRequest{Key: key})
	if err != nil || !resp.GetFound() || string(resp.GetValue()) != "replicated-value" {
		t.Fatalf("forwarded Get = (%v, %v)", resp, err)
	}

	// Kill the primary node!
	for _, nd := range tc.nodes {
		if nd.addr == primary {
			nd.cancel()
			<-nd.done
			break
		}
	}

	// Smart client still has the old 3-node view, tries primary, fails over to replica, and succeeds!
	cli, err := client.New(ctx, client.Options{
		Discovery:         tc.disc,
		ReplicationFactor: 2,
		DialOptions:       tc.dialOpts,
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	defer func() { _ = cli.Close() }()

	val, found, err := cli.Get(ctx, key)
	if err != nil || !found || string(val) != "replicated-value" {
		t.Fatalf("Get after primary failure = (%q, %v, %v)", val, found, err)
	}

	// Concurrent reads against the surviving replica must be race-free.
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				v, ok, err := cli.Get(ctx, key)
				if err != nil || !ok || string(v) != "replicated-value" {
					t.Errorf("concurrent failover Get = (%q, %v, %v)", v, ok, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestClusterBatchGetFailover(t *testing.T) {
	tc := startCluster(t, 3, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cli, err := client.New(ctx, client.Options{
		Discovery:         tc.disc,
		ReplicationFactor: 2,
		DialOptions:       tc.dialOpts,
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	defer func() { _ = cli.Close() }()

	keys := make([]string, 30)
	for i := range keys {
		keys[i] = fmt.Sprintf("bget:%02d", i)
		if err := cli.Set(ctx, keys[i], []byte(fmt.Sprintf("val:%02d", i)), 0); err != nil {
			t.Fatalf("Set(%s): %v", keys[i], err)
		}
	}

	// Kill one node while keeping the client's 3-node ring untouched.
	tc.nodes[0].cancel()
	<-tc.nodes[0].done

	got, err := cli.BatchGet(ctx, keys)
	if err != nil {
		t.Fatalf("BatchGet with 1 dead node failed: %v", err)
	}
	if len(got) != len(keys) {
		t.Fatalf("BatchGet got %d keys, want %d", len(got), len(keys))
	}
}

func TestClusterWriteQuorum(t *testing.T) {
	tc := startClusterWith(t, 2, false, func(cfg *server.Config) {
		cfg.ReplicationFactor = 2
		cfg.WriteQuorum = 2
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cli, err := client.New(ctx, client.Options{
		Discovery:         tc.disc,
		ReplicationFactor: 2,
		DialOptions:       tc.dialOpts,
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	defer func() { _ = cli.Close() }()

	// Both owners alive -> quorum=2 succeeds.
	if err := cli.Set(ctx, "quorum:k1", []byte("v1"), 0); err != nil {
		t.Fatalf("Set with full quorum failed: %v", err)
	}

	// Kill one node -> quorum=2 cannot be met and must fail with Unavailable.
	tc.nodes[1].cancel()
	<-tc.nodes[1].done

	err = cli.Set(ctx, "quorum:k2", []byte("v2"), 0)
	if err == nil {
		t.Fatal("expected Set to fail when write quorum cannot be met")
	}
	if st, ok := status.FromError(unwrapRoot(err)); !ok || st.Code() != codes.Unavailable {
		t.Fatalf("expected Unavailable error, got: %v", err)
	}
}

func TestClusterReadRepair(t *testing.T) {
	tc := startClusterWith(t, 2, false, func(cfg *server.Config) {
		cfg.ReplicationFactor = 2
		cfg.ReadRepair = true
	})

	addrs := []string{tc.nodes[0].addr, tc.nodes[1].addr}
	r := ring.New(128, addrs)
	key := "repair:key:1"
	owners := r.GetN(key, 2)
	primary, replica := owners[0], owners[1]

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Write directly to primary using forwarded metadata so primary does not replicate
	// or wait — simpler: apply directly via PeerService.Apply ONLY on primary!
	pConn, err := grpc.NewClient(primary, tc.dialOpts...)
	if err != nil {
		t.Fatalf("dial primary: %v", err)
	}
	defer func() { _ = pConn.Close() }()

	_, err = ggcachev1.NewPeerServiceClient(pConn).Apply(ctx, &ggcachev1.ApplyRequest{
		Entries: []*ggcachev1.Entry{{
			Key:     key,
			Value:   []byte("repaired-val"),
			Version: 42,
		}},
	})
	if err != nil {
		t.Fatalf("primary Apply: %v", err)
	}

	// Read from replica: misses locally, fetches from primary, repairs replica, and returns value.
	rConn, err := grpc.NewClient(replica, tc.dialOpts...)
	if err != nil {
		t.Fatalf("dial replica: %v", err)
	}
	defer func() { _ = rConn.Close() }()

	resp, err := ggcachev1.NewCacheServiceClient(rConn).Get(ctx, &ggcachev1.GetRequest{Key: key})
	if err != nil || !resp.GetFound() || string(resp.GetValue()) != "repaired-val" {
		t.Fatalf("replica Get with read repair = (%v, %v)", resp, err)
	}

	// Kill primary: replica must now serve the repaired value locally!
	for _, nd := range tc.nodes {
		if nd.addr == primary {
			nd.cancel()
			<-nd.done
			break
		}
	}

	resp2, err := ggcachev1.NewCacheServiceClient(rConn).Get(ctx, &ggcachev1.GetRequest{Key: key})
	if err != nil || !resp2.GetFound() || string(resp2.GetValue()) != "repaired-val" {
		t.Fatalf("replica Get after primary death = (%v, %v)", resp2, err)
	}
}

func TestClusterBoundaryLimits(t *testing.T) {
	tc := startClusterWith(t, 1, false, func(cfg *server.Config) {
		cfg.ReplicationFactor = 1
		cfg.MaxKeyBytes = 16
		cfg.MaxValueBytes = 32
		cfg.MaxBatchKeys = 3
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cli, err := client.New(ctx, client.Options{
		Discovery:         tc.disc,
		ReplicationFactor: 1,
		DialOptions:       tc.dialOpts,
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	defer func() { _ = cli.Close() }()

	if err := cli.Set(ctx, "key-exceeding-sixteen-bytes", []byte("ok"), 0); status.Code(unwrapRoot(err)) != codes.InvalidArgument {
		t.Fatalf("oversized key err = %v, want InvalidArgument", err)
	}
	if err := cli.Set(ctx, "short", make([]byte, 64), 0); status.Code(unwrapRoot(err)) != codes.InvalidArgument {
		t.Fatalf("oversized value err = %v, want InvalidArgument", err)
	}
	if _, err := cli.BatchGet(ctx, []string{"a", "b", "c", "d"}); status.Code(unwrapRoot(err)) != codes.InvalidArgument {
		t.Fatalf("oversized batch err = %v, want InvalidArgument", err)
	}
}

func TestClusterMTLS(t *testing.T) {
	caFile, srvCert, srvKey, cliCert, cliKey := generateTestCerts(t, t.TempDir())
	srvTLS := tlsutil.Config{CertFile: srvCert, KeyFile: srvKey, CAFile: caFile}
	cliTLS := tlsutil.Config{CertFile: cliCert, KeyFile: cliKey, CAFile: caFile, ServerName: "ggcache.local"}

	tc := startClusterWith(t, 2, true, func(cfg *server.Config) {
		cfg.ReplicationFactor = 2
		cfg.TLS = srvTLS
		cfg.PeerTLS = cliTLS
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Valid mTLS client succeeds including cross-node replication.
	cli, err := client.New(ctx, client.Options{
		Discovery:         tc.disc,
		ReplicationFactor: 2,
		TLS:               cliTLS,
		DialOptions:       tc.dialOpts,
	})
	if err != nil {
		t.Fatalf("client.New mTLS: %v", err)
	}
	defer func() { _ = cli.Close() }()

	if err := cli.Set(ctx, "mtls:k", []byte("secret"), 0); err != nil {
		t.Fatalf("mTLS Set: %v", err)
	}
	val, found, err := cli.Get(ctx, "mtls:k")
	if err != nil || !found || string(val) != "secret" {
		t.Fatalf("mTLS Get = (%q, %v, %v)", val, found, err)
	}

	// Client without a client certificate must be rejected by mTLS server.
	unauthCli, err := client.New(ctx, client.Options{
		Discovery:         tc.disc,
		ReplicationFactor: 2,
		TLS:               tlsutil.Config{CAFile: caFile, ServerName: "ggcache.local"},
		DialOptions:       tc.dialOpts,
	})
	if err != nil {
		t.Fatalf("client.New unauth: %v", err)
	}
	defer func() { _ = unauthCli.Close() }()

	if _, _, err := unauthCli.Get(ctx, "mtls:k"); err == nil {
		t.Fatal("expected unauthenticated mTLS client to be rejected")
	}
}

func unwrapRoot(err error) error {
	for err != nil {
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return err
		}
		next := u.Unwrap()
		if next == nil {
			return err
		}
		err = next
	}
	return nil
}

func generateTestCerts(t *testing.T, dir string) (caFile, srvCert, srvKey, cliCert, cliKey string) {
	t.Helper()

	writePEM := func(name, typ string, der []byte) string {
		p := filepath.Join(dir, name)
		data := pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		return p
	}

	caPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ggcache-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caPriv.PublicKey, caPriv)
	if err != nil {
		t.Fatal(err)
	}
	caParsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caFile = writePEM("ca.crt", "CERTIFICATE", caDER)

	issue := func(prefix, cn string, serial int64, ext x509.ExtKeyUsage, dns []string) (string, string) {
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage:  []x509.ExtKeyUsage{ext},
			DNSNames:     dns,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caParsed, &priv.PublicKey, caPriv)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalECPrivateKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		return writePEM(prefix+".crt", "CERTIFICATE", der), writePEM(prefix+".key", "EC PRIVATE KEY", keyDER)
	}

	srvCert, srvKey = issue("server", "ggcache.local", 2, x509.ExtKeyUsageServerAuth, []string{"ggcache.local"})
	cliCert, cliKey = issue("client", "ggcache-client", 3, x509.ExtKeyUsageClientAuth, nil)
	return caFile, srvCert, srvKey, cliCert, cliKey
}
