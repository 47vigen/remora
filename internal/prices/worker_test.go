package prices

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/store"
)

type memStore struct {
	mu        sync.Mutex
	entries   []store.CatalogEntry
	fetchedAt time.Time
	replaces  int
}

func (m *memStore) Catalog(_ context.Context) ([]store.CatalogEntry, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.CatalogEntry, len(m.entries))
	copy(out, m.entries)
	return out, m.fetchedAt, nil
}

func (m *memStore) ReplaceCatalog(_ context.Context, entries []store.CatalogEntry, fetchedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = make([]store.CatalogEntry, len(entries))
	copy(m.entries, entries)
	m.fetchedAt = fetchedAt
	m.replaces++
	return nil
}

func (m *memStore) replaceCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.replaces
}

func storedSample() []store.CatalogEntry {
	return []store.CatalogEntry{{
		Source:     "openai",
		Model:      "gpt-x1",
		Input:      2,
		Output:     8,
		CacheRead:  new(0.5),
		CacheWrite: new(2.5),
	}}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWorkerKeepsStoredCopyOnFailure(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	st := &memStore{
		entries:   storedSample(),
		fetchedAt: time.Now().UTC().Add(-48 * time.Hour),
	}
	var logs bytes.Buffer
	w := &Worker{
		URL:      srv.URL,
		Interval: 24 * time.Hour,
		Store:    st,
		Client:   srv.Client(),
		Log:      slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}

	if err := w.Load(t.Context()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if hits.Load() != 1 {
		t.Errorf("hits = %d, want 1", hits.Load())
	}
	if st.replaceCount() != 0 {
		t.Errorf("replaces = %d, want 0", st.replaceCount())
	}
	p, ok := w.Current().Lookup("openai", "gpt-x1")
	if !ok || p.Input != 2 || p.Output != 8 {
		t.Errorf("Current().Lookup = (%+v, %v), want stored copy", p, ok)
	}
	if !strings.Contains(logs.String(), `"level":"WARN"`) {
		t.Errorf("logs = %q, want WARN entry", logs.String())
	}
}

func TestWorkerSkipsFetchWhenFresh(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	st := &memStore{
		entries:   storedSample(),
		fetchedAt: time.Now().UTC().Add(-time.Hour),
	}
	w := &Worker{
		URL:      srv.URL,
		Interval: 24 * time.Hour,
		Store:    st,
		Client:   srv.Client(),
	}

	if err := w.Load(t.Context()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if hits.Load() != 0 {
		t.Errorf("hits = %d, want 0", hits.Load())
	}
	p, ok := w.Current().Lookup("openai", "gpt-x1")
	if !ok || p.Input != 2 {
		t.Errorf("Current().Lookup = (%+v, %v), want stored copy", p, ok)
	}
}

func TestWorkerRefusesEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	if _, err := Fetch(t.Context(), srv.Client(), srv.URL); err == nil {
		t.Fatal("Fetch({}): want error, got nil")
	}

	st := &memStore{
		entries:   storedSample(),
		fetchedAt: time.Now().UTC().Add(-48 * time.Hour),
	}
	w := &Worker{
		URL:      srv.URL,
		Interval: 24 * time.Hour,
		Store:    st,
		Client:   srv.Client(),
	}
	if err := w.Load(t.Context()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if st.replaceCount() != 0 {
		t.Errorf("replaces = %d, want 0", st.replaceCount())
	}
	p, ok := w.Current().Lookup("openai", "gpt-x1")
	if !ok || p.Input != 2 {
		t.Errorf("Current().Lookup = (%+v, %v), want stored copy", p, ok)
	}
}

func TestWorkerBodyCap(t *testing.T) {
	const overCap = 33 << 20
	prefix := `{"openai":{"id":"openai","models":{"gpt-x1":{"id":"gpt-x1","cost":{"input":99,"output":99},"note":"`
	suffix := `"}}}}`
	padLen := overCap - len(prefix) - len(suffix)
	payload := make([]byte, 0, overCap)
	payload = append(payload, prefix...)
	payload = append(payload, bytes.Repeat([]byte("a"), padLen)...)
	payload = append(payload, suffix...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	if _, err := Fetch(t.Context(), srv.Client(), srv.URL); err == nil {
		t.Fatal("Fetch(33 MiB): want error, got nil")
	}

	st := &memStore{
		entries:   storedSample(),
		fetchedAt: time.Now().UTC().Add(-48 * time.Hour),
	}
	w := &Worker{
		URL:      srv.URL,
		Interval: 24 * time.Hour,
		Store:    st,
		Client:   srv.Client(),
	}
	if err := w.Load(t.Context()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if st.replaceCount() != 0 {
		t.Errorf("replaces = %d, want 0", st.replaceCount())
	}
	p, ok := w.Current().Lookup("openai", "gpt-x1")
	if !ok || p.Input != 2 {
		t.Errorf("Current().Lookup = (%+v, %v), want stored copy at input 2", p, ok)
	}
}

func TestWorkerOff(t *testing.T) {
	client := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("worker dialed upstream when URL is empty")
			return nil, errors.New("unexpected dial")
		}),
	}
	st := &memStore{
		entries: storedSample(),
	}
	w := &Worker{
		URL:      "",
		Interval: 24 * time.Hour,
		Store:    st,
		Client:   client,
	}
	if err := w.Load(t.Context()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	p, ok := w.Current().Lookup("openai", "gpt-x1")
	if !ok || p.Input != 2 {
		t.Errorf("Current().Lookup = (%+v, %v), want stored copy", p, ok)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not exit")
	}
}

func TestWorkerRunRefreshesPeriodically(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"openai":{"id":"openai","models":{"gpt-x1":{"id":"gpt-x1","cost":{"input":2,"output":8}}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"openai":{"id":"openai","models":{"gpt-x1":{"id":"gpt-x1","cost":{"input":4,"output":12}}}}}`))
	}))
	defer srv.Close()

	st := &memStore{}
	w := &Worker{
		URL:      srv.URL,
		Interval: 10 * time.Millisecond,
		Store:    st,
		Client:   srv.Client(),
	}
	if err := w.Load(t.Context()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p, ok := w.Current().Lookup("openai", "gpt-x1"); !ok || p.Input != 2 {
		t.Fatalf("after Load: (%+v, %v), want input 2", p, ok)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if p, ok := w.Current().Lookup("openai", "gpt-x1"); ok && p.Input == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run never updated catalog")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop on context cancellation")
	}
}
