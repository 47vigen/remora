// Package config loads remora's runtime settings from the environment.
package config

import (
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"time"
)

// Environment variables read by Load.
const (
	EnvListen        = "REMORA_LISTEN"
	EnvDrainTimeout  = "REMORA_DRAIN_TIMEOUT"
	EnvData          = "REMORA_DATA"
	EnvAdminPassword = "REMORA_ADMIN_PASSWORD" //nolint:gosec // G101: a variable name, not a credential.
	EnvLogLevel      = "REMORA_LOG_LEVEL"
	EnvEngineDir     = "REMORA_ENGINE_DIR"
	EnvMasterKey     = "REMORA_MASTER_KEY"
	EnvPortRouter    = "REMORA_PORT_ROUTER"
	EnvPortAccounts  = "REMORA_PORT_ACCOUNTS"
	EnvPortSpeech    = "REMORA_PORT_SPEECH"

	EnvSonioxBaseURL       = "REMORA_SONIOX_BASE_URL"
	EnvSonioxPollInterval  = "REMORA_SONIOX_POLL_INTERVAL"
	EnvSonioxDeadline      = "REMORA_SONIOX_DEADLINE"
	EnvSonioxSweepInterval = "REMORA_SONIOX_SWEEP_INTERVAL"
	EnvCooling429Count     = "REMORA_COOLING_429_COUNT"
	EnvCooling429Window    = "REMORA_COOLING_429_WINDOW"
	EnvCoolingDefault      = "REMORA_COOLING_DEFAULT"
	EnvCoolingPoll         = "REMORA_COOLING_POLL"

	EnvCoolingSubscriptionDefault = "REMORA_COOLING_SUBSCRIPTION_DEFAULT"
	EnvPprofAddr                  = "REMORA_PPROF_ADDR"
	EnvLogContent                 = "REMORA_LOG_CONTENT"
	EnvLogRetentionDays           = "REMORA_LOG_RETENTION_DAYS"
	EnvQuotaInterval              = "REMORA_QUOTA_INTERVAL"
	EnvQuotaBaseURL               = "REMORA_TEST_QUOTA_BASE_URL"
	EnvStatsBackfillPace          = "REMORA_STATS_BACKFILL_PACE"
	EnvPricesURL                  = "REMORA_PRICES_URL"
	EnvPricesInterval             = "REMORA_PRICES_INTERVAL"
	EnvSurplusInterval            = "REMORA_SURPLUS_INTERVAL"
	EnvSurplusBaseURL             = "REMORA_TEST_SURPLUS_BASE_URL"
	EnvChainHeaderTimeout         = "REMORA_CHAIN_HEADER_TIMEOUT"
	EnvStreamEarlyHeaders         = "REMORA_STREAM_EARLY_HEADERS"
)

// Defaults applied when a variable is unset or empty.
const (
	DefaultListen       = ":8080"
	DefaultDrainTimeout = 5 * time.Second
	DefaultDataDir      = "/data"
	DefaultEngineDir    = "/usr/local/lib/remora/engines"
	DefaultPortRouter   = 18080
	DefaultPortAccounts = 18317
	DefaultPortSpeech   = 18090

	DefaultSonioxBaseURL       = "https://api.soniox.com"
	DefaultSonioxPollInterval  = time.Second
	DefaultSonioxDeadline      = 30 * time.Minute
	DefaultSonioxSweepInterval = 10 * time.Minute
	DefaultCooling429Count     = 3
	DefaultCooling429Window    = 60 * time.Second
	DefaultCoolingDefault      = 5 * time.Minute
	DefaultCoolingPoll         = time.Second

	DefaultCoolingSubscriptionDefault = 30 * time.Second
	// DefaultQuotaInterval and MinQuotaInterval equal quota.DefaultInterval and quota.MinInterval; quota imports
	// accounts, whose tests import config, so config cannot import quota.
	DefaultQuotaInterval = 15 * time.Minute
	MinQuotaInterval     = 5 * time.Minute

	DefaultPricesURL      = "https://models.dev/api.json"
	DefaultPricesInterval = 24 * time.Hour
	MinPricesInterval     = time.Hour

	DefaultSurplusInterval = 5 * time.Minute
	MinSurplusInterval     = 5 * time.Minute

	DefaultChainHeaderTimeout = 300 * time.Second
	DefaultStreamEarlyHeaders = 60 * time.Second
	DefaultLogRetentionDays   = 7
)

// Ports are the loopback ports of the internal processes. The Go fields name
// the engines; the variables that set them are neutral.
type Ports struct {
	Bifrost     int // REMORA_PORT_ROUTER
	CLIProxyAPI int // REMORA_PORT_ACCOUNTS
	Soniox      int // REMORA_PORT_SPEECH
}

