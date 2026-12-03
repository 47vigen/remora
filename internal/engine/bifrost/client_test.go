package bifrost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

var updateGolden = flag.Bool("update", false, "update golden files")

// recorded is one request the fake engine saw.
type recorded struct {
	method, path, contentType string
	authorization             string
	body                      map[string]any
}

// fakeEngine records every request and answers each one with the canned status and body for its "METHOD path".
type fakeEngine struct {
	mu      sync.Mutex
	reqs    []recorded
	answers map[string]answer
}

type answer struct {
	status int
	body   string
}

func newFakeEngine(t *testing.T, answers map[string]answer) (*fakeEngine, *Client) {
	t.Helper()
	f := &fakeEngine{answers: answers}
	srv := httptest.NewServer(withLogin(f.serve))
	t.Cleanup(srv.Close)
	return f, New(srv.URL, "admin", "secret", srv.Client())
}

func (f *fakeEngine) serve(w http.ResponseWriter, r *http.Request) {
	rec := recorded{method: r.Method, path: r.URL.EscapedPath(), contentType: r.Header.Get("Content-Type")}
	rec.authorization = r.Header.Get("Authorization")
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		_ = json.Unmarshal(raw, &rec.body)
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, rec)
	a, ok := f.answers[r.Method+" "+rec.path]
	f.mu.Unlock()
	if !ok {
		a = answer{http.StatusOK, `{"message":"ok"}`}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

// testSession is the session token withLogin hands out for admin:secret.
const testSession = "session-1"

func sessionCookie(token string) *http.Cookie {
	return &http.Cookie{Name: "token", Value: token, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode}
}

// withLogin answers the engine's session login for admin:secret and passes every other request to h.
func withLogin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/session/login" {
			h(w, r)
			return
		}
		var in struct{ Username, Password string }
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.Username != "admin" || in.Password != "secret" {
			http.Error(w, `{"error":{"message":"Invalid username or password"}}`, http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, sessionCookie(testSession))
		_, _ = io.WriteString(w, `{"message":"Login successful"}`)
	}
}

func (f *fakeEngine) last(t *testing.T) recorded {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		t.Fatal("no request reached the fake engine")
	}
	return f.reqs[len(f.reqs)-1]
}

// subset reports whether every key in want is in got with an equal value; nested maps are compared as subsets too.
func subset(t *testing.T, prefix string, got, want map[string]any) {
	t.Helper()
	for k, wv := range want {
		gv, ok := got[k]
		if !ok {
			t.Errorf("%s%s: missing (body %v)", prefix, k, got)
			continue
		}
		if wm, ok := wv.(map[string]any); ok {
			gm, ok := gv.(map[string]any)
			if !ok {
				t.Errorf("%s%s: got %T %v, want object", prefix, k, gv, gv)
				continue
			}
			subset(t, prefix+k+".", gm, wm)
			continue
		}
		if !reflect.DeepEqual(gv, wv) {
			t.Errorf("%s%s: got %#v, want %#v", prefix, k, gv, wv)
		}
	}
}

