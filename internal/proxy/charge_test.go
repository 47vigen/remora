package proxy

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type seenCharge struct {
	reqID      string
	provider   string
	model      string
	upstreamID string
	keyID      string
	microUSD   *int64
}

type endedCharge struct {
	reqID    string
	provider string
	model    string
}

type recordingChargeSink struct {
	mu      sync.Mutex
	wants   func(string) bool
	seen    []seenCharge
	ended   []endedCharge
	endedCh chan endedCharge
}

func newRecordingChargeSink(wants func(string) bool) *recordingChargeSink {
	return &recordingChargeSink{
		wants:   wants,
		endedCh: make(chan endedCharge, 16),
	}
}

func (s *recordingChargeSink) Wants(engineProvider string) bool {
	return s.wants != nil && s.wants(engineProvider)
}

func (s *recordingChargeSink) Seen(reqID, engineProvider, model, upstreamID, keyID string, microUSD *int64) {
	var costCopy *int64
	if microUSD != nil {
		v := *microUSD
		costCopy = &v
	}
	s.mu.Lock()
	s.seen = append(s.seen, seenCharge{
		reqID:      reqID,
		provider:   engineProvider,
		model:      model,
		upstreamID: upstreamID,
		keyID:      keyID,
		microUSD:   costCopy,
	})
	s.mu.Unlock()
}

func (s *recordingChargeSink) Ended(reqID, engineProvider, model string) {
	ev := endedCharge{reqID: reqID, provider: engineProvider, model: model}
	s.mu.Lock()
	s.ended = append(s.ended, ev)
	s.mu.Unlock()
	select {
	case s.endedCh <- ev:
	default:
	}
}

func (s *recordingChargeSink) snapshot() ([]seenCharge, []endedCharge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]seenCharge(nil), s.seen...), append([]endedCharge(nil), s.ended...)
}

func TestRequestIDAlwaysRemoras(t *testing.T) {
	f := newFixture(t)
	var (
		mu  sync.Mutex
		ids []string
	)
	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		vals := r.Header.Values("X-Request-Id")
		if len(vals) != 1 {
			t.Errorf("upstream X-Request-Id values = %q, want 1", vals)
		}
		mu.Lock()
		if len(vals) > 0 {
			ids = append(ids, vals[0])
		}
		mu.Unlock()
		okJSON(w, r)
	})

	for range 2 {
		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), map[string]string{
			"x-request-id": "dup",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (%s)", resp.StatusCode, resp.Body)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(ids) != 2 {
		t.Fatalf("recorded %d request ids, want 2", len(ids))
	}
	if ids[0] == "" || ids[1] == "" {
		t.Fatalf("empty request id: %q", ids)
	}
	if ids[0] == "dup" || ids[1] == "dup" {
		t.Fatalf("client x-request-id reached upstream: %q", ids)
	}
	if ids[0] == ids[1] {
		t.Fatalf("two requests got identical x-request-id %q", ids[0])
	}
}

func TestChargeKeyedByServedAttempt(t *testing.T) {
	f := newFixture(t)
	sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
	f.px.Charges = sink

	var upstreamReqID string
	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		upstreamReqID = r.Header.Get("X-Request-Id")
		w.Header().Set("X-Bifrost-Routing-Info-Provider", "sp")
		w.Header().Set("X-Bifrost-Routing-Info-Model", "m")
		w.Header().Set("X-Bifrost-Request-Id", "internal-bf-id")
		w.Header().Set("x-si-buyer-cost-micro", "1500")
		w.Header().Set("x-request-id", "up-1")
		okJSON(w, r)
	})

	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d (%s)", resp.StatusCode, resp.Body)
	}
	for name := range resp.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-bifrost-") {
			t.Errorf("client saw engine header %s", name)
		}
	}
	if upstreamReqID == "" {
		t.Fatal("upstream did not receive remora's X-Request-Id")
	}

	seen, ended := sink.snapshot()
	if len(seen) != 1 {
		t.Fatalf("seen = %+v, want 1", seen)
	}
	got := seen[0]
	if got.reqID != upstreamReqID || got.provider != "sp" || got.model != "m" || got.upstreamID != "up-1" || got.keyID != "" {
		t.Errorf("seen = %+v, want reqID=%q provider=sp model=m upstreamID=up-1 keyID=\"\"", got, upstreamReqID)
	}
	if got.microUSD == nil || *got.microUSD != 1500 {
		t.Errorf("microUSD = %v, want 1500", got.microUSD)
	}
	if len(ended) != 1 || ended[0] != (endedCharge{reqID: upstreamReqID, provider: "sp", model: "m"}) {
		t.Errorf("ended = %+v, want 1 matching entry", ended)
	}
}

