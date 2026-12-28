package proxy

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/cooling"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/engine/cliproxyapi"
	"github.com/47vigen/remora/internal/store"
)

// Request headers remora sets for the front door.
const (
	headerVirtualKey  = "X-Bf-Vk"                       // the front door's virtual key (core/utils.go)
	headerExtraParams = "X-Bf-Passthrough-Extra-Params" // forward unknown JSON params instead of dropping them
)

// upstreamIdleConns is how many loopback connections to the front door stay open, so a burst of streams reuses them
// instead of dialing.
const upstreamIdleConns = 1024

// Leave the front door time to emit its error after the default 600s API-key provider deadline.
const upstreamHeaderTimeout = 610 * time.Second

// defaultChainHeaderTimeout caps waiting for response headers on multi-member chains and subscription targets.
const defaultChainHeaderTimeout = 300 * time.Second

// defaultStreamEarlyHeaders is how long a streaming request waits for upstream headers before remora sends early
// 200 text/event-stream headers and keep-alive comments so reverse proxies do not time out.
const defaultStreamEarlyHeaders = 60 * time.Second

// defaultStreamKeepAliveInterval is how often keep-alive comments are sent while waiting after early headers.
const defaultStreamKeepAliveInterval = 15 * time.Second

// ResponseHook sees every proxied response in ModifyResponse, after remora's own x-remora-* headers are set and
// before the first byte is written, so it may rewrite those headers. r is the client's request; reqBody is the
// exact body ExtractModel held (nil on the WebSocket route). Plan 03 uses it for served-by names of internal
// providers; x-remora-dropped-params is set after every hook has run, from the served-by they leave.
type ResponseHook func(r *http.Request, reqBody []byte, resp *http.Response)

// Proxy serves remora's /v1 surface: it authenticates the remora key, checks the model against the key's
// allowlist, swaps in the key's front-door virtual key and streams the front door's answer back unbuffered,
// rewriting only headers and error envelopes so no engine detail reaches a client.
type Proxy struct {
	upstream  *url.URL
	store     *store.Store
	log       *slog.Logger
	transport *http.Transport
	rp        *httputil.ReverseProxy
	uncapped  *httputil.ReverseProxy
	chainMu   sync.Mutex
	chainRP   *httputil.ReverseProxy
	chainCap  time.Duration

	hooksMu sync.RWMutex
	hooks   []ResponseHook

	// Ready, when set, reports whether the front door holds the store's state; until it does, /v1 answers 503
	// instead of meeting missing or stale providers, rules or keys. serve sets it to the reconciler's Synced.
	Ready func() bool
	// Picker, when set, picks the first member of a spreading alias's request (X-Remora-First).
	Picker *Picker
	// Cooler, when set, admits half-open probes. MaxAliasDepth matches the reconciler.
	Cooler        *cooling.Cooler
	MaxAliasDepth int
	// ChainHeaderTimeout caps waiting for response headers on non-transcription multi-member chains and
	// subscription targets. Zero or negative disables the cap.
	ChainHeaderTimeout time.Duration
	// StreamEarlyHeaders is how long a streaming request waits for upstream headers before sending early
	// 200 text/event-stream headers and SSE keep-alive comments. Zero or negative disables early headers.
	StreamEarlyHeaders      time.Duration
	streamKeepAliveInterval time.Duration // defaults to defaultStreamKeepAliveInterval when <= 0
	// LookupAttempt, when set, resolves which chain member the front door was attempting for reqID when a
	// multi-member chain hits ChainHeaderTimeout.
	LookupAttempt func(ctx context.Context, reqID string) (alias.Target, bool)
	// Charges, when set, receives Surplus charge metadata and body-completion events for served responses.
	Charges ChargeSink
	// Redact, when set, masks stored secrets in client-facing error bodies and SSE error events.
	Redact func(string) string
}

