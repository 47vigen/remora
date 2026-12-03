package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
)

// decode unmarshals body into v, failing the test on error.
func decode(t *testing.T, body []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
}

type providerJSON struct {
	Name     string  `json:"name"`
	Kind     string  `json:"kind"`
	Type     *string `json:"type"`
	BaseURL  *string `json:"base_url"`
	KeyCount *int    `json:"key_count"`
	Status   *string `json:"status"`
	Keys     []struct {
		Name  string  `json:"name"`
		Value *string `json:"value"`
	} `json:"keys"`
}

func providerStatus(t *testing.T, env *testEnv, name string) string {
	t.Helper()
	code, body := env.do(t, env.client, http.MethodGet, "/api/providers/"+name, "")
	if code != http.StatusOK {
		t.Fatalf("get %s = %d %s", name, code, body)
	}
	var p providerJSON
	decode(t, body, &p)
	if p.Status == nil {
		t.Fatalf("get %s has no status: %s", name, body)
	}
	return *p.Status
}

func TestProviderStatus(t *testing.T) {
	env := newTestEnv(t)
	for _, name := range []string{"or", "ag", "xs"} {
		if code, body := env.do(t, env.client, http.MethodPost, "/api/providers",
			`{"name":"`+name+`","kind":"openai-compatible","base_url":"http://upstream.test/v1","keys":[{"name":"main","value":"k"}]}`); code != http.StatusCreated {
			t.Fatalf("create %s = %d %s", name, code, body)
		}
	}
	if got := providerStatus(t, env, "or"); got != "unknown" {
		t.Errorf("never tested = %q, want unknown", got)
	}

	if code, body := env.do(t, env.client, http.MethodPost, "/api/providers/or/test", ""); code != http.StatusOK {
		t.Fatalf("test = %d %s", code, body)
	}
	if got := providerStatus(t, env, "or"); got != "ok" {
		t.Errorf("tested ok = %q, want ok", got)
	}

	// ag serves two models through aliases; one of them is cooling.
	env.aliases.m = map[string]alias.Alias{
		"fast": {Name: "fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "ag/a"}, {Ref: "ag/b"}, {Ref: "xs/c"}}},
	}
	until := time.Now().Add(time.Minute)
	env.aliases.setCooling(
		Cooling{Target: alias.Target{Provider: "ag", Model: "a"}, Until: until},
		Cooling{Target: alias.Target{Provider: "xs", Model: "c"}, Until: until},
	)
	if got := providerStatus(t, env, "ag"); got != "degraded" {
		t.Errorf("one of two models cooling = %q, want degraded", got)
	}
	if got := providerStatus(t, env, "xs"); got != "down" {
		t.Errorf("every model cooling = %q, want down", got)
	}

	env.providers.setTest("or", ProviderTest{OK: false, Message: "401 from upstream"})
	if code, body := env.do(t, env.client, http.MethodPost, "/api/providers/or/test", ""); code != http.StatusOK {
		t.Fatalf("test = %d %s", code, body)
	}
	if got := providerStatus(t, env, "or"); got != "down" {
		t.Errorf("test failed = %q, want down", got)
	}

	// The list reports the same status.
	code, body := env.do(t, env.client, http.MethodGet, "/api/providers", "")
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, body)
	}
	var list struct{ Items []providerJSON }
	decode(t, body, &list)
	got := map[string]string{}
	for _, p := range list.Items {
		got[p.Name] = *p.Status
	}
	if got["or"] != "down" || got["ag"] != "degraded" || got["xs"] != "down" {
		t.Errorf("list statuses = %v", got)
	}
}

