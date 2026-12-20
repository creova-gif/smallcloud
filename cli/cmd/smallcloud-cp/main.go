// Command smallcloud-cp serves the hosted control plane: accounts, orgs,
// daemon links, the long-poll tunnel, billing, metering, and the console.
//
// Environment:
//
//	SMALLCLOUD_CP_ADDR        listen address (default 127.0.0.1:9100)
//	SMALLCLOUD_CP_STATE       state file path (default ~/.smallcloud-cp/state.json)
//	SMALLCLOUD_CP_STORE       state backend: json (default) | sqlite[:path] | postgres://dsn
//	SMALLCLOUD_STRIPE_WEBHOOK_SECRET  whsec_ for /v1/webhooks/stripe
//	STRIPE_SECRET_KEY / STRIPE_PRICE_ID   subscription checkout (POST /v1/billing/checkout)
//	SMALLCLOUD_CP_PUBLIC_URL  base URL for checkout redirects + github-app manifest flow (default http://addr)
//	SMALLCLOUD_GITHUB_OAUTH_CLIENT_ID / _SECRET  CP's GitHub OAuth app creds — enable the EXP-F hosted GitHub App flow
//	SMALLCLOUD_GITHUB_API     GitHub API base override (tests/GHE; default https://api.github.com)
//	SMALLCLOUD_HOSTED_COMPUTE "true" flips the THREAT_MODEL §4.2 hosted gate —
//	                        only set once compute isolation actually exists
//	SMALLCLOUD_TLS_CERT / SMALLCLOUD_TLS_KEY  serve TLS (pair, or neither)
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/creova-gif/smallcloud/cp"
)

func main() {
	os.Exit(run())
}

