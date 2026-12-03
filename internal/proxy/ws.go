package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/store"
)

const (
	// wsCreateEvent is the client event that starts a response; the engine routes on its "model"
	// (handlers/wsresponses.go).
	wsCreateEvent = "response.create"
	// maxWSMessage is the largest WebSocket message remora relays in either direction.
	maxWSMessage = MaxBodyBytes
	// wsDialTimeout bounds the handshake with the front door.
	wsDialTimeout = 30 * time.Second
	// maxCloseReason is the longest close reason a close frame can carry.
	maxCloseReason = 123
)

// wsHandshakeHeaders are request headers that belong to the client's own handshake (or name its origin) and are
// never copied to the front door's handshake.
var wsHandshakeHeaders = []string{
	"Connection", "Upgrade", "Host", "Origin", "Content-Length", "Transfer-Encoding", "Te", "Trailer", "Keep-Alive",
	"Proxy-Connection", "Proxy-Authorization", "Sec-Websocket-Key", "Sec-Websocket-Version",
	"Sec-Websocket-Extensions", "Sec-Websocket-Protocol", "Sec-Websocket-Accept",
}

func isWebSocketUpgrade(r *http.Request) bool {
	return headerHasToken(r.Header, "Connection", "upgrade") && headerHasToken(r.Header, "Upgrade", "websocket")
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// serveResponsesWS relays the Responses WebSocket: it dials the front door's /v1/responses with the key's virtual
// key, accepts the client's socket and relays frames both ways. Each client response.create event is checked
// against the key's allowlist on its own model, because the model arrives per message, not per request. A session
// always uses a spreading alias's default (declared-order) rule: headers are fixed at the handshake, before any
// model is known, so no X-Remora-First is sent.
func (p *Proxy) serveResponsesWS(w http.ResponseWriter, r *http.Request, key store.ClientKey) {
	if key.VKValue == "" {
		errKeyNotReady.write(w, shapeOpenAI)
		return
	}
	ctx := r.Context()

	h := r.Header.Clone()
	for _, name := range wsHandshakeHeaders {
		h.Del(name)
	}
	setUpstreamHeaders(h, key.VKValue)
	u := *p.upstream
	u.Path = strings.TrimSuffix(u.Path, "/") + "/v1/responses"
	u.RawPath = ""
	u.RawQuery = r.URL.RawQuery
	u.Fragment = ""

	dialCtx, cancelDial := context.WithTimeout(ctx, wsDialTimeout)
	up, resp, err := websocket.Dial(dialCtx, u.String(), &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: p.transport},
		HTTPHeader: h,
	})
	cancelDial()
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		p.log.WarnContext(ctx, "proxy: dial upstream websocket", slog.Any("err", err))
		errUpstream.write(w, shapeOpenAI)
		return
	}
	defer func() { _ = up.CloseNow() }()
	up.SetReadLimit(maxWSMessage)
	p.runWSHooks(w, r, resp)

	client, err := websocket.Accept(w, r, nil)
	if err != nil {
		// Accept has answered the client already.
		p.log.DebugContext(ctx, "proxy: accept client websocket", slog.Any("err", err))
		_ = up.Close(websocket.StatusGoingAway, "")
		return
	}
	defer func() { _ = client.CloseNow() }()
	client.SetReadLimit(maxWSMessage)

	var probes *wsProbes
	if p.Cooler != nil {
		probes = &wsProbes{}
	}
	finishProbe := func(target alias.Target, outcome wsOutcome, status int) {
		var cerr error
		switch outcome {
		case wsOutcomeSuccess:
			cerr = p.Cooler.CompleteProbe(ctx, target, http.StatusOK, 0)
		case wsOutcomeFail:
			cerr = p.Cooler.FailProbe(ctx, target, status, 0)
		case wsOutcomeInconclusive:
			cerr = p.Cooler.CompleteProbe(context.WithoutCancel(ctx), target, 0, 0)
		}
		if cerr != nil && ctx.Err() == nil {
			p.log.WarnContext(ctx, "proxy: finish cooling probe", "err", cerr)
		}
	}
	upstreamDisconnect := false
	defer func() {
		if probes == nil {
			return
		}
		for _, target := range probes.drain() {
			if upstreamDisconnect && ctx.Err() == nil {
				finishProbe(target, wsOutcomeFail, http.StatusBadGateway)
			} else {
				finishProbe(target, wsOutcomeInconclusive, 0)
			}
		}
	}()

	relayCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type end struct {
		fromClient bool
		clientSide bool
		err        error
	}
	ends := make(chan end, 2)
	go func() {
		clientSide, rerr := relayClientFrames(relayCtx, client, up, p.wsModelCheck(relayCtx, presentedKey(r)), probes, func(target alias.Target) {
			finishProbe(target, wsOutcomeInconclusive, 0)
		})
		ends <- end{fromClient: true, clientSide: clientSide, err: rerr}
	}()
	go func() {
		clientSide, rerr := relayServerFrames(relayCtx, up, client, probes, finishProbe)
		ends <- end{fromClient: false, clientSide: clientSide, err: rerr}
	}()

	first := <-ends
	upstreamDisconnect = !first.clientSide
	code, reason := closeFor(first.err)
	if first.fromClient {
		_ = up.Close(code, reason)
	} else {
		_ = client.Close(code, closeReason(reason))
	}
	cancel()
	<-ends
	if first.err != nil && websocket.CloseStatus(first.err) == -1 && !errors.Is(first.err, context.Canceled) {
		p.log.DebugContext(ctx, "proxy: websocket relay ended", slog.Bool("client", first.fromClient),
			slog.Any("err", first.err))
	}
}

