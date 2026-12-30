package ntopng

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aauren/ntopng-exporter/internal/config"
)

const (
	testAuthMethod = "none"
	testHostIP     = "192.168.1.10"
	testIfName     = "eth0"
)

// TestHostKeyDistinguishesDimensions guards the cache key contract: IP, interface, and
// VLAN are independent dimensions, so the same IP seen on different interfaces or VLANs
// must never collapse into a single map entry. Dropping a field from hostKey breaks this.
func TestHostKeyDistinguishesDimensions(t *testing.T) {
	t.Parallel()
	base := hostKey{IP: testHostIP, IfID: 1, VLAN: 0}
	tests := []struct {
		name      string
		other     hostKey
		wantEqual bool
	}{
		{"identical keys collide", hostKey{IP: testHostIP, IfID: 1, VLAN: 0}, true},
		{"different ip is distinct", hostKey{IP: "10.0.0.1", IfID: 1, VLAN: 0}, false},
		{"different interface is distinct", hostKey{IP: testHostIP, IfID: 2, VLAN: 0}, false},
		{"different vlan is distinct", hostKey{IP: testHostIP, IfID: 1, VLAN: 20}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := map[hostKey]string{base: "first"}
			m[tt.other] = "second"
			if tt.wantEqual {
				assert.Len(t, m, 1, "identical keys should collapse to one entry")
			} else {
				assert.Len(t, m, 2, "distinct keys should remain separate entries")
			}
		})
	}
}

// ntopHostResponse mirrors the host custom_data endpoint envelope so we can drive
// scrapeHostEndpoint through a stub server using the real ntopHost JSON tags.
type ntopHostResponse struct {
	RcStr string     `json:"rc_str"`
	Rsp   []ntopHost `json:"rsp"`
}