func TestChargeUnknownValues(t *testing.T) {
	int64Ptr := func(v int64) *int64 { return &v }
	cases := []struct {
		name   string
		header string
		want   *int64
	}{
		{"empty", "", nil},
		{"non-numeric", "abc", nil},
		{"negative", "-1", nil},
		{"negative zero", "-0", nil},
		{"float", "1.5", nil},
		{"zero", "0", int64Ptr(0)},
		{"positive", "2500", int64Ptr(2500)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
			f.px.Charges = sink
			f.upstream(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Bifrost-Routing-Info-Provider", "sp")
				w.Header().Set("X-Bifrost-Routing-Info-Model", "m")
				if tc.header != "" {
					w.Header().Set("x-si-buyer-cost-micro", tc.header)
				}
				w.Header().Set("x-request-id", "up-val")
				okJSON(w, r)
			})
			resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			seen, _ := sink.snapshot()
			if len(seen) != 1 {
				t.Fatalf("seen = %+v, want 1", seen)
			}
			got := seen[0].microUSD
			if tc.want == nil {
				if got != nil {
					t.Fatalf("header %q: microUSD = %d, want nil", tc.header, *got)
				}
				return
			}
			if got == nil || *got != *tc.want {
				t.Fatalf("header %q: microUSD = %v, want %d", tc.header, got, *tc.want)
			}
		})
	}
}

func TestChargeNotSurplus(t *testing.T) {
	f := newFixture(t)
	sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
	f.px.Charges = sink

	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Bifrost-Routing-Info-Provider", "up-a")
		w.Header().Set("X-Bifrost-Routing-Info-Model", "m1")
		w.Header().Set("x-si-buyer-cost-micro", "1500")
		w.Header().Set("x-request-id", "up-1")
		okJSON(w, r)
	})

	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	seen, ended := sink.snapshot()
	if len(seen) != 0 || len(ended) != 0 {
		t.Fatalf("non-surplus recorded seen=%+v ended=%+v, want empty", seen, ended)
	}

	// Non-Surplus captureCharge must not allocate.
	dummyResp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			headerRoutingProvider: {"up-a"},
			headerRoutingModel:    {"m1"},
		},
	}
	info := &reqInfo{reqID: "req-1"}
	allocs := testing.AllocsPerRun(100, func() {
		if c := f.px.captureCharge(dummyResp, info); c != nil {
			t.Fatal("captureCharge returned non-nil for non-surplus provider")
		}
	})
	if allocs != 0 {
		t.Errorf("non-surplus captureCharge allocs = %v, want 0", allocs)
	}
}

func TestUpstreamIDEqualToOursIsNone(t *testing.T) {
	f := newFixture(t)
	sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
	f.px.Charges = sink

	var sentID string
	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		sentID = r.Header.Get("X-Request-Id")
		w.Header().Set("X-Bifrost-Routing-Info-Provider", "sp")
		w.Header().Set("X-Bifrost-Routing-Info-Model", "m")
		w.Header().Set("X-Request-Id", sentID)
		okJSON(w, r)
	})

	resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	seen, _ := sink.snapshot()
	if len(seen) != 1 {
		t.Fatalf("seen = %+v, want 1", seen)
	}
	if seen[0].reqID != sentID || seen[0].upstreamID != "" {
		t.Errorf("seen = %+v, want reqID=%q upstreamID=\"\"", seen[0], sentID)
	}
}

