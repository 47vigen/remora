package proxy

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/cooling"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/store"
)

const (
	keyFull     = "sk-e2e-full"
	keyLimited  = "sk-e2e-limited"
	keyDisabled = "sk-e2e-disabled"
	keyNoVK     = "sk-e2e-novk"
	keyNarrow   = "sk-e2e-narrow"

	vkFull    = "sk-bf-vk-full"
	vkLimited = "sk-bf-vk-limited"
)

// seen is what the fake front door recorded about one request.
type seen struct {
	method, path string
	header       http.Header
	body         []byte
}

// fixture is a real store, a fake front door and the proxy in front of it.
type fixture struct {
	st      *store.Store
	dbPath  string
	px      *Proxy
	srv     *httptest.Server
	hits    atomic.Int32
	mu      sync.Mutex
	last    seen
	handler atomic.Pointer[http.HandlerFunc]
}

func okJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion"}`)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "remora.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sl, err := store.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	st.SetSealer(sl)

	err = st.Write(ctx, func(tx *store.Tx) error {
		keys := []struct {
			name, value, vk string
			allow           []string
			enabled         bool
		}{
			{"full", keyFull, vkFull, []string{"*"}, true},
			{"limited", keyLimited, vkLimited, []string{"fast", "up-a/*"}, true},
			{"disabled", keyDisabled, "sk-bf-vk-disabled", []string{"*"}, false},
			{"novk", keyNoVK, "", []string{"*"}, true},
			{"narrow", keyNarrow, "sk-bf-vk-narrow", []string{"up-a/*"}, true},
		}
		for _, k := range keys {
			ck, err := tx.PutClientKey(ctx, store.ClientKey{Name: k.name, Allow: k.allow, Enabled: k.enabled}, k.value)
			if err != nil {
				return err
			}
			if k.vk != "" {
				if err := tx.SetClientKeyVK(ctx, ck.ID, "vk-"+k.name, k.vk); err != nil {
					return err
				}
			}
		}
		aliases := []alias.Alias{
			{
				Name: "fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "up-a/m1"}, {Ref: "up-b/m1"}},
				Capabilities: []string{"structured_outputs", "tools"}, ContextWindow: 131072,
			},
			{Name: "memory/fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "fast"}}},
			{Name: "emb", Kind: alias.KindEmbeddings, Members: []alias.Member{{Ref: "up-a/e1"}}},
		}
		for _, a := range aliases {
			if err := tx.PutAlias(ctx, a); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}

	f := &fixture{st: st, dbPath: dbPath}
	h := http.HandlerFunc(okJSON)
	f.handler.Store(&h)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.last = seen{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: body}
		f.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		(*f.handler.Load())(w, r)
	}))
	t.Cleanup(up.Close)
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.px = New(u, st, slog.New(slog.DiscardHandler))
	f.srv = httptest.NewServer(f.px)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) upstream(h http.HandlerFunc) { f.handler.Store(&h) }

func (f *fixture) seen() seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last
}

// result is a response read to the end.
type result struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// do sends a request to the proxy and reads the whole answer. key, when set, is sent as a Bearer token; header
// holds extra request headers.
func (f *fixture) do(t *testing.T, method, path, key, contentType string, body []byte, header map[string]string) result {
	t.Helper()
	resp := f.open(t, method, path, key, contentType, body, header)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return result{StatusCode: resp.StatusCode, Header: resp.Header, Body: b}
}