// New returns a Proxy in front of the front door at upstream (its inference routes), reading keys and aliases from
// st. Mount it at /v1/. The /v1 server must not set a WriteTimeout: streams and transcriptions run long.
func New(upstream *url.URL, st *store.Store, log *slog.Logger) *Proxy {
	p := &Proxy{
		upstream:                upstream,
		store:                   st,
		log:                     log,
		ChainHeaderTimeout:      defaultChainHeaderTimeout,
		StreamEarlyHeaders:      defaultStreamEarlyHeaders,
		streamKeepAliveInterval: defaultStreamKeepAliveInterval,
		transport: &http.Transport{
			Proxy:                 nil, // loopback only; never an environment proxy
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns:          upstreamIdleConns,
			MaxIdleConnsPerHost:   upstreamIdleConns,
			IdleConnTimeout:       90 * time.Second,
			ExpectContinueTimeout: time.Second,
			DisableCompression:    true, // bodies pass byte for byte; the client's Accept-Encoding is not forwarded
			ResponseHeaderTimeout: upstreamHeaderTimeout,
		},
	}
	p.rp = &httputil.ReverseProxy{
		Rewrite:        p.rewrite,
		Transport:      p.transport,
		FlushInterval:  -1,
		ModifyResponse: p.modifyResponse,
		ErrorHandler:   p.errorHandler,
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	// The front door owns the deadlines when a single API-key attempt cannot bound the request.
	transport := p.transport.Clone()
	transport.ResponseHeaderTimeout = 0
	uncapped := *p.rp
	uncapped.Transport = transport
	p.uncapped = &uncapped
	return p
}

// chainProxy returns a dedicated ReverseProxy whose transport enforces ChainHeaderTimeout, falling back to
// uncapped when the cap is disabled.
func (p *Proxy) chainProxy() *httputil.ReverseProxy {
	d := p.ChainHeaderTimeout
	if d <= 0 {
		return p.uncapped
	}
	p.chainMu.Lock()
	defer p.chainMu.Unlock()
	if p.chainRP != nil && p.chainCap == d {
		return p.chainRP
	}
	tr := p.transport.Clone()
	tr.ResponseHeaderTimeout = d
	rp := *p.rp
	rp.Transport = tr
	p.chainRP = &rp
	p.chainCap = d
	return p.chainRP
}

// OnResponse adds a hook that runs on every proxied response, in the order added.
func (p *Proxy) OnResponse(h ResponseHook) {
	p.hooksMu.Lock()
	defer p.hooksMu.Unlock()
	p.hooks = append(p.hooks, h)
}

type routeKind int

const (
	routeForward routeKind = iota // proxied to the front door
	routeModels                   // served by remora from its aliases
)

// route is one /v1 endpoint.
type route struct {
	kind      routeKind
	upstream  string     // front-door path, for routeForward
	aliasKind alias.Kind // the only alias kind this endpoint serves, for routeForward
	streaming bool       // JSON streaming endpoint eligible for early SSE headers when stream: true
}

// routes maps "METHOD /path" to its route. GET /v1/responses with a WebSocket upgrade is served by
// serveResponsesWS.
var routes = map[string]route{
	"POST /v1/chat/completions":     {kind: routeForward, upstream: "/v1/chat/completions", aliasKind: alias.KindChat, streaming: true},
	"POST /v1/responses":            {kind: routeForward, upstream: "/v1/responses", aliasKind: alias.KindChat, streaming: true},
	"POST /v1/messages":             {kind: routeForward, upstream: "/anthropic/v1/messages", aliasKind: alias.KindChat, streaming: true},
	"POST /v1/embeddings":           {kind: routeForward, upstream: "/v1/embeddings", aliasKind: alias.KindEmbeddings},
	"POST /v1/audio/transcriptions": {kind: routeForward, upstream: "/v1/audio/transcriptions", aliasKind: alias.KindTranscription},
	"POST /v1/decisions":            {kind: routeForward, upstream: "/v1/decisions", aliasKind: alias.KindDecisions},
	"POST /v1/systemone":            {kind: routeForward, upstream: "/typesafe/v1/systemone", aliasKind: alias.KindDecisions},
	"GET /v1/models":                {kind: routeModels},
}

// shapeFor is the error shape of a remora path, whatever the method: the SDK that calls it reads that shape.
func shapeFor(path string) shape {
	switch path {
	case "/v1/messages":
		return shapeAnthropic
	case "/v1/systemone":
		return shapeTypeSafe
	default:
		return shapeOpenAI
	}
}

// reqInfo travels with a forwarded request from ServeHTTP to the ReverseProxy callbacks.
type reqInfo struct {
	in          *http.Request // the client's request
	upstream    string
	shape       shape
	model       string
	isAlias     bool
	first       string // X-Remora-First to send, "" for none
	affinity    string // conversation affinity key, computed once in forward and reused in rewrite
	affinitySet bool
	reqID       string // remora-owned x-request-id sent to the front door on HTTP routes
	vk          string
	body        []byte
	spans       bodySpans // where the parts of body the proxy reads sit; zero for multipart

	headerTimeout    cooling.Event // set only for a capped request with one attributable target
	chainCap         bool          // routed through chainRP with ChainHeaderTimeout
	chain            []alias.Target
	probe            alias.Target
	probeStatus      int
	probeRetry       time.Duration
	probeHasResponse bool
	probeStreamError int

	early *earlySSEWriter
}

type reqInfoKey struct{}

func infoFrom(ctx context.Context) *reqInfo {
	info, _ := ctx.Value(reqInfoKey{}).(*reqInfo)
	return info
}

// ServeHTTP serves one /v1 request.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sh := shapeFor(r.URL.Path)
	ws := r.Method == http.MethodGet && r.URL.Path == "/v1/responses" && isWebSocketUpgrade(r)
	rt, ok := routes[r.Method+" "+r.URL.Path]
	if !ok && !ws {
		errNotFound.write(w, sh)
		return
	}
	if p.Ready != nil && !p.Ready() {
		errNotReady.write(w, sh)
		return
	}
	if ws {
		if key, ok := p.authenticate(w, r, sh); ok {
			p.serveResponsesWS(w, r, key)
		}
		return
	}
	key, ok := p.authenticate(w, r, sh)
	if !ok {
		return
	}
	switch rt.kind {
	case routeForward:
		p.forward(w, r, rt, sh, key)
	case routeModels:
		p.serveModels(w, r, key)
	}
}