func TestProvidersCRUD(t *testing.T) {
	env := newTestEnv(t)
	code, body := env.do(t, env.client, http.MethodPost, "/api/providers",
		`{"name":"openrouter","kind":"builtin","type":"openrouter","keys":[{"name":"main","value":"k1"},{"name":"spare","value":"k2"}]}`)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, body)
	}
	check := func(what string, body []byte) {
		t.Helper()
		var p providerJSON
		decode(t, body, &p)
		if p.Name != "openrouter" || p.Kind != "builtin" || p.Type == nil || *p.Type != "openrouter" {
			t.Errorf("%s = %s", what, body)
		}
		if p.KeyCount == nil || *p.KeyCount != 2 || p.Status == nil || *p.Status != "unknown" {
			t.Errorf("%s key_count/status = %s", what, body)
		}
		if len(p.Keys) != 2 || p.Keys[0].Name != "main" || p.Keys[1].Name != "spare" {
			t.Errorf("%s keys = %s", what, body)
		}
		for _, k := range p.Keys {
			if k.Value != nil {
				t.Errorf("%s shows a key value: %s", what, body)
			}
		}
		if strings.Contains(string(body), "k1") || strings.Contains(string(body), "k2") {
			t.Errorf("%s leaks a secret: %s", what, body)
		}
	}
	check("create", body)

	code, body = env.do(t, env.client, http.MethodGet, "/api/providers/openrouter", "")
	if code != http.StatusOK {
		t.Fatalf("get = %d %s", code, body)
	}
	check("get", body)

	code, body = env.do(t, env.client, http.MethodPut, "/api/providers/openrouter",
		`{"name":"openrouter","kind":"builtin","type":"openrouter"}`)
	if code != http.StatusOK {
		t.Fatalf("put = %d %s", code, body)
	}
	check("put", body)
	stored, _ := env.providers.Get(t.Context(), "openrouter")
	if len(stored.Keys) != 2 || stored.Keys[0].Value != "k1" || stored.Keys[1].Value != "k2" {
		t.Errorf("stored keys after PUT without keys = %+v", stored.Keys)
	}

	if code, body := env.do(t, env.client, http.MethodPut, "/api/providers/openrouter",
		`{"name":"other","kind":"builtin","type":"openrouter"}`); code != http.StatusBadRequest {
		t.Errorf("put with a different name = %d %s", code, body)
	}

	if code, body := env.do(t, env.client, http.MethodDelete, "/api/providers/openrouter", ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", code, body)
	}
	code, body = env.do(t, env.client, http.MethodGet, "/api/providers/openrouter", "")
	if code != http.StatusNotFound || errCode(t, body) != "not_found" {
		t.Errorf("get after delete = %d %s", code, body)
	}
}

func TestListProvidersFilters(t *testing.T) {
	env := newTestEnv(t)
	for _, body := range []string{
		`{"name":"openrouter","kind":"builtin","type":"openrouter","keys":[{"name":"main","value":"k"}]}`,
		`{"name":"local","kind":"openai-compatible","base_url":"http://upstream.test/v1","keys":[{"name":"main","value":"k"}]}`,
		`{"name":"speech","kind":"soniox","keys":[{"name":"main","value":"k"}]}`,
	} {
		if code, resp := env.do(t, env.client, http.MethodPost, "/api/providers", body); code != http.StatusCreated {
			t.Fatalf("create = %d %s", code, resp)
		}
	}
	for _, tc := range []struct {
		query string
		want  []string
		total int
	}{
		{"", []string{"local", "openrouter", "speech"}, 3},
		{"?kind=openai-compatible", []string{"local"}, 1},
		{"?type=openrouter", []string{"openrouter"}, 1},
		{"?q=ROUT", []string{"openrouter"}, 1}, // case-insensitive
		{"?limit=1&offset=1", []string{"openrouter"}, 3},
		{"?kinds=builtin&kinds=openai-compatible&status=unknown&limit=1&offset=1", []string{"openrouter"}, 2},
		{"?status=down", nil, 0},
	} {
		code, body := env.do(t, env.client, http.MethodGet, "/api/providers"+tc.query, "")
		if code != http.StatusOK {
			t.Fatalf("list %s = %d %s", tc.query, code, body)
		}
		var list struct {
			Items []providerJSON
			Total int
		}
		decode(t, body, &list)
		var names []string
		for _, p := range list.Items {
			names = append(names, p.Name)
		}
		if strings.Join(names, ",") != strings.Join(tc.want, ",") {
			t.Errorf("list %s = %v, want %v", tc.query, names, tc.want)
		}
		if list.Total != tc.total {
			t.Errorf("list %s total = %d, want %d", tc.query, list.Total, tc.total)
		}
	}
}

