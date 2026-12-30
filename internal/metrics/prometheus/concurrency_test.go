package prometheus

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aauren/ntopng-exporter/internal/config"
	"github.com/aauren/ntopng-exporter/internal/ntopng"
)

// generationFixture serves the current generation as the packet counters for every target, so that a gather
// tells us which snapshot it came from. A generation of 0 fails every request.
func generationFixture(t *testing.T, cfg *config.Config) (*ntopng.Controller, *atomic.Int64) {
	t.Helper()
	var generation atomic.Int64
	generation.Store(1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gen := generation.Load()
		if gen == 0 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		var body string
		switch r.URL.Path {
		case "/lua/rest/v2/get/ntopng/interfaces.lua":
			body = `[{"ifname":"eth0","ifid":7}]`
		case "/lua/rest/v2/get/interface/data.lua":
			body = fmt.Sprintf(`{"ifname":"eth0","ifid":"7","packets_download":%d,"packets_upload":%d,
				"bytes_download":0,"bytes_upload":0,"drops":0,"tcpPacketStats":{"lost":0,"out_of_order":0,"retransmissions":0}}`, gen, gen)
		case "/lua/rest/v2/get/host/custom_data.lua":
			body = fmt.Sprintf(`[{"ip":"192.0.2.1","ifid":7,"packets.rcvd":%d,"packets.sent":%d,
				"bytes.sent":0,"bytes.rcvd":0,"total_alerts":0,"total_flows.as_client":0,"total_flows.as_server":0}]`, gen, gen)
		case "/lua/rest/v2/get/interface/l7/data.lua":
			body = fmt.Sprintf(`[{"application":{"name":"HTTP","id":7},"bytes":{"rcvd":0,"sent":0,"total":0},
				"packets":{"rcvd":%d,"sent":%d,"total":%d}}]`, gen, gen, gen*2)
		}
		_, _ = fmt.Fprintf(w, `{"rc_str":"OK","rsp":%s}`, body)
	}))
	t.Cleanup(server.Close)

	cfg.Ntopng.EndPoint = server.URL
	cfg.Ntopng.AuthMethod = "none"
	cfg.Ntopng.ParallelWorkers = 3
	cfg.Ntopng.ScrapeInterval = "1m"
	cfg.Ntopng.StaleAfter = "3m"
	cfg.Ntopng.ScrapeTargets = []string{config.AllScrape}
	cfg.Host.InterfacesToMonitor = []string{testIfName}
	controller := ntopng.CreateController(t.Context(), cfg, 5*time.Second)
	require.NoError(t, controller.CacheInterfaceIds())
	controller.ScrapeAllConfiguredTargets()
	return &controller, &generation
}

// gatedCollector stops reading after the first metric, which leaves the wrapped collector blocked mid-send
// until it's released
type gatedCollector struct {
	prometheus.Collector
	blocked, release chan struct{}
}

func (g gatedCollector) Collect(ch chan<- prometheus.Metric) {
	inner := make(chan prometheus.Metric)
	go func() {
		defer close(inner)
		g.Collector.Collect(inner)
	}()
	ch <- <-inner
	close(g.blocked)
	<-g.release
	for metric := range inner {
		ch <- metric
	}
}

// packetCounters returns the received and sent packet counters for whichever target the collector covers
func packetCounters(t *testing.T, collector prometheus.Collector, target string) []float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	if !assert.NoError(t, reg.Register(collector)) {
		return nil
	}
	families, err := reg.Gather()
	assert.NoError(t, err)
	var got []float64
	for _, family := range families {
		switch family.GetName() {
		case "ntopng_" + target + "_packets_rcvd", "ntopng_" + target + "_packets_sent":
			for _, metric := range family.GetMetric() {
				got = append(got, metric.GetCounter().GetValue())
			}
		}
	}
	return got
}

