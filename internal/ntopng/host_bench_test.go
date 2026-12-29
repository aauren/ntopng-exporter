package ntopng

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aauren/ntopng-exporter/internal/config"
)

const (
	benchIfID = 1
	// Out of every eight generated hosts, this many are inside the subnets we keep
	benchLocalPerEight = 5
	// We spell out ntopng's own keys, so that a change to our JSON tags can't change the fixture
	benchDNSCounters = `{"num_queries":%[1]d,"num_replies_ok":%[1]d,"num_replies_error":%[1]d,"queries":{"num_a":%[1]d,"num_aaaa":%[1]d,` +
		`"num_any":%[1]d,"num_cname":%[1]d,"num_mx":%[1]d,"num_ns":%[1]d,"num_other":%[1]d,"num_ptr":%[1]d,"num_soa":%[1]d,"num_txt":%[1]d}}`
)

// hostStub answers in process so that we don't measure a server or the loopback. The first host request
// decides the reply and any other is refused, so that we can't end up rendering hosts while timing.
type hostStub struct {
	hosts, interfaces int
	request, reply    []byte
}

func (s *hostStub) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	switch req.URL.Path {
	case luaRestV2Get + interfaceListPath:
		ifList := make([]string, s.interfaces)
		for i := range ifList {
			ifList[i] = fmt.Sprintf(`{"ifid":%d,"ifname":"eth%d"}`, benchIfID+i, i)
		}
		body = fmt.Appendf(nil, `{"rc_str":"OK","rsp":[%s]}`, strings.Join(ifList, ","))
	case luaRestV2Get + hostCustomPath:
		defer req.Body.Close()
		request, err := io.ReadAll(req.Body)
		if err == nil && s.reply == nil {
			s.request = request
			s.reply, err = renderHosts(s.hosts, request)
		}
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(request, s.request) {
			return nil, fmt.Errorf("host request changed from %s to %s", s.request, request)
		}
		body = s.reply
	default:
		if req.Body != nil {
			defer req.Body.Close()
		}
		return nil, fmt.Errorf("no fixture for request path %q", req.URL.Path)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, ContentLength: int64(len(body)), Request: req,
		Body: io.NopCloser(chunkReader{bytes.NewReader(body)})}, nil
}

// chunkReader caps each read and hides WriterTo, because that's how a body comes off of a socket
type chunkReader struct{ body *bytes.Reader }

func (r chunkReader) Read(p []byte) (int, error) {
	return r.body.Read(p[:min(len(p), 16<<10)])
}

func renderHosts(count int, payload []byte) ([]byte, error) {
	var request struct {
		IfID   int    `json:"ifid"`
		Fields string `json:"field_alias"`
	}
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	rng := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- We need reproducible fixtures, not secrets
	hosts := make([]map[string]any, count)
	for i := range hosts {
		// We generate every field regardless, so that the others don't change when one isn't requested
		all := hostFields(rng, i, request.IfID)
		hosts[i] = make(map[string]any, len(all))
		for field := range strings.SplitSeq(request.Fields, ",") {
			value, ok := all[field]
			if !ok {
				return nil, fmt.Errorf("no fixture for requested host field %q", field)
			}
			if value != nil {
				hosts[i][field] = value
			}
		}
	}
	return json.Marshal(map[string]any{"rc": 0, "rc_str": "OK", "rsp": hosts})
}

// hostFields follows the proportions of a live ntopng 7.0, where most hosts have no name and only about half
// have a dns object, which is usually all zeros
func hostFields(rng *rand.Rand, i, ifID int) map[string]any {
	// Traffic is heavily skewed, so we vary the number of digits rather than just the value
	traffic := func() int64 { return rng.Int64N(1 << (10 + rng.IntN(30))) }
	small := func() int { return rng.IntN(500) }
	var name string
	if i%5 < 2 {
		name = fmt.Sprintf("host-%d.example.com", i)
	}
	var dns any
	if slot := i % 25; slot < 12 {
		n := small()
		if slot < 7 {
			n = 0
		}
		dns = json.RawMessage(fmt.Sprintf(`{"rcvd":`+benchDNSCounters+`,"sent":`+benchDNSCounters+`}`, n))
	}
	return map[string]any{
		"ip": hostIP(i), "name": name, "ifid": ifID, "vlan": []int{0, 0, 10, 20}[i/8%4], "dns": dns,
		"mac":        fmt.Sprintf("02:00:00:%02X:%02X:%02X", i>>16, i>>8&0xff, i&0xff),
		"bytes.sent": traffic(), "bytes.rcvd": traffic(), "packets.sent": traffic(), "packets.rcvd": traffic(),
		"active_flows.as_client": small(), "active_flows.as_server": small(),
		"total_flows.as_client": small(), "total_flows.as_server": small(),
		"num_alerts": small(), "total_alerts": small(),
	}
}

