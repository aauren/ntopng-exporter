package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aauren/ntopng-exporter/internal/config"
)

func testListener(t *testing.T) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func TestOccupiedPort(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer upstream.Close()
	listener := testListener(t)
	var cfg config.Config
	cfg.Metric.Serve.IP = "127.0.0.1"
	cfg.Metric.Serve.Port = listener.Addr().(*net.TCPAddr).Port
	cfg.Ntopng.EndPoint = upstream.URL
	cfg.Ntopng.RequestTimeout = "1s"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := run(ctx, &cfg)
	require.ErrorContains(t, err, listener.Addr().String())
	var opErr *net.OpError
	require.ErrorAs(t, err, &opErr)
	assert.Equal(t, "listen", opErr.Op)
	assert.Zero(t, requests.Load())
}

func TestInitializationFailureClosesListener(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	listener := testListener(t)
	var cfg config.Config
	cfg.Ntopng.EndPoint = upstream.URL
	err := serveMetrics(t.Context(), listener, &cfg, time.Second)
	require.ErrorContains(t, err, "caching interface IDs")
	assert.ErrorIs(t, listener.Close(), net.ErrClosed)
}

func TestServeMetrics(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		closeListener bool
	}{
		{"graceful shutdown", false},
		{"unexpected accept error", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, err := io.WriteString(w, `{"rc_str":"OK","rsp":[{"ifname":"eth0","ifid":1,"ip":"192.0.2.1",
					"bytes.sent":0,"bytes.rcvd":0,"packets.sent":0,"packets.rcvd":0,"total_alerts":0,
					"total_flows.as_client":0,"total_flows.as_server":0}]}`)
				assert.NoError(t, err)
			}))
			defer upstream.Close()
			var cfg config.Config
			cfg.Ntopng.EndPoint = upstream.URL
			cfg.Ntopng.ScrapeInterval = "1m"
			cfg.Ntopng.ParallelWorkers = 1
			cfg.Ntopng.ScrapeTargets = []string{config.HostScrape}
			cfg.Host.InterfacesToMonitor = []string{"eth0"}
			listener := testListener(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- serveMetrics(ctx, listener, &cfg, time.Second) }()

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String()+"/metrics", nil)
			require.NoError(t, err)
			client := http.Client{Timeout: 5 * time.Second}
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Contains(t, string(body), "ntopng_request_duration_seconds_count")
			assert.Contains(t, string(body), `ntopng_scrape_success{ifname="eth0",target="hosts"} 1`)

			if tt.closeListener {
				require.NoError(t, listener.Close())
			} else {
				cancel()
			}
			select {
			case err := <-done:
				if tt.closeListener {
					require.ErrorIs(t, err, net.ErrClosed)
				} else {
					require.NoError(t, err)
					assert.ErrorIs(t, listener.Close(), net.ErrClosed)
				}
			case <-time.After(6 * time.Second):
				t.Fatal("exporter didn't stop")
			}
		})
	}
}