// runWSHooks runs the response hooks on the front door's handshake answer, cleaned of engine and handshake
// headers, and copies the headers they leave into the client's handshake answer.
func (p *Proxy) runWSHooks(w http.ResponseWriter, r *http.Request, upResp *http.Response) {
	p.hooksMu.RLock()
	hooks := p.hooks
	p.hooksMu.RUnlock()
	if len(hooks) == 0 || upResp == nil {
		return
	}
	resp := &http.Response{
		Status: upResp.Status, StatusCode: upResp.StatusCode, Proto: upResp.Proto,
		ProtoMajor: upResp.ProtoMajor, ProtoMinor: upResp.ProtoMinor,
		Header: upResp.Header.Clone(), Body: http.NoBody, Request: r,
	}
	cleanResponseHeaders(resp.Header)
	for _, name := range wsHandshakeHeaders {
		resp.Header.Del(name)
	}
	for _, hook := range hooks {
		hook(r, nil, resp)
	}
	for name, vals := range resp.Header {
		w.Header()[name] = vals
	}
}

// wsCheckResult is the rewritten model and optional reserved half-open probe for one response.create frame.
type wsCheckResult struct {
	outModel string
	probe    alias.Target
}

type wsOutcome int

const (
	wsOutcomeNone wsOutcome = iota
	wsOutcomeSuccess
	wsOutcomeFail
	wsOutcomeInconclusive
)

// wsProbes tracks in-flight response.create turns in FIFO order so each terminal server event completes or fails the
// corresponding half-open probe and session close drains any unfinished probe slots.
type wsProbes struct {
	mu      sync.Mutex
	pending []alias.Target
}

func (w *wsProbes) push(target alias.Target) {
	w.mu.Lock()
	w.pending = append(w.pending, target)
	w.mu.Unlock()
}

func (w *wsProbes) pop() (alias.Target, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return alias.Target{}, false
	}
	t := w.pending[0]
	w.pending = w.pending[1:]
	return t, true
}

func (w *wsProbes) hasAny() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.pending) > 0
}

func (w *wsProbes) drain() []alias.Target {
	w.mu.Lock()
	pending := w.pending
	w.pending = nil
	w.mu.Unlock()
	var out []alias.Target
	for _, t := range pending {
		if t != (alias.Target{}) {
			out = append(out, t)
		}
	}
	return out
}

// relayClientFrames copies the client's messages to the front door until either side fails, answering a denied
// message itself instead of forwarding it. clientSide is true when the client connection failed or closed.
func relayClientFrames(
	ctx context.Context,
	client, up *websocket.Conn,
	check func(model string) (wsCheckResult, *apiError),
	probes *wsProbes,
	releaseProbe func(alias.Target),
) (clientSide bool, err error) {
	for {
		typ, data, err := client.Read(ctx)
		if err != nil {
			return true, err
		}
		data, probe, isCreate, e := checkClientFrame(data, check)
		if e != nil {
			if probe != (alias.Target{}) && releaseProbe != nil {
				releaseProbe(probe)
			}
			if err := client.Write(ctx, websocket.MessageText, e.wsEvent()); err != nil {
				return true, err
			}
			continue
		}
		if isCreate && probes != nil {
			probes.push(probe)
		}
		if err := up.Write(ctx, typ, data); err != nil {
			return false, err
		}
	}
}