func TestClient_Requests(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		call     func(c *Client) error
		method   string
		path     string
		wantBody map[string]any // subset match on the decoded JSON
		absent   []string       // top-level keys that must not be sent
	}{
		{"custom openai provider", func(c *Client) error {
			return c.CreateProvider(ctx, Provider{Name: "up-a", BaseType: "openai", BaseURL: "http://fakes:9090/u/a", AllowPrivateNetwork: true})
		}, "POST", "/api/providers", map[string]any{
			"provider":               "up-a",
			"custom_provider_config": map[string]any{"base_provider_type": "openai", "is_key_less": false},
			"network_config": map[string]any{
				"base_url": "http://fakes:9090/u/a", "max_retries": 0.0,
				"allow_private_network": true, "default_request_timeout_in_seconds": 600.0,
				"stream_idle_timeout_in_seconds": 300.0,
			},
			"concurrency_and_buffer_size": map[string]any{"concurrency": 1000.0, "buffer_size": 5000.0},
		}, nil},
		{"custom typesafe provider", func(c *Client) error {
			return c.CreateProvider(ctx, Provider{Name: "ts-a", BaseType: "typesafe", BaseURL: "http://fakes:9090/t"})
		}, "POST", "/api/providers", map[string]any{
			"provider":               "ts-a",
			"custom_provider_config": map[string]any{"base_provider_type": "typesafe"},
		}, nil},
		{"standard provider has no custom config", func(c *Client) error {
			return c.CreateProvider(ctx, Provider{Name: "openrouter"})
		}, "POST", "/api/providers", map[string]any{
			"provider":       "openrouter",
			"network_config": map[string]any{"max_retries": 0.0},
		}, []string{"custom_provider_config"}},
		{"update provider", func(c *Client) error {
			return c.UpdateProvider(ctx, Provider{Name: "up-a", BaseType: "openai", BaseURL: "http://fakes:9090/u/a"})
		}, "PUT", "/api/providers/up-a", map[string]any{
			"network_config":              map[string]any{"max_retries": 0.0, "base_url": "http://fakes:9090/u/a"},
			"concurrency_and_buffer_size": map[string]any{"concurrency": 1000.0, "buffer_size": 5000.0},
			"custom_provider_config":      map[string]any{"base_provider_type": "openai"},
		}, []string{"provider"}},
		{"allowed requests and timeout", func(c *Client) error {
			return c.CreateProvider(ctx, Provider{
				Name: "soniox", BaseType: "openai", BaseURL: "http://fakes:9090/s",
				AllowedRequests: []string{"transcription"}, RequestTimeout: 1860 * time.Second,
			})
		}, "POST", "/api/providers", map[string]any{
			"custom_provider_config": map[string]any{"allowed_requests": map[string]any{"transcription": true}},
			"network_config":         map[string]any{"default_request_timeout_in_seconds": 1860.0},
		}, nil},
		{"provider name is escaped", func(c *Client) error {
			return c.DeleteProvider(ctx, "a/b")
		}, "DELETE", "/api/providers/a%2Fb", nil, nil},
		{"create key", func(c *Client) error {
			return c.CreateKey(ctx, "up-a", Key{ID: "k1", Name: "main", Value: "test-upstream-key", Enabled: true})
		}, "POST", "/api/providers/up-a/keys", map[string]any{
			"id": "k1", "name": "main", "value": "test-upstream-key",
			"models": []any{"*"}, "weight": 1.0, "enabled": true,
		}, nil},
		{"update key", func(c *Client) error {
			return c.UpdateKey(ctx, "up-a", Key{ID: "k1", Name: "main", Value: "test-upstream-key-2"})
		}, "PUT", "/api/providers/up-a/keys/k1", map[string]any{
			"id": "k1", "value": "test-upstream-key-2", "models": []any{"*"}, "enabled": false,
		}, nil},
		{"delete key", func(c *Client) error {
			return c.DeleteKey(ctx, "up-a", "k1")
		}, "DELETE", "/api/providers/up-a/keys/k1", nil, nil},
		{"create virtual key", func(c *Client) error {
			_, err := c.CreateVirtualKey(ctx, VirtualKey{Name: "remora:key:c1", Active: true})
			return err
		}, "POST", "/api/governance/virtual-keys", map[string]any{
			"name": "remora:key:c1", "allow_all_providers": true, "is_active": true,
			"description": "managed by remora",
		}, nil},
		{"update virtual key", func(c *Client) error {
			return c.UpdateVirtualKey(ctx, VirtualKey{ID: "vk1", Name: "remora:key:c1", Active: false})
		}, "PUT", "/api/governance/virtual-keys/vk1", map[string]any{
			"name": "remora:key:c1", "allow_all_providers": true, "is_active": false,
		}, nil},
		{"delete virtual key", func(c *Client) error {
			return c.DeleteVirtualKey(ctx, "vk1")
		}, "DELETE", "/api/governance/virtual-keys/vk1", nil, nil},
		{"create rule", func(c *Client) error {
			_, err := c.CreateRoutingRule(ctx, RoutingRule{
				Name: "remora:alias:fast", CEL: `model == "fast"`,
				Target: Route{"up-a", "m1"}, Fallbacks: []Route{{"up-b", "m1"}},
			})
			return err
		}, "POST", "/api/routing/rules", map[string]any{
			"name": "remora:alias:fast", "cel_expression": `model == "fast"`,
			"enabled": true, "scope": "global", "priority": 0.0,
			"targets":   []any{map[string]any{"provider": "up-a", "model": "m1", "weight": 1.0}},
			"fallbacks": []any{map[string]any{"provider": "up-b", "model": "m1"}},
		}, nil},
		{"update rule", func(c *Client) error {
			return c.UpdateRoutingRule(ctx, RoutingRule{
				ID: "r1", Name: "remora:alias:fast", CEL: `model == "fast"`, Target: Route{"up-a", "m1"}, Priority: 3,
			})
		}, "PUT", "/api/routing/rules/r1", map[string]any{
			"name": "remora:alias:fast", "priority": 3.0,
			"fallbacks": []any{}, // always sent, so an update can clear the chain
		}, nil},
		{"rule target with incoming model", func(c *Client) error {
			_, err := c.CreateRoutingRule(ctx, RoutingRule{Name: "remora-oauth-x", CEL: "true", Target: Route{"remora-oauth", ""}})
			return err
		}, "POST", "/api/routing/rules", map[string]any{
			"targets": []any{map[string]any{"provider": "remora-oauth", "model": nil, "weight": 1.0}},
		}, nil},
		{"delete rule", func(c *Client) error {
			return c.DeleteRoutingRule(ctx, "r1")
		}, "DELETE", "/api/routing/rules/r1", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFakeEngine(t, map[string]answer{
				"POST /api/governance/virtual-keys": {200, `{"virtual_key":{"id":"vk1","value":"sk-bf-x"}}`},
				"POST /api/routing/rules":           {200, `{"rule":{"id":"r1"}}`},
			})
			if err := tc.call(c); err != nil {
				t.Fatalf("call: %v", err)
			}
			got := f.last(t)
			if got.method != tc.method || got.path != tc.path {
				t.Fatalf("request %s %s, want %s %s", got.method, got.path, tc.method, tc.path)
			}
			if got.authorization != "Bearer "+testSession {
				t.Errorf("Authorization %q, want the session token", got.authorization)
			}
			if tc.wantBody != nil {
				if got.contentType != "application/json" {
					t.Errorf("Content-Type %q, want application/json", got.contentType)
				}
				subset(t, "", got.body, tc.wantBody)
			}
			for _, k := range tc.absent {
				if _, ok := got.body[k]; ok {
					t.Errorf("%s sent, want absent: %v", k, got.body[k])
				}
			}
		})
	}
}

