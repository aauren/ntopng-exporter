package prometheus

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aauren/ntopng-exporter/internal/config"
	"github.com/aauren/ntopng-exporter/internal/ntopng"
)

const testIfName = "eth0"

func scrapeFixture(t *testing.T, cfg *config.Config) *ntopng.Controller {
	t.Helper()
	responses := map[string]string{
		"/lua/rest/v2/get/ntopng/interfaces.lua": `[{"ifname":"eth0","ifid":7}]`,
		"/lua/rest/v2/get/interface/data.lua": `{"ifname":"eth0","ifid":"7","throughput":{
			"download":{"pps":11,"bps":1100},"upload":{"pps":23,"bps":2300}}}`,
		"/lua/rest/v2/get/host/custom_data.lua": `[{"ip":"192.0.2.1","ifid":7,"vlan":42,
			"mac":"02:00:00:00:00:01","name":"router","packets.rcvd":31,"packets.sent":47}]`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, err := fmt.Fprintf(w, `{"rc_str":"OK","rsp":%s}`, body)
		assert.NoError(t, err)
	}))
	defer server.Close()

	cfg.Ntopng.EndPoint = server.URL
	cfg.Ntopng.AuthMethod = "none"
	cfg.Ntopng.ParallelWorkers = 1
	cfg.Ntopng.ScrapeInterval = "1m"
	cfg.Host.InterfacesToMonitor = []string{testIfName}
	controller := ntopng.CreateController(t.Context(), cfg, 5*time.Second)
	require.NoError(t, controller.CacheInterfaceIds())
	controller.ScrapeAllConfiguredTargets()
	return &controller
}

func TestInterfaceThroughput(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	cfg.Ntopng.ScrapeTargets = []string{config.InterfaceScrape}
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(NewNtopNGInterfaceCollector(scrapeFixture(t, &cfg), &cfg))
	families, err := reg.Gather()
	require.NoError(t, err)

	got := make(map[string]map[string]float64)
	for _, family := range families {
		name := family.GetName()
		if name != "ntopng_interface_current_throughput_pps" && name != "ntopng_interface_current_throughput_bps" {
			continue
		}
		got[name] = make(map[string]float64)
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "direction" {
					got[name][label.GetValue()] = metric.GetGauge().GetValue()
				}
			}
		}
	}
	assert.Equal(t, map[string]map[string]float64{
		"ntopng_interface_current_throughput_pps": {"received": 11, "sent": 23},
		"ntopng_interface_current_throughput_bps": {"received": 1100, "sent": 2300},
	}, got)
}

func TestHostPackets(t *testing.T) {
	t.Parallel()
	for _, exclude := range []bool{false, true} {
		t.Run(fmt.Sprintf("excludeDNSMetrics=%t", exclude), func(t *testing.T) {
			t.Parallel()
			var cfg config.Config
			cfg.Ntopng.ScrapeTargets = []string{config.HostScrape}
			cfg.Metric.ExcludeDNSMetrics = exclude
			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(NewNtopNGHostCollector(scrapeFixture(t, &cfg), &cfg))
			families, err := reg.Gather()
			require.NoError(t, err)

			got := make(map[string]float64)
			var hasDNS bool
			for _, family := range families {
				switch family.GetName() {
				case "ntopng_host_total_dns_queries":
					hasDNS = true
				case "ntopng_host_packets_rcvd", "ntopng_host_packets_sent":
					require.Len(t, family.GetMetric(), 1)
					metric := family.GetMetric()[0]
					got[family.GetName()] = metric.GetCounter().GetValue()
					labels := make(map[string]string)
					for _, label := range metric.GetLabel() {
						labels[label.GetName()] = label.GetValue()
					}
					assert.Equal(t, map[string]string{
						"ip": "192.0.2.1", "ifname": testIfName, "vlan": "42",
						"mac": "02:00:00:00:00:01", "name": "router",
					}, labels)
				}
			}
			assert.Equal(t, !exclude, hasDNS)
			assert.Equal(t, map[string]float64{"ntopng_host_packets_rcvd": 31, "ntopng_host_packets_sent": 47}, got)
		})
	}
}