// relayServerFrames copies the front door's messages to the client, tracking active cooling probes on terminal
// events and mapping/scrubbing error events. clientSide is true when writing to the client failed.
func relayServerFrames(
	ctx context.Context,
	up, client *websocket.Conn,
	probes *wsProbes,
	finishProbe func(alias.Target, wsOutcome, int),
) (clientSide bool, err error) {
	for {
		typ, data, err := up.Read(ctx)
		if err != nil {
			return false, err
		}
		if typ == websocket.MessageText {
			if probes != nil && probes.hasAny() {
				if outcome, status := wsServerOutcome(data); outcome != wsOutcomeNone {
					if target, ok := probes.pop(); ok && target != (alias.Target{}) && finishProbe != nil {
						finishProbe(target, outcome, status)
					}
				}
			}
			data = rewriteServerFrame(data)
		}
		if err := client.Write(ctx, typ, data); err != nil {
			return true, err
		}
	}
}

// wsServerOutcome classifies a text frame from the front door for probe bookkeeping before error rewriting strips
// status codes from native envelopes.
func wsServerOutcome(data []byte) (wsOutcome, int) {
	if _, ok := findNativeError(data); ok {
		return wsOutcomeFail, wsProbeErrorStatus(data)
	}
	var head struct {
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return wsOutcomeNone, 0
	}
	switch head.Type {
	case "response.completed", "response.done":
		return wsOutcomeSuccess, http.StatusOK
	case "response.failed", "error", "response.error":
		return wsOutcomeFail, wsProbeErrorStatus(data)
	case "response.incomplete":
		return wsOutcomeInconclusive, 0
	}
	if len(head.Error) > 0 && string(bytes.TrimSpace(head.Error)) != "null" {
		return wsOutcomeFail, wsProbeErrorStatus(data)
	}
	return wsOutcomeNone, 0
}

func wsProbeErrorStatus(data []byte) int {
	var ev struct {
		Status     int             `json:"status"`
		StatusCode int             `json:"status_code"`
		Error      json.RawMessage `json:"error"`
	}
	_ = json.Unmarshal(data, &ev)
	for _, status := range []int{ev.Status, ev.StatusCode} {
		if status >= 400 && status < 600 {
			return status
		}
	}
	if len(ev.Error) > 0 {
		var inner struct {
			Status     int `json:"status"`
			StatusCode int `json:"status_code"`
		}
		if json.Unmarshal(ev.Error, &inner) == nil {
			for _, status := range []int{inner.Status, inner.StatusCode} {
				if status >= 400 && status < 600 {
					return status
				}
			}
		}
	}
	return http.StatusBadGateway
}

// checkClientFrame returns nil when data may reach the front door, or the error to answer instead. A message
// passes unchecked only when it is a JSON object with exactly one "type" key, spelled exactly, naming another
// event; anything that could be read as a response.create (the engine's decoder matches keys case-insensitively)
// is checked like an HTTP request body: one "model", no "fallbacks", and the model allowed for the key. A frame for
// an alias goes on with alias.EngineModel in its "model" (or the probed member when probing a tripped breaker).
func checkClientFrame(data []byte, check func(model string) (wsCheckResult, *apiError)) ([]byte, alias.Target, bool, *apiError) {
	if !mayBeCreate(data) {
		return data, alias.Target{}, false, nil
	}
	model, sp, err := scanBody(data)
	switch {
	case errors.Is(err, ErrClientFallbacks):
		return nil, alias.Target{}, true, &errClientFallbacks
	case err != nil:
		return nil, alias.Target{}, true, &errModelRequired
	}
	res, e := check(model)
	if e != nil {
		return data, res.probe, true, e
	}
	if res.outModel == "" || res.outModel == model {
		return data, res.probe, true, nil
	}
	out, err := withModel(data, sp, "application/json", res.outModel)
	if err != nil {
		return nil, res.probe, true, &errModelRequired
	}
	return out, res.probe, true, nil
}

