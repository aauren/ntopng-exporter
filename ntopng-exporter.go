package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/aauren/ntopng-exporter/internal"
	"github.com/aauren/ntopng-exporter/internal/config"
	ntopPrometheus "github.com/aauren/ntopng-exporter/internal/metrics/prometheus"
	"github.com/aauren/ntopng-exporter/internal/ntopng"
)

func main() {
	// Parse and validate the config
	myConfig, err := config.ParseConfig()
	if err != nil {
		fmt.Printf("ran into the following error while attempting to parse config: %v", err)
		os.Exit(1)
	}
	fmt.Printf("Config: %s\n\n", myConfig)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = run(ctx, &myConfig)
	stop()
	if err != nil {
		fmt.Fprintf(os.Stderr, "exporter failed: %v\n", err)
		os.Exit(2)
	}
}

func run(ctx context.Context, myConfig *config.Config) error {
	requestTimeout, err := time.ParseDuration(myConfig.Ntopng.RequestTimeout)
	if err != nil {
		return fmt.Errorf("parsing request timeout: %w", err)
	}
	addr := myConfig.Metric.Serve.Address()
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listening for metrics on %s: %w", addr, err)
	}
	return serveMetrics(ctx, listener, myConfig, requestTimeout)
}

func serveMetrics(ctx context.Context, listener net.Listener, cfg *config.Config, requestTimeout time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	controller := ntopng.CreateController(ctx, cfg, requestTimeout)
	if err := controller.CacheInterfaceIds(); err != nil {
		// Serve takes ownership of the listener once we've primed the cache
		_ = listener.Close()
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("caching interface IDs: %w", err)
	}
	controller.ScrapeAllConfiguredTargets()
	srv := metricsServer(&controller, cfg)
	workers.Go(controller.RunController)

	served := make(chan error, 1)
	go func() {
		served <- srv.Serve(listener)
	}()
	select {
	case err := <-served:
		return fmt.Errorf("serving metrics: %w", err)
	case <-ctx.Done():
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutting down metrics server: %w", err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serving metrics: %w", err)
		}
		return nil
	}
}

func metricsServer(ntopController *ntopng.Controller, myConfig *config.Config) *http.Server {
	reg := prometheus.NewRegistry()
	// Request timing and error counts aren't tied to any one scrape target, so they're always on
	reg.MustRegister(ntopController.Collectors()...)
	if internal.IsItemInArray(myConfig.Ntopng.ScrapeTargets, config.HostScrape) ||
		internal.IsItemInArray(myConfig.Ntopng.ScrapeTargets, config.AllScrape) {
		ntopCollector := ntopPrometheus.NewNtopNGHostCollector(ntopController, myConfig)
		reg.MustRegister(ntopCollector)
	}
	if internal.IsItemInArray(myConfig.Ntopng.ScrapeTargets, config.InterfaceScrape) ||
		internal.IsItemInArray(myConfig.Ntopng.ScrapeTargets, config.AllScrape) {
		ntopCollector := ntopPrometheus.NewNtopNGInterfaceCollector(ntopController, myConfig)
		reg.MustRegister(ntopCollector)
	}
	if internal.IsItemInArray(myConfig.Ntopng.ScrapeTargets, config.L7Protocols) ||
		internal.IsItemInArray(myConfig.Ntopng.ScrapeTargets, config.AllScrape) {
		ntopCollector := ntopPrometheus.NewNtopNGL7Collector(ntopController, myConfig)
		reg.MustRegister(ntopCollector)
	}
	mux := http.NewServeMux()
	gatherers := prometheus.Gatherers{prometheus.DefaultGatherer, reg}
	mux.Handle("/metrics", promhttp.InstrumentMetricHandler(reg, promhttp.HandlerFor(gatherers, promhttp.HandlerOpts{})))

	return &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
}
