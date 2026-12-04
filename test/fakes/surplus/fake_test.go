package surplus_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/47vigen/remora/test/fakes/surplus"
)

func newFake(t *testing.T) (*surplus.Fake, *httptest.Server) {
	t.Helper()
	f := surplus.New()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func call(t *testing.T, method, url, key, body string) (int, http.Header, []byte) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, raw
}

func postScript(t *testing.T, base, name string, s surplus.Script) {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	code, _, raw := call(t, http.MethodPost, base+"/_control/surplus/"+name, "", string(b))
	if code != http.StatusNoContent && code != http.StatusOK {
		t.Fatalf("post script = %d %s", code, raw)
	}
}

func TestSurplusFakeFloorPathRecorded(t *testing.T) {
	_, srv := newFake(t)

	code, _, raw := call(t, http.MethodPost, srv.URL+"/s/a/min30/v1/chat/completions", "k1", `{"model":"m1","messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("chat status = %d %s", code, raw)
	}
	// ZDR + floor stack in either order; embeddings and models accept /zdr without floor.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/zdr/min25/v1/chat/completions", `{"model":"m1"}`},
		{http.MethodPost, "/min25/zdr/v1/chat/completions", `{"model":"m1"}`},
		{http.MethodPost, "/zdr/min10/v1/responses", `{"model":"m1"}`},
		{http.MethodPost, "/min10/zdr/v1/responses", `{"model":"m1"}`},
		{http.MethodPost, "/zdr/v1/embeddings", `{"model":"emb-1","input":"hello"}`},
		{http.MethodGet, "/zdr/v1/models", ""},
	} {
		c, _, b := call(t, tc.method, srv.URL+"/s/a"+tc.path, "k1", tc.body)
		if c != http.StatusOK {
			t.Fatalf("%s %s = %d %s", tc.method, tc.path, c, b)
		}
	}

	// Embeddings must not accept a floor prefix.
	if c, _, _ := call(t, http.MethodPost, srv.URL+"/s/a/min30/v1/embeddings", "k1", `{"model":"emb-1","input":"hello"}`); c != http.StatusNotFound {
		t.Fatalf("floored embeddings = %d, want 404", c)
	}

	code, _, raw = call(t, http.MethodGet, srv.URL+"/_control/surplus/a/paths", "", "")
	if code != http.StatusOK {
		t.Fatalf("paths status = %d %s", code, raw)
	}
	var paths []string
	if err := json.Unmarshal(raw, &paths); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/min30/v1/chat/completions",
		"/zdr/min25/v1/chat/completions",
		"/min25/zdr/v1/chat/completions",
		"/zdr/min10/v1/responses",
		"/min10/zdr/v1/responses",
		"/zdr/v1/embeddings",
		"/zdr/v1/models",
		"/min30/v1/embeddings",
	}
	if !slices.Equal(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
}

func TestSurplusFakeInlineCharge(t *testing.T) {
	_, srv := newFake(t)
	charge := int64(1234)
	postScript(t, srv.URL, "a", surplus.Script{Charge: &charge})

	code, hdr, raw := call(t, http.MethodPost, srv.URL+"/s/a/v1/chat/completions", "k1", `{"model":"m1"}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d %s", code, raw)
	}
	if got := hdr.Get("x-si-buyer-cost-micro"); got != "1234" {
		t.Fatalf("x-si-buyer-cost-micro = %q, want 1234", got)
	}
	if got := hdr.Get("x-request-id"); got == "" {
		t.Fatal("x-request-id empty")
	}
	var resp struct {
		Usage struct {
			BuyerCostMicro *int64 `json:"buyer_cost_micro"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Usage.BuyerCostMicro == nil || *resp.Usage.BuyerCostMicro != 1234 {
		t.Fatalf("usage.buyer_cost_micro = %v, want 1234", resp.Usage.BuyerCostMicro)
	}
}

func TestSurplusFakeStreamCharge(t *testing.T) {
	_, srv := newFake(t)
	charge := int64(1234)
	postScript(t, srv.URL, "a", surplus.Script{Charge: &charge})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/s/a/v1/chat/completions", strings.NewReader(`{"model":"m1","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer k1")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("x-si-buyer-cost-micro"); got != "" {
		t.Fatalf("stream x-si-buyer-cost-micro = %q, want empty", got)
	}
	if got := resp.Header.Get("x-request-id"); got == "" {
		t.Fatal("stream x-request-id empty")
	}

	var (
		content strings.Builder
		last    *int64
	)
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				BuyerCostMicro *int64 `json:"buyer_cost_micro"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("unmarshal chunk %q: %v", data, err)
		}
		for _, ch := range chunk.Choices {
			content.WriteString(ch.Delta.Content)
		}
		if chunk.Usage != nil && chunk.Usage.BuyerCostMicro != nil {
			last = chunk.Usage.BuyerCostMicro
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if last == nil || *last != 1234 {
		t.Fatalf("final usage buyer_cost_micro = %v, want 1234", last)
	}
	const wantZWNJ = "می\u200cشود و نمی\u200cخواهم"
	if content.String() != wantZWNJ {
		t.Fatalf("streamed content = %q (%x), want %q (%x)", content.String(), []byte(content.String()), wantZWNJ, []byte(wantZWNJ))
	}
}

func TestSurplusFakeRequestsLookup(t *testing.T) {
	_, srv := newFake(t)
	charge := int64(1234)
	postScript(t, srv.URL, "a", surplus.Script{Charge: &charge, ChargeIn: "requests"})

	code, hdr, raw := call(t, http.MethodPost, srv.URL+"/s/a/v1/chat/completions", "key-one", `{"model":"m1"}`)
	if code != http.StatusOK {
		t.Fatalf("chat = %d %s", code, raw)
	}
	if hdr.Get("x-si-buyer-cost-micro") != "" {
		t.Fatalf("unexpected inline cost header %q", hdr.Get("x-si-buyer-cost-micro"))
	}
	var body struct {
		Usage struct {
			BuyerCostMicro *int64 `json:"buyer_cost_micro"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body.Usage.BuyerCostMicro != nil {
		t.Fatalf("unexpected inline body cost %v", *body.Usage.BuyerCostMicro)
	}
	reqID := hdr.Get("x-request-id")
	if reqID == "" {
		t.Fatal("missing x-request-id")
	}

	// Same key succeeds.
	code, _, raw = call(t, http.MethodGet, srv.URL+"/s/a/v1/requests/"+reqID, "key-one", "")
	if code != http.StatusOK {
		t.Fatalf("lookup same key = %d %s", code, raw)
	}
	var lookup struct {
		ID    string `json:"id"`
		Usage struct {
			BuyerCostMicro *int64 `json:"buyer_cost_micro"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &lookup); err != nil {
		t.Fatal(err)
	}
	if lookup.ID != reqID || lookup.Usage.BuyerCostMicro == nil || *lookup.Usage.BuyerCostMicro != 1234 {
		t.Fatalf("lookup = %+v, want id=%s cost=1234", lookup, reqID)
	}

	// Different or missing key returns 401.
	if c, _, _ := call(t, http.MethodGet, srv.URL+"/s/a/v1/requests/"+reqID, "key-two", ""); c != http.StatusUnauthorized {
		t.Fatalf("lookup wrong key = %d, want 401", c)
	}
	if c, _, _ := call(t, http.MethodGet, srv.URL+"/s/a/v1/requests/"+reqID, "", ""); c != http.StatusUnauthorized {
		t.Fatalf("lookup no key = %d, want 401", c)
	}

	// Control /requests lists the looked-up id.
	code, _, raw = call(t, http.MethodGet, srv.URL+"/_control/surplus/a/requests", "", "")
	if code != http.StatusOK {
		t.Fatalf("control requests = %d %s", code, raw)
	}
	var reqIDs []string
	if err := json.Unmarshal(raw, &reqIDs); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reqIDs, []string{reqID}) {
		t.Fatalf("control requests = %v, want [%s]", reqIDs, reqID)
	}
}

func TestSurplusFakeScriptedErrors(t *testing.T) {
	_, srv := newFake(t)

	cases := []struct {
		name      string
		err       surplus.ScriptedError
		wantParam bool
		wantRetry string
	}{
		{
			name: "404_minimum_discount_not_met_no_param",
			err:  surplus.ScriptedError{Status: http.StatusNotFound, Code: "minimum_discount_not_met"},
		},
		{
			name:      "400_with_param",
			err:       surplus.ScriptedError{Status: http.StatusBadRequest, Code: "invalid_request", Param: "model"},
			wantParam: true,
		},
		{
			name:      "503_cooldown_with_retry_after",
			err:       surplus.ScriptedError{Status: http.StatusServiceUnavailable, Code: "minimum_discount_supply_cooldown", RetryAfter: "17"},
			wantRetry: "17",
		},
		{
			name: "503_no_healthy_sellers",
			err:  surplus.ScriptedError{Status: http.StatusServiceUnavailable, Code: "no_healthy_sellers"},
		},
		{
			name: "503_no_healthy_trusted_sellers",
			err:  surplus.ScriptedError{Status: http.StatusServiceUnavailable, Code: "no_healthy_trusted_sellers"},
		},
		{
			name: "402_insufficient_credit",
			err:  surplus.ScriptedError{Status: http.StatusPaymentRequired, Code: "insufficient_credit"},
		},
		{
			name: "402_budget_exceeded",
			err:  surplus.ScriptedError{Status: http.StatusPaymentRequired, Code: "budget_exceeded"},
		},
		{
			name: "429_rate_limit_exceeded",
			err:  surplus.ScriptedError{Status: http.StatusTooManyRequests, Code: "rate_limit_exceeded"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			postScript(t, srv.URL, "a", surplus.Script{Error: &tc.err})
			code, hdr, raw := call(t, http.MethodPost, srv.URL+"/s/a/v1/chat/completions", "k1", `{"model":"m1"}`)
			if code != tc.err.Status {
				t.Fatalf("status = %d, want %d (body %s)", code, tc.err.Status, raw)
			}
			if got := hdr.Get("Retry-After"); got != tc.wantRetry {
				t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetry)
			}
			var env struct {
				Error map[string]any `json:"error"`
			}
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatal(err)
			}
			if env.Error["code"] != tc.err.Code {
				t.Fatalf("error.code = %v, want %q", env.Error["code"], tc.err.Code)
			}
			_, hasParam := env.Error["param"]
			if hasParam != tc.wantParam {
				t.Fatalf("hasParam = %v, want %v (body %s)", hasParam, tc.wantParam, raw)
			}
			if tc.wantParam && env.Error["param"] != tc.err.Param {
				t.Fatalf("error.param = %v, want %q", env.Error["param"], tc.err.Param)
			}
		})
	}
}

func TestSurplusFakeMarketsPublic(t *testing.T) {
	_, srv := newFake(t)

	code, _, raw := call(t, http.MethodGet, srv.URL+"/s/a/api/markets", "", "")
	if code != http.StatusOK {
		t.Fatalf("markets without auth = %d %s", code, raw)
	}
	var m struct {
		Markets []map[string]any `json:"markets"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || len(m.Markets) < 2 {
		t.Fatalf("markets = %s (err %v)", raw, err)
	}
	for i, entry := range m.Markets {
		if name, _ := entry["model"].(string); name == "" {
			t.Errorf("markets[%d] missing non-empty model field: %v", i, entry)
		}
		if _, hasID := entry["id"]; hasID {
			t.Errorf("markets[%d] must not carry id field (real /api/markets uses model): %v", i, entry)
		}
		if _, has := entry["direct_cache_read_per_1m"]; has {
			t.Errorf("markets[%d] must not carry direct_cache_read_per_1m (only /v1/models carries it)", i)
		}
		if _, has := entry["direct_cache_write_per_1m"]; has {
			t.Errorf("markets[%d] must not carry direct_cache_write_per_1m (only /v1/models carries it)", i)
		}
	}

	if c, _, _ := call(t, http.MethodGet, srv.URL+"/s/a/v1/payments/balance", "", ""); c != http.StatusUnauthorized {
		t.Fatalf("balance without auth = %d, want 401", c)
	}
	code, _, raw = call(t, http.MethodGet, srv.URL+"/s/a/v1/payments/balance", "k1", "")
	if code != http.StatusOK {
		t.Fatalf("balance with auth = %d %s", code, raw)
	}
	var bal struct {
		CreditBalanceUSDC string `json:"credit_balance_usdc"`
	}
	if err := json.Unmarshal(raw, &bal); err != nil || bal.CreditBalanceUSDC != "5000000" {
		t.Fatalf("balance = %s (err %v)", raw, err)
	}
}

func TestSurplusFakeReset(t *testing.T) {
	_, srv := newFake(t)

	bal := "100"
	postScript(t, srv.URL, "a", surplus.Script{
		Balance:       &bal,
		MarketsStatus: http.StatusServiceUnavailable,
		Error:         &surplus.ScriptedError{Status: http.StatusPaymentRequired, Code: "insufficient_credit"},
	})
	if c, _, _ := call(t, http.MethodPost, srv.URL+"/s/a/min30/v1/chat/completions", "k1", `{"model":"m1"}`); c != http.StatusPaymentRequired {
		t.Fatalf("scripted error = %d, want 402", c)
	}

	if c, _, _ := call(t, http.MethodPost, srv.URL+"/_control/reset", "", ""); c != http.StatusNoContent {
		t.Fatalf("reset = %d, want 204", c)
	}

	code, _, raw := call(t, http.MethodGet, srv.URL+"/_control/surplus/a/paths", "", "")
	if code != http.StatusOK || !bytes.Equal(bytes.TrimSpace(raw), []byte("[]")) {
		t.Fatalf("paths after reset = %d %s", code, raw)
	}
	code, _, raw = call(t, http.MethodGet, srv.URL+"/_control/surplus/a/headers", "", "")
	if code != http.StatusOK || !bytes.Equal(bytes.TrimSpace(raw), []byte("[]")) {
		t.Fatalf("headers after reset = %d %s", code, raw)
	}
	if c, _, _ := call(t, http.MethodGet, srv.URL+"/s/a/api/markets", "", ""); c != http.StatusOK {
		t.Fatalf("markets after reset = %d, want 200", c)
	}
	code, _, raw = call(t, http.MethodGet, srv.URL+"/s/a/v1/payments/balance", "k1", "")
	if code != http.StatusOK || !strings.Contains(string(raw), `"5000000"`) {
		t.Fatalf("balance after reset = %d %s", code, raw)
	}
}

func TestSurplusFakeHeadersRecorded(t *testing.T) {
	_, srv := newFake(t)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/s/a/v1/chat/completions", strings.NewReader(`{"model":"model-cheap"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer k1")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Custom-Trace", "trace-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	code, _, raw := call(t, http.MethodGet, srv.URL+"/_control/surplus/a/headers", "", "")
	if code != http.StatusOK {
		t.Fatalf("headers status = %d %s", code, raw)
	}
	var hdrs []http.Header
	if err := json.Unmarshal(raw, &hdrs); err != nil {
		t.Fatal(err)
	}
	if len(hdrs) != 1 || hdrs[0].Get("X-Custom-Trace") != "trace-1" {
		t.Fatalf("recorded headers = %+v, want X-Custom-Trace=trace-1", hdrs)
	}
}