// wsModelCheck checks the model of one response.create frame against the client key as it is now, not as it was
// at the handshake: a key disabled, deleted or narrowed while the socket is open applies to its next frame.
// When circuit breakers are open, it also runs half-open probe admission matching forward.
func (p *Proxy) wsModelCheck(ctx context.Context, value string) func(model string) (wsCheckResult, *apiError) {
	return func(model string) (wsCheckResult, *apiError) {
		key, err := p.store.ClientKeyByValue(ctx, value)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return wsCheckResult{}, &errInvalidKey
		case err != nil:
			p.log.ErrorContext(ctx, "proxy: look up client key", slog.Any("err", err))
			return wsCheckResult{}, &errInternal
		case !key.Enabled:
			return wsCheckResult{}, &errInvalidKey
		case strings.HasPrefix(model, bifrost.SonioxProvider+"/") || !Allowed(key.Allow, model):
			e := errModelNotAllowed(model)
			return wsCheckResult{}, &e
		}
		isAlias, e := p.checkAliasKind(ctx, model, alias.KindChat, "/v1/responses")
		if e != nil {
			return wsCheckResult{}, e
		}
		var probe alias.Target
		if p.Cooler != nil && p.Cooler.HasBreakers() {
			var chain []alias.Target
			if isAlias {
				all, err := p.store.Aliases(ctx)
				if err != nil {
					p.log.ErrorContext(ctx, "proxy: load alias chain", "err", err)
					return wsCheckResult{}, &errInternal
				}
				// If the current alias cannot compile, the last valid engine configuration may still be serving it.
				chain, _ = alias.Compile(all, model, p.MaxAliasDepth)
			} else if provider, name, ok := strings.Cut(model, "/"); ok && provider != "" && name != "" {
				chain = []alias.Target{{Provider: provider, Model: name}}
			}
			if len(chain) != 0 {
				var denied *apiError
				probe, denied = p.admit(chain)
				if denied != nil {
					return wsCheckResult{}, denied
				}
			}
		}
		outModel := model
		if isAlias {
			outModel = alias.EngineModel(model)
			if probe != (alias.Target{}) {
				outModel = probe.Provider + "/" + probe.Model
			}
		}
		if name, ok := strings.CutPrefix(outModel, bifrost.SonioxPublicName+"/"); ok {
			outModel = bifrost.SonioxProvider + "/" + name
		}
		return wsCheckResult{outModel: outModel, probe: probe}, nil
	}
}

// mayBeCreate reports whether the engine could read data as a response.create event.
func mayBeCreate(data []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return true
	}
	var (
		typ   string
		count int
	)
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return true
		}
		k, ok := tok.(string)
		if !ok {
			return true
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return true
		}
		if strings.EqualFold(k, "type") {
			count++
			if k != "type" || json.Unmarshal(v, &typ) != nil {
				return true
			}
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return true
	}
	return count != 1 || strings.EqualFold(strings.TrimSpace(typ), wsCreateEvent)
}

// rewriteServerFrame maps the front door's native error envelope to an OpenAI error event and scrubs any other
// error event. Other messages are returned unchanged.
func rewriteServerFrame(data []byte) []byte {
	if n, ok := findNativeError(data); ok {
		out, err := encodeJSON(wsErrorEvent{Type: "error", Error: n.openAI()})
		if err == nil {
			return scrub(out)
		}
	}
	if isErrorEvent(data) {
		return scrub(data)
	}
	return data
}

// wsErrorEvent is the Responses WebSocket error event.
type wsErrorEvent struct {
	Type   string          `json:"type"`
	Status int             `json:"status,omitempty"`
	Error  openAIErrorBody `json:"error"`
}

// wsEvent renders e as a Responses WebSocket error event.
func (e apiError) wsEvent() []byte {
	return marshal(wsErrorEvent{Type: "error", Status: e.status, Error: openAIErrorBody{
		Message: e.message, Type: jsonString(e.typ), Code: jsonString(e.code), Param: json.RawMessage("null"),
	}})
}

// closeFor is the close code and reason to pass on to the other side when one side's relay ends with err.
func closeFor(err error) (websocket.StatusCode, string) {
	var ce websocket.CloseError
	if !errors.As(err, &ce) {
		return websocket.StatusGoingAway, ""
	}
	switch ce.Code {
	case websocket.StatusNoStatusRcvd:
		return websocket.StatusNormalClosure, ce.Reason
	case websocket.StatusAbnormalClosure, websocket.StatusTLSHandshake:
		return websocket.StatusGoingAway, ""
	}
	return ce.Code, ce.Reason
}

// closeReason scrubs a close reason from the front door and fits it in a close frame.
func closeReason(reason string) string {
	reason = scrubString(reason)
	if len(reason) > maxCloseReason {
		reason = strings.ToValidUTF8(reason[:maxCloseReason], "")
	}
	return reason
}