func TestClient_KeyValueRejectsEngineReferences(t *testing.T) {
	_, c := newFakeEngine(t, nil)
	for _, v := range []string{"env.HOME", "vault.secret/x"} {
		if err := c.CreateKey(context.Background(), "up-a", Key{ID: "k1", Value: v}); err == nil {
			t.Errorf("CreateKey(%q): want error", v)
		}
		if err := c.UpdateKey(context.Background(), "up-a", Key{ID: "k1", Value: v}); err == nil {
			t.Errorf("UpdateKey(%q): want error", v)
		}
	}
}

func TestClient_CreateVirtualKeyReturnsIDAndValue(t *testing.T) {
	_, c := newFakeEngine(t, map[string]answer{
		"POST /api/governance/virtual-keys": {200, `{"message":"created","virtual_key":{"id":"vk1","name":"remora:key:c1","is_active":true,"value":{"value":"sk-bf-x"}}}`},
	})
	got, err := c.CreateVirtualKey(context.Background(), VirtualKey{Name: "remora:key:c1", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	want := VirtualKey{ID: "vk1", Name: "remora:key:c1", Value: "sk-bf-x", Active: true}
	if got != want {
		t.Fatalf("object value: got %+v, want %+v", got, want)
	}

	// The engine at transports/v2.3.0 encodes a virtual key's value as a plain string.
	_, c = newFakeEngine(t, map[string]answer{
		"POST /api/governance/virtual-keys": {200, `{"message":"created","virtual_key":{"id":"vk1","name":"remora:key:c1","is_active":true,"value":"sk-bf-x"}}`},
	})
	if got, err = c.CreateVirtualKey(context.Background(), VirtualKey{Name: "remora:key:c1", Active: true}); err != nil || got != want {
		t.Fatalf("string value: got %+v, %v; want %+v", got, err, want)
	}

	_, c = newFakeEngine(t, map[string]answer{
		"POST /api/governance/virtual-keys": {200, `{"message":"created","virtual_key":{"id":"vk1"}}`},
	})
	if _, err = c.CreateVirtualKey(context.Background(), VirtualKey{Name: "remora:key:c1"}); err == nil {
		t.Fatal("answer without value: want error")
	}
}

func TestClient_VirtualKeyValidation(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			_, c := newFakeEngine(t, map[string]answer{
				"POST /api/governance/virtual-keys":    {status, `{"error":"private engine detail"}`},
				"PUT /api/governance/virtual-keys/vk1": {status, `{"error":"private engine detail"}`},
			})
			v := VirtualKey{ID: "vk1", Name: "remora:key:c1", Active: true}
			_, createErr := c.CreateVirtualKey(t.Context(), v)
			for op, err := range map[string]error{"create": createErr, "update": c.UpdateVirtualKey(t.Context(), v)} {
				wantValidation := status != http.StatusInternalServerError
				if errors.Is(err, ErrInvalidVirtualKey) != wantValidation {
					t.Errorf("%s: validation = %t, want %t", op, !wantValidation, wantValidation)
				}
				var upstream *APIError
				if !errors.As(err, &upstream) || upstream.Status != status {
					t.Errorf("%s: error does not preserve upstream status %d", op, status)
				}
			}
		})
	}
}

