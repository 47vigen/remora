package config

import (
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Listen != ":8080" {
		t.Errorf("Listen = %q", c.Listen)
	}
	if c.DataDir != "/data" {
		t.Errorf("DataDir = %q", c.DataDir)
	}
	if c.AdminPassword != "" {
		t.Errorf("AdminPassword = %q", c.AdminPassword)
	}
	if c.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v", c.LogLevel)
	}
	if c.EngineDir != "/usr/local/lib/remora/engines" {
		t.Errorf("EngineDir = %q", c.EngineDir)
	}
	if c.MasterKey != "" {
		t.Errorf("MasterKey = %q", c.MasterKey)
	}
	if want := (Ports{18080, 18317, 18090}); c.Ports != want {
		t.Errorf("Ports = %+v, want %+v", c.Ports, want)
	}
	if got := c.DBPath(); got != "/data/remora.db" {
		t.Errorf("DBPath = %q", got)
	}
	if c.StatsBackfillPace != 500*time.Millisecond {
		t.Errorf("StatsBackfillPace = %v, want 500ms", c.StatsBackfillPace)
	}
	if c.LogRetentionDays != 7 {
		t.Errorf("LogRetentionDays = %d, want 7", c.LogRetentionDays)
	}
}

func TestLoadDrainTimeout(t *testing.T) {
	for _, tc := range []struct {
		value       string
		drain, stop time.Duration
	}{
		{"", 5 * time.Second, 8 * time.Second},
		{"90s", 90 * time.Second, 93 * time.Second},
	} {
		c, err := Load(envFrom(map[string]string{"REMORA_DRAIN_TIMEOUT": tc.value}))
		if err != nil {
			t.Fatalf("Load(%q): %v", tc.value, err)
		}
		if c.DrainTimeout != tc.drain || c.StopTimeout() != tc.stop {
			t.Errorf("Load(%q): drain %v, stop %v; want %v, %v", tc.value, c.DrainTimeout, c.StopTimeout(), tc.drain, tc.stop)
		}
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := Load(envFrom(map[string]string{
		"REMORA_LISTEN":              "127.0.0.1:9000",
		"REMORA_DATA":                "/tmp/x",
		"REMORA_ADMIN_PASSWORD":      "s3cret",
		"REMORA_LOG_LEVEL":           "debug",
		"REMORA_ENGINE_DIR":          "/opt/e",
		"REMORA_MASTER_KEY":          "a2V5",
		"REMORA_PORT_ROUTER":         "28080",
		"REMORA_DRAIN_TIMEOUT":       "2500ms",
		"REMORA_STATS_BACKFILL_PACE": "800ms",
		"REMORA_LOG_RETENTION_DAYS":  "14",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		Listen:        "127.0.0.1:9000",
		DataDir:       "/tmp/x",
		AdminPassword: "s3cret",
		LogLevel:      slog.LevelDebug,
		EngineDir:     "/opt/e",
		MasterKey:     "a2V5",
		Ports:         Ports{Bifrost: 28080, CLIProxyAPI: 18317, Soniox: 18090},
		DrainTimeout:  2500 * time.Millisecond,
		Cooling:       Cooling{Count429: 3, Window429: time.Minute, Default: 5 * time.Minute, Poll: time.Second, SubscriptionDefault: 30 * time.Second},

		SonioxAddr:          "127.0.0.1:18090",
		SonioxBaseURL:       "https://api.soniox.com",
		SonioxPollInterval:  time.Second,
		SonioxDeadline:      30 * time.Minute,
		SonioxSweepInterval: 10 * time.Minute,
		QuotaInterval:       15 * time.Minute,
		StatsBackfillPace:   800 * time.Millisecond,
		LogRetentionDays:    14,
		PricesURL:           DefaultPricesURL,
		PricesInterval:      DefaultPricesInterval,
		SurplusInterval:     DefaultSurplusInterval,
		ChainHeaderTimeout:  DefaultChainHeaderTimeout,
		StreamEarlyHeaders:  DefaultStreamEarlyHeaders,
	}
	if c != want {
		t.Errorf("Load = %+v, want %+v", c, want)
	}
	if got := c.DBPath(); got != "/tmp/x/remora.db" {
		t.Errorf("DBPath = %q", got)
	}
}

func TestLoadRejects(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"bad level", map[string]string{"REMORA_LOG_LEVEL": "loud"}, "REMORA_LOG_LEVEL"},
		{"port not a number", map[string]string{"REMORA_PORT_SPEECH": "x"}, "REMORA_PORT_SPEECH"},
		{"port out of range", map[string]string{"REMORA_PORT_ROUTER": "70000"}, "REMORA_PORT_ROUTER"},
		{"internal ports collide", map[string]string{"REMORA_PORT_SPEECH": "18080"}, "REMORA_PORT_SPEECH"},
		{"listen collides with internal", map[string]string{"REMORA_LISTEN": ":18317"}, "REMORA_LISTEN"},
		{"listen unparsable", map[string]string{"REMORA_LISTEN": "nonsense"}, "REMORA_LISTEN"},
		{"poll interval unparsable", map[string]string{"REMORA_SONIOX_POLL_INTERVAL": "soon"}, "REMORA_SONIOX_POLL_INTERVAL"},
		{"deadline not positive", map[string]string{"REMORA_SONIOX_DEADLINE": "0s"}, "REMORA_SONIOX_DEADLINE"},
		{"sweep interval negative", map[string]string{"REMORA_SONIOX_SWEEP_INTERVAL": "-1m"}, "REMORA_SONIOX_SWEEP_INTERVAL"},
		{"drain timeout not a duration", map[string]string{"REMORA_DRAIN_TIMEOUT": "soon"}, "REMORA_DRAIN_TIMEOUT"},
		{"drain timeout not positive", map[string]string{"REMORA_DRAIN_TIMEOUT": "0s"}, "REMORA_DRAIN_TIMEOUT"},
		{"stats backfill pace not positive", map[string]string{"REMORA_STATS_BACKFILL_PACE": "0s"}, "REMORA_STATS_BACKFILL_PACE"},
		{"drain timeout leaves no room for stop", map[string]string{"REMORA_DRAIN_TIMEOUT": "9223372036854775807ns"}, "REMORA_DRAIN_TIMEOUT"},
		{"soniox base URL not http", map[string]string{"REMORA_SONIOX_BASE_URL": "ftp://x.test"}, "REMORA_SONIOX_BASE_URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(envFrom(tt.env))
			if err == nil {
				t.Fatal("Load: want error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %q, want it to name %q", err, tt.wantErr)
			}
		})
	}
}