// hostIP is unique for the first 128k hosts
func hostIP(i int) string {
	high, mid, low := i>>16, i>>8&0xff, i&0xff
	switch slot := i % 8; {
	case slot < 3:
		return fmt.Sprintf("10.%d.%d.%d", high, mid, low)
	case slot < 6:
		// The last of these three lands in 2001:db8:2::/48, which we filter out
		return fmt.Sprintf("2001:db8:%d:0:211:22ff:fe%02x:%x", 1+slot/5, high, i&0xffff)
	}
	return fmt.Sprintf("198.%d.%d.%d", 18+high, mid, low)
}

func newStubbedController(tb testing.TB, hosts, interfaces int, dns, subnets bool) *Controller {
	tb.Helper()
	cfg := &config.Config{}
	cfg.Ntopng.EndPoint = "http://ntopng.invalid"
	cfg.Metric.ExcludeDNSMetrics = !dns
	if subnets {
		cfg.Metric.LocalSubnetsOnly = []string{"10.0.0.0/8", "2001:db8:1::/48"}
	}
	c := CreateController(tb.Context(), cfg, config.DefaultRequestTimeout)
	c.httpClient.Transport = &hostStub{hosts: hosts, interfaces: interfaces}
	require.NoError(tb, c.CacheInterfaceIds())
	return &c
}

func TestHostFixture(t *testing.T) {
	t.Parallel()
	const count = 1000
	withoutDNS := strings.Replace(hostCustomFields, "dns,", "", 1)
	for fields, wantDNS := range map[string]int{"dns," + withoutDNS: 480, withoutDNS: 0} {
		body, err := renderHosts(count, fmt.Appendf(nil, `{"ifid":%d,"field_alias":"%s"}`, benchIfID, fields))
		require.NoError(t, err)
		var response struct{ Rsp []map[string]json.RawMessage }
		require.NoError(t, json.Unmarshal(body, &response))
		require.Equal(t, count, len(response.Rsp))
		for _, host := range response.Rsp {
			delete(host, "dns")
			require.ElementsMatch(t, strings.Split(withoutDNS, ","), slices.Collect(maps.Keys(host)))
		}
		require.Equal(t, wantDNS, bytes.Count(body, []byte(`"dns":{`)), "hosts with a dns object")
		for _, key := range []string{"num_queries", "num_replies_ok", "num_replies_error", "num_a", "num_txt"} {
			require.Equal(t, 2*wantDNS, bytes.Count(body, []byte(`"`+key+`":`)), key)
		}
	}

	hosts, err := newStubbedController(t, count, 2, true, false).scrapeHostEndpoint(t.Context(), benchIfID)
	require.NoError(t, err)
	require.Equal(t, count, len(hosts), "host keys should be unique")
	local, err := newStubbedController(t, count, 2, true, true).scrapeHostEndpoint(t.Context(), benchIfID)
	require.NoError(t, err)
	require.Equal(t, count*benchLocalPerEight/8, len(local))
	for key, host := range hosts {
		require.Equal(t, testIfName, host.IfName)
		_, kept := local[key]
		require.Equal(t, strings.HasPrefix(key.IP, "10.") || strings.HasPrefix(key.IP, "2001:db8:1:"), kept, key.IP)
	}
}

// BenchmarkHostScrape times scraping the hosts of a single interface, from building the request through decoding,
// subnet filtering, and building the host map. ntopng is stubbed in memory, so there's no network time in here, and
// we don't cover the worker pool or publishing snapshots. The interfaces cases still only scrape one interface, they
// measure what it costs to resolve each host's interface name when ntopng knows about more of them.
func BenchmarkHostScrape(b *testing.B) {
	for _, hosts := range []int{1_000, 10_000, 100_000} {
		for _, dns := range []bool{true, false} {
			for _, subnets := range []bool{false, true} {
				benchmarkHostScrape(b, hosts, 1, dns, subnets)
			}
		}
	}
	for _, interfaces := range []int{10, 50} {
		benchmarkHostScrape(b, 10_000, interfaces, true, false)
	}
}

func benchmarkHostScrape(b *testing.B, hosts, interfaces int, dns, subnets bool) {
	b.Run(fmt.Sprintf("hosts=%d/dns=%t/subnets=%t/interfaces=%d", hosts, dns, subnets, interfaces), func(b *testing.B) {
		want := hosts
		if subnets {
			want = hosts * benchLocalPerEight / 8
		}
		c := newStubbedController(b, hosts, interfaces, dns, subnets)
		// The first scrape renders the reply, so it has to happen before we start timing
		_, err := c.scrapeHostEndpoint(b.Context(), benchIfID)
		require.NoError(b, err)

		b.ReportAllocs()
		for b.Loop() {
			got, err := c.scrapeHostEndpoint(b.Context(), benchIfID)
			if err != nil || len(got) != want {
				b.Fatalf("got %d hosts, want %d, error: %v", len(got), want, err)
			}
		}
	})
}