func TestCreateProviderValidation(t *testing.T) {
	env := newTestEnv(t)
	if code, body := env.do(t, env.client, http.MethodPost, "/api/providers",
		`{"name":"taken","kind":"soniox","keys":[{"name":"main","value":"k"}]}`); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, body)
	}
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"empty name", `{"name":"","kind":"soniox"}`, http.StatusBadRequest},
		{"slash in name", `{"name":"a/b","kind":"soniox"}`, http.StatusBadRequest},
		{"upper case name", `{"name":"OpenRouter","kind":"builtin","type":"openrouter"}`, http.StatusBadRequest},
		{"non-canonical kind", `{"name":"x","kind":"openai"}`, http.StatusBadRequest},
		{"builtin without type", `{"name":"x","kind":"builtin"}`, http.StatusBadRequest},
		{"openai-compatible with a type", `{"name":"x","kind":"openai-compatible","type":"openrouter","base_url":"http://upstream.test"}`, http.StatusBadRequest},
		{"openai-compatible without base_url", `{"name":"x","kind":"openai-compatible"}`, http.StatusBadRequest},
		{"typesafe-compatible without base_url", `{"name":"x","kind":"typesafe-compatible"}`, http.StatusBadRequest},
		{"key without a value", `{"name":"x","kind":"soniox","keys":[{"name":"main"}]}`, http.StatusBadRequest},
		{"key without a name", `{"name":"x","kind":"soniox","keys":[{"name":"","value":"k"}]}`, http.StatusBadRequest},
		{"duplicate key names", `{"name":"x","kind":"soniox","keys":[{"name":"a","value":"k"},{"name":"a","value":"j"}]}`, http.StatusBadRequest},
		{"duplicate", `{"name":"taken","kind":"soniox","keys":[{"name":"main","value":"k"}]}`, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := env.do(t, env.client, http.MethodPost, "/api/providers", tc.body)
			if code != tc.status {
				t.Errorf("status = %d %s, want %d", code, body, tc.status)
			}
			want := "invalid_request"
			if tc.status == http.StatusConflict {
				want = "conflict"
			}
			if got := errCode(t, body); got != want {
				t.Errorf("code = %q, want %q", got, want)
			}
		})
	}
}

func TestTestProvider(t *testing.T) {
	env := newTestEnv(t)
	if code, body := env.do(t, env.client, http.MethodPost, "/api/providers",
		`{"name":"or","kind":"builtin","type":"openrouter","keys":[{"name":"main","value":"k"}]}`); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, body)
	}
	env.providers.setTest("or", ProviderTest{OK: false, Latency: 120 * time.Millisecond, Message: "401 from upstream"})
	code, body := env.do(t, env.client, http.MethodPost, "/api/providers/or/test", "")
	if code != http.StatusOK || strings.TrimSpace(string(body)) != `{"latency_ms":120,"message":"401 from upstream","ok":false}` {
		t.Errorf("test = %d %s", code, body)
	}
	if code, body := env.do(t, env.client, http.MethodPost, "/api/providers/none/test", ""); code != http.StatusNotFound {
		t.Errorf("test unknown = %d %s", code, body)
	}
}

func TestGetProviderModels(t *testing.T) {
	env := newTestEnv(t)
	env.providers.m = map[string]Provider{
		"acme":  {Name: "acme", Kind: "openai-compatible"},
		"empty": {Name: "empty", Kind: "openai-compatible"},
	}
	env.providers.models = map[string][]string{"acme": {"small", "vendor/large"}}
	for _, tc := range []struct {
		name   string
		status int
		models []string
	}{
		{"acme", http.StatusOK, []string{"acme/small", "acme/vendor/large"}},
		{"empty", http.StatusOK, []string{}},
		{"unknown", http.StatusNotFound, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := env.do(t, env.client, http.MethodGet, "/api/providers/"+tc.name+"/models", "")
			if code != tc.status {
				t.Fatalf("status = %d, want %d: %s", code, tc.status, body)
			}
			if code == http.StatusOK {
				var got struct{ Models []string }
				decode(t, body, &got)
				if got.Models == nil || !slices.Equal(got.Models, tc.models) {
					t.Errorf("models = %s, want %v", body, tc.models)
				}
			}
		})
	}
}

