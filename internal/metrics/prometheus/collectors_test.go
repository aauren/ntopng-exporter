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

func scrapeFixture(t *testing.T, cfg *config.Config) *ntopng.Controller {
	t.Helper()
	responses := map[string]string{
		"/lua/rest/v2/get/ntopng/interfaces.lua": `[{"ifname":"eth0","ifid":7}]`,
		"/lua/rest/v2/get/interface/data.lua": `{"ifname":"eth0","ifid":"7","throughput":{
			"download":{"pps":11,"bps":1100},"upload":{"pps":23,"bps":2300}}}`,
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
	cfg.Host.InterfacesToMonitor = []string{"eth0"}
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
