// Package surplus is a scriptable fake of the Surplus Intelligence API
// (markets, models, balance, request lookup, chat/responses/embeddings with
// floor and ZDR prefixes, and scripted errors).
package surplus

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const (
	maxBodyBytes     = 64 << 20
	defaultBalance   = "5000000"
	defaultChatID    = "chatcmpl-surplus-fake"
	defaultRespID    = "resp_surplus_fake"
	defaultCreated   = 1700000000
	defaultPromptTok = 3
	defaultOutputTok = 5
	defaultDims      = 8

	// DefaultChatContent holds two zero-width non-joiners (U+200C) so
	// byte-for-byte streaming fidelity is verified.
	DefaultChatContent = "می\u200cشود و نمی\u200cخواهم"
)

// ChargeIn values for Script.ChargeIn.
const (
	ChargeInline   = "inline"
	ChargeRequests = "requests"
	ChargeNone     = "none"
)

// ScriptedError configures an error returned by the next N inference calls.
type ScriptedError struct {
	Status     int    `json:"status"`
	Code       string `json:"code"`
	Message    string `json:"message,omitempty"`
	Type       string `json:"type,omitempty"`
	Param      string `json:"param,omitempty"`
	RetryAfter string `json:"retry_after,omitempty"`
	Count      int    `json:"count,omitempty"` // 0 defaults to 1 call; negative repeats until reset
}

// Script configures a named fake Surplus instance (/s/{name}).
type Script struct {
	Markets       json.RawMessage `json:"markets,omitempty"`        // whole /api/markets body; default: four models
	Models        json.RawMessage `json:"models,omitempty"`         // whole /v1/models body; default: four models
	Balance       *string         `json:"balance,omitempty"`        // credit_balance_usdc; nil = default "5000000"
	Charge        *int64          `json:"charge,omitempty"`         // micro-USD; nil = omit header, body field and /v1/requests value
	ChargeIn      string          `json:"charge_in,omitempty"`      // "inline" (default) | "requests" | "none"
	Error         *ScriptedError  `json:"error,omitempty"`          // next N inference calls: status, code, param, retry_after
	MarketsStatus int             `json:"markets_status,omitempty"` // non-zero: /api/markets answers this status
}

type recordedCall struct {
	key      string
	charge   *int64
	chargeIn string
}

type instance struct {
	script       Script
	errRemaining int
	paths        []string
	headers      []http.Header
	reqLookups   []string
	requests     map[string]recordedCall
}

// Fake is a multi-instance Surplus fake. Each /s/{name} has independent script
// and recorded state. It is safe for concurrent use.
type Fake struct {
	mu        sync.Mutex
	instances map[string]*instance
	handler   http.Handler
}

// New returns an empty Fake.
func New() *Fake {
	f := &Fake{instances: make(map[string]*instance)}
	f.handler = f.mux()
	return f
}

// ServeHTTP handles /s/{name}/... and /_control/surplus/{name}...
func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.handler.ServeHTTP(w, r)
}

// Reset clears every instance's script, paths, and recorded requests.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.instances = make(map[string]*instance)
}

// SetScript replaces the script for instance name.
func (f *Fake) SetScript(name string, s Script) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inst := f.instanceLocked(name)
	inst.script = s
	if s.Error != nil {
		switch {
		case s.Error.Count > 0:
			inst.errRemaining = s.Error.Count
		case s.Error.Count < 0:
			inst.errRemaining = -1
		default:
			inst.errRemaining = 1
		}
	} else {
		inst.errRemaining = 0
	}
}

// Paths returns a copy of the paths received by instance name in order.
func (f *Fake) Paths(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	inst := f.instances[name]
	if inst == nil || len(inst.paths) == 0 {
		return []string{}
	}
	return append([]string{}, inst.paths...)
}

// Headers returns a copy of the request headers received by instance name in order.
func (f *Fake) Headers(name string) []http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	inst := f.instances[name]
	if inst == nil || len(inst.headers) == 0 {
		return []http.Header{}
	}
	out := make([]http.Header, len(inst.headers))
	for i, h := range inst.headers {
		out[i] = h.Clone()
	}
	return out
}

