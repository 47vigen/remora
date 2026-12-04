package proxy

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const (
	headerRequestID        = "X-Request-Id"
	headerSurplusCostMicro = "X-Si-Buyer-Cost-Micro"
)

// ChargeSink receives per-request charge metadata captured by the proxy for Surplus responses.
type ChargeSink interface {
	Wants(engineProvider string) bool
	Seen(reqID, engineProvider, model, upstreamID, keyID string, microUSD *int64)
	Ended(reqID, engineProvider, model string)
}

// captureCharge reads Surplus routing and cost headers before setRemoraHeaders removes engine headers.
// On non-Surplus responses (or when Charges is nil) it returns nil without allocating.
func (p *Proxy) captureCharge(resp *http.Response, info *reqInfo) *chargeBody {
	if p.Charges == nil || info == nil || info.reqID == "" {
		return nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil
	}
	engineProvider := resp.Header.Get(headerRoutingProvider)
	if engineProvider == "" || !p.Charges.Wants(engineProvider) {
		return nil
	}
	model := resp.Header.Get(headerRoutingModel)
	upstreamID := strings.TrimSpace(resp.Header.Get(headerRequestID))
	if upstreamID == info.reqID {
		upstreamID = ""
	}
	microUSD := parseMicroUSD(resp.Header.Get(headerSurplusCostMicro))
	if isEventStream(resp.Header) && upstreamID != "" && microUSD != nil && *microUSD == 0 {
		microUSD = nil
	}
	p.Charges.Seen(info.reqID, engineProvider, model, upstreamID, "", microUSD)
	return &chargeBody{
		sink:     p.Charges,
		reqID:    info.reqID,
		provider: engineProvider,
		model:    model,
	}
}

func parseMicroUSD(raw string) *int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw[0] < '0' || raw[0] > '9' {
		return nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return nil
	}
	return &v
}

// chargeBody wraps a Surplus response body and notifies sink.Ended once on EOF or Close.
type chargeBody struct {
	io.ReadCloser
	sink     ChargeSink
	reqID    string
	provider string
	model    string
	once     sync.Once
}

func (b *chargeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.finish()
	}
	return n, err
}

func (b *chargeBody) Close() error {
	err := b.ReadCloser.Close()
	b.finish()
	return err
}

func (b *chargeBody) finish() {
	b.once.Do(func() {
		b.sink.Ended(b.reqID, b.provider, b.model)
	})
}