func TestClient_EmptyIDsNeverReachTheEngine(t *testing.T) {
	f, c := newFakeEngine(t, nil)
	ctx := context.Background()
	calls := map[string]error{
		"UpdateProvider":    c.UpdateProvider(ctx, Provider{}),
		"DeleteProvider":    c.DeleteProvider(ctx, ""),
		"ListKeys":          func() error { _, err := c.ListKeys(ctx, ""); return err }(),
		"CreateKey":         c.CreateKey(ctx, "", Key{ID: "k1", Value: "v"}),
		"UpdateKey":         c.UpdateKey(ctx, "up-a", Key{Value: "v"}),
		"DeleteKey":         c.DeleteKey(ctx, "up-a", ""),
		"UpdateVirtualKey":  c.UpdateVirtualKey(ctx, VirtualKey{Name: "n"}),
		"DeleteVirtualKey":  c.DeleteVirtualKey(ctx, ""),
		"UpdateRoutingRule": c.UpdateRoutingRule(ctx, RoutingRule{Name: "n"}),
		"DeleteRoutingRule": c.DeleteRoutingRule(ctx, ""),
	}
	for name, err := range calls {
		if err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: got %v, want a non-NotFound error", name, err)
		}
	}
	if len(f.reqs) != 0 {
		t.Errorf("%d requests reached the engine", len(f.reqs))
	}
}