func run() int {
	addr := strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_ADDR"))
	if addr == "" {
		addr = "127.0.0.1:9100"
	}
	statePath := strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_STATE"))
	if statePath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "smallcloud-cp: %v\n", err)
			return 1
		}
		statePath = filepath.Join(home, ".smallcloud-cp", "state.json")
	}

	store, err := cp.NewStoreFromEnv(statePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "smallcloud-cp: %v\n", err)
		return 1
	}
	// Read replicas (SMALLCLOUD_CP_ROLE=reader) poll the versioned
	// backend for new snapshots; refresh failures are logged, never
	// fatal — stale reads beat no reads, and /healthz exposes the lag
	// via state_version.
	refreshDone := make(chan struct{})
	defer close(refreshDone)
	if store.IsReadOnly() {
		interval := 2 * time.Second
		if v := strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_REFRESH_MS")); v != "" {
			if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
				interval = time.Duration(ms) * time.Millisecond
			}
		}
		fmt.Fprintf(os.Stderr, "smallcloud-cp: read replica — refreshing state every %s\n", interval)
		go func() {
			t := time.NewTicker(interval)
			defer t.Stop()
			for {
				select {
				case <-refreshDone:
					return
				case <-t.C:
					if err := store.Refresh(); err != nil {
						fmt.Fprintf(os.Stderr, "smallcloud-cp: state refresh failed: %v\n", err)
					}
				}
			}
		}()
	}
	srv := cp.NewServer(store)
	if secret := strings.TrimSpace(os.Getenv("SMALLCLOUD_STRIPE_WEBHOOK_SECRET")); secret != "" {
		srv.SetStripeSecret(secret)
	}
	if key := strings.TrimSpace(os.Getenv("STRIPE_SECRET_KEY")); key != "" {
		price := strings.TrimSpace(os.Getenv("STRIPE_PRICE_ID"))
		pub := strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_PUBLIC_URL"))
		if pub == "" {
			pub = "http://" + addr
		}
		srv.SetStripeCheckout(cp.StripeCheckout{SecretKey: key, PriceID: price, PublicURL: pub})
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("SMALLCLOUD_HOSTED_COMPUTE")), "true") {
		srv.SetHostedEnabled(true)
		fmt.Fprintln(os.Stderr, "smallcloud-cp: hosted compute ENABLED — ensure THREAT_MODEL §4.2 isolation is in place")
	} else {
		fmt.Fprintln(os.Stderr, "smallcloud-cp: hosted compute gated off (SMALLCLOUD_HOSTED_COMPUTE)")
	}
	// Managed replica buckets need a real object-storage backend —
	// without one the CP reports not-configured rather than handing
	// daemons placeholder credentials that cannot reach storage.
	ms := &cp.ManagedStorage{
		Bucket:    strings.TrimSpace(os.Getenv("SMALLCLOUD_S3_BUCKET")),
		Region:    strings.TrimSpace(os.Getenv("SMALLCLOUD_S3_REGION")),
		Endpoint:  strings.TrimSpace(os.Getenv("SMALLCLOUD_S3_ENDPOINT")),
		AccessKey: strings.TrimSpace(os.Getenv("SMALLCLOUD_S3_ACCESS_KEY")),
		SecretKey: strings.TrimSpace(os.Getenv("SMALLCLOUD_S3_SECRET_KEY")),
	}
	if ms.Configured() {
		srv.SetManagedStorage(ms)
		fmt.Fprintf(os.Stderr, "smallcloud-cp: managed replica storage enabled (bucket %s)\n", ms.Bucket)
		if os.Getenv("SMALLCLOUD_S3_SHARED_CREDS") == "1" {
			srv.SetSharedBucketCreds(true)
			fmt.Fprintln(os.Stderr, "smallcloud-cp: WARNING — SMALLCLOUD_S3_SHARED_CREDS=1 hands bucket-wide S3 credentials to linked daemons; any tenant can read every org's replica prefix")
		} else {
			fmt.Fprintln(os.Stderr, "smallcloud-cp: managed bucket credentials restricted to hosted-compute daemons (set SMALLCLOUD_S3_SHARED_CREDS=1 to share with linked daemons)")
		}
	} else {
		fmt.Fprintln(os.Stderr, "smallcloud-cp: managed replica storage disabled (set SMALLCLOUD_S3_BUCKET/ACCESS_KEY/SECRET_KEY to enable)")
	}

	if exportDir := strings.TrimSpace(os.Getenv("SMALLCLOUD_EXPORT_DIR")); exportDir != "" {
		srv.SetExportDir(exportDir)
		fmt.Fprintf(os.Stderr, "smallcloud-cp: export staging dir %s\n", exportDir)
	}

	// EXP-F P2: hosted GitHub App flow — per-org Apps created via the
	// manifest flow, OAuth install redirects, and CP-side installation
	// token vending so hosted daemons never hold the App private key.
	// Requires the CP's own GitHub OAuth app credentials (used only to
	// authenticate /app-manifests/{code}/conversions).
	ghPub := strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_PUBLIC_URL"))
	if ghPub == "" {
		ghPub = "http://" + addr
	}
	srv.SetGitHubAppConfig(cp.GitHubAppConfig{
		APIBase:      strings.TrimSpace(os.Getenv("SMALLCLOUD_GITHUB_API")),
		PublicURL:    ghPub,
		ClientID:     strings.TrimSpace(os.Getenv("SMALLCLOUD_GITHUB_OAUTH_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(os.Getenv("SMALLCLOUD_GITHUB_OAUTH_CLIENT_SECRET")),
	})
	if strings.TrimSpace(os.Getenv("SMALLCLOUD_GITHUB_OAUTH_CLIENT_ID")) != "" {
		fmt.Fprintln(os.Stderr, "smallcloud-cp: github app flow enabled (/v1/github-app/*)")
	} else {
		fmt.Fprintln(os.Stderr, "smallcloud-cp: github app flow disabled (set SMALLCLOUD_GITHUB_OAUTH_CLIENT_ID/SECRET to enable)")
	}

	tlsCert := strings.TrimSpace(os.Getenv("SMALLCLOUD_TLS_CERT"))
	tlsKey := strings.TrimSpace(os.Getenv("SMALLCLOUD_TLS_KEY"))
	if (tlsCert == "") != (tlsKey == "") {
		fmt.Fprintln(os.Stderr, "smallcloud-cp: SMALLCLOUD_TLS_CERT and SMALLCLOUD_TLS_KEY must be set together")
		return 1
	}
	if host, _, err := net.SplitHostPort(addr); err == nil && host != "127.0.0.1" && host != "::1" && host != "localhost" && tlsCert == "" {
		fmt.Fprintln(os.Stderr, "warning: non-loopback bind without TLS — account and tunnel credentials travel cleartext; set SMALLCLOUD_TLS_CERT/SMALLCLOUD_TLS_KEY or terminate TLS upstream")
	}

	// Tunnel polls hold a request open for the poll window (~25s); slow
	// relays (deploys, source uploads) run synchronously on the daemon
	// and legitimately hold a request for the 15min relay deadline, so
	// the write deadline must exceed it with margin. Read/header
	// deadlines still stop slowloris-style connection exhaustion.
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      20 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "smallcloud-cp: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "smallcloud-cp: listening on %s (state %s, console /console)\n", ln.Addr(), statePath)

	serveErr := make(chan error, 1)
	go func() {
		if tlsCert != "" {
			serveErr <- httpSrv.ServeTLS(ln, tlsCert, tlsKey)
		} else {
			serveErr <- httpSrv.Serve(ln)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sig:
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
		store.Close()
		return 0
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "smallcloud-cp: %v\n", err)
			return 1
		}
		return 0
	}
}