func TestConfigSonioxDefaults(t *testing.T) {
	c, err := Load(func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.SonioxAddr != "127.0.0.1:18090" {
		t.Errorf("SonioxAddr = %q", c.SonioxAddr)
	}
	if c.SonioxBaseURL != "https://api.soniox.com" {
		t.Errorf("SonioxBaseURL = %q", c.SonioxBaseURL)
	}
	if c.SonioxPollInterval != time.Second {
		t.Errorf("SonioxPollInterval = %v", c.SonioxPollInterval)
	}
	if c.SonioxDeadline != 30*time.Minute {
		t.Errorf("SonioxDeadline = %v", c.SonioxDeadline)
	}
	if c.SonioxSweepInterval != 10*time.Minute {
		t.Errorf("SonioxSweepInterval = %v", c.SonioxSweepInterval)
	}
}

func TestConfigSonioxOverrides(t *testing.T) {
	c, err := Load(envFrom(map[string]string{
		"REMORA_PORT_SPEECH":           "19000",
		"REMORA_SONIOX_DEADLINE":       "1h",
		"REMORA_SONIOX_BASE_URL":       "http://fakes:9090/u/sx",
		"REMORA_SONIOX_POLL_INTERVAL":  "500ms",
		"REMORA_SONIOX_SWEEP_INTERVAL": "2s",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.SonioxAddr != "127.0.0.1:19000" {
		t.Errorf("SonioxAddr = %q", c.SonioxAddr)
	}
	if c.SonioxDeadline != time.Hour {
		t.Errorf("SonioxDeadline = %v", c.SonioxDeadline)
	}
	if c.SonioxBaseURL != "http://fakes:9090/u/sx" {
		t.Errorf("SonioxBaseURL = %q", c.SonioxBaseURL)
	}
	if c.SonioxPollInterval != 500*time.Millisecond {
		t.Errorf("SonioxPollInterval = %v", c.SonioxPollInterval)
	}
	if c.SonioxSweepInterval != 2*time.Second {
		t.Errorf("SonioxSweepInterval = %v", c.SonioxSweepInterval)
	}
}

func TestConfigPerformanceSettings(t *testing.T) {
	c, err := Load(func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.PprofAddr != "" || c.LogContent || c.Cooling.SubscriptionDefault != 30*time.Second {
		t.Errorf("defaults: PprofAddr=%q LogContent=%v SubscriptionDefault=%v", c.PprofAddr, c.LogContent,
			c.Cooling.SubscriptionDefault)
	}
	c, err = Load(envFrom(map[string]string{
		EnvPprofAddr: "127.0.0.1:6060", EnvLogContent: "true", EnvCoolingSubscriptionDefault: "10s",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.PprofAddr != "127.0.0.1:6060" || !c.LogContent || c.Cooling.SubscriptionDefault != 10*time.Second {
		t.Errorf("overrides: PprofAddr=%q LogContent=%v SubscriptionDefault=%v", c.PprofAddr, c.LogContent,
			c.Cooling.SubscriptionDefault)
	}
	for name, env := range map[string]map[string]string{
		"pprof on a public address": {EnvPprofAddr: "0.0.0.0:6060"},
		"pprof without a port":      {EnvPprofAddr: "localhost"},
		"log content not a bool":    {EnvLogContent: "maybe"},
	} {
		if _, err := Load(envFrom(env)); err == nil {
			t.Errorf("%s: Load succeeded, want an error", name)
		}
	}
}

func TestLoadQuotaInterval(t *testing.T) {
	for v, want := range map[string]time.Duration{"": 15 * time.Minute, "0": 0, "5m": 5 * time.Minute} {
		c, err := Load(envFrom(map[string]string{"REMORA_QUOTA_INTERVAL": v}))
		if err != nil || c.QuotaInterval != want {
			t.Errorf("REMORA_QUOTA_INTERVAL=%q: %v, %v; want %v", v, c.QuotaInterval, err, want)
		}
	}
	for _, v := range []string{"4m59s", "abc", "-1m"} {
		_, err := Load(envFrom(map[string]string{"REMORA_QUOTA_INTERVAL": v}))
		if err == nil || !strings.Contains(err.Error(), "REMORA_QUOTA_INTERVAL") || !strings.Contains(err.Error(), "want 0 (off) or a duration of at least 5m") {
			t.Errorf("REMORA_QUOTA_INTERVAL=%q: err = %v", v, err)
		}
	}
}

func TestLoadQuotaBaseURL(t *testing.T) {
	for _, v := range []string{"", "http://fakes:9090/u/quota"} {
		c, err := Load(envFrom(map[string]string{"REMORA_TEST_QUOTA_BASE_URL": v}))
		if err != nil || c.QuotaBaseURL != v {
			t.Errorf("REMORA_TEST_QUOTA_BASE_URL=%q: %q, %v", v, c.QuotaBaseURL, err)
		}
	}
	if _, err := Load(envFrom(map[string]string{"REMORA_TEST_QUOTA_BASE_URL": "ftp://x"})); err == nil || !strings.Contains(err.Error(), "REMORA_TEST_QUOTA_BASE_URL") {
		t.Errorf("ftp base: err = %v", err)
	}
}

func TestLoadLegacyQuotaBaseURLIgnored(t *testing.T) {
	c, err := Load(envFrom(map[string]string{"REMORA_QUOTA_BASE_URL": "http://example.test"}))
	if err != nil || c.QuotaBaseURL != "" {
		t.Fatalf("legacy quota URL: %q, %v", c.QuotaBaseURL, err)
	}
}

func TestPricesIntervalEnv(t *testing.T) {
	lookupFrom := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			v, ok := m[k]
			return v, ok
		}
	}

	c, err := LoadLookup(lookupFrom(map[string]string{}))
	if err != nil {
		t.Fatalf("unset: %v", err)
	}
	if c.PricesInterval != 24*time.Hour {
		t.Errorf("unset PricesInterval = %v, want 24h", c.PricesInterval)
	}
	if c.PricesURL != DefaultPricesURL {
		t.Errorf("unset PricesURL = %q, want %q", c.PricesURL, DefaultPricesURL)
	}

	c, err = LoadLookup(lookupFrom(map[string]string{
		"REMORA_PRICES_INTERVAL": "2h",
		"REMORA_PRICES_URL":      "",
	}))
	if err != nil {
		t.Fatalf("2h + empty URL: %v", err)
	}
	if c.PricesInterval != 2*time.Hour {
		t.Errorf("PricesInterval = %v, want 2h", c.PricesInterval)
	}
	if c.PricesURL != "" {
		t.Errorf("PricesURL = %q, want empty string (off)", c.PricesURL)
	}

	for _, bad := range []string{"30m", "0", "-1h", "abc"} {
		_, err := LoadLookup(lookupFrom(map[string]string{"REMORA_PRICES_INTERVAL": bad}))
		if err == nil || !strings.Contains(err.Error(), "REMORA_PRICES_INTERVAL") {
			t.Errorf("REMORA_PRICES_INTERVAL=%q: err = %v, want error naming REMORA_PRICES_INTERVAL", bad, err)
		}
	}

	if _, err := LoadLookup(lookupFrom(map[string]string{"REMORA_PRICES_URL": "ftp://x.test"})); err == nil || !strings.Contains(err.Error(), "REMORA_PRICES_URL") {
		t.Errorf("ftp prices URL: err = %v, want error naming REMORA_PRICES_URL", err)
	}

	t.Setenv("REMORA_PRICES_URL", "")
	c, err = LoadLookup(os.LookupEnv)
	if err != nil {
		t.Fatalf("LoadLookup(os.LookupEnv): %v", err)
	}
	if c.PricesURL != "" {
		t.Errorf("PricesURL with explicit empty env = %q, want empty (off)", c.PricesURL)
	}
}

func TestConfigSurplusInterval(t *testing.T) {
	c, err := Load(envFrom(map[string]string{}))
	if err != nil {
		t.Fatalf("empty env: %v", err)
	}
	if c.SurplusInterval != 5*time.Minute {
		t.Errorf("unset SurplusInterval = %v, want 5m", c.SurplusInterval)
	}

	c, err = Load(envFrom(map[string]string{
		"REMORA_SURPLUS_INTERVAL":      "10m",
		"REMORA_TEST_SURPLUS_BASE_URL": "http://127.0.0.1:8090/s/a",
	}))
	if err != nil {
		t.Fatalf("10m: %v", err)
	}
	if c.SurplusInterval != 10*time.Minute {
		t.Errorf("10m SurplusInterval = %v, want 10m", c.SurplusInterval)
	}
	if c.SurplusBaseURL != "http://127.0.0.1:8090/s/a" {
		t.Errorf("SurplusBaseURL = %q", c.SurplusBaseURL)
	}

	for _, bad := range []string{"4m", "0", "x"} {
		_, err := Load(envFrom(map[string]string{"REMORA_SURPLUS_INTERVAL": bad}))
		if err == nil || !strings.Contains(err.Error(), "REMORA_SURPLUS_INTERVAL") || !strings.Contains(err.Error(), "want a duration of at least 5m") {
			t.Errorf("REMORA_SURPLUS_INTERVAL=%q: err = %v, want REMORA_SURPLUS_INTERVAL: want a duration of at least 5m", bad, err)
		}
	}

	if _, err := Load(envFrom(map[string]string{"REMORA_TEST_SURPLUS_BASE_URL": "ftp://x.test"})); err == nil || !strings.Contains(err.Error(), "REMORA_TEST_SURPLUS_BASE_URL") {
		t.Errorf("ftp surplus base URL: err = %v", err)
	}
}

func TestLoadChainHeaderTimeout(t *testing.T) {
	for v, want := range map[string]time.Duration{
		"":    300 * time.Second,
		"0":   0,
		"0s":  0,
		"45s": 45 * time.Second,
	} {
		c, err := Load(envFrom(map[string]string{EnvChainHeaderTimeout: v}))
		if err != nil || c.ChainHeaderTimeout != want {
			t.Errorf("%s=%q: %v, %v; want %v", EnvChainHeaderTimeout, v, c.ChainHeaderTimeout, err, want)
		}
	}
	for _, bad := range []string{"-1s", "soon"} {
		_, err := Load(envFrom(map[string]string{EnvChainHeaderTimeout: bad}))
		if err == nil || !strings.Contains(err.Error(), EnvChainHeaderTimeout) {
			t.Errorf("%s=%q: err = %v, want error naming %s", EnvChainHeaderTimeout, bad, err, EnvChainHeaderTimeout)
		}
	}
}

func TestLoadStreamEarlyHeaders(t *testing.T) {
	for v, want := range map[string]time.Duration{
		"":    60 * time.Second,
		"0":   0,
		"0s":  0,
		"30s": 30 * time.Second,
	} {
		c, err := Load(envFrom(map[string]string{EnvStreamEarlyHeaders: v}))
		if err != nil || c.StreamEarlyHeaders != want {
			t.Errorf("%s=%q: %v, %v; want %v", EnvStreamEarlyHeaders, v, c.StreamEarlyHeaders, err, want)
		}
	}
	for _, bad := range []string{"-1s", "soon"} {
		_, err := Load(envFrom(map[string]string{EnvStreamEarlyHeaders: bad}))
		if err == nil || !strings.Contains(err.Error(), EnvStreamEarlyHeaders) {
			t.Errorf("%s=%q: err = %v, want error naming %s", EnvStreamEarlyHeaders, bad, err, EnvStreamEarlyHeaders)
		}
	}
}

func TestLoadLogRetentionDays(t *testing.T) {
	for v, want := range map[string]int{
		"":   7,
		"1":  1,
		"30": 30,
	} {
		c, err := Load(envFrom(map[string]string{EnvLogRetentionDays: v}))
		if err != nil || c.LogRetentionDays != want {
			t.Errorf("%s=%q: %d, %v; want %d", EnvLogRetentionDays, v, c.LogRetentionDays, err, want)
		}
	}
	for _, bad := range []string{"0", "-1", "-7", "abc", "7.5", "7d"} {
		_, err := Load(envFrom(map[string]string{EnvLogRetentionDays: bad}))
		if err == nil || !strings.Contains(err.Error(), EnvLogRetentionDays) {
			t.Errorf("%s=%q: err = %v, want error naming %s", EnvLogRetentionDays, bad, err, EnvLogRetentionDays)
		}
	}
}
