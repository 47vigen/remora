package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/api/gen"
	"github.com/47vigen/remora/internal/config"
	"github.com/47vigen/remora/internal/cost"
	"github.com/47vigen/remora/internal/store"
)

// populate gives the fakes a provider, two aliases and a client key.
func (e *testEnv) populate(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.providers.Create(ctx, Provider{
		Name: "up-a", Kind: "openai-compatible", BaseURL: "http://upstream.test/a",
		Keys: []ProviderKey{{Name: "main", Value: "sk-upstream-secret"}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []alias.Alias{
		{Name: "inner", Kind: alias.KindChat, Members: []alias.Member{{Ref: "up-a/m1"}}},
		{Name: "fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "inner"}, {Ref: "up-a/m2"}}},
	} {
		if _, err := e.aliases.Put(ctx, a, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := e.keys.Create(ctx, "full", []string{"*"}, "sk-client-secret-value", true); err != nil {
		t.Fatal(err)
	}
}

func configBody(t *testing.T, doc string, secrets map[string]string, prune *bool) string {
	t.Helper()
	req := gen.ConfigRequest{Document: doc, Prune: prune}
	if secrets != nil {
		req.Secrets = &secrets
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func decodeChanges(t *testing.T, body []byte) []gen.Change {
	t.Helper()
	var cs gen.ConfigChanges
	if err := json.Unmarshal(body, &cs); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return cs.Changes
}

func TestConfigEndpoints(t *testing.T) {
	env := newTestEnv(t)
	env.populate(t)

	// Export: the YAML document as an attachment, without secrets.
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, env.srv.URL+"/api/config/export", http.NoBody)
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/yaml" ||
		resp.Header.Get("Content-Disposition") != "attachment; filename=remora.yaml" {
		t.Fatalf("export = %d %v\n%s", resp.StatusCode, resp.Header, exported)
	}
	doc := string(exported)
	if strings.Contains(doc, "sk-upstream-secret") || strings.Contains(doc, "sk-client-secret-value") {
		t.Errorf("export shows a secret:\n%s", doc)
	}
	if _, err := config.Parse([]byte(doc)); err != nil {
		t.Fatalf("exported document does not parse: %v\n%s", err, doc)
	}

	// Plan of the export: no changes.
	code, body := env.do(t, env.client, http.MethodPost, "/api/config/plan", configBody(t, doc, nil, nil))
	if code != http.StatusOK || len(decodeChanges(t, body)) != 0 {
		t.Fatalf("plan(export) = %d %s", code, body)
	}

	// Invalid documents: 400 naming the problem's path.
	for _, bad := range []struct{ doc, want string }{
		{"providers: [\n", "remora.yaml"},
		{"version: 2\n", "version"},
		{"aliases:\n  - {name: v, kind: video, members: [up-a/m1]}\n", "aliases[0].kind"},
	} {
		for _, path := range []string{"/api/config/plan", "/api/config/apply"} {
			code, body := env.do(t, env.client, http.MethodPost, path, configBody(t, bad.doc, nil, nil))
			if code != http.StatusBadRequest || errCode(t, body) != "invalid_request" || !strings.Contains(string(body), bad.want) {
				t.Errorf("%s %q = %d %s, want 400 invalid_request mentioning %q", path, bad.doc, code, body, bad.want)
			}
		}
	}

	// Plan, then apply, an added alias; plan changes nothing.
	added := strings.Replace(doc, "aliases:\n", "aliases:\n  - name: x\n    kind: chat\n    members: [fast]\n", 1)
	code, body = env.do(t, env.client, http.MethodPost, "/api/config/plan", configBody(t, added, nil, nil))
	want := []gen.Change{{Op: gen.Create, Kind: gen.ChangeKindAlias, Name: "x", Fields: []string{}}}
	if code != http.StatusOK || !reflect.DeepEqual(decodeChanges(t, body), want) {
		t.Fatalf("plan = %d %s", code, body)
	}
	if _, err := env.aliases.Get(context.Background(), "x"); err == nil {
		t.Fatal("plan created the alias")
	}
	code, body = env.do(t, env.client, http.MethodPost, "/api/config/apply", configBody(t, added, nil, nil))
	if code != http.StatusOK || !reflect.DeepEqual(decodeChanges(t, body), want) {
		t.Fatalf("apply = %d %s", code, body)
	}
	if _, err := env.aliases.Get(context.Background(), "x"); err != nil {
		t.Fatalf("apply did not create the alias: %v", err)
	}

	// prune defaults to true; false keeps what the document leaves out.
	off := false
	code, body = env.do(t, env.client, http.MethodPost, "/api/config/plan", configBody(t, "version: 1\n", nil, &off))
	if code != http.StatusOK || len(decodeChanges(t, body)) != 0 {
		t.Errorf("plan(empty, prune false) = %d %s", code, body)
	}
	code, body = env.do(t, env.client, http.MethodPost, "/api/config/plan", configBody(t, "version: 1\n", nil, nil))
	if code != http.StatusOK || len(decodeChanges(t, body)) != 5 { // key full, aliases x, fast, inner, provider up-a
		t.Errorf("plan(empty) = %d %s", code, body)
	}

	// A new provider whose secret is not sent: 400 naming the variable.
	newProvider := "providers:\n  - {name: new, kind: soniox, keys: [{name: main, value: env:NEW_KEY}]}\n"
	code, body = env.do(t, env.client, http.MethodPost, "/api/config/plan", configBody(t, newProvider, nil, &off))
	if code != http.StatusBadRequest || !strings.Contains(string(body), "env:NEW_KEY") {
		t.Errorf("unset secret = %d %s", code, body)
	}

	// A client key created without a value: its generated value is answered once.
	code, body = env.do(t, env.client, http.MethodPost, "/api/config/apply", configBody(t, "keys:\n  - {name: gen, allow: ['*']}\n", nil, &off))
	cs := decodeChanges(t, body)
	if code != http.StatusOK || len(cs) != 1 || cs[0].Value == nil || !strings.HasPrefix(*cs[0].Value, "sk-") {
		t.Errorf("apply new key = %d %s", code, body)
	}
}

func TestApplyConfigReportsFailedChange(t *testing.T) {
	env := newTestEnv(t)
	env.aliases.putErr = fmt.Errorf("alias: %w: nowhere", alias.ErrUnknownMember)
	doc := "providers:\n  - {name: p, kind: soniox, keys: [{name: main, value: env:P_KEY}]}\n" +
		"aliases:\n  - {name: a, kind: chat, members: [p/m]}\n"
	code, body := env.do(t, env.client, http.MethodPost, "/api/config/apply", configBody(t, doc, map[string]string{"P_KEY": "sk-p"}, nil))
	if code != http.StatusBadRequest || !strings.Contains(string(body), "create alias a") || !strings.Contains(string(body), "Nothing was changed.") {
		t.Errorf("apply = %d %s; want 400 naming the failed change", code, body)
	}
	var e gen.Error
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatal(err)
	}
	if e.Error.Applied != nil {
		t.Errorf("applied = %+v; want none", e.Error.Applied)
	}
}

// pendingOperations are the operations plan 05 has not implemented yet. Remove each one as its task lands.
var pendingOperations = map[string]bool{}

// TestNoUnimplementedLeft calls every operation of the generated interface over HTTP, with path parameters set and
// an empty JSON object as the body, and expects an answer other than 501.
func TestNoUnimplementedLeft(t *testing.T) {
	env := newTestEnv(t)
	env.populate(t)
	spec := loadSpec(t)
	type route struct{ method, path string }
	routes := map[string]route{}
	for path, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			routes[strings.ToUpper(op.OperationID[:1])+op.OperationID[1:]] = route{method, path}
		}
	}

	iface := reflect.TypeFor[gen.StrictServerInterface]()
	var last *route // logout ends the session, so it goes last
	for i := range iface.NumMethod() {
		name := iface.Method(i).Name
		r, ok := routes[name]
		if !ok {
			t.Errorf("%s: no operation in the contract", name)
			continue
		}
		if pendingOperations[name] {
			continue
		}
		if name == "Logout" {
			last = &r
			continue
		}
		if code := callRoute(t, env, r.method, r.path); code == http.StatusNotImplemented {
			t.Errorf("%s (%s %s) answers 501", name, r.method, r.path)
		}
	}
	if last == nil {
		t.Fatal("no Logout operation")
	}
	if code := callRoute(t, env, last.method, last.path); code == http.StatusNotImplemented {
		t.Errorf("Logout answers 501")
	}
}

func callRoute(t *testing.T, env *testEnv, method, path string) int {
	t.Helper()
	for _, p := range []string{"{name}", "{id}", "{state}", "{key}"} {
		path = strings.ReplaceAll(path, p, "x")
	}
	body := ""
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
		body = "{}"
	}
	code, _ := env.do(t, env.client, method, path, body)
	return code
}

func planHash(t *testing.T, body []byte) string {
	t.Helper()
	var cs gen.ConfigChanges
	if err := json.Unmarshal(body, &cs); err != nil || cs.PlanHash == nil {
		t.Fatalf("no plan_hash in %s (%v)", body, err)
	}
	return *cs.PlanHash
}

func hashedBody(t *testing.T, doc, hash string) string {
	t.Helper()
	off := false
	b, err := json.Marshal(gen.ConfigRequest{Document: doc, Prune: &off, PlanHash: &hash})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const fastDoc = "aliases:\n  - {name: fast, kind: chat, members: [up-a/m3]}\n"

func TestPlanConfigReturnsPlanHash(t *testing.T) {
	env := newTestEnv(t)
	env.populate(t)
	off := false
	var hashes []string
	for range 2 {
		code, body := env.do(t, env.client, http.MethodPost, "/api/config/plan", configBody(t, fastDoc, nil, &off))
		if code != http.StatusOK {
			t.Fatalf("plan = %d %s", code, body)
		}
		hashes = append(hashes, planHash(t, body))
	}
	if len(hashes[0]) != 64 || hashes[0] != hashes[1] {
		t.Errorf("hashes %v, want one stable 64-char hash", hashes)
	}
}

func TestApplyConfigPlanHashMismatch(t *testing.T) {
	env := newTestEnv(t)
	env.populate(t)
	off := false
	_, body := env.do(t, env.client, http.MethodPost, "/api/config/plan", configBody(t, fastDoc, nil, &off))
	stale := planHash(t, body)
	if code, body := env.do(t, env.client, http.MethodPut, "/api/aliases/inner", `{"name":"inner","kind":"chat","members":["up-a/m9"]}`); code != http.StatusOK {
		t.Fatalf("edit inner = %d %s", code, body)
	}
	code, body := env.do(t, env.client, http.MethodPost, "/api/config/apply", hashedBody(t, fastDoc, stale))
	if code != http.StatusPreconditionFailed {
		t.Fatalf("apply = %d %s, want 412", code, body)
	}
	want := []gen.Change{{Op: gen.Update, Kind: gen.ChangeKindAlias, Name: "fast", Fields: []string{"members"}}}
	if got := decodeChanges(t, body); !reflect.DeepEqual(got, want) {
		t.Errorf("fresh changes = %+v, want %+v", got, want)
	}
	if h := planHash(t, body); h == stale || len(h) != 64 {
		t.Errorf("fresh hash %q, stale %q", h, stale)
	}
	if a, _ := env.aliases.Get(context.Background(), "fast"); len(a.Members) != 2 {
		t.Errorf("fast = %+v; want it unchanged", a)
	}
}

func TestApplyConfigPlanHashMatch(t *testing.T) {
	env := newTestEnv(t)
	env.populate(t)
	off := false
	_, body := env.do(t, env.client, http.MethodPost, "/api/config/plan", configBody(t, fastDoc, nil, &off))
	if code, body := env.do(t, env.client, http.MethodPost, "/api/config/apply", hashedBody(t, fastDoc, planHash(t, body))); code != http.StatusOK || len(decodeChanges(t, body)) != 1 {
		t.Fatalf("apply with the fresh hash = %d %s", code, body)
	}
	doc := "aliases:\n  - {name: fast, kind: chat, members: [up-a/m4]}\n"
	if code, body := env.do(t, env.client, http.MethodPost, "/api/config/apply", configBody(t, doc, nil, &off)); code != http.StatusOK || len(decodeChanges(t, body)) != 1 {
		t.Fatalf("apply without a hash = %d %s", code, body)
	}
}

func TestApplyConfigBillingRefreshesPricer(t *testing.T) {
	env := newTestEnv(t)
	env.populate(t)
	pricer := &spyPricer{
		Pricer: cost.New(cost.Deps{
			Providers: func(ctx context.Context) ([]store.Provider, error) {
				ps, err := env.providers.List(ctx)
				if err != nil {
					return nil, err
				}
				out := make([]store.Provider, 0, len(ps))
				for _, p := range ps {
					out = append(out, store.Provider{Name: p.Name, Kind: store.ProviderKind(p.Kind), Type: p.Type})
				}
				return out, nil
			},
			Billings:  env.server.d.Costs.Billings,
			Overrides: env.server.d.Costs.PriceOverrides,
		}),
	}
	if err := pricer.Pricer.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	env.server.d.Pricer = pricer

	off := false
	doc := "billing:\n  - {provider: codex, mode: subscription, monthly_fee_usd: 25}\nprice_as:\n  - {provider: up-a, model: m1, price_as: openai/gpt-x1}\n"
	before := pricer.refreshes
	code, body := env.do(t, env.client, http.MethodPost, "/api/config/apply", configBody(t, doc, nil, &off))
	if code != http.StatusOK {
		t.Fatalf("apply = %d %s", code, body)
	}
	if pricer.refreshes != before+1 {
		t.Errorf("Refresh calls = %d, want %d", pricer.refreshes, before+1)
	}
	mode, fee := pricer.Mode("codex")
	if mode != cost.ModeSubscription || fee == nil || *fee != 25 {
		t.Errorf("pricer.Mode(codex) = (%v, %v), want subscription/25", mode, fee)
	}
}
