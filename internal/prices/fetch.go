package prices

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/47vigen/remora/internal/store"
)

const (
	// maxCatalogBytes caps the downloaded catalogue body at 32 MiB.
	maxCatalogBytes = 32 << 20
	fetchTimeout    = 60 * time.Second
)

// Fetch downloads and parses the price catalogue from rawURL with a 60 s timeout and a 32 MiB body cap,
// refusing empty results.
func Fetch(ctx context.Context, client *http.Client, rawURL string) ([]store.CatalogEntry, error) {
	if client == nil {
		client = http.DefaultClient
	}
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(fctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("prices: request %q: %w", rawURL, err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req) //nolint:gosec // G704: URL comes from trusted operator config (REMORA_PRICES_URL).
	if err != nil {
		return nil, fmt.Errorf("prices: fetch %q: %w", rawURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("prices: fetch %q: status %d", rawURL, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if err != nil {
		return nil, fmt.Errorf("prices: read body: %w", err)
	}
	if len(body) > maxCatalogBytes {
		return nil, fmt.Errorf("prices: catalog body exceeds %d bytes", maxCatalogBytes)
	}

	entries, err := Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("prices: catalog has no priced models")
	}
	return entries, nil
}