// Requests returns a copy of the /v1/requests ids looked up on instance name.
func (f *Fake) Requests(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	inst := f.instances[name]
	if inst == nil || len(inst.reqLookups) == 0 {
		return []string{}
	}
	return append([]string{}, inst.reqLookups...)
}

func (f *Fake) instanceLocked(name string) *instance {
	inst := f.instances[name]
	if inst == nil {
		inst = &instance{requests: make(map[string]recordedCall)}
		f.instances[name] = inst
	}
	return inst
}

func (f *Fake) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/s/{name}/{rest...}", f.handleInstance)
	mux.HandleFunc("/s/{name}", f.handleInstance)
	f.controlRoutes(mux)
	return mux
}

func (f *Fake) handleInstance(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "not_found_error", "", "Not found")
		return
	}
	relPath := strings.TrimPrefix(r.URL.Path, "/s/"+name)
	if relPath == "" {
		relPath = "/"
	}

	f.mu.Lock()
	inst := f.instanceLocked(name)
	inst.paths = append(inst.paths, relPath)
	inst.headers = append(inst.headers, r.Header.Clone())
	f.mu.Unlock()

	if r.Method == http.MethodGet && relPath == "/api/markets" {
		f.handleMarkets(w, name)
		return
	}
	if r.Method == http.MethodGet && relPath == "/v1/payments/balance" {
		f.handleBalance(w, r, name)
		return
	}
	if r.Method == http.MethodGet && strings.HasPrefix(relPath, "/v1/requests/") {
		reqID := strings.TrimPrefix(relPath, "/v1/requests/")
		if reqID != "" && !strings.Contains(reqID, "/") {
			f.handleGetRequest(w, r, name, reqID)
			return
		}
	}

	rest, _, hasFloor := parsePrefix(relPath)
	switch {
	case r.Method == http.MethodGet && rest == "/v1/models" && !hasFloor:
		f.handleModels(w, name)
	case r.Method == http.MethodPost && rest == "/v1/chat/completions":
		f.handleChat(w, r, name)
	case r.Method == http.MethodPost && rest == "/v1/responses":
		f.handleResponses(w, r, name)
	case r.Method == http.MethodPost && rest == "/v1/embeddings" && !hasFloor:
		f.handleEmbeddings(w, r, name)
	default:
		writeOpenAIError(w, http.StatusNotFound, "not_found", "not_found_error", "", "Unknown route: "+relPath)
	}
}

// parsePrefix strips optional /zdr and /min{N} (N in 0..100) segments in either order.
func parsePrefix(relPath string) (rest string, hasZDR, hasFloor bool) {
	rest = relPath
	for range 2 {
		if !hasZDR && strings.HasPrefix(rest, "/zdr/") {
			hasZDR = true
			rest = strings.TrimPrefix(rest, "/zdr")
			continue
		}
		if !hasFloor && strings.HasPrefix(rest, "/min") {
			seg, after, found := strings.Cut(rest[1:], "/")
			if !found {
				break
			}
			numStr, ok := strings.CutPrefix(seg, "min")
			if !ok || !isDigits(numStr) {
				break
			}
			n, err := strconv.Atoi(numStr)
			if err != nil || n < 0 || n > 100 {
				break
			}
			hasFloor = true
			rest = "/" + after
			continue
		}
		break
	}
	return rest, hasZDR, hasFloor
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (f *Fake) handleMarkets(w http.ResponseWriter, name string) {
	f.mu.Lock()
	inst := f.instanceLocked(name)
	status := inst.script.MarketsStatus
	raw := inst.script.Markets
	f.mu.Unlock()

	if status != 0 {
		writeOpenAIError(w, status, "markets_error", errorTypeFor(status), "", http.StatusText(status))
		return
	}
	if len(raw) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, defaultMarketsJSON)
}

func (f *Fake) handleModels(w http.ResponseWriter, name string) {
	f.mu.Lock()
	raw := f.instanceLocked(name).script.Models
	f.mu.Unlock()

	if len(raw) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, defaultModelsJSON)
}