// open sends a request to the proxy and returns the response unread; the caller closes its body.
func (f *fixture) open(t *testing.T, method, path, key, contentType string, body []byte, header map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, f.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func chatBody(model string) []byte {
	return []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`)
}

// errCode returns error.code of an OpenAI-shaped error body.
func errCode(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("error body %q: %v", body, err)
	}
	return e.Error.Code
}

func TestProxy_UpstreamPool(t *testing.T) {
	p := New(&url.URL{Scheme: "http", Host: "127.0.0.1:1"}, nil, slog.New(slog.DiscardHandler))
	if p.transport.MaxIdleConns != upstreamIdleConns || p.transport.MaxIdleConnsPerHost != upstreamIdleConns {
		t.Errorf("idle pool = %d/%d, want %d", p.transport.MaxIdleConns, p.transport.MaxIdleConnsPerHost, upstreamIdleConns)
	}
	if upstreamIdleConns != 1024 {
		t.Errorf("upstreamIdleConns = %d, want 1024", upstreamIdleConns)
	}
}

func TestProxy_Auth(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		name   string
		header map[string]string
		want   int
	}{
		{"no key", nil, http.StatusUnauthorized},
		{"wrong bearer", map[string]string{"Authorization": "Bearer wrong"}, http.StatusUnauthorized},
		{"disabled key", map[string]string{"Authorization": "Bearer " + keyDisabled}, http.StatusUnauthorized},
		{"not bearer", map[string]string{"Authorization": "Basic " + keyFull}, http.StatusUnauthorized},
		{"x-api-key", map[string]string{"x-api-key": keyFull}, http.StatusOK},
		{"bearer", map[string]string{"Authorization": "Bearer " + keyFull}, http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := f.hits.Load()
			resp := f.do(t, http.MethodPost, "/v1/chat/completions", "", "application/json", chatBody("fast"), c.header)
			body := resp.Body
			if resp.StatusCode != c.want {
				t.Fatalf("status = %d, want %d (%s)", resp.StatusCode, c.want, body)
			}
			hit := f.hits.Load() - before
			if c.want == http.StatusOK && hit != 1 {
				t.Fatalf("upstream hits = %d, want 1", hit)
			}
			if c.want != http.StatusOK {
				if hit != 0 {
					t.Fatalf("upstream hits = %d, want 0", hit)
				}
				if code := errCode(t, body); code != "invalid_api_key" {
					t.Fatalf("code = %q, want invalid_api_key", code)
				}
			}
		})
	}
}

func TestProxy_RequestErrors(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		name, key, body string
		status          int
		code            string
	}{
		{"no model", keyFull, `{"messages":[]}`, http.StatusBadRequest, "model_required"},
		{"client fallbacks", keyFull, `{"model":"fast","fallbacks":["up-b/m1"]}`, http.StatusBadRequest, "fallbacks_not_supported"},
		{"no virtual key yet", keyNoVK, `{"model":"fast"}`, http.StatusServiceUnavailable, "key_not_ready"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := f.do(t, http.MethodPost, "/v1/chat/completions", c.key, "application/json", []byte(c.body), nil)
			body := resp.Body
			if resp.StatusCode != c.status || errCode(t, body) != c.code {
				t.Fatalf("got %d %s, want %d %s", resp.StatusCode, body, c.status, c.code)
			}
		})
	}
	t.Run("too large", func(t *testing.T) {
		big := bytes.Repeat([]byte("a"), MaxBodyBytes+1)
		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", big, nil)
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
	})
	if n := f.hits.Load(); n != 0 {
		t.Fatalf("upstream hits = %d, want 0", n)
	}
}

func TestProxy_Routes(t *testing.T) {
	f := newFixture(t)
	cases := []struct{ path, upstream string }{
		{"/v1/chat/completions", "/v1/chat/completions"},
		{"/v1/responses", "/v1/responses"},
		{"/v1/messages", "/anthropic/v1/messages"},
		{"/v1/embeddings", "/v1/embeddings"},
		{"/v1/decisions", "/v1/decisions"},
		{"/v1/systemone", "/typesafe/v1/systemone"},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			resp := f.do(t, http.MethodPost, c.path, keyFull, "application/json", chatBody("up-a/m1"), nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			if got := f.seen(); got.path != c.upstream || got.method != http.MethodPost {
				t.Fatalf("upstream saw %s %s, want POST %s", got.method, got.path, c.upstream)
			}
		})
	}
	t.Run("/v1/audio/transcriptions", func(t *testing.T) {
		body, ct := multipartBody(t, []field{{name: "file", filename: "a.wav", value: []byte("RIFF")}, {name: "model", value: []byte("up-a/m1")}})
		resp := f.do(t, http.MethodPost, "/v1/audio/transcriptions", keyFull, ct, body, nil)
		if resp.StatusCode != http.StatusOK || f.seen().path != "/v1/audio/transcriptions" {
			t.Fatalf("status = %d, upstream path %q", resp.StatusCode, f.seen().path)
		}
	})
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/nope"},
		{http.MethodPost, "/v1/nope"},
		{http.MethodGet, "/v1/chat/completions"},
		{http.MethodPost, "/v1/chat/completions/extra"},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			before := f.hits.Load()
			resp := f.do(t, c.method, c.path, keyFull, "application/json", chatBody("fast"), nil)
			body := resp.Body
			if resp.StatusCode != http.StatusNotFound || errCode(t, body) != "not_found" {
				t.Fatalf("got %d %s, want 404 not_found", resp.StatusCode, body)
			}
			if f.hits.Load() != before {
				t.Fatal("upstream was hit")
			}
		})
	}
}

func TestProxy_SpeechProviderKeepsPublicName(t *testing.T) {
	f := newFixture(t)
	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(headerRoutingProvider, "remora-soniox")
		w.Header().Set(headerRoutingModel, "stt-async-v5")
		okJSON(w, r)
	})
	post := func(model string) result {
		body, ct := multipartBody(t, []field{{name: "file", filename: "a.wav", value: []byte("RIFF")}, {name: "model", value: []byte(model)}})
		return f.do(t, http.MethodPost, "/v1/audio/transcriptions", keyFull, ct, body, nil)
	}
	resp := post("soniox/stt-async-v5")
	if resp.StatusCode != http.StatusOK || resp.Header.Get(headerServedBy) != "soniox/stt-async-v5" {
		t.Fatalf("status = %d, served by %q", resp.StatusCode, resp.Header.Get(headerServedBy))
	}
	got := f.seen()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, got.path, bytes.NewReader(got.body))
	r.Header = got.header
	if r.FormValue("model") != "remora-soniox/stt-async-v5" {
		t.Fatalf("upstream model = %q", r.FormValue("model"))
	}
	if resp := post("remora-soniox/stt-async-v5"); resp.StatusCode != http.StatusForbidden || f.hits.Load() != 1 {
		t.Fatalf("private route returned %d; upstream hits %d", resp.StatusCode, f.hits.Load())
	}
}

func TestProxy_Allowlist(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		model string
		want  int
	}{
		{"fast", http.StatusOK},
		{"up-a/m1", http.StatusOK},
		{"memory/fast", http.StatusForbidden},
		{"up-b/m1", http.StatusForbidden},
	} {
		t.Run(c.model, func(t *testing.T) {
			before := f.hits.Load()
			resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyLimited, "application/json", chatBody(c.model), nil)
			body := resp.Body
			if resp.StatusCode != c.want {
				t.Fatalf("status = %d, want %d (%s)", resp.StatusCode, c.want, body)
			}
			if c.want == http.StatusForbidden {
				if errCode(t, body) != "model_not_allowed" || !strings.Contains(string(body), c.model) {
					t.Fatalf("body = %s", body)
				}
				if f.hits.Load() != before {
					t.Fatal("upstream was hit on 403")
				}
			}
		})
	}
	t.Run("anthropic shape", func(t *testing.T) {
		resp := f.do(t, http.MethodPost, "/v1/messages", keyLimited, "application/json", chatBody("up-b/m1"), nil)
		var e struct {
			Type  string `json:"type"`
			Error struct{ Type, Message string }
		}
		if err := json.Unmarshal(resp.Body, &e); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusForbidden || e.Type != "error" || e.Error.Type != "permission_error" ||
			!strings.Contains(e.Error.Message, "up-b/m1") {
			t.Fatalf("got %d %+v", resp.StatusCode, e)
		}
	})
	t.Run("typesafe shape", func(t *testing.T) {
		resp := f.do(t, http.MethodPost, "/v1/systemone", keyLimited, "application/json", chatBody("up-b/m1"), nil)
		var e struct {
			Detail struct {
				ErrorType string `json:"error_type"`
				Message   string `json:"message"`
			} `json:"detail"`
		}
		if err := json.Unmarshal(resp.Body, &e); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusForbidden || e.Detail.ErrorType != "permission_error" || e.Detail.Message == "" {
			t.Fatalf("got %d %+v", resp.StatusCode, e)
		}
	})
}

func TestProxy_StripsClientEngineHeaders(t *testing.T) {
	f := newFixture(t)
	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), map[string]string{
		"x-bf-vk":                         "sk-bf-evil",
		"x-bf-compat":                     "true",
		"x-bf-passthrough-extra-params":   "false",
		"X-Bifrost-Anything":              "1",
		"Cookie":                          "a=b",
		"x-api-key":                       keyLimited,
		"Accept-Encoding":                 "gzip",
		"X-Custom-Header":                 "kept",
		"x-request-id":                    "client-supplied",
		"x-bifrost-routing-info-provider": "evil",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	h := f.seen().header
	if got := h.Values("X-Request-Id"); len(got) != 1 || got[0] == "" || got[0] == "client-supplied" {
		t.Fatalf("x-request-id = %q, want a single remora-generated id", got)
	}
	if got := h.Values("X-Bf-Vk"); len(got) != 1 || got[0] != vkFull {
		t.Fatalf("x-bf-vk = %q, want [%q]", got, vkFull)
	}
	if got := h.Values("X-Bf-Passthrough-Extra-Params"); len(got) != 1 || got[0] != "true" {
		t.Fatalf("x-bf-passthrough-extra-params = %q", got)
	}
	for name := range h {
		l := strings.ToLower(name)
		switch {
		case l == "authorization", l == "cookie", l == "x-api-key", l == "x-bf-compat",
			strings.HasPrefix(l, "x-bifrost-"):
			t.Errorf("upstream saw client header %s: %q", name, h.Values(name))
		}
	}
	if h.Get("X-Custom-Header") != "kept" {
		t.Error("an ordinary client header was dropped")
	}
	if strings.Contains(h.Get("Accept-Encoding"), "gzip") {
		t.Errorf("Accept-Encoding = %q reached upstream", h.Get("Accept-Encoding"))
	}
}

func TestProxy_BodyUnchanged(t *testing.T) {
	f := newFixture(t)
	t.Run("persian json", func(t *testing.T) {
		body := []byte("{\"model\":\"up-a/m1\",\"messages\":[{\"role\":\"user\",\"content\":\"\u0645\u06cc\u200c\u0634\u0648\u062f \"}],\"x\":1}")
		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", body, nil)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(f.seen().body, body) {
			t.Fatalf("status %d, upstream body %q, want %q", resp.StatusCode, f.seen().body, body)
		}
	})
	t.Run("persian json for an alias", func(t *testing.T) {
		// Only the model changes, to the name the front door routes on; every other byte stays.
		body := []byte("{ \"model\" : \"memory/fast\",\"messages\":[{\"role\":\"user\",\"content\":\"\u0645\u06cc\u200c\u0634\u0648\u062f \"}],\"x\":1}")
		want := []byte("{ \"model\" : \"remora-alias/memory/fast\",\"messages\":[{\"role\":\"user\",\"content\":\"\u0645\u06cc\u200c\u0634\u0648\u062f \"}],\"x\":1}")
		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", body, nil)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(f.seen().body, want) {
			t.Fatalf("status %d, upstream body %q, want %q", resp.StatusCode, f.seen().body, want)
		}
	})
	t.Run("multipart", func(t *testing.T) {
		body, ct := multipartBody(t, []field{
			{name: "file", filename: "a.wav", value: bytes.Repeat([]byte{0, 1, 2, 0xff}, 1<<16)},
			{name: "model", value: []byte("up-a/m1")},
		})
		resp := f.do(t, http.MethodPost, "/v1/audio/transcriptions", keyFull, ct, body, nil)
		got := f.seen()
		if resp.StatusCode != http.StatusOK || !bytes.Equal(got.body, body) || got.header.Get("Content-Type") != ct {
			t.Fatalf("status %d, body equal %v, content type %q", resp.StatusCode, bytes.Equal(got.body, body), got.header.Get("Content-Type"))
		}
	})
}

func TestProxy_StreamsUnbuffered(t *testing.T) {
	f := newFixture(t)
	chunk1 := "data: {\"choices\":[{\"delta\":{\"content\":\"\u0645\u06cc\u200c\u0634\u0648\u062f\"}}]}\n\n"
	chunk2 := "data: {\"choices\":[{\"delta\":{\"content\":\"bifrost is a word in content\"}}]}\n\n"
	done := "data: [DONE]\n\n"
	release := make(chan struct{})
	f.upstream(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chunk1)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-time.After(10 * time.Second):
			return
		}
		_, _ = io.WriteString(w, chunk2+done)
	})
	resp := f.open(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReader(resp.Body)
	got := make([]byte, len(chunk1))
	readDone := make(chan error, 1)
	go func() { _, err := io.ReadFull(br, got); readDone <- err }()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("first chunk was not flushed before the upstream wrote the rest")
	}
	close(release)
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatal(err)
	}
	if all := string(got) + string(rest); all != chunk1+chunk2+done {
		t.Fatalf("client bytes = %q", all)
	}
}

func TestProxy_ResponseHeaders(t *testing.T) {
	f := newFixture(t)
	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-bifrost-routing-info-provider", "up-b")
		w.Header().Set("x-bifrost-routing-info-model", "m1")
		w.Header().Set("x-bifrost-routing-info-is-fallback", "true")
		w.Header().Set("x-bifrost-request-id", "r")
		w.Header().Set("x-bf-other", "1")
		w.Header().Set("Server", "Bifrost")
		w.Header().Set("X-Provider-Note", "via bifrost key sk-bf-abc")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Bf-Setup-Token")
		okJSON(w, r)
	})
	for _, c := range []struct{ model, alias string }{{"fast", "fast"}, {"memory/fast", "memory/fast"}, {"up-a/m1", ""}} {
		t.Run(c.model, func(t *testing.T) {
			resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody(c.model), nil)
			h := resp.Header
			if got := h.Get("x-remora-alias"); got != c.alias {
				t.Errorf("x-remora-alias = %q, want %q", got, c.alias)
			}
			if _, ok := h[http.CanonicalHeaderKey("x-remora-alias")]; c.alias == "" && ok {
				t.Error("x-remora-alias set for a provider model")
			}
			if got := h.Get("x-remora-served-by"); got != "up-b/m1" {
				t.Errorf("x-remora-served-by = %q", got)
			}
			if got := h.Get("x-remora-fallback"); got != "true" {
				t.Errorf("x-remora-fallback = %q", got)
			}
			for name := range h {
				if strings.HasPrefix(strings.ToLower(name), "access-control-") {
					t.Errorf("client saw the front door's CORS header %s", name)
				}
			}
			for name, vals := range h {
				all := strings.ToLower(name + ":" + strings.Join(vals, ","))
				if strings.Contains(all, "bifrost") || strings.Contains(all, "sk-bf-") || strings.HasPrefix(strings.ToLower(name), "x-bf-") {
					t.Errorf("client saw engine header %s: %q", name, vals)
				}
			}
		})
	}
	t.Run("not a fallback", func(t *testing.T) {
		f.upstream(okJSON)
		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
		if got := resp.Header.Get("x-remora-fallback"); got != "false" {
			t.Errorf("x-remora-fallback = %q, want false", got)
		}
		if _, ok := resp.Header[http.CanonicalHeaderKey("x-remora-served-by")]; ok {
			t.Error("x-remora-served-by set without routing info")
		}
	})
}

func TestProxy_ErrorMapping(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		name, path, upstream, want string
		status                     int
	}{
		{
			name: "native envelope", path: "/v1/chat/completions", status: http.StatusTooManyRequests,
			upstream: `{"is_bifrost_error":true,"status_code":429,"error":{"type":"rate_limit","code":"insufficient_quota","message":"bifrost: all fallbacks failed, key sk-bf-abc"},"extra_fields":{}}`,
			want:     `{"error":{"message":"remora: all fallbacks failed, key [redacted]","type":"rate_limit","code":"insufficient_quota","param":null}}`,
		},
		{
			name: "native envelope without type and code", path: "/v1/embeddings", status: http.StatusBadGateway,
			upstream: `{"is_bifrost_error":false,"error":{"message":"upstream <said> & failed","param":"model"}}`,
			want:     `{"error":{"message":"upstream <said> & failed","type":null,"code":null,"param":"model"}}`,
		},
		{
			name: "native envelope on messages", path: "/v1/messages", status: http.StatusTooManyRequests,
			upstream: `{"is_bifrost_error":true,"status_code":429,"error":{"type":"rate_limit_error","code":"insufficient_quota","message":"bifrost: key sk-bf-abc"},"extra_fields":{}}`,
			want:     `{"type":"error","error":{"type":"rate_limit_error","message":"remora: key [redacted]"}}`,
		},
		{
			name: "native envelope without type on messages", path: "/v1/messages", status: http.StatusBadGateway,
			upstream: `{"is_bifrost_error":true,"error":{"message":"upstream <said> & failed"}}`,
			want:     `{"type":"error","error":{"type":"api_error","message":"upstream <said> & failed"}}`,
		},
		{
			name: "native envelope on systemone", path: "/v1/systemone", status: http.StatusBadRequest,
			upstream: `{"is_bifrost_error":true,"status_code":400,"error":{"type":"invalid_request_error","message":"Bifrost rejected it"}}`,
			want:     `{"detail":{"error_type":"invalid_request_error","message":"remora rejected it"}}`,
		},
		{
			name: "native envelope without type on systemone", path: "/v1/systemone", status: http.StatusInternalServerError,
			upstream: `{"is_bifrost_error":true,"error":{"code":"x"}}`,
			want:     `{"detail":{"error_type":"api_error","message":"The upstream request failed."}}`,
		},
		{
			name: "anthropic passthrough", path: "/v1/messages", status: http.StatusBadRequest,
			upstream: `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`,
			want:     `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`,
		},
		{
			name: "typesafe passthrough scrubbed", path: "/v1/systemone", status: http.StatusBadRequest,
			upstream: `{"detail":{"error_type":"invalid","message":"BiFrost could not use sk-bf-x_y-1 or CLIProxyAPI"}}`,
			want:     `{"detail":{"error_type":"invalid","message":"remora could not use [redacted] or remora"}}`,
		},
		{
			name: "plain text scrubbed", path: "/v1/chat/completions", status: http.StatusInternalServerError,
			upstream: `internal bifrost failure`,
			want:     `internal remora failure`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f.upstream(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.upstream)
			})
			resp := f.do(t, http.MethodPost, c.path, keyFull, "application/json", chatBody("up-a/m1"), nil)
			body := resp.Body
			if resp.StatusCode != c.status || string(body) != c.want {
				t.Fatalf("got %d %s\nwant %d %s", resp.StatusCode, body, c.status, c.want)
			}
			if cl := resp.Header.Get("Content-Length"); cl != "" && cl != "0" && cl != itoa(len(body)) {
				t.Fatalf("Content-Length = %s, body is %d bytes", cl, len(body))
			}
		})
	}
	t.Run("oversized error body is replaced", func(t *testing.T) {
		big := strings.Repeat("x", 2<<20) + " bifrost sk-bf-abc"
		f.upstream(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, big)
		})
		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
		body := resp.Body
		if resp.StatusCode != http.StatusBadRequest || errCode(t, body) != "upstream_error" ||
			strings.Contains(string(body), "bifrost") {
			t.Fatalf("got %d %.200s", resp.StatusCode, body)
		}
	})
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestProxy_SSEErrorEvent(t *testing.T) {
	f := newFixture(t)
	first := "data: {\"choices\":[{\"delta\":{\"content\":\"Bifrost \u200c\"}}]}\n\n"
	cases := []struct{ name, path, event, want string }{
		{
			name:  "native envelope on messages",
			path:  "/v1/messages",
			event: "event: error\ndata: {\"error\":{\"is_bifrost_error\":true,\"error\":{\"type\":\"overloaded_error\",\"message\":\"bifrost busy\"}}}\n\n",
			want:  "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"remora busy\"}}\n\n",
		},
		{
			name:  "top-level envelope",
			event: "data: {\"is_bifrost_error\":true,\"error\":{\"message\":\"Bifrost x\"}}\n\n",
			want:  "data: {\"error\":{\"message\":\"remora x\",\"type\":null,\"code\":null,\"param\":null}}\n\n",
		},
		{
			name:  "nested envelope",
			event: "data: {\"error\":{\"is_bifrost_error\":true,\"status_code\":500,\"error\":{\"type\":\"server_error\",\"message\":\"bifrost down, vk sk-bf-zz\"}}}\r\n\r\n",
			want:  "data: {\"error\":{\"message\":\"remora down, vk [redacted]\",\"type\":\"server_error\",\"code\":null,\"param\":null}}\r\n\r\n",
		},
		{
			name:  "anthropic error event",
			event: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"bifrost overloaded\"}}\n\n",
			want:  "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"remora overloaded\"}}\n\n",
		},
		{
			name:  "plain error event",
			event: "data: {\"error\":\"bifrost plugin failed\"}\n\n",
			want:  "data: {\"error\":\"remora plugin failed\"}\n\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f.upstream(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				_, _ = io.WriteString(w, first)
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, c.event)
			})
			path := c.path
			if path == "" {
				path = "/v1/chat/completions"
			}
			resp := f.do(t, http.MethodPost, path, keyFull, "application/json", chatBody("fast"), nil)
			body := string(resp.Body)
			if body != first+c.want {
				t.Fatalf("stream = %q\nwant     %q", body, first+c.want)
			}
		})
	}
}

func TestProxy_SSELongLine(t *testing.T) {
	f := newFixture(t)
	long := "data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("\u0645", 200<<10) + "\"}}]}\n\n"
	f.upstream(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, long+"data: [DONE]\n\n")
	})
	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
	if body := string(resp.Body); body != long+"data: [DONE]\n\n" {
		t.Fatalf("long line changed: got %d bytes", len(body))
	}
}

func TestProxy_ClientCancelReachesUpstream(t *testing.T) {
	f := newFixture(t)
	canceled := make(chan struct{})
	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(10 * time.Second):
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.srv.URL+"/v1/chat/completions", bytes.NewReader(chatBody("fast")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+keyFull)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not observe the client's cancellation")
	}
}

func TestProxy_OnResponseHook(t *testing.T) {
	f := newFixture(t)
	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-bifrost-routing-info-provider", "up-a")
		w.Header().Set("x-bifrost-routing-info-model", "m1")
		okJSON(w, r)
	})
	body := []byte("{\"model\":\"fast\",\"messages\":[{\"content\":\"\u200c\"}]}")
	var (
		gotBody     []byte
		gotServedBy string
		gotPath     string
	)
	f.px.OnResponse(func(r *http.Request, reqBody []byte, resp *http.Response) {
		gotBody = append([]byte(nil), reqBody...)
		gotServedBy = resp.Header.Get("x-remora-served-by")
		gotPath = r.URL.Path
		resp.Header.Set("x-remora-dropped-params", "temperature")
		resp.Header.Set("x-remora-served-by", "codex/m1")
	})
	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", body, nil)
	if !bytes.Equal(gotBody, body) || gotServedBy != "up-a/m1" || gotPath != "/v1/chat/completions" {
		t.Fatalf("hook saw body %q, served-by %q, path %q", gotBody, gotServedBy, gotPath)
	}
	if resp.Header.Get("x-remora-dropped-params") != "temperature" || resp.Header.Get("x-remora-served-by") != "codex/m1" {
		t.Fatalf("hook headers did not reach the client: %v", resp.Header)
	}
}

func TestProxy_UpstreamDown(t *testing.T) {
	f := newFixture(t)
	f.px.transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("dial bifrost 127.0.0.1:18080: refused")
	}
	for _, c := range []struct{ path, want string }{
		{"/v1/chat/completions", `"code":"upstream_unavailable"`},
		{"/v1/messages", `"type":"error"`},
		{"/v1/systemone", `"detail":`},
	} {
		resp := f.do(t, http.MethodPost, c.path, keyFull, "application/json", chatBody("up-a/m1"), nil)
		body := string(resp.Body)
		if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, c.want) ||
			strings.Contains(strings.ToLower(body), "bifrost") || strings.Contains(body, "18080") {
			t.Fatalf("%s: got %d %s", c.path, resp.StatusCode, body)
		}
	}
}

func TestHeaderCapSingleTargetOnly(t *testing.T) {
	apiKey := alias.Target{Provider: "up-a", Model: "m1"}
	subscription := alias.Target{Provider: "grok", Model: "m1"}
	for _, tc := range []struct {
		name, model, path string
		upstream, want    int
		wantCooling       bool
	}{
		{"api_key", "up-a/m1", "/v1/chat/completions", http.StatusOK, http.StatusBadGateway, true},
		{"api_key_fallback", "fast", "/v1/chat/completions", http.StatusOK, http.StatusOK, false},
		{"subscription", "grok/m1", "/v1/chat/completions", http.StatusOK, http.StatusOK, false},
		{"subscription_fallback", "mixed", "/v1/chat/completions", http.StatusOK, http.StatusOK, false},
		{"engine_timeout", "grok/m1", "/v1/chat/completions", http.StatusGatewayTimeout, http.StatusGatewayTimeout, false},
		{"transcription", "up-a/m1", "/v1/audio/transcriptions", http.StatusOK, http.StatusOK, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if got := f.px.transport.ResponseHeaderTimeout; got != 610*time.Second {
				t.Fatalf("ResponseHeaderTimeout = %v, want 610s", got)
			}
			f.px.transport.ResponseHeaderTimeout = 100 * time.Millisecond
			f.px.Cooler = cooling.New(cooling.Config{}, nil, nil, nil)
			now := time.Now()
			for _, target := range []alias.Target{apiKey, {Provider: "up-b", Model: "m1"}, subscription} {
				for range 4 { // One proxy failure is enough to open a seeded breaker's circuit.
					if err := f.px.Cooler.Observe(t.Context(), cooling.Event{Target: target, At: now, StatusCode: 503}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.model == "mixed" {
				if err := f.st.Write(t.Context(), func(tx *store.Tx) error {
					if err := tx.PutAlias(t.Context(), alias.Alias{Name: "subscription", Kind: alias.KindChat, Members: []alias.Member{{Ref: "grok/m1"}}}); err != nil {
						return err
					}
					return tx.PutAlias(t.Context(), alias.Alias{Name: "mixed", Kind: alias.KindChat, Members: []alias.Member{{Ref: "up-a/m1"}, {Ref: "subscription"}}})
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.upstream(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(250 * time.Millisecond):
				}
				if tc.upstream == http.StatusGatewayTimeout {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.upstream)
					_, _ = io.WriteString(w, `{"error":{"type":"request_timed_out","message":"deadline exceeded"}}`)
					return
				}
				if tc.name == "api_key_fallback" {
					// The primary timed out without headers; the engine is now returning the fallback.
					w.Header().Set(headerRoutingProvider, "up-b")
					w.Header().Set(headerRoutingModel, "m1")
					w.Header().Set(headerRoutingIsFallback, "true")
				}
				okJSON(w, r)
			})
			body, ct := chatBody(tc.model), "application/json"
			if tc.name == "transcription" {
				body, ct = multipartBody(t, []field{{name: "file", filename: "a.wav", value: []byte("RIFF")}, {name: "model", value: []byte(tc.model)}})
			}
			resp := f.do(t, http.MethodPost, tc.path, keyFull, ct, body, nil)
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			if tc.name == "api_key_fallback" && (resp.Header.Get(headerServedBy) != "up-b/m1" ||
				resp.Header.Get(headerFallback) != "true" || !bytes.Contains(resp.Body, []byte(`"object":"chat.completion"`))) {
				t.Fatalf("fallback answer missing: headers = %v, body = %s", resp.Header, resp.Body)
			}
			rows := f.px.Cooler.Snapshot()
			if tc.wantCooling {
				if len(rows) != 1 || rows[0].Target != apiKey || rows[0].Reason != "504" || rows[0].Backoff == 0 {
					t.Errorf("cooling = %+v, want one breaker opened by the header timeout", rows)
				}
			} else if len(rows) != 0 {
				t.Errorf("cooling = %+v, want no local breaker failure", rows)
			}
		})
	}
}

func TestProxy_HeaderTimeoutIgnoresClientCancellation(t *testing.T) {
	f := newFixture(t)
	f.px.transport.ResponseHeaderTimeout = time.Second
	f.px.Cooler = cooling.New(cooling.Config{}, nil, nil, nil)
	e := cooling.Event{Target: alias.Target{Provider: "up-a", Model: "m1"}, At: time.Now(), StatusCode: 503}
	for range 4 {
		if err := f.px.Cooler.Observe(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	f.upstream(func(_ http.ResponseWriter, r *http.Request) {
		cancel(context.DeadlineExceeded) // A client deadline must not be mistaken for the proxy cap.
		<-r.Context().Done()
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(chatBody("up-a/m1")))
	req.Header.Set("Authorization", "Bearer "+keyFull)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	f.px.ServeHTTP(resp, req)
	if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) || resp.Code != http.StatusBadGateway {
		t.Fatalf("client cancellation not exercised: cause = %v, status = %d", context.Cause(ctx), resp.Code)
	}
	if rows := f.px.Cooler.Snapshot(); len(rows) != 0 {
		t.Fatalf("cooling = %+v, want no breaker failure", rows)
	}
}

func TestHeaderCapChargesAttemptedMember(t *testing.T) {
	upA := alias.Target{Provider: "up-a", Model: "m1"}
	upB := alias.Target{Provider: "up-b", Model: "m1"}

	seedNearTrip := func(t *testing.T, c *cooling.Cooler, targets ...alias.Target) {
		t.Helper()
		now := time.Now()
		for _, target := range targets {
			for range 4 {
				if err := c.Observe(t.Context(), cooling.Event{Target: target, At: now, StatusCode: http.StatusServiceUnavailable}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	t.Run("charges_looked_up_fallback_member", func(t *testing.T) {
		f := newFixture(t)
		f.px.ChainHeaderTimeout = 100 * time.Millisecond
		f.px.Cooler = cooling.New(cooling.Config{}, nil, nil, nil)
		seedNearTrip(t, f.px.Cooler, upA, upB)

		var lookedUpID string
		f.px.LookupAttempt = func(_ context.Context, reqID string) (alias.Target, bool) {
			lookedUpID = reqID
			return upB, true
		}
		f.upstream(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		})

		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
		if resp.StatusCode != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504 (%s)", resp.StatusCode, resp.Body)
		}
		if gotReqID := f.seen().header.Get(headerRequestID); gotReqID == "" || lookedUpID != gotReqID {
			t.Fatalf("LookupAttempt reqID = %q, upstream X-Request-Id = %q", lookedUpID, gotReqID)
		}
		rows := f.px.Cooler.Snapshot()
		if len(rows) != 1 || rows[0].Target != upB || rows[0].Reason != "504" || rows[0].Backoff == 0 {
			t.Fatalf("cooling = %+v, want only %+v cooled with reason 504", rows, upB)
		}
	})

	t.Run("lookup_miss_does_not_charge_primary", func(t *testing.T) {
		f := newFixture(t)
		f.px.ChainHeaderTimeout = 100 * time.Millisecond
		f.px.Cooler = cooling.New(cooling.Config{}, nil, nil, nil)
		seedNearTrip(t, f.px.Cooler, upA, upB)
		f.px.LookupAttempt = func(context.Context, string) (alias.Target, bool) {
			return alias.Target{}, false
		}
		f.upstream(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		})

		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
		if resp.StatusCode != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504 (%s)", resp.StatusCode, resp.Body)
		}
		if rows := f.px.Cooler.Snapshot(); len(rows) != 0 {
			t.Fatalf("cooling = %+v, want no member charged when lookup misses", rows)
		}
	})

	t.Run("lookup_target_outside_chain_ignored", func(t *testing.T) {
		f := newFixture(t)
		f.px.ChainHeaderTimeout = 100 * time.Millisecond
		f.px.Cooler = cooling.New(cooling.Config{}, nil, nil, nil)
		upC := alias.Target{Provider: "up-c", Model: "m1"}
		seedNearTrip(t, f.px.Cooler, upA, upB, upC)
		f.px.LookupAttempt = func(context.Context, string) (alias.Target, bool) {
			return upC, true
		}
		f.upstream(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		})

		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
		if resp.StatusCode != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504 (%s)", resp.StatusCode, resp.Body)
		}
		if rows := f.px.Cooler.Snapshot(); len(rows) != 0 {
			t.Fatalf("cooling = %+v, want no member charged for target outside chain", rows)
		}
	})
}

func TestHeaderCapSubscriptionChain(t *testing.T) {
	target := alias.Target{Provider: "codex", Model: "gpt-5"}

	t.Run("single_subscription_times_out_and_cools", func(t *testing.T) {
		f := newFixture(t)
		f.px.ChainHeaderTimeout = 100 * time.Millisecond
		f.px.Cooler = cooling.New(cooling.Config{}, nil, nil, nil)
		now := time.Now()
		for range 4 {
			if err := f.px.Cooler.Observe(t.Context(), cooling.Event{Target: target, At: now, StatusCode: http.StatusServiceUnavailable, Subscription: true}); err != nil {
				t.Fatal(err)
			}
		}
		lookupCalled := false
		f.px.LookupAttempt = func(context.Context, string) (alias.Target, bool) {
			lookupCalled = true
			return alias.Target{}, false
		}
		f.upstream(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		})

		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("codex/gpt-5"), nil)
		if resp.StatusCode != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504 (%s)", resp.StatusCode, resp.Body)
		}
		if lookupCalled {
			t.Error("LookupAttempt was called for a single-member subscription target")
		}
		rows := f.px.Cooler.Snapshot()
		if len(rows) != 1 || rows[0].Target != target || rows[0].Reason != "504" || rows[0].Backoff == 0 {
			t.Fatalf("cooling = %+v, want %+v cooled with reason 504", rows, target)
		}
	})

	t.Run("zero_disables_chain_cap", func(t *testing.T) {
		f := newFixture(t)
		f.px.ChainHeaderTimeout = 0
		f.upstream(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
			okJSON(w, r)
		})

		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("codex/gpt-5"), nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 when cap is disabled (%s)", resp.StatusCode, resp.Body)
		}
	})

	t.Run("transcription_stays_uncapped", func(t *testing.T) {
		f := newFixture(t)
		f.px.ChainHeaderTimeout = 100 * time.Millisecond
		f.upstream(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			okJSON(w, r)
		})

		body, ct := multipartBody(t, []field{{name: "file", filename: "a.wav", value: []byte("RIFF")}, {name: "model", value: []byte("soniox/stt-async-v5")}})
		resp := f.do(t, http.MethodPost, "/v1/audio/transcriptions", keyFull, ct, body, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 for uncapped transcription (%s)", resp.StatusCode, resp.Body)
		}
	})
}

func TestProxy_NotReadyUntilSynced(t *testing.T) {
	f := newFixture(t)
	var ready atomic.Bool
	f.px.Ready = ready.Load
	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(resp.Body), `"not_ready"`) {
		t.Fatalf("before sync: %d %s, want 503 not_ready", resp.StatusCode, resp.Body)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Error("before sync: no Retry-After")
	}
	resp = f.do(t, http.MethodPost, "/v1/messages", keyFull, "application/json", chatBody("fast"), nil)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(resp.Body), `"type":"error"`) {
		t.Errorf("before sync on /v1/messages: %d %s, want 503 in Anthropic's shape", resp.StatusCode, resp.Body)
	}
	if n := f.hits.Load(); n != 0 {
		t.Errorf("front door called %d times before sync", n)
	}
	ready.Store(true)
	if resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil); resp.StatusCode != http.StatusOK {
		t.Errorf("after sync: %d %s", resp.StatusCode, resp.Body)
	}
}

func TestProxy_AliasKindMustMatchEndpoint(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		path, model string
		want        int
	}{
		{"/v1/chat/completions", "emb", http.StatusBadRequest},
		{"/v1/embeddings", "fast", http.StatusBadRequest},
		{"/v1/decisions", "memory/fast", http.StatusBadRequest},
		{"/v1/chat/completions", "fast", http.StatusOK},
		{"/v1/embeddings", "emb", http.StatusOK},
		{"/v1/embeddings", "up-a/m1", http.StatusOK}, // a provider model is not an alias: the front door decides
	} {
		before := f.hits.Load()
		resp := f.do(t, http.MethodPost, c.path, keyFull, "application/json", chatBody(c.model), nil)
		if resp.StatusCode != c.want {
			t.Errorf("%s %s: %d %s, want %d", c.path, c.model, resp.StatusCode, resp.Body, c.want)
		}
		if c.want == http.StatusBadRequest {
			if !strings.Contains(string(resp.Body), `"model_kind_mismatch"`) {
				t.Errorf("%s %s: body %s, want model_kind_mismatch", c.path, c.model, resp.Body)
			}
			if f.hits.Load() != before {
				t.Errorf("%s %s: refused request reached the front door", c.path, c.model)
			}
		}
	}
}

func TestProxy_AliasesUnreadableFailsClosed(t *testing.T) {
	f := newFixture(t)
	db, err := sql.Open("sqlite", f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), `UPDATE aliases SET capabilities = 'not a list' WHERE name = 'emb'`); err != nil {
		t.Fatal(err)
	}
	_ = f.st.Refresh(t.Context()) // the edit bypassed Write; the failed rebuild sends reads back to SQL
	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("emb"), nil)
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(string(resp.Body), `"internal_error"`) {
		t.Fatalf("unreadable aliases: %d %s, want 500 internal_error", resp.StatusCode, resp.Body)
	}
	if n := f.hits.Load(); n != 0 {
		t.Errorf("front door called %d times with unreadable aliases", n)
	}
}

func TestProxy_SSEOversizedErrorReplaced(t *testing.T) {
	f := newFixture(t)
	big := "data: {\"error\":{\"message\":\"bifrost sk-bf-leak " + strings.Repeat("x", maxSSELine+(64<<10)) + "\"}}\n\n"
	f.upstream(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[]}\n\n"+big+"data: [DONE]\n\n")
	})
	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
	body := string(resp.Body)
	if strings.Contains(body, "bifrost") || strings.Contains(body, "sk-bf-") || strings.Contains(body, "xxxx") {
		t.Fatalf("oversized error line forwarded: %d bytes", len(body))
	}
	if !strings.Contains(body, `"upstream_error"`) || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Errorf("body = %q, want remora's error then the rest of the stream", body)
	}
}

func TestProxy_SSEErrorLateInOversizedLine(t *testing.T) {
	f := newFixture(t)
	big := "data: {\"pad\":\"" + strings.Repeat("x", maxSSELine+(64<<10)) + "\",\"error\":{\"message\":\"bifrost sk-bf-leak\"}}\n\n"
	f.upstream(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, big+"data: [DONE]\n\n")
	})
	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
	body := string(resp.Body)
	if strings.Contains(body, "bifrost") || strings.Contains(body, "sk-bf-") {
		t.Fatal("error late in an oversized line forwarded unscrubbed")
	}
	if !strings.Contains(body, `"upstream_error"`) || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Errorf("body tail = %q, want remora's error then the rest of the stream", body[max(0, len(body)-300):])
	}
}

func TestProxy_RoutingHeadersScrubbed(t *testing.T) {
	f := newFixture(t)
	f.upstream(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(headerRoutingProvider, "bifrost-up")
		w.Header().Set(headerRoutingModel, "m1")
		okJSON(w, nil)
	})
	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
	if v := resp.Header.Get(headerServedBy); v == "" || strings.Contains(strings.ToLower(v), "bifrost") {
		t.Errorf("%s = %q, want a scrubbed value", headerServedBy, v)
	}
}

func TestDropReaderReleasesAtEOF(t *testing.T) {
	d := &dropReader{b: []byte("hello")}
	if got, err := io.ReadAll(d); err != nil || string(got) != "hello" {
		t.Fatalf("ReadAll = %q, %v", got, err)
	}
	if d.b != nil {
		t.Fatal("bytes still held at EOF")
	}
	d = &dropReader{b: []byte("hello")}
	_ = d.Close()
	if n, err := d.Read(make([]byte, 4)); d.b != nil || n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("after Close: held %v, Read = %d, %v", d.b != nil, n, err)
	}
}

func TestModifyResponseReleasesBody(t *testing.T) {
	f := newFixture(t)
	var (
		info     *reqInfo
		seen     int
		upstream []byte
	)
	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		upstream, _ = io.ReadAll(r.Body)
		okJSON(w, r)
	})
	f.px.OnResponse(func(_ *http.Request, reqBody []byte, resp *http.Response) {
		info, seen = infoFrom(resp.Request.Context()), len(reqBody)
	})
	body := []byte(`{"model":"up-a/m1","messages":[{"role":"user","content":"x"}]}`)
	f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", body, nil)
	if seen != len(body) || !bytes.Equal(upstream, body) {
		t.Fatalf("hook saw %d bytes, upstream got %q", seen, upstream)
	}
	if info == nil || info.body != nil || info.spans != (bodySpans{}) {
		t.Fatal("the request body is still held after the response started")
	}
}

func TestErrorHandlerReleasesBody(t *testing.T) {
	f := newFixture(t)
	info := &reqInfo{shape: shapeOpenAI, body: []byte("{}"), spans: bodySpans{model: span{1, 2}}}
	r := httptest.NewRequestWithContext(context.WithValue(t.Context(), reqInfoKey{}, info), http.MethodPost, "/v1/chat/completions", nil)
	f.px.errorHandler(httptest.NewRecorder(), r, errors.New("down"))
	if info.body != nil || info.spans != (bodySpans{}) {
		t.Fatal("the request body is still held after an upstream failure")
	}
}

func TestProxy_NonStreamStripsExtraFields(t *testing.T) {
	f := newFixture(t)
	f.upstream(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cpa-Trace-Id", "t1")
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","extra_fields":{"provider":"remora-oauth","routing_info":{"key":"k1"}}}`)
	})
	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("up-a/m1"), nil)
	if want := `{"id":"x","object":"chat.completion"}`; string(resp.Body) != want {
		t.Fatalf("body = %s, want %s", resp.Body, want)
	}
	if cl := resp.Header.Get("Content-Length"); cl != strconv.Itoa(len(resp.Body)) {
		t.Fatalf("Content-Length = %q for %d bytes", cl, len(resp.Body))
	}
	if resp.Header.Get("X-Cpa-Trace-Id") != "" {
		t.Fatal("an OAuth engine header reached the client")
	}
}

