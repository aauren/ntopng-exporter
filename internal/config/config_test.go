package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const thirtySeconds = "30s"

func TestMetricServe(t *testing.T) {
	const base = "ntopng: {authMethod: none}\nhost: {interfacesToMonitor: [eth0]}\n"
	const invalidPort = "metric.serve.port must be between 1 and 65535"
	for _, tt := range []struct {
		name, yaml, address, wantErr string
	}{
		{"defaults", "", "0.0.0.0:3001", ""},
		{"IPv4", "ip: 192.0.2.1, port: 1", "192.0.2.1:1", ""},
		{"IPv6", "ip: '2001:db8::1', port: 65535", "[2001:db8::1]:65535", ""},
		{"default port", "ip: 127.0.0.1", "127.0.0.1:3001", ""},
		{"default IP", "port: 8080", "0.0.0.0:8080", ""},
		{"empty IP", "ip: ''", "", "metric.serve.ip"},
		{"partial IP", "ip: 127.0", "", "metric.serve.ip"},
		{"negative port", "port: -1", "", invalidPort},
		{"zero port", "port: 0", "", invalidPort},
		{"large port", "port: 65536", "", invalidPort},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "ntopng-exporter.yaml")
			data := base
			if tt.yaml != "" {
				data += "metric: {serve: {" + tt.yaml + "}}\n"
			}
			require.NoError(t, os.WriteFile(file, []byte(data), 0600))
			v := viper.New()
			v.SetConfigFile(file)
			cfg, err := parseConfig(v)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.address, cfg.Metric.Serve.Address())
		})
	}
}

func TestStaleAfter(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, yaml, want, wantErr string
	}{
		{"default interval", "", "3m0s", ""},
		{"follows scrape interval", "scrapeInterval: 15s", "45s", ""},
		{"explicit value", "scrapeInterval: 15s, staleAfter: 10m", "10m", ""},
		{"zero disables retention", "staleAfter: 0s", "0s", ""},
		{"negative", "staleAfter: -1s", "", "ntopng staleAfter must not be negative"},
		{"invalid", "staleAfter: later", "", "was not able to parse configured staleAfter: later"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "ntopng-exporter.yaml")
			data := "host: {interfacesToMonitor: [eth0]}\nntopng: {authMethod: none, " + tt.yaml + "}\n"
			require.NoError(t, os.WriteFile(file, []byte(data), 0600))
			v := viper.New()
			v.SetConfigFile(file)
			cfg, err := parseConfig(v)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.Ntopng.StaleAfter)
		})
	}
}

func TestValidateRequestTimeout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		scrapeInterval string
		requestTimeout string
		wantTimeout    string
		wantErr        string
	}{
		{name: "shorter than scrape interval", scrapeInterval: "1m", requestTimeout: thirtySeconds, wantTimeout: thirtySeconds},
		{name: "equal to scrape interval", scrapeInterval: thirtySeconds, requestTimeout: thirtySeconds, wantTimeout: thirtySeconds},
		{
			name:           "longer than scrape interval gets clamped",
			scrapeInterval: "15s",
			requestTimeout: thirtySeconds,
			wantTimeout:    "15s",
		},
		{
			name:           "zero timeout",
			scrapeInterval: "1m",
			requestTimeout: "0s",
			wantErr:        "ntopng requestTimeout must be greater than zero",
		},
		{
			name:           "negative timeout",
			scrapeInterval: "1m",
			requestTimeout: "-5s",
			wantErr:        "ntopng requestTimeout must be greater than zero",
		},
		{
			name:           "invalid timeout",
			scrapeInterval: "1m",
			requestTimeout: "slow",
			wantErr:        "was not able to parse configured request timeout: slow - time: invalid duration \"slow\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			config := Config{
				Ntopng: ntopng{
					AuthMethod:      "none",
					ScrapeInterval:  tt.scrapeInterval,
					RequestTimeout:  tt.requestTimeout,
					StaleAfter:      "3m",
					ScrapeTargets:   []string{AllScrape},
					ParallelWorkers: DefaultParallelWorkers,
				},
				Host: host{InterfacesToMonitor: []string{"eth0"}},
				Metric: metric{
					Serve: metricServe{IP: "0.0.0.0", Port: DefaultMetricServePort},
				},
			}

			err := config.validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.wantTimeout, config.Ntopng.RequestTimeout)
				return
			}
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestDefaultRequestTimeout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		scrapeInterval time.Duration
		want           time.Duration
	}{
		{name: "long interval capped at default", scrapeInterval: time.Minute, want: DefaultRequestTimeout},
		{name: "short interval wins", scrapeInterval: 15 * time.Second, want: 15 * time.Second},
		{name: "equal interval", scrapeInterval: DefaultRequestTimeout, want: DefaultRequestTimeout},
		{name: "zero interval falls back to default", scrapeInterval: 0, want: DefaultRequestTimeout},
		{name: "negative interval falls back to default", scrapeInterval: -time.Second, want: DefaultRequestTimeout},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, defaultRequestTimeout(tt.scrapeInterval))
		})
	}
}