func TestClient_CreateRoutingRuleReturnsID(t *testing.T) {
	_, c := newFakeEngine(t, map[string]answer{
		"POST /api/routing/rules": {200, `{"message":"created","rule":{"id":"r1","name":"remora:alias:fast","cel_expression":"model == \"fast\"","targets":[{"provider":"up-a","model":"m1","weight":1}],"fallbacks":["up-b/m1"],"priority":0}}`},
	})
	got, err := c.CreateRoutingRule(context.Background(), RoutingRule{Name: "remora:alias:fast", CEL: `model == "fast"`, Target: Route{"up-a", "m1"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "r1" {
		t.Fatalf("ID %q, want r1", got.ID)
	}
	if got.Target != (Route{"up-a", "m1"}) || !reflect.DeepEqual(got.Fallbacks, []Route{{"up-b", "m1"}}) {
		t.Fatalf("decoded %+v", got)
	}
}

func TestClient_ListsDecode(t *testing.T) {
	_, c := newFakeEngine(t, map[string]answer{
		"GET /api/providers": {200, `{"providers":[
			{"name":"up-a","network_config":{"base_url":"u","default_request_timeout_in_seconds":1860,"allow_private_network":true},
			 "custom_provider_config":{"base_provider_type":"openai","allowed_requests":{"transcription":true,"chat_completion":false,"embedding":true}}},
			{"name":"openrouter","network_config":{"default_request_timeout_in_seconds":600}}],"total":2}`},
		"GET /api/providers/up-a/keys":     {200, `{"keys":[{"id":"k1","name":"main","value":{"value":"te****ey"},"models":["*"],"weight":1,"enabled":false},{"id":"k2","name":"spare","value":{"value":""}}],"total":2}`},
		"GET /api/governance/virtual-keys": {200, `{"virtual_keys":[{"id":"vk1","name":"remora:key:c1","value":"sk-bf-x","is_active":true},{"id":"vk2","name":"remora:key:c2","value":{"value":"sk-bf-y"},"is_active":false}],"count":2}`},
		"GET /api/routing/rules": {200, `{"rules":[
			{"id":"r1","name":"n","cel_expression":"c","priority":2,"targets":[{"provider":"up-a","model":"m1","weight":0.5},{"provider":"up-x","model":"m9","weight":0.5}],"fallbacks":["up-b/org/m2",{"provider":"up-c","model":"m3","key_id":"k9"}]},
			{"id":"r2","name":"o","cel_expression":"true","targets":[{"provider":"remora-oauth","weight":1}]}],"count":2}`},
	})
	ctx := context.Background()

	providers, err := c.ListProviders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantProviders := []Provider{
		{
			Name: "up-a", BaseType: "openai", BaseURL: "u", AllowPrivateNetwork: true,
			AllowedRequests: []string{"embedding", "transcription"}, RequestTimeout: 1860 * time.Second,
		},
		{Name: "openrouter", RequestTimeout: 600 * time.Second},
	}
	if !reflect.DeepEqual(providers, wantProviders) {
		t.Errorf("providers %+v, want %+v", providers, wantProviders)
	}

	keys, err := c.ListKeys(ctx, "up-a")
	if err != nil {
		t.Fatal(err)
	}
	wantKeys := []Key{{ID: "k1", Name: "main", Models: []string{"*"}, Enabled: false, Weight: 1}, {ID: "k2", Name: "spare", Enabled: true}}
	if !reflect.DeepEqual(keys, wantKeys) {
		t.Errorf("keys %+v, want %+v", keys, wantKeys)
	}

	vks, err := c.ListVirtualKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []VirtualKey{
		{ID: "vk1", Name: "remora:key:c1", Value: "sk-bf-x", Active: true},
		{ID: "vk2", Name: "remora:key:c2", Value: "sk-bf-y"},
	}
	if !reflect.DeepEqual(vks, want) {
		t.Errorf("virtual keys %+v, want %+v", vks, want)
	}

	rules, err := c.ListRoutingRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantRules := []RoutingRule{
		{
			ID: "r1", Name: "n", CEL: "c", Priority: 2, Target: Route{"up-a", "m1"}, // an old spread rule reads as its first target

			Fallbacks: []Route{{"up-b", "org/m2"}, {"up-c", "m3"}},
		},
		{ID: "r2", Name: "o", CEL: "true", Target: Route{"remora-oauth", ""}},
	}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Errorf("rules %+v, want %+v", rules, wantRules)
	}
}

func TestClient_Errors(t *testing.T) {
	_, c := newFakeEngine(t, map[string]answer{
		"DELETE /api/providers/gone":   {404, `{"is_bifrost_error":false,"status_code":404,"error":{"message":"Provider not found"}}`},
		"POST /api/providers":          {409, `{"error":"x","message":"Provider up-a already exists"}`},
		"POST /api/routing/rules":      {409, `{"is_bifrost_error":false,"status_code":409,"error":{"message":"priority taken"}}`},
		"GET /api/providers/up-a/keys": {500, `not json`},
	})
	ctx := context.Background()

	err := c.DeleteProvider(ctx, "gone")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("404: got %v, want ErrNotFound", err)
	}

	err = c.CreateProvider(ctx, Provider{Name: "up-a", BaseType: "openai"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || *apiErr != (APIError{Status: 409, Message: "Provider up-a already exists"}) {
		t.Errorf("409: got %#v", err)
	}
	if errors.Is(err, ErrNotFound) {
		t.Error("409 must not be ErrNotFound")
	}

	_, err = c.CreateRoutingRule(ctx, RoutingRule{Name: "n", CEL: "true", Target: Route{"up-a", ""}})
	if !errors.As(err, &apiErr) || apiErr.Message != "priority taken" {
		t.Errorf("nested error message: got %#v", err)
	}

	_, err = c.ListKeys(ctx, "up-a")
	if !errors.As(err, &apiErr) || apiErr.Status != 500 || apiErr.Message == "" {
		t.Errorf("500: got %#v", err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.ListProviders(cancelled); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: got %v, want context.Canceled", err)
	}
}

func TestClient_Health(t *testing.T) {
	_, ok := newFakeEngine(t, map[string]answer{"GET /health": {200, `{"status":"ok","components":{}}`}})
	if err := ok.Health(context.Background()); err != nil {
		t.Errorf("200: %v", err)
	}
	_, down := newFakeEngine(t, map[string]answer{"GET /health": {503, `{"status":"error"}`}})
	if err := down.Health(context.Background()); err == nil {
		t.Error("503: want error")
	}
}

func TestIsStandardProvider(t *testing.T) {
	for name, want := range map[string]bool{
		"openrouter": true, "openai": true, "typesafe": true, "github-copilot": true, "bedrock_mantle": true,
		"up-a": false, OAuthProvider: false, "": false, "OpenAI": false,
	} {
		if got := IsStandardProvider(name); got != want {
			t.Errorf("IsStandardProvider(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestRuleWireSingleTarget(t *testing.T) {
	w := ruleWire(RoutingRule{Name: "n", CEL: "c", Target: Route{"up-a", "m1"}, Fallbacks: []Route{{"up-b", "m1"}}})
	if len(w.Targets) != 1 || w.Targets[0].Provider != "up-a" || *w.Targets[0].Model != "m1" || w.Targets[0].Weight != 1 {
		t.Errorf("targets = %+v, want one at weight 1", w.Targets)
	}
}

func TestClient_SessionLoginOnceAndAgainOnExpiry(t *testing.T) {
	var (
		mu     sync.Mutex
		logins int
		valid  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/session/login" {
			logins++
			valid = "session-" + strconv.Itoa(logins)
			http.SetCookie(w, sessionCookie(valid))
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+valid {
			http.Error(w, `{"error":{"message":"Unauthorized"}}`, http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"providers":[]}`)
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "admin", "secret", srv.Client())
	ctx := context.Background()

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := c.ListProviders(ctx); err != nil {
				t.Errorf("ListProviders: %v", err)
			}
		})
	}
	wg.Wait()
	if logins != 1 {
		t.Fatalf("%d logins for 8 calls, want 1", logins)
	}

	mu.Lock()
	valid = "expired"
	mu.Unlock()
	if _, err := c.ListProviders(ctx); err != nil {
		t.Fatalf("ListProviders after expiry: %v", err)
	}
	if logins != 2 {
		t.Errorf("%d logins after expiry, want 2", logins)
	}
}

func TestProviderModels(t *testing.T) {
	srv := httptest.NewServer(withLogin(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/api/models" || q.Get("provider") != "acme" ||
			q.Get("unfiltered") != "true" || q.Get("limit") != "0" || q.Get("include_deprecated") != "true" {
			t.Errorf("unexpected catalog request: %s %s", r.Method, r.URL)
		}
		_, _ = io.WriteString(w, `{"models":[{"name":"small","provider":"acme"},{"name":"vendor/large","provider":"acme"},{"name":"other","provider":"another"}]}`)
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "admin", "secret", srv.Client())
	if got, err := c.ProviderModels(context.Background(), "acme"); err != nil || !slices.Equal(got, []string{"small", "vendor/large"}) {
		t.Errorf("ProviderModels = %v, %v", got, err)
	}
}

func TestProviderWireRequestPathOverrides(t *testing.T) {
	overrides := map[string]string{
		"embedding":   "https://api.surplusintelligence.ai/v1/embeddings",
		"list_models": "https://api.surplusintelligence.ai/v1/models",
	}
	f, c := newFakeEngine(t, map[string]answer{
		"GET /api/providers": {200, `{"providers":[{"name":"sp","network_config":{"base_url":"https://api.surplusintelligence.ai/min30","default_request_timeout_in_seconds":600},"custom_provider_config":{"base_provider_type":"openai","request_path_overrides":{"embedding":"https://api.surplusintelligence.ai/v1/embeddings","list_models":"https://api.surplusintelligence.ai/v1/models"}}}],"total":1}`},
	})
	ctx := context.Background()

	if err := c.CreateProvider(ctx, Provider{
		Name:                 "sp",
		BaseType:             "openai",
		BaseURL:              "https://api.surplusintelligence.ai/min30",
		RequestPathOverrides: overrides,
	}); err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	got := f.last(t)
	subset(t, "", got.body, map[string]any{
		"custom_provider_config": map[string]any{
			"base_provider_type": "openai",
			"request_path_overrides": map[string]any{
				"embedding":   overrides["embedding"],
				"list_models": overrides["list_models"],
			},
		},
	})

	providers, err := c.ListProviders(ctx)
	if err != nil {
		t.Fatalf("ListProviders: %v", err)
	}
	if len(providers) != 1 || !reflect.DeepEqual(providers[0].RequestPathOverrides, overrides) {
		t.Errorf("decoded RequestPathOverrides = %+v, want %+v", providers, overrides)
	}

	for _, tc := range []struct {
		name      string
		overrides map[string]string
	}{
		{"nil omitted", nil},
		{"empty omitted", map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(providerWire(Provider{
				Name:                 "sp",
				BaseType:             "openai",
				BaseURL:              "https://api.surplusintelligence.ai",
				RequestPathOverrides: tc.overrides,
			}))
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			cfg, ok := body["custom_provider_config"].(map[string]any)
			if !ok {
				t.Fatalf("custom_provider_config missing: %s", raw)
			}
			if v, exists := cfg["request_path_overrides"]; exists {
				t.Errorf("request_path_overrides sent (%v), want omitted", v)
			}
		})
	}
}

func TestRandomProviderWireUnchanged(t *testing.T) {
	pw := providerWire(Provider{
		Name:                "up-a",
		BaseType:            "openai",
		BaseURL:             "http://fakes:9090/u/a",
		AllowPrivateNetwork: true,
	})
	kw, err := keyWire("up-a", Key{ID: "k1", Name: "k1", Value: "test-key", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(struct {
		Provider providerBody `json:"provider"`
		Key      keyBody      `json:"key"`
	}{pw, kw}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	const golden = "testdata/random_provider.golden.json"
	if *updateGolden {
		if err := os.MkdirAll("testdata", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("wire JSON changed:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestKeySelectionWire(t *testing.T) {
	f, c := newFakeEngine(t, map[string]answer{
		"GET /api/providers": {200, `{"providers":[{"name":"up-a","network_config":{"base_url":"http://fakes:9090/u/a","default_request_timeout_in_seconds":600,"key_selection":"p2c"},"custom_provider_config":{"base_provider_type":"openai"}}],"total":1}`},
	})
	ctx := context.Background()

	if err := c.CreateProvider(ctx, Provider{
		Name:         "up-a",
		BaseType:     "openai",
		BaseURL:      "http://fakes:9090/u/a",
		KeySelection: "p2c",
	}); err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	got := f.last(t)
	subset(t, "", got.body, map[string]any{
		"network_config": map[string]any{"key_selection": "p2c"},
	})

	providers, err := c.ListProviders(ctx)
	if err != nil {
		t.Fatalf("ListProviders: %v", err)
	}
	if len(providers) != 1 || providers[0].KeySelection != "p2c" {
		t.Errorf("ListProviders KeySelection = %+v, want p2c", providers)
	}

	if err := c.CreateKey(ctx, "up-a", Key{ID: "k1", Name: "k1", Value: "test-key", Enabled: true, Weight: 5}); err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	subset(t, "", f.last(t).body, map[string]any{"weight": 5.0, "models": []any{"*"}})

	if err := c.UpdateKey(ctx, "up-a", Key{ID: "k1", Name: "k1", Value: "test-key", Models: []string{"regex:stt-.+"}, Enabled: true}); err != nil {
		t.Fatalf("UpdateKey: %v", err)
	}
	subset(t, "", f.last(t).body, map[string]any{"models": []any{"regex:stt-.+"}})
}