func (f *Fake) handleBalance(w http.ResponseWriter, r *http.Request, name string) {
	key, ok := bearerToken(r)
	if !ok || key == "" {
		writeOpenAIError(w, http.StatusUnauthorized, "unauthorized", "authentication_error", "", "Missing Authorization header")
		return
	}

	f.mu.Lock()
	balPtr := f.instanceLocked(name).script.Balance
	f.mu.Unlock()

	bal := defaultBalance
	if balPtr != nil {
		bal = *balPtr
	}
	writeJSON(w, http.StatusOK, map[string]string{"credit_balance_usdc": bal})
}

func (f *Fake) handleGetRequest(w http.ResponseWriter, r *http.Request, name, reqID string) {
	key, ok := bearerToken(r)
	if !ok || key == "" {
		writeOpenAIError(w, http.StatusUnauthorized, "unauthorized", "authentication_error", "", "Missing Authorization header")
		return
	}

	f.mu.Lock()
	inst := f.instanceLocked(name)
	rec, exists := inst.requests[reqID]
	if !exists {
		f.mu.Unlock()
		writeOpenAIError(w, http.StatusNotFound, "not_found", "not_found_error", "", "Request not found")
		return
	}
	if rec.key == "" || rec.key != key {
		f.mu.Unlock()
		writeOpenAIError(w, http.StatusUnauthorized, "unauthorized", "authentication_error", "", "API key does not match request")
		return
	}
	inst.reqLookups = append(inst.reqLookups, reqID)
	f.mu.Unlock()

	usage := map[string]any{}
	if rec.charge != nil && rec.chargeIn != ChargeNone {
		usage["buyer_cost_micro"] = *rec.charge
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":    reqID,
		"usage": usage,
	})
}

func (f *Fake) prepareInference(name string, r *http.Request) (reqID string, charge *int64, chargeIn string, scriptedErr *ScriptedError) {
	key, _ := bearerToken(r)

	f.mu.Lock()
	defer f.mu.Unlock()
	inst := f.instanceLocked(name)
	if inst.errRemaining != 0 && inst.script.Error != nil {
		errCopy := *inst.script.Error
		if inst.errRemaining > 0 {
			inst.errRemaining--
			if inst.errRemaining == 0 {
				inst.script.Error = nil
			}
		}
		return "", nil, "", &errCopy
	}

	reqID = newID()
	chargeIn = inst.script.ChargeIn
	if chargeIn == "" {
		chargeIn = ChargeInline
	}
	if inst.script.Charge != nil {
		c := *inst.script.Charge
		charge = &c
	}
	inst.requests[reqID] = recordedCall{
		key:      key,
		charge:   charge,
		chargeIn: chargeIn,
	}
	return reqID, charge, chargeIn, nil
}

func writeScriptedError(w http.ResponseWriter, se *ScriptedError) {
	if se.RetryAfter != "" {
		w.Header().Set("Retry-After", se.RetryAfter)
	}
	status := se.Status
	if status == 0 {
		status = http.StatusInternalServerError
	}
	typ := se.Type
	if typ == "" {
		typ = errorTypeFor(status)
	}
	msg := se.Message
	if msg == "" {
		if se.Code != "" {
			msg = se.Code
		} else {
			msg = http.StatusText(status)
		}
	}
	writeOpenAIError(w, status, se.Code, typ, se.Param, msg)
}