// Cooling tunes when an alias member that keeps failing is left out of its chains, and how often the front door's
// log is read for failures.
type Cooling struct {
	Count429  int           // REMORA_COOLING_429_COUNT, default 3: 429s within Window429 that cool a member
	Window429 time.Duration // REMORA_COOLING_429_WINDOW, default 60s
	Default   time.Duration // REMORA_COOLING_DEFAULT, default 5m: cooldown when the upstream gave no retry hint
	Poll      time.Duration // REMORA_COOLING_POLL, default 1s: how often the front door's log is read
	// SubscriptionDefault is the cooldown of a subscription member without a retry hint: the accounts behind it come
	// back within seconds. REMORA_COOLING_SUBSCRIPTION_DEFAULT, default 30s.
	SubscriptionDefault time.Duration
}

// Config is remora's runtime configuration.
type Config struct {
	Listen        string        // REMORA_LISTEN, default ":8080"
	DataDir       string        // REMORA_DATA, default "/data"
	AdminPassword string        // REMORA_ADMIN_PASSWORD, "" = generate at first boot
	LogLevel      slog.Level    // REMORA_LOG_LEVEL, default info
	EngineDir     string        // REMORA_ENGINE_DIR, default "/usr/local/lib/remora/engines"
	MasterKey     string        // REMORA_MASTER_KEY, "" = $REMORA_DATA/master.key
	Ports         Ports         // REMORA_PORT_ROUTER, REMORA_PORT_ACCOUNTS, REMORA_PORT_SPEECH
	DrainTimeout  time.Duration // REMORA_DRAIN_TIMEOUT, default 5s

	// The speech-to-text adapter.
	SonioxAddr          string        // "127.0.0.1:" + Ports.Soniox
	SonioxBaseURL       string        // REMORA_SONIOX_BASE_URL, default "https://api.soniox.com"
	SonioxPollInterval  time.Duration // REMORA_SONIOX_POLL_INTERVAL, default 1s
	SonioxDeadline      time.Duration // REMORA_SONIOX_DEADLINE, default 30m
	SonioxSweepInterval time.Duration // REMORA_SONIOX_SWEEP_INTERVAL, default 10m
	Cooling             Cooling       // REMORA_COOLING_*

	PprofAddr         string        // REMORA_PPROF_ADDR, "" = off: a loopback host:port that serves net/http/pprof
	LogContent        bool          // REMORA_LOG_CONTENT, default false: keep request and response bodies in the request log
	LogRetentionDays  int           // REMORA_LOG_RETENTION_DAYS, default 7, at least 1: days to keep request logs
	StatsBackfillPace time.Duration // REMORA_STATS_BACKFILL_PACE, default 500ms between historical pages

	QuotaInterval      time.Duration // REMORA_QUOTA_INTERVAL, default 15m, at least 5m, 0 = background checks off
	QuotaBaseURL       string        // REMORA_TEST_QUOTA_BASE_URL, "" = the providers; tests point quota checks at a fake
	PricesURL          string        // REMORA_PRICES_URL, default "https://models.dev/api.json", "" = off
	PricesInterval     time.Duration // REMORA_PRICES_INTERVAL, default 24h, at least 1h
	SurplusInterval    time.Duration // REMORA_SURPLUS_INTERVAL, default 5m, at least 5m
	SurplusBaseURL     string        // REMORA_TEST_SURPLUS_BASE_URL, "" = default Surplus host
	ChainHeaderTimeout time.Duration // REMORA_CHAIN_HEADER_TIMEOUT, default 300s, 0 = off
	StreamEarlyHeaders time.Duration // REMORA_STREAM_EARLY_HEADERS, default 60s, 0 = off
	// MemoryLimit is the container's memory limit in bytes, 0 = none. serve fills it from the cgroup; it is not read
	// from the environment.
	MemoryLimit int64
}

// Load reads the configuration through getenv. Every error names its variable.
func Load(getenv func(string) string) (Config, error) {
	return LoadLookup(func(k string) (string, bool) {
		v := getenv(k)
		return v, v != ""
	})
}

