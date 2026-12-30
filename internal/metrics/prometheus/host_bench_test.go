package prometheus

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/aauren/ntopng-exporter/internal/config"
	"github.com/aauren/ntopng-exporter/internal/ntopng"
)

const (
	benchInterfaces = 4
	benchDNS        = `{"num_queries":4211,"num_replies_ok":3977,"num_replies_error":234,"queries":{"num_a":2100,` +
		`"num_aaaa":1400,"num_any":3,"num_cname":41,"num_mx":12,"num_ns":9,"num_other":310,"num_ptr":280,"num_soa":17,"num_txt":39}}`
)

func benchHosts(ifID, count int) []string {
	hosts := make([]string, count)
	for i := range hosts {
		ip := fmt.Sprintf("10.%d.%d.%d", ifID, i>>8, i&0xff)
		if i%4 == 0 {
			ip = fmt.Sprintf("2001:db8:%x:0:211:22ff:fe00:%x", ifID+1, i)
		}
		// The byte counters don't fit in an int on 32-bit platforms
		n := int64(i)
		hosts[i] = fmt.Sprintf(`{"ip":"%s","ifid":%d,"vlan":%d,"mac":"02:00:00:%02X:%02X:%02X","name":"workstation-%d.example.com",`+
			`"total_alerts":0,"total_flows.as_client":0,"total_flows.as_server":0,`+
			`"bytes.sent":%d,"bytes.rcvd":%d,"packets.sent":%d,"packets.rcvd":%d,"dns":{"sent":%s,"rcvd":%s}}`,
			ip, ifID, i%3*10, ifID, i>>8, i&0xff, i, n*70_001, n*90_001, n*101, n*103, benchDNS, benchDNS)
	}
	return hosts
}

func hostBenchFixture(b *testing.B, cfg *config.Config, hosts int) *ntopng.Controller {
	b.Helper()
	ifNames := make([]string, benchInterfaces)
	ifList := make([]string, benchInterfaces)
	for id := range benchInterfaces {
		ifNames[id] = fmt.Sprintf("eth%d", id)
		ifList[id] = fmt.Sprintf(`{"ifname":"%s","ifid":%d}`, ifNames[id], id)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entries := ifList
		if !strings.HasSuffix(r.URL.Path, "/ntopng/interfaces.lua") {
			var request struct{ IfID int }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				b.Errorf("decoding host request: %v", err)
				return
			}
			entries = benchHosts(request.IfID, hosts/benchInterfaces)
		}
		if _, err := fmt.Fprintf(w, `{"rc_str":"OK","rsp":[%s]}`, strings.Join(entries, ",")); err != nil {
			b.Errorf("writing fixture response: %v", err)
		}
	}))
	defer server.Close()

	cfg.Ntopng.EndPoint = server.URL
	cfg.Ntopng.ParallelWorkers = benchInterfaces
	cfg.Ntopng.ScrapeInterval = "1m"
	cfg.Ntopng.ScrapeTargets = []string{config.HostScrape}
	cfg.Host.InterfacesToMonitor = ifNames
	controller := ntopng.CreateController(b.Context(), cfg, config.DefaultRequestTimeout)
	require.NoError(b, controller.CacheInterfaceIds())
	controller.ScrapeAllConfiguredTargets()
	return &controller
}

func collectAndCount(collector prometheus.Collector) int {
	// Mirrors the capacity that the registry collects with
	ch := make(chan prometheus.Metric, 1000)
	go func() {
		defer close(ch)
		collector.Collect(ch)
	}()
	var count int
	for range ch {
		count++
	}
	return count
}

// BenchmarkHostCollect times turning hosts that we've already scraped into Prometheus metrics, with the hosts split
// evenly across benchInterfaces interfaces. The gather=false cases only run our collector and count what it emits,
// while gather=true goes through a registry, which adds Prometheus's own checks and sorting. Neither one covers
// scraping ntopng, rendering the text output, or serving it over HTTP.
func BenchmarkHostCollect(b *testing.B) {
	for _, hosts := range []int{1_000, 10_000, 100_000} {
		for _, dns := range []bool{true, false} {
			for _, gather := range []bool{false, true} {
				// 100,000 hosts with DNS would be 3.6 million samples, which is too much for a full gather
				if gather && hosts > 10_000 {
					continue
				}
				b.Run(fmt.Sprintf("hosts=%d/dns=%t/gather=%t", hosts, dns, gather), func(b *testing.B) {
					var cfg config.Config
					cfg.Metric.ExcludeDNSMetrics = !dns
					collector := standalone{NewNtopNGHostCollector(&cfg), hostBenchFixture(b, &cfg, hosts)}
					run := func() (int, error) { return collectAndCount(collector), nil }
					if gather {
						reg := prometheus.NewRegistry()
						reg.MustRegister(collector)
						run = func() (int, error) { return testutil.GatherAndCount(reg) }
					}
					want := hosts * 10
					if dns {
						want += hosts * 26
					}
					b.ReportAllocs()
					for b.Loop() {
						if got, err := run(); err != nil || got != want {
							b.Fatalf("got %d metrics, want %d, error: %v", got, want, err)
						}
					}
				})
			}
		}
	}
}