// authenticate finds the enabled client key the request presents (Authorization: Bearer, else x-api-key). On
// failure it writes the error and returns false.
func (p *Proxy) authenticate(w http.ResponseWriter, r *http.Request, sh shape) (store.ClientKey, bool) {
	value := presentedKey(r)
	if value == "" {
		errInvalidKey.write(w, sh)
		return store.ClientKey{}, false
	}
	key, err := p.store.ClientKeyByValue(r.Context(), value)
	switch {
	case errors.Is(err, store.ErrNotFound):
		errInvalidKey.write(w, sh)
		return store.ClientKey{}, false
	case err != nil:
		p.log.ErrorContext(r.Context(), "proxy: look up client key", slog.Any("err", err))
		errInternal.write(w, sh)
		return store.ClientKey{}, false
	case !key.Enabled:
		errInvalidKey.write(w, sh)
		return store.ClientKey{}, false
	}
	return key, true
}

// presentedKey is the client key value the request presents: Authorization: Bearer, else x-api-key.
func presentedKey(r *http.Request) string {
	if v := bearer(r.Header.Get("Authorization")); v != "" {
		return v
	}
	return strings.TrimSpace(r.Header.Get("X-Api-Key"))
}

func bearer(h string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(h), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// forward checks the request's model and hands it to the reverse proxy.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, rt route, sh shape, key store.ClientKey) {
	ctx := r.Context()
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(2 * time.Minute))
	model, raw, sp, err := extractModel(r)
	_ = controller.SetReadDeadline(time.Time{})
	switch {
	case errors.Is(err, ErrBodyTooLarge):
		errTooLarge.write(w, sh)
		return
	case errors.Is(err, ErrClientFallbacks):
		errClientFallbacks.write(w, sh)
		return
	case errors.Is(err, ErrNoModel):
		errModelRequired.write(w, sh)
		return
	case err != nil:
		// The client went away or sent a broken body.
		p.log.DebugContext(ctx, "proxy: read request body", slog.Any("err", err))
		errModelRequired.write(w, sh)
		return
	}
	if strings.HasPrefix(model, bifrost.SonioxProvider+"/") || !Allowed(key.Allow, model) {
		errModelNotAllowed(model).write(w, sh)
		return
	}
	if key.VKValue == "" {
		errKeyNotReady.write(w, sh)
		return
	}

	info := &reqInfo{in: r, upstream: rt.upstream, shape: sh, model: model, vk: key.VKValue, body: raw, spans: sp}
	isAlias, e := p.checkAliasKind(ctx, model, rt.aliasKind, r.URL.Path)
	if e != nil {
		e.write(w, sh)
		return
	}
	info.isAlias = isAlias
	transcription := rt.aliasKind == alias.KindTranscription
	breakers := p.Cooler != nil && p.Cooler.HasBreakers()
	var chain []alias.Target
	var limit int // the alias's attempt timeout, seconds
	if isAlias && (!transcription || breakers) {
		all, err := p.store.Aliases(ctx)
		if err != nil {
			p.log.ErrorContext(ctx, "proxy: load alias chain", "err", err)
			errInternal.write(w, sh)
			return
		}
		// If the current alias cannot compile, the last valid engine configuration may still be serving it.
		chain, _ = alias.Compile(all, model, p.MaxAliasDepth)
		limit = all[model].AttemptTimeoutSeconds
	} else if !isAlias {
		if provider, name, ok := strings.Cut(model, "/"); ok && provider != "" && name != "" {
			chain = []alias.Target{{Provider: provider, Model: name}}
		}
	}
	if breakers && len(chain) != 0 {
		probe, denied := p.admit(chain)
		if denied != nil {
			denied.write(w, sh)
			return
		}
		info.probe = probe
	}
	probe := info.probe
	if probe != (alias.Target{}) {
		defer func() {
			status := info.probeStatus
			complete := p.Cooler.CompleteProbe
			if info.probeStreamError != 0 {
				status, complete = info.probeStreamError, p.Cooler.FailProbe
			} else if status == 0 && info.probeHasResponse && ctx.Err() == nil {
				// A body-copy error can unwind the handler without calling ErrorHandler.
				status = http.StatusBadGateway
			}
			if err := complete(ctx, probe, status, info.probeRetry); err != nil && ctx.Err() == nil {
				p.log.WarnContext(ctx, "proxy: finish cooling probe", "err", err)
			}
		}()
	}
	info.affinity = affinityKey(r.Header, key.VKValue, sp.promptCacheKeyIn(raw), affinitySource(raw, sp))
	info.affinitySet = true
	body := raw
	outModel := model
	if isAlias {
		outModel = alias.EngineModel(model)
		if probe != (alias.Target{}) {
			// shortcut: a probe has no fallback; add a probe-only rule if failed probes must fall back.
			outModel = probe.Provider + "/" + probe.Model
			chain = []alias.Target{probe}
		} else if slow, ok := p.retrySlow(chain, limit); ok {
			info.first = slow.Provider + "/" + slow.Model
		} else if p.Picker != nil {
			info.first = p.Picker.Pick(model, info.affinity)
		}
	}
	if name, ok := strings.CutPrefix(outModel, bifrost.SonioxPublicName+"/"); ok {
		outModel = bifrost.SonioxProvider + "/" + name
	}
	if outModel != model {
		if body, err = withModel(raw, sp, r.Header.Get("Content-Type"), outModel); err != nil {
			errModelRequired.write(w, sh)
			return
		}
	}

	out := r.WithContext(context.WithValue(ctx, reqInfoKey{}, info))
	out.Body = &dropReader{b: body}
	out.ContentLength = int64(len(body))
	out.TransferEncoding = nil
	if rt.streaming && sp.stream && p.StreamEarlyHeaders > 0 {
		var aliasHeader string
		if info.isAlias {
			aliasHeader = scrubString(info.model)
		}
		early := newEarlySSEWriter(ctx, w, aliasHeader, p.StreamEarlyHeaders, p.streamKeepAliveInterval)
		defer early.handoff()
		info.early = early
		w = early
	}
	// Transcriptions stay uncapped: speech jobs run up to 30m.
	if transcription {
		p.uncapped.ServeHTTP(w, out)
		return
	}
	// Multi-member chains and subscription targets use ChainHeaderTimeout (or uncapped when <= 0).
	if len(chain) != 1 || cliproxyapi.IsSubscription(chain[0].Provider) {
		if p.ChainHeaderTimeout <= 0 {
			p.uncapped.ServeHTTP(w, out)
			return
		}
		info.chainCap = true
		info.chain = chain
		if p.Cooler != nil && len(chain) == 1 {
			info.headerTimeout = cooling.Event{
				At:           time.Now(),
				Target:       chain[0],
				StatusCode:   http.StatusGatewayTimeout,
				Subscription: cliproxyapi.IsSubscription(chain[0].Provider),
			}
		}
		p.chainProxy().ServeHTTP(w, out)
		return
	}
	if p.Cooler != nil {
		info.headerTimeout = cooling.Event{At: time.Now(), Target: chain[0], StatusCode: http.StatusGatewayTimeout}
	}
	p.rp.ServeHTTP(w, out)
}

