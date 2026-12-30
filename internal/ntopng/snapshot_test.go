package ntopng

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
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
	flakyIfName   = "eth1"
	flakyIfID     = 2
	testStale     = 3 * time.Minute
	testHostsPath = luaRestV2Get + hostCustomPath
	jsonNull      = "null"
)

// snapshotFixture monitors two interfaces where every request works except for hosts on eth1, which each
// test scripts through flakyHosts
type snapshotFixture struct {
	*Controller
	clock      time.Time
	flakyHosts atomic.Pointer[http.HandlerFunc]
}

func newSnapshotFixture(t *testing.T, staleAfter time.Duration) *snapshotFixture {
	t.Helper()
	fixture := &snapshotFixture{clock: time.Unix(1798459200, 0)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.URL.Query().Get("ifid"))
		switch r.URL.Path {
		case testHostsPath:
			var payload struct {
				IfID int `json:"ifid"`
			}
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload)) {
				return
			}
			if payload.IfID == flakyIfID {
				(*fixture.flakyHosts.Load())(w, r)
				return
			}
			_, _ = w.Write([]byte(hostBody(payload.IfID, 1)))
		case luaRestV2Get + interfaceDataPath:
			_, _ = fmt.Fprintf(w, `{"rc_str":"OK","rsp":{"ifname":"if%d","ifid":"%d",`+interfaceCounters+`}}`, id, id)
		case luaRestV2Get + l7DataPath:
			_, _ = w.Write([]byte(`{"rc_str":"OK","rsp":[{"application":{"name":"HTTP","id":7},` + l7Counters + `}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	cfg := &config.Config{}
	cfg.Ntopng.EndPoint = server.URL
	cfg.Ntopng.AuthMethod = testAuthMethod
	cfg.Ntopng.ScrapeInterval = "1m"
	cfg.Ntopng.StaleAfter = staleAfter.String()
	cfg.Ntopng.ScrapeTargets = []string{config.AllScrape}
	cfg.Ntopng.ParallelWorkers = 4
	cfg.Host.InterfacesToMonitor = []string{testIfName, flakyIfName}
	controller := CreateController(t.Context(), cfg, config.DefaultRequestTimeout)
	controller.ifList = map[string]int{testIfName: 1, flakyIfName: flakyIfID}
	controller.now = func() time.Time { return fixture.clock }
	fixture.Controller = &controller
	return fixture
}

const (
	otherHostCounters = `"bytes.rcvd":0,"packets.rcvd":0,"packets.sent":0,"total_alerts":0,` +
		`"total_flows.as_client":0,"total_flows.as_server":0`
	interfaceCounters = `"bytes_download":0,"bytes_upload":0,"packets_download":0,"packets_upload":0,` +
		`"drops":0,"tcpPacketStats":{"lost":0,"out_of_order":0,"retransmissions":0}`
	l7Counters = `"bytes":{"rcvd":0,"sent":0,"total":0},"packets":{"rcvd":0,"sent":0,"total":0}`
)

func hostBody(ifID int, bytesSent float64) string {
	return fmt.Sprintf(`{"rc_str":"OK","rsp":[{"ip":%q,"ifid":%d,"bytes.sent":%g,`+otherHostCounters+`}]}`,
		testHostIP, ifID, bytesSent)
}

func respond(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

func fail(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "boom", http.StatusInternalServerError)
}

func hang(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

func (f *snapshotFixture) scrape(hosts http.HandlerFunc) {
	f.flakyHosts.Store(&hosts)
	f.ScrapeAllConfiguredTargets()
}

// bytesSent returns what we currently publish for the hosts on one interface
func (f *snapshotFixture) bytesSent(ifName string) []float64 {
	var got []float64
	for host := range f.Snapshot().Hosts() {
		if host.IfName == ifName {
			got = append(got, host.BytesSent)
		}
	}
	return got
}

// assertHealth checks the health gauges for hosts on eth1 and that everything else is still healthy
func (f *snapshotFixture) assertHealth(t *testing.T, success int, lastSuccess int64, stale int) {
	t.Helper()
	var expected strings.Builder
	write := func(name, help string, flaky, healthy int64) {
		fmt.Fprintf(&expected, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
		for _, ifName := range []string{testIfName, flakyIfName} {
			for _, target := range []string{config.HostScrape, config.InterfaceScrape, config.L7Protocols} {
				value := healthy
				if ifName == flakyIfName && target == config.HostScrape {
					value = flaky
				}
				fmt.Fprintf(&expected, "%s{ifname=%q,target=%q} %d\n", name, ifName, target, value)
			}
		}
	}
	write("ntopng_scrape_success", "whether the last completed scrape of ntopng succeeded, by interface and scrape target",
		int64(success), 1)
	write("ntopng_scrape_last_success_timestamp_seconds",
		"unix time of the last successful scrape of ntopng, 0 if there hasn't been one, by interface and scrape target",
		lastSuccess, f.snapshots.interfaces[testIfName].lastSuccess.Unix())
	write("ntopng_scrape_stale", "whether we're serving data retained from before a failed scrape, by interface and scrape target",
		int64(stale), 0)
	require.NoError(t, testutil.CollectAndCompare(newScrapeCollector(f.Controller), strings.NewReader(expected.String())))
}

func TestSnapshotLifecycle(t *testing.T) {
	t.Parallel()
	f := newSnapshotFixture(t, testStale)
	start := f.clock.Unix()
	recovery := f.clock.Add(7 * time.Minute).Unix()

	for _, step := range []struct {
		name        string
		advance     time.Duration
		hosts       http.HandlerFunc // nil means that no cycle has finished since the last step
		want        []float64
		success     int
		lastSuccess int64
		stale       int
	}{
		{"failure before the first success", 0, fail, nil, 0, 0, 0},
		{"first success", 0, respond(hostBody(flakyIfID, 10)), []float64{10}, 1, start, 0},
		{"failure retains data", time.Minute, fail, []float64{10}, 0, start, 1},
		{"repeated failure doesn't extend retention", time.Minute, fail, []float64{10}, 0, start, 1},
		{"just before expiry", time.Minute - time.Nanosecond, nil, []float64{10}, 0, start, 1},
		{"exact expiry without a new cycle", time.Nanosecond, nil, nil, 0, start, 0},
		{"failure after expiry", time.Minute, fail, nil, 0, start, 0},
		{"recovery", 3 * time.Minute, respond(hostBody(flakyIfID, 20)), []float64{20}, 1, recovery, 0},
		{"retention starts over after recovery", time.Minute, fail, []float64{20}, 0, recovery, 1},
		{"recovery replaces retained data", 0, respond(hostBody(flakyIfID, 30)), []float64{30}, 1, recovery + 60, 0},
		{"valid empty list clears data", time.Minute, respond(`{"rc_str":"OK","rsp":[]}`), nil, 1, recovery + 120, 0},
	} {
		f.clock = f.clock.Add(step.advance)
		if step.hosts != nil {
			f.scrape(step.hosts)
		}
		require.Equal(t, step.want, f.bytesSent(flakyIfName), step.name)
		require.Equal(t, []float64{1}, f.bytesSent(testIfName), "%s: other interface's hosts", step.name)
		require.Len(t, slices.Collect(f.Snapshot().Interfaces()), 2, step.name)
		require.Len(t, slices.Collect(f.Snapshot().L7Protocols()), 2, step.name)
		f.assertHealth(t, step.success, step.lastSuccess, step.stale)
	}
}

func TestExpiredSnapshotIsReleased(t *testing.T) {
	t.Parallel()
	f := newSnapshotFixture(t, testStale)
	f.scrape(respond(hostBody(flakyIfID, 10)))
	f.clock = f.clock.Add(testStale)
	f.scrape(fail)
	assert.Nil(t, f.snapshots.hosts[flakyIfName].values)
}

func TestSnapshotPinsExpiry(t *testing.T) {
	t.Parallel()
	f := newSnapshotFixture(t, testStale)
	f.scrape(respond(hostBody(flakyIfID, 0)))
	f.scrape(fail)
	before := f.Snapshot()
	f.clock = f.clock.Add(testStale)
	assert.Len(t, slices.Collect(before.Hosts()), 2)
	assert.Len(t, slices.Collect(f.Snapshot().Hosts()), 1)
}

func TestIncompleteCountersRetainData(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ target, payload string }{
		{config.InterfaceScrape, `{"ifname":"if1",` + strings.Replace(interfaceCounters, `"drops":0,`, "", 1) + `}`},
		{config.InterfaceScrape, `{"ifname":"if1",` + strings.Replace(interfaceCounters, `"lost":0`, `"lost":null`, 1) + `}`},
		{config.L7Protocols, `[{"application":{"name":"HTTP"},` + strings.Replace(l7Counters, `"sent":0,`, "", 1) + `}]`},
	} {
		t.Run(tt.target+" "+tt.payload, func(t *testing.T) {
			t.Parallel()
			f := newSnapshotFixture(t, testStale)
			f.config.Ntopng.ScrapeTargets = []string{tt.target}
			f.ScrapeAllConfiguredTargets()
			server := httptest.NewServer(respond(`{"rc_str":"OK","rsp":` + tt.payload + `}`))
			defer server.Close()
			f.config.Ntopng.EndPoint = server.URL
			f.ScrapeAllConfiguredTargets()
			s := f.Snapshot()
			if tt.target == config.InterfaceScrape {
				assert.Len(t, slices.Collect(s.Interfaces()), 2)
				assert.True(t, s.interfaces[testIfName].stale(s.now, s.staleAfter))
			} else {
				assert.Len(t, slices.Collect(s.L7Protocols()), 2)
				assert.True(t, s.l7Protocols[testIfName].stale(s.now, s.staleAfter))
			}
			assert.Equal(t, 1.0, testutil.ToFloat64(f.requestMetrics.errors.WithLabelValues(testIfName, tt.target, reasonParse)))
		})
	}
}

func TestZeroStaleAfterDropsOnFirstFailure(t *testing.T) {
	t.Parallel()
	f := newSnapshotFixture(t, 0)
	f.scrape(respond(hostBody(flakyIfID, 10)))
	start := f.clock.Unix()
	f.clock = f.clock.Add(time.Hour)
	assert.Equal(t, []float64{10}, f.bytesSent(flakyIfName), "only a failure should drop data")
	f.clock = time.Unix(start, 0)
	f.scrape(fail)
	assert.Empty(t, f.bytesSent(flakyIfName))
	f.assertHealth(t, 0, start, 0)
}

func TestFilteringOutEveryHostIsSuccess(t *testing.T) {
	t.Parallel()
	f := newSnapshotFixture(t, testStale)
	f.scrape(respond(hostBody(flakyIfID, 10)))
	f.config.Metric.LocalSubnetsOnly = []string{"10.0.0.0/8"}
	f.scrape(respond(hostBody(flakyIfID, 20)))
	assert.Empty(t, f.bytesSent(flakyIfName))
	f.assertHealth(t, 1, f.clock.Unix(), 0)
}

func TestFailedScrapesRetainData(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name           string
		hosts          http.HandlerFunc
		requestTimeout time.Duration
		scrapeInterval string
	}{
		{name: "request timeout", hosts: hang, requestTimeout: 100 * time.Millisecond},
		{name: "missed cycle deadline", hosts: hang, scrapeInterval: "200ms"},
		{name: "http status", hosts: fail},
		{name: "ntopng error", hosts: respond(`{"rc_str":"NOT_GRANTED","rsp":[]}`)},
		{name: "not json", hosts: respond("nope")},
		{name: "missing payload", hosts: respond(`{"rc_str":"OK"}`)},
		{name: "null payload", hosts: respond(`{"rc_str":"OK","rsp":null}`)},
		{name: "wrong payload type", hosts: respond(`{"rc_str":"OK","rsp":{}}`)},
		{name: "missing counter", hosts: respond(strings.Replace(hostBody(flakyIfID, 10), `"bytes.sent":10,`, "", 1))},
		{name: "null counter", hosts: respond(strings.Replace(hostBody(flakyIfID, 10), `"packets.sent":0`, `"packets.sent":null`, 1))},
		{name: "incomplete DNS", hosts: respond(strings.Replace(hostBody(flakyIfID, 10), `"ip"`, `"dns":{},"ip"`, 1))},
		{name: "no usable hosts", hosts: respond(
			`{"rc_str":"OK","rsp":[{"ip":"192.0.2.1","ifid":2},{"ip":"192.0.2.2","ifid":2,"bytes.sent":"bad"}]}`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newSnapshotFixture(t, testStale)
			f.scrape(respond(hostBody(flakyIfID, 10)))
			start := f.clock.Unix()
			f.clock = f.clock.Add(time.Minute)
			if tt.requestTimeout > 0 {
				f.httpClient.Timeout = tt.requestTimeout
			}
			if tt.scrapeInterval != "" {
				f.config.Ntopng.ScrapeInterval = tt.scrapeInterval
			}
			f.scrape(tt.hosts)
			assert.Equal(t, []float64{10}, f.bytesSent(flakyIfName))
			f.assertHealth(t, 0, start, 1)
		})
	}
}

// TestUnusableHostsAreSkipped checks that a host we can't use only costs us that host, wherever it is in the list
func TestUnusableHostsAreSkipped(t *testing.T) {
	t.Parallel()
	good := fmt.Sprintf(`{"ip":%q,"ifid":%d,"bytes.sent":20,`+otherHostCounters+`}`, testHostIP, flakyIfID)
	for name, bad := range map[string]string{
		"missing counter":  `{"ip":"192.0.2.2","ifid":2,` + otherHostCounters + `}`,
		"null counter":     `{"ip":"192.0.2.2","ifid":2,"bytes.sent":null,` + otherHostCounters + `}`,
		"string counter":   `{"ip":"192.0.2.2","ifid":2,"bytes.sent":"1",` + otherHostCounters + `}`,
		"negative counter": `{"ip":"192.0.2.2","ifid":2,"bytes.sent":-5,` + otherHostCounters + `}`,
		"incomplete DNS":   `{"ip":"192.0.2.2","ifid":2,"dns":{},"bytes.sent":1,` + otherHostCounters + `}`,
		"DNS as a list":    `{"ip":"192.0.2.2","ifid":2,"dns":[],"bytes.sent":1,` + otherHostCounters + `}`,
		"missing IP":       `{"ifid":2,"bytes.sent":1,` + otherHostCounters + `}`,
		"null host":        jsonNull,
	} {
		for _, hosts := range [][]string{{bad, good}, {good, bad}, {bad, good, bad}} {
			t.Run(fmt.Sprintf("%s in %d hosts", name, len(hosts)), func(t *testing.T) {
				t.Parallel()
				f := newSnapshotFixture(t, testStale)
				f.scrape(respond(hostBody(flakyIfID, 10)))
				f.clock = f.clock.Add(time.Minute)
				f.scrape(respond(`{"rc_str":"OK","rsp":[` + strings.Join(hosts, ",") + `]}`))
				assert.Equal(t, []float64{20}, f.bytesSent(flakyIfName))
				f.assertHealth(t, 1, f.clock.Unix(), 0)
				assert.Equal(t, 1.0, testutil.ToFloat64(
					f.requestMetrics.errors.WithLabelValues(flakyIfName, config.HostScrape, reasonParse)),
					"we count the response once, not every host that we skipped")
			})
		}
	}
}

// TestUnnamedPayloadsAreFailures covers payloads that decode cleanly but would publish blank series
func TestUnnamedPayloadsAreFailures(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		target, payload string
	}{
		{config.InterfaceScrape, `{}`},
		{config.InterfaceScrape, `{` + interfaceCounters + `}`},
		{config.InterfaceScrape, jsonNull},
		{config.L7Protocols, `[null]`},
		{config.L7Protocols, `[{` + l7Counters + `}]`},
		{config.L7Protocols, jsonNull},
	} {
		t.Run(tt.target+" "+tt.payload, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(respond(fmt.Sprintf(`{"rc_str":"OK","rsp":%s}`, tt.payload)))
			defer server.Close()
			f := newSnapshotFixture(t, testStale)
			f.config.Ntopng.EndPoint = server.URL
			f.config.Ntopng.ScrapeTargets = []string{tt.target}
			f.ScrapeAllConfiguredTargets()
			assert.Empty(t, slices.Collect(f.Snapshot().Interfaces()))
			assert.Empty(t, slices.Collect(f.Snapshot().L7Protocols()))
			assert.Equal(t, 2, testutil.CollectAndCount(f.requestMetrics.errors), "one error per interface")
		})
	}
}

func TestShutdownDoesNotCountAsFailure(t *testing.T) {
	t.Parallel()
	f := newSnapshotFixture(t, testStale)
	f.scrape(respond(hostBody(flakyIfID, 10)))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f.ctx = ctx
	f.scrape(fail)
	assert.Equal(t, []float64{10}, f.bytesSent(flakyIfName))
	f.assertHealth(t, 1, f.clock.Unix(), 0)
}

// TestDuplicateKeysAcrossInterfaces guards against duplicate series, which would fail the entire gather
func TestDuplicateKeysAcrossInterfaces(t *testing.T) {
	t.Parallel()
	now := time.Unix(1798459200, 0)
	var published targetSnapshots[string, int]
	published = published.next([]scrapeResult[string, int]{
		{ifName: testIfName, values: map[string]int{"shared": 1, "old": 2}, completedAt: now},
		{ifName: flakyIfName, values: map[string]int{"shared": 3, "new": 4}, completedAt: now.Add(time.Second)},
	}, now, testStale)
	assert.ElementsMatch(t, []int{2, 3, 4}, slices.Collect(published.all(now, testStale)))
}

func TestNextLeavesPublishedSnapshotsAlone(t *testing.T) {
	t.Parallel()
	now := time.Unix(1798459200, 0)
	published := targetSnapshots[string, int](nil).next([]scrapeResult[string, int]{
		{ifName: testIfName, values: map[string]int{"host": 1}, completedAt: now},
	}, now, testStale)
	_ = published.next([]scrapeResult[string, int]{
		{ifName: testIfName, values: map[string]int{"host": 2}, completedAt: now},
	}, now, testStale)
	assert.Equal(t, []int{1}, slices.Collect(published.all(now, testStale)))
}