func (f *Fake) handleChat(w http.ResponseWriter, r *http.Request, name string) {
	reqID, charge, chargeIn, se := f.prepareInference(name, r)
	if se != nil {
		writeScriptedError(w, se)
		return
	}

	var req struct {
		Model          string `json:"model"`
		Stream         bool   `json:"stream"`
		ResponseFormat *struct {
			Type string `json:"type"`
		} `json:"response_format"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Model == "" {
		req.Model = "m1"
	}
	content := DefaultChatContent
	if req.ResponseFormat != nil && (req.ResponseFormat.Type == "json_schema" || req.ResponseFormat.Type == "json_object") {
		content = `{"answer":"` + DefaultChatContent + `"}`
	}

	var inlineCharge *int64
	if charge != nil && chargeIn == ChargeInline {
		inlineCharge = charge
	}

	w.Header().Set("x-request-id", reqID)
	if req.Stream {
		streamChat(w, r, req.Model, content, inlineCharge)
		return
	}

	if inlineCharge != nil {
		w.Header().Set("x-si-buyer-cost-micro", strconv.FormatInt(*inlineCharge, 10))
	}

	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	type choice struct {
		Index        int     `json:"index"`
		Message      message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	}
	type chatUsage struct {
		PromptTokens     int    `json:"prompt_tokens"`
		CompletionTokens int    `json:"completion_tokens"`
		TotalTokens      int    `json:"total_tokens"`
		BuyerCostMicro   *int64 `json:"buyer_cost_micro,omitempty"`
	}
	writeJSON(w, http.StatusOK, struct {
		ID      string    `json:"id"`
		Object  string    `json:"object"`
		Created int64     `json:"created"`
		Model   string    `json:"model"`
		Choices []choice  `json:"choices"`
		Usage   chatUsage `json:"usage"`
	}{
		ID:      defaultChatID,
		Object:  "chat.completion",
		Created: defaultCreated,
		Model:   req.Model,
		Choices: []choice{{Message: message{Role: "assistant", Content: content}, FinishReason: "stop"}},
		Usage: chatUsage{
			PromptTokens:     defaultPromptTok,
			CompletionTokens: defaultOutputTok,
			TotalTokens:      defaultPromptTok + defaultOutputTok,
			BuyerCostMicro:   inlineCharge,
		},
	})
}

func streamChat(w http.ResponseWriter, r *http.Request, model, content string, inlineCharge *int64) {
	type delta struct {
		Role    string `json:"role,omitempty"`
		Content string `json:"content,omitempty"`
	}
	type choice struct {
		Index        int     `json:"index"`
		Delta        delta   `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	}
	type streamUsage struct {
		PromptTokens     int    `json:"prompt_tokens"`
		CompletionTokens int    `json:"completion_tokens"`
		TotalTokens      int    `json:"total_tokens"`
		BuyerCostMicro   *int64 `json:"buyer_cost_micro,omitempty"`
	}
	type chunk struct {
		ID      string       `json:"id"`
		Object  string       `json:"object"`
		Created int64        `json:"created"`
		Model   string       `json:"model"`
		Choices []choice     `json:"choices"`
		Usage   *streamUsage `json:"usage,omitempty"`
	}
	mk := func(choices []choice, u *streamUsage) string {
		b, err := json.Marshal(chunk{
			ID: defaultChatID, Object: "chat.completion.chunk", Created: defaultCreated,
			Model: model, Choices: choices, Usage: u,
		})
		if err != nil {
			panic(err)
		}
		return string(b)
	}
	stop := "stop"
	events := []string{mk([]choice{{Delta: delta{Role: "assistant"}}}, nil)}
	for _, part := range splitRunes(content, 3) {
		events = append(events, mk([]choice{{Delta: delta{Content: part}}}, nil))
	}
	u := streamUsage{
		PromptTokens:     defaultPromptTok,
		CompletionTokens: defaultOutputTok,
		TotalTokens:      defaultPromptTok + defaultOutputTok,
		BuyerCostMicro:   inlineCharge,
	}
	events = append(events,
		mk([]choice{{FinishReason: &stop}}, nil),
		mk([]choice{}, &u),
	)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	for _, e := range append(events, "[DONE]") {
		if r.Context().Err() != nil {
			return
		}
		if _, err := io.WriteString(w, "data: "+e+"\n\n"); err != nil {
			return
		}
		_ = rc.Flush()
	}
}