func TestStreamEndedCallsEnded(t *testing.T) {
	t.Run("EOF", func(t *testing.T) {
		f := newFixture(t)
		sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
		f.px.Charges = sink

		var sentID string
		f.upstream(func(w http.ResponseWriter, r *http.Request) {
			sentID = r.Header.Get("X-Request-Id")
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Bifrost-Routing-Info-Provider", "sp")
			w.Header().Set("X-Bifrost-Routing-Info-Model", "m")
			w.Header().Set("X-Request-Id", "up-stream-1")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		})

		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		seen, ended := sink.snapshot()
		if len(seen) != 1 || seen[0].reqID != sentID || seen[0].upstreamID != "up-stream-1" || seen[0].microUSD != nil {
			t.Fatalf("seen = %+v", seen)
		}
		if len(ended) != 1 || ended[0] != (endedCharge{reqID: sentID, provider: "sp", model: "m"}) {
			t.Fatalf("ended = %+v, want 1", ended)
		}
	})

	t.Run("client cancel mid-stream", func(t *testing.T) {
		f := newFixture(t)
		sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
		f.px.Charges = sink

		var (
			mu     sync.Mutex
			sentID string
		)
		f.upstream(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			sentID = r.Header.Get("X-Request-Id")
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Bifrost-Routing-Info-Provider", "sp")
			w.Header().Set("X-Bifrost-Routing-Info-Model", "m")
			w.Header().Set("X-Request-Id", "up-stream-2")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})

		ctx, cancel := context.WithCancel(t.Context())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.srv.URL+"/v1/chat/completions", bytes.NewReader(chatBody("fast")))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+keyFull)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		cancel()
		_ = resp.Body.Close()

		select {
		case ev := <-sink.endedCh:
			mu.Lock()
			wantID := sentID
			mu.Unlock()
			if ev != (endedCharge{reqID: wantID, provider: "sp", model: "m"}) {
				t.Fatalf("ended = %+v, want reqID=%q provider=sp model=m", ev, wantID)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Ended not called after client cancelled stream")
		}
		seen, ended := sink.snapshot()
		if len(seen) != 1 || len(ended) != 1 {
			t.Fatalf("seen=%d ended=%d, want 1 each", len(seen), len(ended))
		}
	})
}

