package prometheus

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aauren/ntopng-exporter/internal/config"
	"github.com/aauren/ntopng-exporter/internal/ntopng"
)

const testIfName = "eth0"

// standalone registers one target's collector on its own, which production only does through Controller.Collectors
type standalone struct {
	ntopng.SnapshotCollector
	controller *ntopng.Controller
}

func (s standalone) Collect(ch chan<- prometheus.Metric) {
	s.CollectSnapshot(ch, s.controller.Snapshot())
}

func scrapeFixture(t *testing.T, cfg *config.Config) *ntopng.Controller {
	t.Helper()
	responses := map[string]string{
		"/lua/rest/v2/get/ntopng/interfaces.lua": `[{"ifname":"eth0","ifid":7}]`,
		"/lua/rest/v2/get/interface/data.lua": `{"ifname":"eth0","ifid":"7","bytes_download":0,"bytes_upload":0,
			"packets_download":0,"packets_upload":0,"drops":0,"tcpPacketStats":{"lost":0,"out_of_order":0,"retransmissions":0},"throughput":{
			"download":{"pps":11,"bps":1100},"upload":{"pps":23,"bps":2300}}}`,
		"/lua/rest/v2/get/host/custom_data.lua": `[{"ip":"192.0.2.1","ifid":7,"vlan":42,
			"mac":"02:00:00:00:00:01","name":"router","packets.rcvd":31,"packets.sent":47,
			"bytes.rcvd":53,"bytes.sent":59,"active_flows.as_client":61,"active_flows.as_server":67,
			"total_flows.as_client":71,"total_flows.as_server":73,"num_alerts":79,"total_alerts":83,"dns":{
			"rcvd":{"num_queries":101,"num_replies_ok":102,"num_replies_error":103,"queries":{
				"num_a":104,"num_aaaa":105,"num_any":106,"num_cname":107,"num_mx":108,
				"num_ns":109,"num_other":110,"num_ptr":111,"num_soa":112,"num_txt":113}},
			"sent":{"num_queries":201,"num_replies_ok":202,"num_replies_error":203,"queries":{
				"num_a":204,"num_aaaa":205,"num_any":206,"num_cname":207,"num_mx":208,
				"num_ns":209,"num_other":210,"num_ptr":211,"num_soa":212,"num_txt":213}}}}]`,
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
	reg.MustRegister(standalone{NewNtopNGInterfaceCollector(&cfg), scrapeFixture(t, &cfg)})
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

func TestHostMetrics(t *testing.T) {
	t.Parallel()
	for _, exclude := range []bool{false, true} {
		t.Run(fmt.Sprintf("excludeDNSMetrics=%t", exclude), func(t *testing.T) {
			t.Parallel()
			var cfg config.Config
			cfg.Ntopng.ScrapeTargets = []string{config.HostScrape}
			cfg.Metric.ExcludeDNSMetrics = exclude
			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(standalone{NewNtopNGHostCollector(&cfg), scrapeFixture(t, &cfg)})
			families, err := reg.Gather()
			require.NoError(t, err)

			got := make(map[string]float64)
			var gotDNS, wantDNS []string
			for _, family := range families {
				if strings.Contains(family.GetName(), "dns") {
					gotDNS = append(gotDNS, family.GetName())
					continue
				}
				require.Len(t, family.GetMetric(), 1)
				metric := family.GetMetric()[0]
				// The type is part of the key, and the getter for the other type reads as 0
				got[family.GetType().String()+" "+family.GetName()] = metric.GetCounter().GetValue() + metric.GetGauge().GetValue()
				labels := make(map[string]string)
				for _, label := range metric.GetLabel() {
					labels[label.GetName()] = label.GetValue()
				}
				assert.Equal(t, map[string]string{
					"ip": "192.0.2.1", "ifname": testIfName, "vlan": "42",
					"mac": "02:00:00:00:00:01", "name": "router",
				}, labels)
			}
			if !exclude {
				wantDNS = []string{"ntopng_host_total_dns_queries", "ntopng_host_total_dns_replies", "ntopng_host_dns_queries_by_type"}
			}
			assert.ElementsMatch(t, wantDNS, gotDNS)
			assert.Equal(t, map[string]float64{
				"COUNTER ntopng_host_packets_rcvd": 31, "COUNTER ntopng_host_packets_sent": 47,
				"COUNTER ntopng_host_bytes_rcvd": 53, "COUNTER ntopng_host_bytes_sent": 59,
				"GAUGE ntopng_host_active_client_flows": 61, "GAUGE ntopng_host_active_server_flows": 67,
				"COUNTER ntopng_host_total_client_flows": 71, "COUNTER ntopng_host_total_server_flows": 73,
				"GAUGE ntopng_host_num_alerts": 79, "COUNTER ntopng_host_total_alerts": 83,
			}, got)
		})
	}
}

func TestHostDNS(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	cfg.Ntopng.ScrapeTargets = []string{config.HostScrape}
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(standalone{NewNtopNGHostCollector(&cfg), scrapeFixture(t, &cfg)})
	families, err := reg.Gather()
	require.NoError(t, err)

	got := make(map[string]map[string]float64)
	for _, family := range families {
		values := make(map[string]float64)
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string)
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			assert.Subset(t, labels, map[string]string{
				"ip": "192.0.2.1", "ifname": testIfName, "vlan": "42", "mac": "02:00:00:00:00:01", "name": "router",
			}, family.GetName())
			values[labels["direction"]+" "+labels["status"]+labels["record_type"]] = metric.GetCounter().GetValue()
		}
		got[family.GetName()] = values
	}
	for name, want := range map[string]map[string]float64{
		"ntopng_host_total_dns_queries": {"received ": 101, "sent ": 201},
		"ntopng_host_total_dns_replies": {"received ok": 102, "received error": 103, "sent ok": 202, "sent error": 203},
		"ntopng_host_dns_queries_by_type": {
			"received A": 104, "received AAAA": 105, "received ANY": 106, "received CNAME": 107, "received MX": 108,
			"received NS": 109, "received OTHER": 110, "received PTR": 111, "received SOA": 112, "received TXT": 113,
			"sent A": 204, "sent AAAA": 205, "sent ANY": 206, "sent CNAME": 207, "sent MX": 208,
			"sent NS": 209, "sent OTHER": 210, "sent PTR": 211, "sent SOA": 212, "sent TXT": 213,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, want, got[name])
		})
	}
}