// retrySlow names the slow member this request should try first, if one is due. Its rule has the alias's deadline and
// falls back to the live members, so the client is served either way.
func (p *Proxy) retrySlow(chain []alias.Target, limit int) (alias.Target, bool) {
	if limit == 0 || p.Cooler == nil {
		return alias.Target{}, false
	}
	return p.Cooler.RetrySlow(chain, limit)
}

func (p *Proxy) admit(chain []alias.Target) (alias.Target, *apiError) {
	if probe, ok := p.Cooler.Admit(chain); ok {
		return probe, nil
	}
	e := apiError{
		status: http.StatusServiceUnavailable, typ: typeAPI, code: "upstream_unavailable",
		message: "The inference service is unavailable; try again shortly.", retryAfterSec: 5,
	}
	return alias.Target{}, &e
}

// dropReader serves b once and lets go of it at EOF or Close, so a long stream does not keep its request body alive.
// The transport may Close it from another goroutine while a Read runs, hence the lock.
type dropReader struct {
	mu sync.Mutex
	b  []byte
}

func (d *dropReader) Read(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.b) == 0 {
		d.b = nil
		return 0, io.EOF
	}
	n := copy(p, d.b)
	if d.b = d.b[n:]; len(d.b) == 0 {
		d.b = nil
	}
	return n, nil
}

