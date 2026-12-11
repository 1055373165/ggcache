// Command ggcache-cli is a command-line client for interacting with a ggcache cluster.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/1055373165/ggcache/pkg/client"
	"github.com/1055373165/ggcache/pkg/discovery"
	"github.com/1055373165/ggcache/pkg/tlsutil"
)

func main() {
	var (
		peers         = flag.String("peers", "127.0.0.1:9001", "comma-separated static peer addresses")
		etcdEndpoints = flag.String("etcd-endpoints", "", "comma-separated etcd endpoints (overrides -peers)")
		serviceName   = flag.String("service-name", "ggcache", "etcd service prefix")
		ttl           = flag.Duration("ttl", 0, "TTL for set command (e.g. 30s, 5m)")
		timeout       = flag.Duration("timeout", 3*time.Second, "per-request timeout")
		tlsCert       = flag.String("tls-cert", "", "client TLS certificate file (mTLS)")
		tlsKey        = flag.String("tls-key", "", "client TLS private key file (mTLS)")
		tlsCA         = flag.String("tls-ca", "", "CA certificate file to verify server")
		tlsServerName = flag.String("tls-server-name", "", "override TLS server name verification")
		tlsSkipVerify = flag.Bool("tls-skip-verify", false, "skip TLS certificate verification")
	)
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: ggcache-cli [flags] <get|set|del|mget> [args...]\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	args := flag.Args()
	if len(args) < 2 {
		flag.Usage()
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	var opts client.Options
	opts.RequestTimeout = *timeout
	opts.TLS = tlsutil.Config{
		CertFile:           *tlsCert,
		KeyFile:            *tlsKey,
		CAFile:             *tlsCA,
		ServerName:         *tlsServerName,
		InsecureSkipVerify: *tlsSkipVerify,
	}
	if *etcdEndpoints != "" {
		disc, err := discovery.NewEtcd(discovery.EtcdConfig{
			Endpoints:   splitCSV(*etcdEndpoints),
			ServiceName: *serviceName,
		})
		if err != nil {
			fatal(err)
		}
		defer func() { _ = disc.Close() }()
		opts.Discovery = disc
	} else {
		opts.StaticPeers = splitCSV(*peers)
	}

	cli, err := client.New(ctx, opts)
	if err != nil {
		fatal(err)
	}
	defer func() { _ = cli.Close() }()

	switch strings.ToLower(args[0]) {
	case "get":
		val, found, err := cli.Get(ctx, args[1])
		if err != nil {
			fatal(err)
		}
		if !found {
			fmt.Println("(nil)")
			return
		}
		fmt.Println(string(val))

	case "set":
		if len(args) < 3 {
			fatal(fmt.Errorf("set requires <key> <value>"))
		}
		if err := cli.Set(ctx, args[1], []byte(args[2]), *ttl); err != nil {
			fatal(err)
		}
		fmt.Println("OK")

	case "del", "delete":
		if err := cli.Delete(ctx, args[1]); err != nil {
			fatal(err)
		}
		fmt.Println("OK")

	case "mget", "batchget":
		vals, err := cli.BatchGet(ctx, args[1:])
		if err != nil {
			fatal(err)
		}
		for _, k := range args[1:] {
			if v, ok := vals[k]; ok {
				fmt.Printf("%s = %s\n", k, string(v))
			} else {
				fmt.Printf("%s = (nil)\n", k)
			}
		}

	default:
		fatal(fmt.Errorf("unknown command %q (expected get, set, del, mget)", args[0]))
	}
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

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	os.Exit(1)
}