// LoadLookup reads the configuration through lookupEnv, distinguishing an unset variable from an explicit empty value.
// Every error names its variable.
func LoadLookup(lookupEnv func(string) (string, bool)) (Config, error) {
	getenv := func(k string) string {
		v, _ := lookupEnv(k)
		return v
	}
	c := Config{
		Listen:        orDefault(getenv(EnvListen), DefaultListen),
		DataDir:       orDefault(getenv(EnvData), DefaultDataDir),
		AdminPassword: getenv(EnvAdminPassword),
		LogLevel:      slog.LevelInfo,
		EngineDir:     orDefault(getenv(EnvEngineDir), DefaultEngineDir),
		MasterKey:     getenv(EnvMasterKey),
		SonioxBaseURL: orDefault(getenv(EnvSonioxBaseURL), DefaultSonioxBaseURL),
	}

	if v := getenv(EnvLogLevel); v != "" {
		if err := c.LogLevel.UnmarshalText([]byte(v)); err != nil {
			return Config{}, fmt.Errorf("config: %s=%q: want debug, info, warn or error: %w", EnvLogLevel, v, err)
		}
	}

	var err error
	if c.DrainTimeout, err = positiveDuration(getenv, EnvDrainTimeout, DefaultDrainTimeout); err != nil {
		return Config{}, err
	}
	if c.DrainTimeout > time.Duration(math.MaxInt64)-stopReserve {
		return Config{}, fmt.Errorf("config: %s is too long to leave room for shutdown", EnvDrainTimeout)
	}
	if c.Ports.Bifrost, err = port(getenv, EnvPortRouter, DefaultPortRouter); err != nil {
		return Config{}, err
	}
	if c.Ports.CLIProxyAPI, err = port(getenv, EnvPortAccounts, DefaultPortAccounts); err != nil {
		return Config{}, err
	}
	if c.Ports.Soniox, err = port(getenv, EnvPortSpeech, DefaultPortSpeech); err != nil {
		return Config{}, err
	}

	if err := c.checkPorts(); err != nil {
		return Config{}, err
	}
	c.SonioxAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(c.Ports.Soniox))

	if u, perr := url.Parse(c.SonioxBaseURL); perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Config{}, fmt.Errorf("config: %s=%q: want an http or https URL", EnvSonioxBaseURL, c.SonioxBaseURL)
	}
	if c.SonioxPollInterval, err = positiveDuration(getenv, EnvSonioxPollInterval, DefaultSonioxPollInterval); err != nil {
		return Config{}, err
	}
	if c.SonioxDeadline, err = positiveDuration(getenv, EnvSonioxDeadline, DefaultSonioxDeadline); err != nil {
		return Config{}, err
	}
	if c.SonioxSweepInterval, err = positiveDuration(getenv, EnvSonioxSweepInterval, DefaultSonioxSweepInterval); err != nil {
		return Config{}, err
	}

	if c.Cooling.Count429, err = positiveInt(getenv, EnvCooling429Count, DefaultCooling429Count); err != nil {
		return Config{}, err
	}
	if c.Cooling.Window429, err = positiveDuration(getenv, EnvCooling429Window, DefaultCooling429Window); err != nil {
		return Config{}, err
	}
	if c.Cooling.Default, err = positiveDuration(getenv, EnvCoolingDefault, DefaultCoolingDefault); err != nil {
		return Config{}, err
	}
	if c.Cooling.SubscriptionDefault, err = positiveDuration(getenv, EnvCoolingSubscriptionDefault,
		DefaultCoolingSubscriptionDefault); err != nil {
		return Config{}, err
	}
	if c.PprofAddr, err = loopbackAddr(getenv, EnvPprofAddr); err != nil {
		return Config{}, err
	}
	if v := getenv(EnvLogContent); v != "" {
		if c.LogContent, err = strconv.ParseBool(v); err != nil {
			return Config{}, fmt.Errorf("config: %s=%q: want true or false", EnvLogContent, v)
		}
	}
	if c.LogRetentionDays, err = positiveInt(getenv, EnvLogRetentionDays, DefaultLogRetentionDays); err != nil {
		return Config{}, err
	}
	if c.Cooling.Poll, err = positiveDuration(getenv, EnvCoolingPoll, DefaultCoolingPoll); err != nil {
		return Config{}, err
	}
	if c.StatsBackfillPace, err = positiveDuration(getenv, EnvStatsBackfillPace, 500*time.Millisecond); err != nil {
		return Config{}, err
	}
	c.QuotaInterval = DefaultQuotaInterval
	if v := getenv(EnvQuotaInterval); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || (d != 0 && d < MinQuotaInterval) {
			return Config{}, fmt.Errorf("config: %s=%q: want 0 (off) or a duration of at least 5m", EnvQuotaInterval, v)
		}
		c.QuotaInterval = d
	}
	if c.QuotaBaseURL = getenv(EnvQuotaBaseURL); c.QuotaBaseURL != "" {
		if u, perr := url.Parse(c.QuotaBaseURL); perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("config: %s=%q: want an http or https URL", EnvQuotaBaseURL, c.QuotaBaseURL)
		}
	}
	c.PricesURL = DefaultPricesURL
	if v, ok := lookupEnv(EnvPricesURL); ok {
		c.PricesURL = v
	}
	if c.PricesURL != "" {
		if u, perr := url.Parse(c.PricesURL); perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("config: %s=%q: want an http or https URL", EnvPricesURL, c.PricesURL)
		}
	}
	c.PricesInterval = DefaultPricesInterval
	if v := getenv(EnvPricesInterval); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < MinPricesInterval {
			return Config{}, fmt.Errorf("config: %s=%q: want a duration of at least 1h", EnvPricesInterval, v)
		}
		c.PricesInterval = d
	}
	c.SurplusInterval = DefaultSurplusInterval
	if v := getenv(EnvSurplusInterval); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < MinSurplusInterval {
			return Config{}, fmt.Errorf("config: %s=%q: want a duration of at least 5m", EnvSurplusInterval, v)
		}
		c.SurplusInterval = d
	}
	if c.SurplusBaseURL = getenv(EnvSurplusBaseURL); c.SurplusBaseURL != "" {
		if u, perr := url.Parse(c.SurplusBaseURL); perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("config: %s=%q: want an http or https URL", EnvSurplusBaseURL, c.SurplusBaseURL)
		}
	}
	c.ChainHeaderTimeout = DefaultChainHeaderTimeout
	if v := getenv(EnvChainHeaderTimeout); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("config: %s=%q: want 0 (off) or a positive duration such as 300s", EnvChainHeaderTimeout, v)
		}
		c.ChainHeaderTimeout = d
	}
	c.StreamEarlyHeaders = DefaultStreamEarlyHeaders
	if v := getenv(EnvStreamEarlyHeaders); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("config: %s=%q: want 0 (off) or a positive duration such as 60s", EnvStreamEarlyHeaders, v)
		}
		c.StreamEarlyHeaders = d
	}
	return c, nil
}