func TestNonStreamWithoutHeaderEnded(t *testing.T) {
	t.Run("without cost header", func(t *testing.T) {
		f := newFixture(t)
		sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
		f.px.Charges = sink

		var sentID string
		f.upstream(func(w http.ResponseWriter, r *http.Request) {
			sentID = r.Header.Get("X-Request-Id")
			w.Header().Set("X-Bifrost-Routing-Info-Provider", "sp")
			w.Header().Set("X-Bifrost-Routing-Info-Model", "m")
			w.Header().Set("X-Request-Id", "up-no-hdr")
			okJSON(w, r)
		})

		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		seen, ended := sink.snapshot()
		if len(seen) != 1 || seen[0].reqID != sentID || seen[0].upstreamID != "up-no-hdr" || seen[0].microUSD != nil {
			t.Fatalf("seen = %+v", seen)
		}
		if len(ended) != 1 || ended[0] != (endedCharge{reqID: sentID, provider: "sp", model: "m"}) {
			t.Fatalf("ended = %+v, want 1", ended)
		}
	})

	t.Run("with cost header also ends once", func(t *testing.T) {
		f := newFixture(t)
		sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
		f.px.Charges = sink

		var sentID string
		f.upstream(func(w http.ResponseWriter, r *http.Request) {
			sentID = r.Header.Get("X-Request-Id")
			w.Header().Set("X-Bifrost-Routing-Info-Provider", "sp")
			w.Header().Set("X-Bifrost-Routing-Info-Model", "m")
			w.Header().Set("X-Request-Id", "up-with-hdr")
			w.Header().Set("x-si-buyer-cost-micro", "900")
			okJSON(w, r)
		})

		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		seen, ended := sink.snapshot()
		if len(seen) != 1 || seen[0].microUSD == nil || *seen[0].microUSD != 900 {
			t.Fatalf("seen = %+v", seen)
		}
		if len(ended) != 1 || ended[0] != (endedCharge{reqID: sentID, provider: "sp", model: "m"}) {
			t.Fatalf("ended = %+v, want 1", ended)
		}
	})

	t.Run("nil or NoBody ends immediately", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body io.ReadCloser
		}{
			{"nil body", nil},
			{"http.NoBody", http.NoBody},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
				f.px.Charges = sink

				info := &reqInfo{reqID: "req-empty", shape: shapeOpenAI}
				req, err := http.NewRequestWithContext(context.WithValue(t.Context(), reqInfoKey{}, info), http.MethodPost, "/v1/chat/completions", http.NoBody)
				if err != nil {
					t.Fatal(err)
				}
				info.in = req
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						headerRoutingProvider: {"sp"},
						headerRoutingModel:    {"m"},
						headerRequestID:       {"up-empty"},
					},
					Body:    tc.body,
					Request: req,
				}
				if err := f.px.modifyResponse(resp); err != nil {
					t.Fatalf("modifyResponse: %v", err)
				}
				seen, ended := sink.snapshot()
				if len(seen) != 1 || len(ended) != 1 {
					t.Fatalf("seen=%+v ended=%+v, want 1 each immediately", seen, ended)
				}
			})
		}
	})
}

func TestWSHandshakeHasNoRequestID(t *testing.T) {
	f := newFixture(t)
	f.upstream((&wsEcho{}).handler(t))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	h := http.Header{}
	h.Set("Authorization", "Bearer "+keyFull)
	h.Set("X-Request-Id", "client-ws-id")
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.srv.URL, "http")+"/v1/responses", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	if resp.Body != nil {
		_ = resp.Body.Close()
	}

	wsRoundTrip(t, c, createFrame("fast"))
	if got := f.seen().header.Values("X-Request-Id"); len(got) != 0 {
		t.Errorf("upstream WS handshake carried X-Request-Id: %q, want none", got)
	}
}

func TestChargeStreamZeroHeaderDefersToLookup(t *testing.T) {
	t.Run("SSE zero header defers to lookup", func(t *testing.T) {
		f := newFixture(t)
		sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
		f.px.Charges = sink

		var sentID string
		f.upstream(func(w http.ResponseWriter, r *http.Request) {
			sentID = r.Header.Get("X-Request-Id")
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Bifrost-Routing-Info-Provider", "sp")
			w.Header().Set("X-Bifrost-Routing-Info-Model", "m1")
			w.Header().Set("X-Request-Id", "up-1")
			w.Header().Set("X-Si-Buyer-Cost-Micro", "0")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		})

		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (%s)", resp.StatusCode, resp.Body)
		}
		seen, ended := sink.snapshot()
		if len(seen) != 1 {
			t.Fatalf("seen = %+v, want 1", seen)
		}
		if seen[0].reqID != sentID || seen[0].provider != "sp" || seen[0].model != "m1" || seen[0].upstreamID != "up-1" {
			t.Fatalf("seen[0] = %+v, want reqID=%q provider=sp model=m1 upstreamID=up-1", seen[0], sentID)
		}
		if seen[0].microUSD != nil {
			t.Fatalf("SSE microUSD = %d, want nil (defer to lookup)", *seen[0].microUSD)
		}
		if len(ended) != 1 || ended[0] != (endedCharge{reqID: sentID, provider: "sp", model: "m1"}) {
			t.Fatalf("ended = %+v, want 1 matching entry", ended)
		}
	})

	t.Run("non-stream JSON zero header keeps 0", func(t *testing.T) {
		f := newFixture(t)
		sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
		f.px.Charges = sink

		var sentID string
		f.upstream(func(w http.ResponseWriter, r *http.Request) {
			sentID = r.Header.Get("X-Request-Id")
			w.Header().Set("X-Bifrost-Routing-Info-Provider", "sp")
			w.Header().Set("X-Bifrost-Routing-Info-Model", "m1")
			w.Header().Set("X-Request-Id", "up-1")
			w.Header().Set("X-Si-Buyer-Cost-Micro", "0")
			okJSON(w, r)
		})

		resp := f.do(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json", chatBody("fast"), nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (%s)", resp.StatusCode, resp.Body)
		}
		seen, ended := sink.snapshot()
		if len(seen) != 1 {
			t.Fatalf("seen = %+v, want 1", seen)
		}
		if seen[0].reqID != sentID || seen[0].upstreamID != "up-1" {
			t.Fatalf("seen[0] = %+v, want reqID=%q upstreamID=up-1", seen[0], sentID)
		}
		if seen[0].microUSD == nil || *seen[0].microUSD != 0 {
			t.Fatalf("non-stream microUSD = %v, want 0", seen[0].microUSD)
		}
		if len(ended) != 1 || ended[0] != (endedCharge{reqID: sentID, provider: "sp", model: "m1"}) {
			t.Fatalf("ended = %+v, want 1 matching entry", ended)
		}
	})
}