// withSpread stores alias "spread" (random over up-a, up-b, up-c) and gives the proxy a picker that always picks
// up-b/m1 for it.
func (f *fixture) withSpread(t *testing.T) *Picker {
	t.Helper()
	ctx := context.Background()
	err := f.st.Write(ctx, func(tx *store.Tx) error {
		return tx.PutAlias(ctx, alias.Alias{
			Name: "spread", Kind: alias.KindChat, Strategy: alias.StrategyRandom,
			Members: []alias.Member{{Ref: "up-a/m1"}, {Ref: "up-b/m1"}, {Ref: "up-c/m1"}},
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	p := NewPicker(nil, func(int) int { return 1 })
	p.SetChains(map[string]alias.Chain{"spread": {Strategy: alias.StrategyRandom, Members: []string{"up-a/m1", "up-b/m1", "up-c/m1"}}})
	f.px.Picker = p
	return p
}

func TestRewriteReplacesClientFirstHeader(t *testing.T) {
	f := newFixture(t)
	f.withSpread(t)
	for _, name := range []string{"X-Remora-First", "x-remora-first", "X-REMORA-FIRST"} {
		for _, tc := range []struct{ model, want string }{{"spread", "up-b/m1"}, {"fast", ""}, {"up-a/m1", ""}} {
			resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody(tc.model),
				map[string]string{name: "up-c/m1"})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: status = %d %s", tc.model, resp.StatusCode, resp.Body)
			}
			if got := f.seen().header.Values(alias.FirstHeader); (tc.want == "" && len(got) != 0) || (tc.want != "" && (len(got) != 1 || got[0] != tc.want)) {
				t.Errorf("%s with %s: upstream saw %q, want %q", tc.model, name, got, tc.want)
			}
		}
	}
}

func TestStartedCountsServedBy(t *testing.T) {
	f := newFixture(t)
	p := f.withSpread(t)
	f.px.OnResponse(ServedByHook(func(provider, model string) string {
		if provider == "remora-oauth" {
			return model
		}
		return ""
	}))
	serve := func(provider, model string) {
		f.upstream(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(headerRoutingProvider, provider)
			w.Header().Set(headerRoutingModel, model)
			okJSON(w, r)
		})
		if resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("spread"), nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
	}
	serve("up-b", "m1") // picked up-b/m1, but count where it landed
	serve("up-c", "m1")
	if a, b, c := p.starts("up-a/m1"), p.starts("up-b/m1"), p.starts("up-c/m1"); a != 0 || b != 1 || c != 1 {
		t.Errorf("starts a=%d b=%d c=%d, want 0 1 1", a, b, c)
	}
	p.SetChains(map[string]alias.Chain{"spread": {Strategy: alias.StrategyRandom, Members: []string{"up-a/m1", "codex/m"}}})
	serve("remora-oauth", "codex/m") // the renamed served-by value is what counts
	if got := p.starts("codex/m"); got != 1 {
		t.Errorf("starts(codex/m) = %d, want 1", got)
	}
}

func TestProxy_ProbesOpenAliasMember(t *testing.T) {
	f := newFixture(t)
	target := alias.Target{Provider: "up-a", Model: "m1"}
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	clock := func() time.Time { return time.Unix(0, now.Load()) }
	f.px.Cooler = cooling.New(cooling.Config{}, nil, clock, nil)
	for range 5 {
		if err := f.px.Cooler.Observe(t.Context(), cooling.Event{Target: target, At: clock(), StatusCode: 503}); err != nil {
			t.Fatal(err)
		}
	}
	send := func() string {
		t.Helper()
		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyLimited, "application/json", chatBody("fast"), nil)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Remora-Alias") != "fast" {
			t.Fatalf("probe response = %d %s, headers %v", resp.StatusCode, resp.Body, resp.Header)
		}
		var request struct{ Model string }
		if err := json.Unmarshal(f.seen().body, &request); err != nil {
			t.Fatal(err)
		}
		return request.Model
	}
	if got := send(); got != alias.EngineModel("fast") {
		t.Fatalf("request routed to %q while breaker was open", got)
	}
	now.Add(int64(30 * time.Second))
	if got := send(); got != "up-a/m1" {
		t.Fatalf("probe routed to %q, want up-a/m1", got)
	}
	// The response can reach the client before the handler's deferred probe bookkeeping.
	deadline := time.Now().Add(time.Second)
	for f.px.Cooler.HasBreakers() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if f.px.Cooler.HasBreakers() {
		t.Fatal("successful probe did not restore the member")
	}
	if got := send(); got != alias.EngineModel("fast") {
		t.Fatalf("request routed to %q after closing the breaker", got)
	}
}

