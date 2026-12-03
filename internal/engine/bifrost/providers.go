package bifrost

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Values remora always sends for a provider.
const (
	defaultRequestTimeout   = 600 * time.Second
	streamIdleTimeoutSecond = 300
	providerConcurrency     = 1000
	providerBufferSize      = 5000
)

// Provider is one front-door provider. BaseType "" is a standard provider; "openai" or "typesafe" makes a custom
// provider on that base.
type Provider struct {
	Name                 string
	BaseType             string
	BaseURL              string
	AllowPrivateNetwork  bool
	AllowedRequests      []string          // custom_provider_config.allowed_requests as {"<type>": true}; nil = omitted (all allowed)
	RequestPathOverrides map[string]string // custom_provider_config.request_path_overrides; nil/empty = omitted
	RequestTimeout       time.Duration     // network_config.default_request_timeout_in_seconds; 0 = 600 s
	KeySelection         string            // network_config.key_selection; "" omitted
}

// Key is one upstream key of a provider. Value is write-only: lists leave it empty, and the engine refuses an update
// without it. Empty Models is sent as ["*"].
type Key struct {
	ID, Name, Value string
	Models          []string
	Enabled         bool
	Weight          float64 // 0 is sent as 1
}

type networkConfig struct {
	BaseURL                        string `json:"base_url,omitempty"`
	DefaultRequestTimeoutInSeconds int    `json:"default_request_timeout_in_seconds"`
	MaxRetries                     int    `json:"max_retries"`
	StreamIdleTimeoutInSeconds     int    `json:"stream_idle_timeout_in_seconds"`
	AllowPrivateNetwork            bool   `json:"allow_private_network"`
	KeySelection                   string `json:"key_selection,omitempty"`
}

type concurrencyAndBufferSize struct {
	Concurrency int `json:"concurrency"`
	BufferSize  int `json:"buffer_size"`
}

type customProviderConfig struct {
	IsKeyLess            bool              `json:"is_key_less"`
	BaseProviderType     string            `json:"base_provider_type"`
	AllowedRequests      map[string]bool   `json:"allowed_requests,omitempty"`
	RequestPathOverrides map[string]string `json:"request_path_overrides,omitempty"`
}

type providerBody struct {
	Provider                 string                   `json:"provider,omitempty"` // create only
	NetworkConfig            networkConfig            `json:"network_config"`
	ConcurrencyAndBufferSize concurrencyAndBufferSize `json:"concurrency_and_buffer_size"`
	CustomProviderConfig     *customProviderConfig    `json:"custom_provider_config,omitempty"`
}

type providerAnswer struct {
	Name                 string                `json:"name"`
	NetworkConfig        networkConfig         `json:"network_config"`
	CustomProviderConfig *customProviderConfig `json:"custom_provider_config"`
}

func providerWire(p Provider) providerBody {
	timeout := p.RequestTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	b := providerBody{
		NetworkConfig: networkConfig{
			BaseURL:                        p.BaseURL,
			DefaultRequestTimeoutInSeconds: int((timeout + time.Second - 1) / time.Second),
			MaxRetries:                     0,
			StreamIdleTimeoutInSeconds:     streamIdleTimeoutSecond,
			AllowPrivateNetwork:            p.AllowPrivateNetwork,
			KeySelection:                   p.KeySelection,
		},
		ConcurrencyAndBufferSize: concurrencyAndBufferSize{Concurrency: providerConcurrency, BufferSize: providerBufferSize},
	}
	if p.BaseType != "" {
		cfg := &customProviderConfig{BaseProviderType: p.BaseType}
		if p.AllowedRequests != nil {
			cfg.AllowedRequests = make(map[string]bool, len(p.AllowedRequests))
			for _, r := range p.AllowedRequests {
				cfg.AllowedRequests[r] = true
			}
		}
		if len(p.RequestPathOverrides) > 0 {
			cfg.RequestPathOverrides = maps.Clone(p.RequestPathOverrides)
		}
		b.CustomProviderConfig = cfg
	}
	return b
}

func providerFromWire(a providerAnswer) Provider {
	p := Provider{
		Name:                a.Name,
		BaseURL:             a.NetworkConfig.BaseURL,
		AllowPrivateNetwork: a.NetworkConfig.AllowPrivateNetwork,
		RequestTimeout:      time.Duration(a.NetworkConfig.DefaultRequestTimeoutInSeconds) * time.Second,
		KeySelection:        a.NetworkConfig.KeySelection,
	}
	if cfg := a.CustomProviderConfig; cfg != nil {
		p.BaseType = cfg.BaseProviderType
		if cfg.AllowedRequests != nil {
			p.AllowedRequests = []string{}
			for r, ok := range cfg.AllowedRequests {
				if ok {
					p.AllowedRequests = append(p.AllowedRequests, r)
				}
			}
			sort.Strings(p.AllowedRequests)
		}
		if len(cfg.RequestPathOverrides) > 0 {
			p.RequestPathOverrides = maps.Clone(cfg.RequestPathOverrides)
		}
	}
	return p
}