func (f *Fake) handleResponses(w http.ResponseWriter, r *http.Request, name string) {
	reqID, charge, chargeIn, se := f.prepareInference(name, r)
	if se != nil {
		writeScriptedError(w, se)
		return
	}

	var req struct {
		Model string `json:"model"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Model == "" {
		req.Model = "m1"
	}

	var inlineCharge *int64
	if charge != nil && chargeIn == ChargeInline {
		inlineCharge = charge
	}

	w.Header().Set("x-request-id", reqID)
	if inlineCharge != nil {
		w.Header().Set("x-si-buyer-cost-micro", strconv.FormatInt(*inlineCharge, 10))
	}

	type part struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Annotations []any  `json:"annotations"`
	}
	type item struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Status  string `json:"status"`
		Role    string `json:"role"`
		Content []part `json:"content"`
	}
	type respUsage struct {
		InputTokens    int    `json:"input_tokens"`
		OutputTokens   int    `json:"output_tokens"`
		TotalTokens    int    `json:"total_tokens"`
		BuyerCostMicro *int64 `json:"buyer_cost_micro,omitempty"`
	}
	writeJSON(w, http.StatusOK, struct {
		ID        string    `json:"id"`
		Object    string    `json:"object"`
		CreatedAt int64     `json:"created_at"`
		Status    string    `json:"status"`
		Model     string    `json:"model"`
		Output    []item    `json:"output"`
		Usage     respUsage `json:"usage"`
	}{
		ID: defaultRespID, Object: "response", CreatedAt: defaultCreated, Status: "completed", Model: req.Model,
		Output: []item{{
			ID: "msg_surplus_fake", Type: "message", Status: "completed", Role: "assistant",
			Content: []part{{Type: "output_text", Text: DefaultChatContent, Annotations: []any{}}},
		}},
		Usage: respUsage{
			InputTokens:    defaultPromptTok,
			OutputTokens:   defaultOutputTok,
			TotalTokens:    defaultPromptTok + defaultOutputTok,
			BuyerCostMicro: inlineCharge,
		},
	})
}

func (f *Fake) handleEmbeddings(w http.ResponseWriter, r *http.Request, name string) {
	reqID, charge, chargeIn, se := f.prepareInference(name, r)
	if se != nil {
		writeScriptedError(w, se)
		return
	}

	var req struct {
		Model          string          `json:"model"`
		Input          json.RawMessage `json:"input"`
		Dimensions     int             `json:"dimensions"`
		EncodingFormat string          `json:"encoding_format"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	n, err := inputCount(req.Input)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "input", "fake: "+err.Error())
		return
	}
	dims := req.Dimensions
	if dims <= 0 {
		dims = defaultDims
	}

	var inlineCharge *int64
	if charge != nil && chargeIn == ChargeInline {
		inlineCharge = charge
	}

	w.Header().Set("x-request-id", reqID)
	if inlineCharge != nil {
		w.Header().Set("x-si-buyer-cost-micro", strconv.FormatInt(*inlineCharge, 10))
	}

	type item struct {
		Object    string `json:"object"`
		Index     int    `json:"index"`
		Embedding any    `json:"embedding"`
	}
	type embUsage struct {
		PromptTokens   int    `json:"prompt_tokens"`
		TotalTokens    int    `json:"total_tokens"`
		BuyerCostMicro *int64 `json:"buyer_cost_micro,omitempty"`
	}
	data := make([]item, n)
	for i := range data {
		vec := make([]float32, dims)
		for j := range vec {
			vec[j] = float32(i+1) + float32(j+1)/8
		}
		var emb any = vec
		if req.EncodingFormat == "base64" {
			buf := make([]byte, 4*len(vec))
			for j, v := range vec {
				binary.LittleEndian.PutUint32(buf[4*j:], math.Float32bits(v))
			}
			emb = base64.StdEncoding.EncodeToString(buf)
		}
		data[i] = item{Object: "embedding", Index: i, Embedding: emb}
	}
	writeJSON(w, http.StatusOK, struct {
		Object string   `json:"object"`
		Data   []item   `json:"data"`
		Model  string   `json:"model"`
		Usage  embUsage `json:"usage"`
	}{
		Object: "list",
		Data:   data,
		Model:  req.Model,
		Usage: embUsage{
			PromptTokens:   n,
			TotalTokens:    n,
			BuyerCostMicro: inlineCharge,
		},
	})
}

func inputCount(raw json.RawMessage) (int, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return 1, nil
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return 0, fmt.Errorf("input must be a string or an array")
	}
	if len(arr) == 0 {
		return 0, fmt.Errorf("input must not be empty")
	}
	var n float64
	if json.Unmarshal(arr[0], &n) == nil {
		return 1, nil
	}
	return len(arr), nil
}