func (d *dropReader) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.b = nil
	return nil
}

// checkAliasKind reports whether model names an alias, and refuses an alias of another kind than the endpoint
// serves. It fails closed: when the aliases cannot be read, the request is refused rather than sent unchecked.
func (p *Proxy) checkAliasKind(ctx context.Context, model string, kind alias.Kind, path string) (bool, *apiError) {
	a, ok, err := p.store.Alias(ctx, model)
	if err != nil {
		p.log.ErrorContext(ctx, "proxy: load aliases", slog.Any("err", err))
		return false, &errInternal
	}
	if !ok {
		return false, nil
	}
	if a.Kind != kind {
		e := errAliasKind(model, a.Kind, path)
		return true, &e
	}
	return true, nil
}

// rewrite points the outbound request at the front door and replaces every client credential and engine control
// header with remora's own.
func (p *Proxy) rewrite(pr *httputil.ProxyRequest) {
	info := infoFrom(pr.In.Context())
	u := *p.upstream
	u.Path = strings.TrimSuffix(u.Path, "/") + info.upstream
	u.RawPath = ""
	u.RawQuery = pr.In.URL.RawQuery
	u.Fragment = ""
	pr.Out.URL = &u
	pr.Out.Host = u.Host

	setUpstreamHeaders(pr.Out.Header, info.vk)
	info.reqID = rand.Text()
	pr.Out.Header.Set(headerRequestID, info.reqID)
	if info.first != "" {
		pr.Out.Header.Set(alias.FirstHeader, info.first)
	}
	pr.Out.Header.Set(headerForwardSession, opencodeSession(pr.In.Header, info.body, info.spans))
	k := info.affinity
	if !info.affinitySet {
		k = affinityKey(pr.In.Header, info.vk, info.spans.promptCacheKeyIn(info.body), affinitySource(info.body, info.spans))
	}
	if k != "" {
		pr.Out.Header.Set(headerForwardAffinity, k)
	}
}