func TestProxy_UnknownProviderModelError(t *testing.T) {
	f := newFixture(t)
	f.upstream(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"type":"model_blocked","is_bifrost_error":false,"status_code":403,"error":{"message":"Model 'missing' is not allowed for virtual key 'remora:key:fixture'"}}`)
	})
	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("up-a/missing"), nil)
	const want = "Model `up-a/missing` is not offered by provider `up-a`"
	var body struct {
		Error struct{ Message string }
	}
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusForbidden || body.Error.Message != want || strings.Contains(string(resp.Body), "remora:key:") {
		t.Fatalf("unexpected model error (status %d)", resp.StatusCode)
	}
}

func TestProbeTruncatedBodyFails(t *testing.T) {
	const partial = "data: {\"delta\":\"hello\"}\n\n"
	const complete = partial + "data: [DONE]\n\n"
	for _, tc := range []struct {
		name, body string
		wantAbort  any
	}{
		{"truncated", partial, http.ErrAbortHandler},
		{"complete", complete, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			target := alias.Target{Provider: "up-a", Model: "m1"}
			now := time.Now()
			f.px.Cooler = cooling.New(cooling.Config{}, nil, func() time.Time { return now }, nil)
			for range 5 {
				if err := f.px.Cooler.Observe(t.Context(), cooling.Event{Target: target, At: now, StatusCode: 503}); err != nil {
					t.Fatal(err)
				}
			}
			now = now.Add(30 * time.Second)
			f.upstream(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Length", strconv.Itoa(len(complete)))
				_, _ = io.WriteString(w, tc.body)
			})

			// Exercise the server's abort path without racing the handler's deferred bookkeeping.
			ctx := context.WithValue(t.Context(), http.ServerContextKey, f.srv.Config)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(chatBody("up-a/m1")))
			req.Header.Set("Authorization", "Bearer "+keyFull)
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			var aborted any
			func() {
				defer func() { aborted = recover() }()
				f.px.ServeHTTP(resp, req)
			}()
			if aborted != tc.wantAbort || resp.Code != http.StatusOK || resp.Body.String() != tc.body {
				t.Fatalf("response = %d %q, panic = %v; want 200 %q, panic = %v", resp.Code, resp.Body, aborted, tc.body, tc.wantAbort)
			}
			rows := f.px.Cooler.Snapshot()
			if tc.wantAbort != nil {
				if len(rows) != 1 || rows[0].Target != target || rows[0].Reason != "502" || !rows[0].Until.After(now) {
					t.Fatalf("cooling = %+v, want member tripped again by a 502", rows)
				}
			} else if len(rows) != 0 {
				t.Fatalf("cooling = %+v, want breaker closed after complete stream", rows)
			}
		})
	}
}

func TestProbeSSEErrorFails(t *testing.T) {
	for _, tc := range []struct {
		name, event, wantReason string
	}{
		{"native_status", `{"error":{"is_bifrost_error":true,"status_code":429,"error":{"message":"busy"}}}`, "429"},
		{"client_status_in_stream", `{"status_code":422,"error":{"message":"failed"}}`, "422"},
		{"no_status", `{"type":"error","error":{"message":"failed"}}`, "502"},
		{"oversized", `{"error":{"message":"` + strings.Repeat("x", maxSSELine+(64<<10)) + `"}}`, "502"},
		{"complete", `[DONE]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			target := alias.Target{Provider: "up-a", Model: "m1"}
			now := time.Now()
			f.px.Cooler = cooling.New(cooling.Config{}, nil, func() time.Time { return now }, nil)
			for range 5 {
				if err := f.px.Cooler.Observe(t.Context(), cooling.Event{Target: target, At: now, StatusCode: 503}); err != nil {
					t.Fatal(err)
				}
			}
			now = now.Add(30 * time.Second)
			const first = "data: {\"delta\":\"error\"}\n\n"
			f.upstream(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, first)
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, "data: "+tc.event+"\n\n")
			})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader(chatBody("up-a/m1")))
			req.Header.Set("Authorization", "Bearer "+keyFull)
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			f.px.ServeHTTP(resp, req)
			if resp.Code != http.StatusOK || !strings.HasPrefix(resp.Body.String(), first) {
				t.Fatalf("probe response = %d %q, want 200 and a streamed chunk", resp.Code, resp.Body)
			}
			rows := f.px.Cooler.Snapshot()
			if tc.wantReason == "" {
				if len(rows) != 0 {
					t.Fatalf("cooling = %+v, want breaker closed after complete stream", rows)
				}
			} else if len(rows) != 1 || rows[0].Target != target || rows[0].Reason != tc.wantReason || !rows[0].Until.After(now) {
				t.Fatalf("cooling = %+v, want member tripped again by %s", rows, tc.wantReason)
			}
		})
	}
}