func splitRunes(s string, n int) []string {
	var starts []int
	for i := range s {
		starts = append(starts, i)
	}
	total := len(starts)
	if total == 0 {
		return nil
	}
	n = min(n, total)
	out := make([]string, 0, n)
	for k := range n {
		from, to := starts[k*total/n], len(s)
		if k < n-1 {
			to = starts[(k+1)*total/n]
		}
		out = append(out, s[from:to])
	}
	return out
}

func bearerToken(r *http.Request) (string, bool) {
	key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(key), true
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "", "fake: decode body: "+err.Error())
		return false
	}
	return true
}

func errorTypeFor(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusPaymentRequired:
		return "insufficient_quota"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	}
	if status >= http.StatusInternalServerError {
		return "server_error"
	}
	return "api_error"
}

func writeOpenAIError(w http.ResponseWriter, status int, code, typ, param, msg string) {
	type errBody struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code,omitempty"`
		Param   string `json:"param,omitempty"`
	}
	writeJSON(w, status, struct {
		Error errBody `json:"error"`
	}{
		Error: errBody{
			Message: msg,
			Type:    typ,
			Code:    code,
			Param:   param,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

const defaultMarketsJSON = `{"markets":[{"model":"m1","best_input_per_1m":2100000,"best_output_per_1m":10500000,"best_cache_read_per_1m":210000,"best_cache_write_per_1m":2625000,"best_discount_pct":30,"direct_input_per_1m":3000000,"direct_output_per_1m":15000000,"healthy_seller_count":3,"best_live_discount_pct":30,"discount_trend":{"current_discount_pct":30,"previous_discount_pct":25,"direction":"deepening"},"providers":[{"provider":"seller-a","trusted":true,"best_input_per_1m":2100000,"best_output_per_1m":10500000,"best_cache_read_per_1m":210000,"best_cache_write_per_1m":2625000,"best_discount_pct":30,"healthy_seller_count":3}]},{"model":"m2","best_input_per_1m":1000000,"best_output_per_1m":5000000,"best_discount_pct":50,"direct_input_per_1m":2000000,"direct_output_per_1m":10000000,"healthy_seller_count":2,"best_live_discount_pct":50,"discount_trend":{"current_discount_pct":50,"previous_discount_pct":50,"direction":"stable"},"providers":[{"provider":"seller-b","trusted":true,"best_input_per_1m":1000000,"best_output_per_1m":5000000,"best_discount_pct":50,"healthy_seller_count":2}]},{"model":"model-dear","best_input_per_1m":4000000,"best_output_per_1m":16000000,"best_discount_pct":20,"direct_input_per_1m":5000000,"direct_output_per_1m":20000000,"healthy_seller_count":2,"best_live_discount_pct":20,"discount_trend":{"current_discount_pct":20,"previous_discount_pct":20,"direction":"stable"},"providers":[{"provider":"seller-c","trusted":true,"best_input_per_1m":4000000,"best_output_per_1m":16000000,"best_discount_pct":20,"healthy_seller_count":2}]},{"model":"model-cheap","best_input_per_1m":500000,"best_output_per_1m":2000000,"best_discount_pct":50,"direct_input_per_1m":1000000,"direct_output_per_1m":4000000,"healthy_seller_count":4,"best_live_discount_pct":50,"discount_trend":{"current_discount_pct":50,"previous_discount_pct":45,"direction":"deepening"},"providers":[{"provider":"seller-d","trusted":true,"best_input_per_1m":500000,"best_output_per_1m":2000000,"best_discount_pct":50,"healthy_seller_count":4}]}]}`

const defaultModelsJSON = `{"object":"list","data":[{"id":"m1","name":"Model One","context_length":128000,"pricing":{"prompt":"0.000003","completion":"0.000015","input_cache_read":"0.0000003","input_cache_write":"0.00000375"}},{"id":"m2","name":"Model Two","context_length":128000,"pricing":{"prompt":"0.000002","completion":"0.00001"}},{"id":"model-dear","name":"Model Dear","context_length":128000,"pricing":{"prompt":"0.000005","completion":"0.00002"}},{"id":"model-cheap","name":"Model Cheap","context_length":128000,"pricing":{"prompt":"0.000001","completion":"0.000004"}}]}`