// setUpstreamHeaders replaces every client credential and engine control header in h with remora's own. No client
// may set X-Remora-First (it selects a front-door rule) or X-Request-Id (remora owns the engine log row id).
func setUpstreamHeaders(h http.Header, vk string) {
	for name := range h {
		switch l := strings.ToLower(name); {
		// Expect: the body is already read, so the front door must not be asked to confirm it.
		case l == "authorization", l == "x-api-key", l == "cookie", l == "accept-encoding", l == "expect", l == "x-remora-first", l == "x-request-id",
			strings.HasPrefix(l, "x-bf-"), strings.Contains(l, "bifrost"):
			delete(h, name)
		}
	}
	h.Set(headerVirtualKey, vk)
	h.Set(headerExtraParams, "true")
}

// modifyResponse rewrites the front door's answer: engine headers out, remora headers in, error bodies mapped and
// scrubbed, SSE error events rewritten as they pass. The body itself is never buffered on success.
func (p *Proxy) modifyResponse(resp *http.Response) (err error) {
	info := infoFrom(resp.Request.Context())
	var earlyCommitted bool
	if info.early != nil {
		earlyCommitted = info.early.handoff()
	}
	var probe *probeBody
	if info.probe != (alias.Target{}) && resp.StatusCode != http.StatusSwitchingProtocols {
		info.probeHasResponse = true
		probe = &probeBody{info: info, status: resp.StatusCode, retry: cooling.RetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	charge := p.captureCharge(resp, info)
	if charge != nil {
		defer func() {
			if err != nil {
				charge.finish()
			}
		}()
	}
	setRemoraHeaders(resp.Header, info)
	switch {
	case earlyCommitted && (resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices):
		if rerr := rewriteEarlySSEErrorBody(resp, info.shape, p.Redact); rerr != nil {
			return rerr
		}
	case isEventStream(resp.Header):
		stream := newSSEScrubber(resp.Body, info.shape)
		stream.redact = p.Redact
		if probe != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			stream.probeError = &info.probeStreamError
		}
		resp.Body = stream
		resp.Header.Del("Content-Length")
		resp.ContentLength = -1
	case resp.StatusCode >= http.StatusBadRequest:
		if rerr := rewriteErrorBody(resp, info.shape, p.Redact); rerr != nil {
			return rerr
		}
	case isJSON(resp.Header):
		if serr := stripJSONBody(resp); serr != nil {
			return serr
		}
	}
	p.hooksMu.RLock()
	hooks := p.hooks
	p.hooksMu.RUnlock()
	for _, h := range hooks {
		h(info.in, info.body, resp)
	}
	setDroppedParams(resp.Header, info)
	if p.Picker != nil {
		p.Picker.Started(resp.Header.Get(headerServedBy))
	}
	// Nothing reads the request body past this point; a stream may run for minutes.
	info.body, info.spans = nil, bodySpans{}
	if charge != nil {
		if resp.Body == nil || resp.Body == http.NoBody {
			charge.finish()
		} else {
			charge.ReadCloser = resp.Body
			resp.Body = charge
		}
	}
	if probe != nil {
		probe.ReadCloser = resp.Body
		resp.Body = probe
	}
	return nil
}

type probeBody struct {
	io.ReadCloser
	info   *reqInfo
	status int
	retry  time.Duration
	eof    bool
}

func (b *probeBody) Read(p []byte) (int, error) {
	n, err := 0, io.EOF
	if !b.eof {
		n, err = b.ReadCloser.Read(p)
	}
	if err == io.EOF {
		if n > 0 {
			// Wait until the proxy has written these last bytes before crediting the probe.
			b.eof = true
			return n, nil
		}
		b.info.probeStatus, b.info.probeRetry = b.status, b.retry
	} else if err != nil && b.info.in.Context().Err() == nil {
		b.info.probeStatus = http.StatusBadGateway
	}
	return n, err
}

// errorHandler answers when the front door cannot be reached or its answer cannot be read. The cause, which names
// the engine's address, is logged and never sent.
func (p *Proxy) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	sh := shapeOpenAI
	// net/http does not export its response-header timeout sentinel. Other timeouts aren't this cap.
	isHeaderTimeout := errors.Is(err, context.DeadlineExceeded) &&
		err.Error() == "net/http: timeout awaiting response headers"
	var chainTimedOut bool
	var earlyCommitted bool
	if info := infoFrom(r.Context()); info != nil {
		if info.early != nil {
			earlyCommitted = info.early.handoff()
		}
		sh = info.shape
		ctx := r.Context()
		if ctx.Err() == nil {
			chainTimedOut = info.chainCap && isHeaderTimeout
			if e := info.headerTimeout; e.StatusCode != 0 && isHeaderTimeout {
				if info.probe != (alias.Target{}) {
					info.probeStatus = e.StatusCode
				} else if oerr := p.Cooler.Observe(ctx, e); oerr != nil && ctx.Err() == nil {
					p.log.WarnContext(ctx, "proxy: observe header timeout", "err", oerr)
				}
			} else if chainTimedOut && len(info.chain) > 1 && p.Cooler != nil {
				if p.LookupAttempt != nil && info.reqID != "" {
					if target, ok := p.LookupAttempt(ctx, info.reqID); ok && slices.Contains(info.chain, target) {
						e := cooling.Event{
							At:           time.Now(),
							Target:       target,
							StatusCode:   http.StatusGatewayTimeout,
							Subscription: cliproxyapi.IsSubscription(target.Provider),
						}
						if oerr := p.Cooler.Observe(ctx, e); oerr != nil && ctx.Err() == nil {
							p.log.WarnContext(ctx, "proxy: observe chain header timeout", "err", oerr)
						}
					} else {
						p.log.WarnContext(ctx, "proxy: chain header timeout target unknown; skipping cooling", "req_id", info.reqID)
					}
				} else {
					p.log.WarnContext(ctx, "proxy: chain header timeout target unknown; skipping cooling", "req_id", info.reqID)
				}
			} else if info.probe != (alias.Target{}) {
				var timeout net.Error
				if !errors.Is(err, context.Canceled) && (!errors.As(err, &timeout) || !timeout.Timeout()) {
					info.probeStatus = http.StatusBadGateway
				}
			}
		}
		info.body, info.spans = nil, bodySpans{}
	}
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		p.log.DebugContext(r.Context(), "proxy: client went away", slog.Any("err", err))
	} else {
		p.log.WarnContext(r.Context(), "proxy: upstream request failed", slog.Any("err", err))
	}
	apiErr := errUpstream
	if chainTimedOut {
		apiErr = errUpstreamTimeout
	}
	if earlyCommitted {
		if r.Context().Err() == nil {
			_, _ = w.Write(apiErr.sseEvent(sh)) //nolint:gosec // remora-encoded JSON SSE error event
			_ = http.NewResponseController(w).Flush()
		}
		return
	}
	apiErr.write(w, sh)
}