// TestScrapeHostEndpointKeepsHostPerInterfaceAndVLAN is the regression guard for the
// composite key: ntopng reports the same IP under every interface and VLAN it's seen on,
// and every (ip, ifid, vlan) combination must survive instead of clobbering each other
// the way the old IP-only cache key did.
func TestScrapeHostEndpointKeepsHostPerInterfaceAndVLAN(t *testing.T) {
	t.Parallel()
	const (
		localIfID    = 1
		vlanIfID     = 2
		unknownIfID  = 99
		localIfName  = testIfName
		vlanIfName   = "eth1"
		localBytes   = 1000.0
		crossIfBytes = 50.0
		vlanBytes    = 75.0
		unknownBytes = 25.0
		taggedVLAN   = 20
	)
	// Keyed by the ifid the stub is asked about, so each scrape returns that interface's view.
	responses := map[int][]ntopHost{
		localIfID: {
			// The last one has to win when ntopng repeats a host
			{IP: testHostIP, IfID: localIfID, VLAN: 0, BytesSent: 1},
			{IP: testHostIP, IfID: localIfID, VLAN: 0, BytesSent: localBytes},
		},
		vlanIfID: {
			{IP: testHostIP, IfID: vlanIfID, VLAN: 0, BytesSent: crossIfBytes},
			{IP: testHostIP, IfID: vlanIfID, VLAN: taggedVLAN, BytesSent: vlanBytes},
			{IP: testHostIP, IfID: unknownIfID, VLAN: 0, BytesSent: unknownBytes},
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
			return
		}
		var payload struct {
			IfID int `json:"ifid"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("unmarshaling request payload: %v", err)
			return
		}
		out, err := json.Marshal(ntopHostResponse{RcStr: "OK", Rsp: responses[payload.IfID]})
		if err != nil {
			t.Errorf("marshaling stub response: %v", err)
			return
		}
		if _, err := w.Write(out); err != nil {
			t.Errorf("writing stub response: %v", err)
		}
	}))
	defer server.Close()

	requestTimeout := 2 * time.Second
	c := CreateController(context.Background(), &config.Config{}, requestTimeout)
	assert.Equal(t, requestTimeout, c.httpClient.Timeout)
	c.config.Ntopng.EndPoint = server.URL
	c.config.Ntopng.AuthMethod = testAuthMethod
	c.ifList = map[string]int{localIfName: localIfID, vlanIfName: vlanIfID}

	hosts, err := c.scrapeHostEndpoint(context.Background(), localIfID)
	require.NoError(t, err)
	vlanHosts, err := c.scrapeHostEndpoint(context.Background(), vlanIfID)
	require.NoError(t, err)
	require.Len(t, hosts, 1)
	require.Len(t, vlanHosts, 3, "every (ip, ifid, vlan) combination should be retained")
	maps.Copy(hosts, vlanHosts)
	require.Len(t, hosts, 4, "keys should stay distinct across interfaces")

	checks := []struct {
		name      string
		key       hostKey
		wantBytes float64
		wantIf    string
	}{
		{"local interface retained", hostKey{IP: testHostIP, IfID: localIfID, VLAN: 0}, localBytes, localIfName},
		{"same ip on second interface retained", hostKey{IP: testHostIP, IfID: vlanIfID, VLAN: 0}, crossIfBytes, vlanIfName},
		{"same ip and interface on tagged vlan retained", hostKey{IP: testHostIP, IfID: vlanIfID, VLAN: taggedVLAN}, vlanBytes, vlanIfName},
		{"unknown interface named by its id", hostKey{IP: testHostIP, IfID: unknownIfID, VLAN: 0}, unknownBytes, "99"},
	}
	for _, ck := range checks {
		got, ok := hosts[ck.key]
		require.Truef(t, ok, "%s: expected map entry to be present", ck.name)
		assert.Equalf(t, ck.wantBytes, got.BytesSent, "%s: bytes sent", ck.name)
		assert.Equalf(t, ck.wantIf, got.IfName, "%s: resolved interface name", ck.name)
	}
}

func TestScrapeHostEndpointRequestedFields(t *testing.T) {
	t.Parallel()
	const ifID = 7
	fieldsWithoutDNS := []string{
		"ip", "ifid", "vlan", "mac", "name", "bytes.sent", "bytes.rcvd", "packets.sent", "packets.rcvd",
		"active_flows.as_client", "active_flows.as_server", "total_flows.as_client", "total_flows.as_server",
		"num_alerts", "total_alerts",
	}
	for exclude, wantFields := range map[bool][]string{
		false: append([]string{"dns"}, fieldsWithoutDNS...),
		true:  fieldsWithoutDNS,
	} {
		t.Run(fmt.Sprintf("excludeDNSMetrics=%t", exclude), func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					IfID       int    `json:"ifid"`
					FieldAlias string `json:"field_alias"`
				}
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.NoError(t, json.Unmarshal(body, &payload))
				assert.Equal(t, ifID, payload.IfID)
				// Newer ntopng versions reject repeated fields, and ElementsMatch fails on those and on empty ones
				assert.ElementsMatch(t, wantFields, strings.Split(payload.FieldAlias, ","))
				_, err = w.Write([]byte(`{"rc_str":"OK","rsp":[]}`))
				assert.NoError(t, err)
			}))
			defer server.Close()

			myConfig := &config.Config{}
			myConfig.Ntopng.EndPoint = server.URL
			myConfig.Ntopng.AuthMethod = testAuthMethod
			myConfig.Metric.ExcludeDNSMetrics = exclude
			c := CreateController(t.Context(), myConfig, config.DefaultRequestTimeout)
			c.ifList = map[string]int{testIfName: ifID}
			_, err := c.scrapeHostEndpoint(t.Context(), ifID)
			require.NoError(t, err)
		})
	}
}

// TestScrapeHostEndpointAcceptsLooseJSON pins what we tolerate from ntopng, because a stricter decoder would either
// reject these responses or silently leave fields empty.
func TestScrapeHostEndpointAcceptsLooseJSON(t *testing.T) {
	t.Parallel()
	const host = `{"ip":"192.168.1.10","ifid":1,"bytes.sent":5,` + otherHostCounters + `}`
	tests := []struct {
		name     string
		body     string
		wantName string
	}{
		{"code after the hosts", `{"rsp":[` + host + `],"rc_str":"OK"}`, ""},
		{"trailing newline", `{"rc_str":"OK","rsp":[` + host + `]}` + "\n", ""},
		{"envelope names in another case", `{"RC_STR":"OK","Rsp":[` + host + `]}`, ""},
		{"host names in another case", `{"rc_str":"OK","rsp":[{"Ip":"192.168.1.10","IFID":1,"Bytes.Sent":5,` + otherHostCounters + `}]}`, ""},
		{"repeated envelope keys", `{"rc_str":"NOT_GRANTED","rsp":[{"ip":"192.0.2.1"}],"rc_str":"OK","rsp":[` + host + `]}`, ""},
		{"repeated host keys", `{"rc_str":"OK","rsp":[{"ip":"192.0.2.1","bytes.sent":1,` + host[1:] + `]}`, ""},
		{"invalid UTF-8", `{"rc_str":"OK","rsp":[{"name":"a` + "\xff" + `b",` + host[1:] + `]}`, "a\uFFFDb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(respond(tt.body))
			defer server.Close()

			c := CreateController(t.Context(), &config.Config{}, config.DefaultRequestTimeout)
			c.config.Ntopng.EndPoint = server.URL
			c.config.Ntopng.AuthMethod = testAuthMethod
			c.ifList = map[string]int{testIfName: 1}

			hosts, err := c.scrapeHostEndpoint(t.Context(), 1)
			require.NoError(t, err)
			assert.Equal(t, map[hostKey]*ntopHost{
				{IP: testHostIP, IfID: 1}: {IP: testHostIP, IfID: 1, IfName: testIfName, BytesSent: 5, Name: tt.wantName},
			}, hosts)
			assert.Zero(t, testutil.CollectAndCount(c.requestMetrics.errors))
		})
	}
}

func TestScrapeL7ProtocolEndpoint(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/lua/rest/v2/get/interface/l7/data.lua", r.URL.Path)
		assert.Equal(t, "1", r.URL.Query().Get("ifid"))
		_, err := w.Write([]byte(`{"rc_str":"OK","rsp":[{"application":{"name":"HTTP","id":7},` +
			`"bytes":{"rcvd":100,"sent":50,"total":150,"percentage":75},` +
			`"packets":{"rcvd":10,"sent":5,"total":15},"breed":"Safe","tot_num_flows":2}]}`))
		require.NoError(t, err)
	}))
	defer server.Close()

	c := CreateController(context.Background(), &config.Config{}, config.DefaultRequestTimeout)
	c.config.Ntopng.EndPoint = server.URL
	c.config.Ntopng.AuthMethod = testAuthMethod
	c.ifList = map[string]int{testIfName: 1}

	protocols, err := c.scrapeL7ProtocolEndpoint(context.Background(), 1)
	require.NoError(t, err)
	protocol, ok := protocols["1:HTTP"]
	require.True(t, ok)
	assert.Equal(t, testIfName, protocol.IfName)
	assert.Equal(t, 100.0, protocol.Bytes.Received)
	assert.Equal(t, 15.0, protocol.Packets.Total)
	assert.Equal(t, 2.0, protocol.Flows)
}

func TestScrapeL7ProtocolEndpointSkipsUnusableProtocols(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(respond(`{"rc_str":"OK","rsp":[{"application":{"name":"DNS"}},null,` +
		`{"application":{"name":"HTTP","id":7},` + l7Counters + `},{` + l7Counters + `}]}`))
	defer server.Close()

	c := CreateController(t.Context(), &config.Config{}, config.DefaultRequestTimeout)
	c.config.Ntopng.EndPoint = server.URL
	c.config.Ntopng.AuthMethod = testAuthMethod
	c.ifList = map[string]int{testIfName: 1}

	protocols, err := c.scrapeL7ProtocolEndpoint(t.Context(), 1)
	require.NoError(t, err)
	assert.Len(t, protocols, 1)
	assert.Contains(t, protocols, "1:HTTP")
	assert.Equal(t, 1.0, testutil.ToFloat64(
		c.requestMetrics.errors.WithLabelValues(testIfName, config.L7Protocols, reasonParse)))
}

func TestScrapeL7ProtocolEndpointHonorsControllerContext(t *testing.T) {
	t.Parallel()
	requestStarted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	c := CreateController(ctx, &config.Config{}, config.DefaultRequestTimeout)
	c.config.Ntopng.EndPoint = server.URL
	c.config.Ntopng.AuthMethod = testAuthMethod
	c.ifList = map[string]int{testIfName: 1}

	errCh := make(chan error, 1)
	go func() {
		_, err := c.scrapeL7ProtocolEndpoint(ctx, 1)
		errCh <- err
	}()

	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the L7 request to start")
	}
	cancel()

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("L7 request did not stop after canceling the controller context")
	}
}

// TestQueueScrapesParallelWorkers checks that every interface gets its own result, concurrency never exceeds
// the configured worker count even across shared targets, and a failing interface doesn't take the others down.
func TestQueueScrapesParallelWorkers(t *testing.T) {
	t.Parallel()
	interfaces := make([]string, 8)
	for i := range interfaces {
		interfaces[i] = fmt.Sprintf("test-if%d", i)
	}
	tests := []struct {
		name    string
		workers int
	}{
		{"serial by default", 1},
		{"parallel workers", 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			myConfig := &config.Config{}
			myConfig.Ntopng.ParallelWorkers = tt.workers
			myConfig.Host.InterfacesToMonitor = interfaces
			c := CreateController(context.Background(), myConfig, config.DefaultRequestTimeout)
			c.ifList = make(map[string]int, len(interfaces))
			for i, ifName := range interfaces {
				c.ifList[ifName] = i
			}

			var inFlight, maxInFlight atomic.Int64
			scrape := func(_ context.Context, interfaceId int) (map[int]string, error) {
				current := inFlight.Add(1)
				defer inFlight.Add(-1)
				for {
					seen := maxInFlight.Load()
					if current <= seen || maxInFlight.CompareAndSwap(seen, current) {
						break
					}
				}
				// We sleep briefly so that workers overlap when the limit allows them to
				time.Sleep(10 * time.Millisecond)
				if interfaceId == 0 {
					return nil, fmt.Errorf("simulated scrape failure")
				}
				return map[int]string{interfaceId: interfaces[interfaceId]}, nil
			}

			// Two targets share one group, the way ScrapeAllConfiguredTargets queues them, so the
			// worker cap must hold across both rather than per target
			group := c.newScrapeGroup()
			first := queueScrapes(context.Background(), &c, group, "first target", scrape)
			second := queueScrapes(context.Background(), &c, group, "second target", scrape)
			require.NoError(t, group.Wait())

			for _, results := range [][]scrapeResult[int, string]{first, second} {
				require.Len(t, results, len(interfaces))
				for i, result := range results {
					assert.Equal(t, interfaces[i], result.ifName)
					if i == 0 {
						require.Error(t, result.err)
						continue
					}
					require.NoError(t, result.err, "one bad interface shouldn't fail the others")
					assert.Equal(t, map[int]string{i: interfaces[i]}, result.values)
				}
			}
			assert.LessOrEqual(t, maxInFlight.Load(), int64(tt.workers),
				"concurrency should never exceed the configured worker count")
			if tt.workers == 1 {
				assert.Equal(t, int64(1), maxInFlight.Load(), "a single worker should scrape serially")
			}
		})
	}
}

// TestScrapeCycleHonorsDeadline checks that a hung endpoint can't drag a scrape cycle past
// scrapeInterval, even when requestTimeout is much larger.
func TestScrapeCycleHonorsDeadline(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	myConfig := &config.Config{}
	myConfig.Ntopng.EndPoint = server.URL
	myConfig.Ntopng.AuthMethod = testAuthMethod
	myConfig.Ntopng.ScrapeInterval = "100ms"
	myConfig.Ntopng.ScrapeTargets = []string{config.L7Protocols}
	myConfig.Host.InterfacesToMonitor = []string{testIfName, "eth1"}

	c := CreateController(context.Background(), myConfig, config.DefaultRequestTimeout)
	c.ifList = map[string]int{testIfName: 1, "eth1": 2}

	done := make(chan struct{})
	go func() {
		c.ScrapeAllConfiguredTargets()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scrape cycle was not bounded by the per-cycle deadline")
	}
}