func TestFromGenProviderSurplus(t *testing.T) {
	env := newTestEnv(t)

	// Create valid surplus provider with min_discount and zdr.
	code, body := env.do(t, env.client, http.MethodPost, "/api/providers",
		`{"name":"sp","kind":"surplus","min_discount":30,"zdr":true,"keys":[{"name":"main","value":"sk-test-1"}]}`)
	if code != http.StatusCreated {
		t.Fatalf("create surplus = %d %s", code, body)
	}
	var got struct {
		Name        string `json:"name"`
		Kind        string `json:"kind"`
		MinDiscount *int   `json:"min_discount"`
		ZDR         *bool  `json:"zdr"`
	}
	decode(t, body, &got)
	if got.Kind != "surplus" || got.MinDiscount == nil || *got.MinDiscount != 30 || got.ZDR == nil || !*got.ZDR {
		t.Fatalf("created surplus = %+v", got)
	}

	// min_discount 0 stored/returned as nil (omitted).
	code, body = env.do(t, env.client, http.MethodPost, "/api/providers",
		`{"name":"sp-zero","kind":"surplus","min_discount":0,"keys":[{"name":"main","value":"sk-test-2"}]}`)
	if code != http.StatusCreated {
		t.Fatalf("create surplus zero = %d %s", code, body)
	}
	got = struct {
		Name        string `json:"name"`
		Kind        string `json:"kind"`
		MinDiscount *int   `json:"min_discount"`
		ZDR         *bool  `json:"zdr"`
	}{}
	decode(t, body, &got)
	if got.MinDiscount != nil || got.ZDR == nil || *got.ZDR {
		t.Fatalf("created surplus zero = %+v, want min_discount nil and zdr false", got)
	}

	for _, tc := range []struct {
		name    string
		body    string
		wantMsg string
	}{
		{
			"surplus with base_url",
			`{"name":"bad1","kind":"surplus","base_url":"https://example.invalid/v1","keys":[{"name":"main","value":"k"}]}`,
			"a surplus provider takes no base_url; its address is fixed",
		},
		{
			"surplus with type",
			`{"name":"bad2","kind":"surplus","type":"openai","keys":[{"name":"main","value":"k"}]}`,
			"type is only for builtin providers",
		},
		{
			"min_discount 101",
			`{"name":"bad3","kind":"surplus","min_discount":101,"keys":[{"name":"main","value":"k"}]}`,
			"min_discount",
		},
		{
			"min_discount -1",
			`{"name":"bad4","kind":"surplus","min_discount":-1,"keys":[{"name":"main","value":"k"}]}`,
			"min_discount",
		},
		{
			"min_discount on openai-compatible",
			`{"name":"bad5","kind":"openai-compatible","base_url":"http://example.invalid/v1","min_discount":10,"keys":[{"name":"main","value":"k"}]}`,
			"min_discount is only for surplus providers",
		},
		{
			"zdr on builtin",
			`{"name":"bad6","kind":"builtin","type":"openrouter","zdr":true,"keys":[{"name":"main","value":"k"}]}`,
			"zdr is only for surplus providers",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, b := env.do(t, env.client, http.MethodPost, "/api/providers", tc.body)
			if c != http.StatusBadRequest || errCode(t, b) != "invalid_request" {
				t.Fatalf("status = %d %s, want 400 invalid_request", c, b)
			}
			if !strings.Contains(string(b), tc.wantMsg) {
				t.Errorf("body = %s, want substring %q", b, tc.wantMsg)
			}
		})
	}
}