func TestProbeClientCancelLeavesBreaker(t *testing.T) {
	f := newFixture(t)
	target := alias.Target{Provider: "up-a", Model: "m1"}
	now := time.Now()
	f.px.Cooler = cooling.New(cooling.Config{}, nil, func() time.Time { return now }, nil)
	for range 5 {
		if err := f.px.Cooler.Observe(t.Context(), cooling.Event{Target: target, At: now, StatusCode: 503}); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(30 * time.Second)
	before := f.px.Cooler.Snapshot()

	const first = "data: {\"delta\":\"hello\"}\n\n"
	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, first)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	finished := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		f.px.ServeHTTP(w, r)
	}))
	defer srv.Close()
	deadline, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(deadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader(chatBody("up-a/m1")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+keyFull)
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got, err := io.ReadFull(resp.Body, make([]byte, len(first))); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("probe response = %d, read %d bytes: %v", resp.StatusCode, got, err)
	}
	cancel()
	select {
	case <-finished:
	case <-deadline.Done():
		t.Fatal("proxy did not finish after client cancellation")
	}
	after := f.px.Cooler.Snapshot()
	if len(before) != 1 || len(after) != 1 || after[0] != before[0] {
		t.Fatalf("cooling after a client cancel = %+v, want unchanged %+v", after, before)
	}
	// The probe slot is released, so the next request can probe.
	if _, ok := f.px.Cooler.Admit([]alias.Target{target}); !ok {
		t.Fatal("no probe admitted after the cancelled one")
	}
}

