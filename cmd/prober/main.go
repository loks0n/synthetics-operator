// Command prober executes HTTPProbe, DNSProbe, TCPProbe, and SMTPProbe runs. Stateless: pulls
// jobs from synthetics.probes.jobs via a NATS queue group and publishes
// results to synthetics.probes.results. Each job carries the spec it needs,
// so there is nothing to hydrate at startup. No Kubernetes API access.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-logr/logr"

	"github.com/loks0n/synthetics-operator/internal/natsbus"
	"github.com/loks0n/synthetics-operator/internal/prober"
	"github.com/loks0n/synthetics-operator/internal/probes"
)

func main() {
	var natsURL, deniedNetworks, cipherSuites string
	var concurrency int
	flag.StringVar(&natsURL, "nats-url", "", "NATS server URL (required).")
	flag.IntVar(&concurrency, "concurrency", prober.DefaultConcurrency, "Probes this replica runs at once.")
	flag.StringVar(&deniedNetworks, "denied-networks", "", "Comma-separated CIDRs probes may not connect to; `private` adds the private, loopback, link-local and CGNAT ranges. Empty allows everything.")
	flag.StringVar(&cipherSuites, "tls-cipher-suites", "", "Comma-separated Go names of the TLS 1.2 cipher suites HTTP probes offer, which sets their TLS fingerprint. Empty offers Go's defaults.")
	flag.Parse()

	ctrl := logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	log := ctrl.WithName("prober")

	if err := run(log, natsURL, deniedNetworks, cipherSuites, concurrency); err != nil {
		log.Error(err, "exiting")
		os.Exit(1)
	}
}

func run(log logr.Logger, natsURL, deniedNetworks, cipherSuites string, concurrency int) error {
	if natsURL == "" {
		return errors.New("--nats-url is required")
	}
	denied, err := probes.ParseDeniedNetworks(deniedNetworks)
	if err != nil {
		return fmt.Errorf("--denied-networks: %w", err)
	}
	suites, err := probes.ParseCipherSuites(cipherSuites)
	if err != nil {
		return fmt.Errorf("--tls-cipher-suites: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	bus, err := natsbus.Connect(log.WithName("nats"), natsURL)
	if err != nil {
		return fmt.Errorf("connecting NATS: %w", err)
	}
	defer bus.Close()

	healthErr := serveHealth(ctx, log.WithName("health"))
	workerErr := make(chan error, 1)

	worker := prober.NewWorker(log, bus, bus, concurrency, probes.Egress{Denied: denied, CipherSuites: suites})
	go func() { workerErr <- worker.Start(ctx) }()

	// Wait for the worker even after a signal: it returns once the jobs it was
	// already handed are probed and published, which closing the bus would cut short.
	select {
	case err := <-workerErr:
		return err
	case err := <-healthErr:
		return err
	}
}

// serveHealth starts a minimal HTTP server on :8081 answering /healthz and
// /readyz. Returns a channel that fires only on unexpected ListenAndServe
// error — ctx cancellation shuts down cleanly and sends nothing.
func serveHealth(ctx context.Context, log logr.Logger) <-chan error {
	errCh := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := &http.Server{Addr: ":8081", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Error(err, "health server shutdown")
		}
	}()
	return errCh
}