func TestChargeEarlyHeadersStream(t *testing.T) {
	f := newFixture(t)
	f.px.StreamEarlyHeaders = 30 * time.Millisecond
	f.px.streamKeepAliveInterval = 15 * time.Millisecond
	sink := newRecordingChargeSink(func(p string) bool { return p == "sp" })
	f.px.Charges = sink

	release := make(chan struct{})
	var (
		mu     sync.Mutex
		sentID string
	)
	f.upstream(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sentID = r.Header.Get("X-Request-Id")
		mu.Unlock()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Bifrost-Routing-Info-Provider", "sp")
		w.Header().Set("X-Bifrost-Routing-Info-Model", "m1")
		w.Header().Set("X-Request-Id", "up-early-1")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_ = http.NewResponseController(w).Flush()
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})

	resp := f.open(t, http.MethodPost, "/v1/chat/completions", keyFull, "application/json",
		[]byte(`{"model":"fast","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil)
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// Confirm early SSE headers + keep-alive arrived before releasing upstream.
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read keep-alive: %v", err)
	}
	if line != ": keep-alive\n" {
		t.Fatalf("first line = %q, want keep-alive comment", line)
	}
	if blank, err := br.ReadString('\n'); err != nil || blank != "\n" {
		t.Fatalf("blank line after keep-alive = %q, %v", blank, err)
	}

	close(release)

	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read remaining stream: %v", err)
	}
	if !strings.Contains(string(rest), "data: [DONE]") {
		t.Fatalf("stream body missing [DONE]: %q", rest)
	}
	_ = resp.Body.Close()

	select {
	case ev := <-sink.endedCh:
		mu.Lock()
		wantID := sentID
		mu.Unlock()
		if ev != (endedCharge{reqID: wantID, provider: "sp", model: "m1"}) {
			t.Fatalf("ended = %+v, want reqID=%q provider=sp model=m1", ev, wantID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ended not called after early-headers stream completed")
	}

	mu.Lock()
	wantID := sentID
	mu.Unlock()
	seen, ended := sink.snapshot()
	if len(seen) != 1 {
		t.Fatalf("seen = %+v, want 1", seen)
	}
	if seen[0].reqID != wantID || seen[0].provider != "sp" || seen[0].model != "m1" || seen[0].upstreamID != "up-early-1" || seen[0].microUSD != nil {
		t.Fatalf("seen[0] = %+v, want reqID=%q provider=sp model=m1 upstreamID=up-early-1 microUSD=nil", seen[0], wantID)
	}
	if len(ended) != 1 {
		t.Fatalf("ended = %+v, want 1", ended)
	}
}