func TestAffinityComputedOnce(t *testing.T) {
	f := newFixture(t)
	if err := f.st.Write(t.Context(), func(tx *store.Tx) error {
		return tx.PutAlias(t.Context(), alias.Alias{
			Name:     "cost-chat",
			Kind:     alias.KindChat,
			Strategy: alias.StrategyCost,
			Members:  []alias.Member{{Ref: "up-a/m1"}, {Ref: "up-b/m1"}},
		})
	}); err != nil {
		t.Fatalf("seed cost alias: %v", err)
	}
	f.px.Picker = NewPicker(nil, nil)
	f.px.Picker.SetChains(map[string]alias.Chain{
		"cost-chat": {Strategy: alias.StrategyCost, Members: []string{"up-a/m1", "up-b/m1"}, Prices: []int64{100, 110}},
	})

	body := []byte(`{"model":"cost-chat","messages":[{"role":"user","content":"hello cost"}]}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+keyFull)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.px.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	got := f.seen()
	_, sp, _ := scanBody(body)
	wantAff := affinityKey(req.Header, vkFull, sp.promptCacheKeyIn(body), affinitySource(body, sp))
	if wantAff == "" {
		t.Fatal("expected non-empty derived affinity key")
	}
	if gotAff := got.header.Get(headerForwardAffinity); gotAff != wantAff {
		t.Errorf("%s = %q, want %q", headerForwardAffinity, gotAff, wantAff)
	}
	if gotFirst := got.header.Get(alias.FirstHeader); gotFirst != "up-a/m1" {
		t.Errorf("%s = %q, want up-a/m1", alias.FirstHeader, gotFirst)
	}
	if entry, ok := f.px.Picker.cost.entries[sessKey{alias: "cost-chat", session: wantAff}]; !ok || entry.ref != "up-a/m1" {
		t.Errorf("cost session for derived affinity %q = (%+v, %v), want up-a/m1", wantAff, entry, ok)
	}

	// Verify rewrite reuses info.affinity rather than recomputing from headers/body.
	in := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", nil)
	in.Header.Set(headerSessionID, "different-header")
	info := &reqInfo{
		in: in, upstream: "/v1/chat/completions", vk: vkFull, body: body, spans: sp,
		affinity: "precomputed-aff", affinitySet: true,
	}
	in = in.WithContext(context.WithValue(in.Context(), reqInfoKey{}, info))
	out := in.Clone(in.Context())
	out.Header = in.Header.Clone()
	f.px.rewrite(&httputil.ProxyRequest{In: in, Out: out})
	if gotAff := out.Header.Get(headerForwardAffinity); gotAff != "precomputed-aff" {
		t.Errorf("rewrite recomputed affinity: got %q, want precomputed-aff", gotAff)
	}
}

// A due slow member is tried through its own rule on the alias, so the request keeps the deadline and the fallbacks.
func TestProxy_RetriesSlowMemberOnTheAlias(t *testing.T) {
	f := newFixture(t)
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	clock := func() time.Time { return time.Unix(0, now.Load()) }
	f.px.Cooler = cooling.New(cooling.Config{}, nil, clock, nil)
	rows := make(chan bifrost.Log)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.px.Cooler.Run(ctx, rows, func(_ context.Context, id string) (bifrost.Log, error) {
			return bifrost.Log{ID: id, ErrorDetails: json.RawMessage(`{"status_code":504,"error":{"code":"ttft_timeout","message":"TTFT timeout: stream produced no first token before the deadline of 30s"}}`)}, nil
		}, time.Hour)
	}()
	defer func() { cancel(); <-done }()
	time.Sleep(10 * time.Millisecond) // Run skips rows from before it started
	now.Add(int64(time.Second))
	for i := range 6 { // unbuffered: the sixth is taken once the fifth is recorded
		rows <- bifrost.Log{ID: strconv.Itoa(i), Timestamp: clock(), Provider: "up-a", Model: "m1", Status: "error"}
	}
	setTimeout := func(seconds int) {
		if err := f.st.Write(t.Context(), func(tx *store.Tx) error {
			return tx.PutAlias(t.Context(), alias.Alias{
				Name: "fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "up-a/m1"}, {Ref: "up-b/m1"}}, AttemptTimeoutSeconds: seconds,
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	first := func() string {
		t.Helper()
		f.do(t, http.MethodPost, "/v1/chat/completions", keyLimited, "application/json", chatBody("fast"), nil)
		if body := string(f.seen().body); !strings.Contains(body, alias.EngineModel("fast")) {
			t.Fatalf("sent %s, want the alias", body)
		}
		return f.seen().header.Get(alias.FirstHeader)
	}
	setTimeout(30)
	if got := first(); got != "" {
		t.Fatalf("first = %q before the member is due", got)
	}
	now.Add(int64(2 * time.Minute))
	setTimeout(0)
	if got := first(); got != "" {
		t.Fatalf("first = %q on an alias without an attempt timeout", got)
	}
	setTimeout(30)
	if got := first(); got != "up-a/m1" {
		t.Fatalf("first = %q, want the due member", got)
	}
	if got := first(); got != "" {
		t.Fatalf("first = %q right after a retry", got)
	}
}