func providerPath(name string) string {
	return "/api/providers/" + url.PathEscape(name)
}

// ListProviders returns every provider the engine has configured.
func (c *Client) ListProviders(ctx context.Context) ([]Provider, error) {
	var out struct {
		Providers []providerAnswer `json:"providers"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/providers", nil, &out); err != nil {
		return nil, err
	}
	providers := make([]Provider, 0, len(out.Providers))
	for _, a := range out.Providers {
		providers = append(providers, providerFromWire(a))
	}
	return providers, nil
}

// ProviderModels reads the provider's catalog without contacting the upstream.
func (c *Client) ProviderModels(ctx context.Context, name string) ([]string, error) {
	if err := requireID("provider name", name); err != nil {
		return nil, err
	}
	q := url.Values{"provider": {name}, "unfiltered": {"true"}, "limit": {"0"}, "include_deprecated": {"true"}}
	var out struct {
		Models []struct {
			Name     string `json:"name"`
			Provider string `json:"provider"`
		} `json:"models"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/models?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	models := make([]string, 0, len(out.Models))
	for _, m := range out.Models {
		if m.Provider == name && m.Name != "" {
			models = append(models, m.Name)
		}
	}
	return models, nil
}

// CreateProvider adds a provider.
func (c *Client) CreateProvider(ctx context.Context, p Provider) error {
	body := providerWire(p)
	body.Provider = p.Name
	return c.do(ctx, http.MethodPost, "/api/providers", body, nil)
}

// UpdateProvider replaces a provider's network, concurrency and (for a custom provider) custom configuration. The
// engine creates the provider when it does not have it.
func (c *Client) UpdateProvider(ctx context.Context, p Provider) error {
	if err := requireID("provider name", p.Name); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPut, providerPath(p.Name), providerWire(p), nil)
}

// DeleteProvider removes a provider and its keys. The engine answers success for a provider it does not have.
func (c *Client) DeleteProvider(ctx context.Context, name string) error {
	if err := requireID("provider name", name); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, providerPath(name), nil, nil)
}

type keyBody struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Value   string   `json:"value"`
	Models  []string `json:"models"`
	Weight  float64  `json:"weight"`
	Enabled bool     `json:"enabled"`
}

type keyAnswer struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Models  []string `json:"models"`
	Weight  float64  `json:"weight"`
	Enabled *bool    `json:"enabled"`
}

// errEngineReference rejects key values the engine would read as a reference instead of a literal: a value
// starting with "env." makes the engine send its own environment variable upstream, "vault." a vault secret.
var errEngineReference = errors.New(`bifrost: key value must not start with "env." or "vault."`)

func keyWire(provider string, k Key) (keyBody, error) {
	if err := requireID("provider name", provider); err != nil {
		return keyBody{}, err
	}
	if strings.HasPrefix(k.Value, "env.") || strings.HasPrefix(k.Value, "vault.") {
		return keyBody{}, errEngineReference
	}
	w := k.Weight
	if w == 0 {
		w = 1
	}
	models := k.Models
	if len(models) == 0 {
		models = []string{"*"}
	}
	return keyBody{ID: k.ID, Name: k.Name, Value: k.Value, Models: models, Weight: w, Enabled: k.Enabled}, nil
}

// ListKeys returns a provider's keys without their values.
func (c *Client) ListKeys(ctx context.Context, provider string) ([]Key, error) {
	var out struct {
		Keys []keyAnswer `json:"keys"`
	}
	if err := requireID("provider name", provider); err != nil {
		return nil, err
	}
	if err := c.do(ctx, http.MethodGet, providerPath(provider)+"/keys", nil, &out); err != nil {
		return nil, err
	}
	keys := make([]Key, 0, len(out.Keys))
	for _, a := range out.Keys {
		keys = append(keys, Key{ID: a.ID, Name: a.Name, Models: a.Models, Enabled: a.Enabled == nil || *a.Enabled, Weight: a.Weight})
	}
	return keys, nil
}

// CreateKey adds a key to a provider. An empty ID lets the engine generate one. The engine wants key IDs and names
// unique across all providers.
func (c *Client) CreateKey(ctx context.Context, provider string, k Key) error {
	body, err := keyWire(provider, k)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, providerPath(provider)+"/keys", body, nil)
}

// UpdateKey replaces a key. The engine refuses an empty Value.
func (c *Client) UpdateKey(ctx context.Context, provider string, k Key) error {
	if err := requireID("key id", k.ID); err != nil {
		return err
	}
	body, err := keyWire(provider, k)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPut, providerPath(provider)+"/keys/"+url.PathEscape(k.ID), body, nil)
}

// DeleteKey removes a key from a provider.
func (c *Client) DeleteKey(ctx context.Context, provider, id string) error {
	if err := requireID("provider name", provider); err != nil {
		return err
	}
	if err := requireID("key id", id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, providerPath(provider)+"/keys/"+url.PathEscape(id), nil, nil)
}