func positiveInt(getenv func(string) string, env string, def int) (int, error) {
	v := getenv(env)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("config: %s=%q: want a whole number of at least 1", env, v)
	}
	return n, nil
}

func positiveDuration(getenv func(string) string, env string, def time.Duration) (time.Duration, error) {
	v := getenv(env)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("config: %s=%q: want a positive duration such as 30s or 5m", env, v)
	}
	return d, nil
}

const stopReserve = 3 * time.Second

// StopTimeout bounds shutdown, including the time reserved for cleanup after the drain.
func (c Config) StopTimeout() time.Duration { return c.DrainTimeout + stopReserve }

// DBPath is the path of the SQLite store.
func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "remora.db")
}

// checkPorts rejects an unparsable listen address and any port used twice.
func (c Config) checkPorts() error {
	_, p, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("config: %s=%q: %w", EnvListen, c.Listen, err)
	}
	listenPort, err := parsePort(p)
	if err != nil {
		return fmt.Errorf("config: %s=%q: %w", EnvListen, c.Listen, err)
	}

	internal := []struct {
		env  string
		port int
	}{
		{EnvPortRouter, c.Ports.Bifrost},
		{EnvPortAccounts, c.Ports.CLIProxyAPI},
		{EnvPortSpeech, c.Ports.Soniox},
	}
	for i, a := range internal {
		for _, b := range internal[:i] {
			if a.port == b.port {
				return fmt.Errorf("config: %s=%d collides with %s", a.env, a.port, b.env)
			}
		}
		if a.port == listenPort {
			return fmt.Errorf("config: %s=%q collides with %s=%d", EnvListen, c.Listen, a.env, a.port)
		}
	}
	return nil
}

func port(getenv func(string) string, env string, def int) (int, error) {
	v := getenv(env)
	if v == "" {
		return def, nil
	}
	p, err := parsePort(v)
	if err != nil {
		return 0, fmt.Errorf("config: %s=%q: %w", env, v, err)
	}
	return p, nil
}

func parsePort(v string) (int, error) {
	p, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("port is not a number: %w", err)
	}
	if p < 1 || p > 65535 {
		return 0, fmt.Errorf("port %d is out of range 1-65535", p)
	}
	return p, nil
}

// loopbackAddr reads a host:port on a loopback address, or "" when env is unset.
func loopbackAddr(getenv func(string) string, env string) (string, error) {
	v := getenv(env)
	if v == "" {
		return "", nil
	}
	host, port, err := net.SplitHostPort(v)
	if err != nil || port == "" {
		return "", fmt.Errorf("config: %s=%q: want host:port", env, v)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return "", fmt.Errorf("config: %s=%q: want a loopback address", env, v)
	}
	return v, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