func TestBlockedCollectorDoesNotDelayPublication(t *testing.T) {
	t.Parallel()
	for target, newCollector := range map[string]func(*ntopng.Controller, *config.Config) prometheus.Collector{
		"host": func(c *ntopng.Controller, cfg *config.Config) prometheus.Collector {
			return standalone{NewNtopNGHostCollector(cfg), c}
		},
		"interface": func(c *ntopng.Controller, cfg *config.Config) prometheus.Collector {
			return standalone{NewNtopNGInterfaceCollector(cfg), c}
		},
		"l7": func(c *ntopng.Controller, cfg *config.Config) prometheus.Collector {
			return standalone{NewNtopNGL7Collector(cfg), c}
		},
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			var cfg config.Config
			controller, generation := generationFixture(t, &cfg)
			collector := newCollector(controller, &cfg)
			gated := gatedCollector{collector, make(chan struct{}), make(chan struct{})}
			release := sync.OnceFunc(func() { close(gated.release) })
			defer release()

			oldValues := make(chan []float64, 1)
			go func() { oldValues <- packetCounters(t, gated, target) }()
			<-gated.blocked

			generation.Store(2)
			published := make(chan struct{})
			go func() {
				controller.ScrapeAllConfiguredTargets()
				close(published)
			}()
			select {
			case <-published:
			case <-time.After(5 * time.Second):
				t.Fatal("a blocked collector held up publication")
			}

			release()
			assert.Equal(t, []float64{1, 1}, <-oldValues, "the blocked gather should finish with what it started with")
			assert.Equal(t, []float64{2, 2}, packetCounters(t, collector, target))
		})
	}
}

type publishDuringGather struct {
	ntopng.SnapshotCollector
	publish func()
}

func (p publishDuringGather) CollectSnapshot(ch chan<- prometheus.Metric, snapshot ntopng.Snapshot) {
	p.publish()
	p.SnapshotCollector.CollectSnapshot(ch, snapshot)
}

func TestGatherPinsHealthAndTargets(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	controller, generation := generationFixture(t, &cfg)
	generation.Store(0)
	controller.ScrapeAllConfiguredTargets()

	// Recover after health has been emitted but before any target has sent its counters
	host := publishDuringGather{NewNtopNGHostCollector(&cfg), sync.OnceFunc(func() {
		generation.Store(2)
		controller.ScrapeAllConfiguredTargets()
	})}
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(controller.Collectors(host, NewNtopNGInterfaceCollector(&cfg),
		NewNtopNGL7Collector(&cfg))...)

	for _, want := range []float64{1, 2} {
		families, err := reg.Gather()
		require.NoError(t, err)
		var counters, health int
		for _, family := range families {
			for _, metric := range family.GetMetric() {
				switch family.GetName() {
				case "ntopng_host_packets_sent", "ntopng_interface_packets_sent", "ntopng_l7_packets_sent":
					assert.Equal(t, want, metric.GetCounter().GetValue(), family.GetName())
					counters++
				case "ntopng_scrape_stale":
					assert.Equal(t, 2-want, metric.GetGauge().GetValue())
					health++
				case "ntopng_scrape_success":
					assert.Equal(t, want-1, metric.GetGauge().GetValue())
					health++
				}
			}
		}
		assert.Equal(t, 3, counters)
		assert.Equal(t, 6, health)
	}
}

// TestConcurrentGathersAndUpdates is mostly here for the race detector
func TestConcurrentGathersAndUpdates(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	controller, generation := generationFixture(t, &cfg)
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(controller.Collectors(NewNtopNGHostCollector(&cfg),
		NewNtopNGInterfaceCollector(&cfg), NewNtopNGL7Collector(&cfg))...)

	done := make(chan struct{})
	var gathers sync.WaitGroup
	for range 4 {
		gathers.Go(func() {
			for {
				_, err := reg.Gather()
				assert.NoError(t, err)
				counters := packetCounters(t, standalone{NewNtopNGHostCollector(&cfg), controller}, "host")
				if assert.Len(t, counters, 2) {
					assert.Equal(t, counters[0], counters[1], "a gather should never mix two snapshots")
				}
				select {
				case <-done:
					return
				default:
				}
			}
		})
	}
	for i := range int64(50) {
		// Every fifth cycle fails, so we cover retained data as well
		generation.Store(i % 5)
		controller.ScrapeAllConfiguredTargets()
	}
	close(done)
	gathers.Wait()
}
