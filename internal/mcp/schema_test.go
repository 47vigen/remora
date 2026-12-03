package mcp

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

func TestAllToolsOutputMatchesOutputSchema(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /api/health", http.StatusOK, `{"status":"ok","engines":{"router":"ok","accounts":"ok"}}`)
	f.on("GET /api/system/version", http.StatusOK, `{"remora":"0.11.0","engines":[{"name":"router","version":"1.0.0"}]}`)
	f.on("GET /api/providers", http.StatusOK, `{"items":[{"name":"p1","kind":"openai-compatible","base_url":"https://example.invalid/v1","keys":[]}],"total":1}`)
	f.on("GET /api/aliases", http.StatusOK, `{"items":[{"name":"a1","strategy":"priority","members":[]}],"total":1}`)
	f.on("GET /api/keys", http.StatusOK, `{"items":[{"id":"k1","name":"default","enabled":true}],"total":1}`)
	f.on("GET /api/accounts", http.StatusOK, `{"items":[{"id":"acc1","provider":"codex","enabled":true,"priority":1,"status":"active","models":[],"quota":[]}],"total":1}`)
	f.on("GET /api/accounts/pool", http.StatusOK, `[{"provider":"codex","enabled":2,"out":[{"id":"acc2","label":"two","reason":"cooling"}]}]`)
	f.on("GET /api/cooling", http.StatusOK, `{"items":[],"total":0}`)
	f.on("GET /api/quota", http.StatusOK, `{"items":[{"provider":"codex","supported":true,"available":1,"cooling":1,"exhausted":0,"sign_in":0,"suspended":0,"next_reset":"2026-12-03T12:00:00Z","accounts":[{"account":{"id":"acc1","provider":"codex","enabled":true,"priority":1,"status":"active","models":[],"quota":[]}}]}],"balances":[{"provider":"surp","credit_usd":12.5,"checked_at":"2026-12-03T10:00:00Z","error":null}],"total":1}`)
	f.on("GET /api/stats", http.StatusOK, `{"summary":{"requests":5,"errors":0,"prompt_tokens":100,"completion_tokens":50,"total_tokens":150,"actual_cost_usd":1.25,"equivalent_cost_usd":3.5,"saving_usd":2.25,"fees_usd":0.5,"unpriced":{"actual":1,"equivalent":2}},"series":[],"groups":[]}`)
	f.on("GET /api/logs", http.StatusOK, `{"items":[],"total":0}`)
	f.on("POST /api/aliases/compile", http.StatusOK, `{"steps":[]}`)
	f.on("POST /api/providers/p1/test", http.StatusOK, `{"ok":true,"latency_ms":10}`)
	f.onType("GET /api/config/export", http.StatusOK, "text/yaml", "version: 1\n")
	f.on("POST /api/config/plan", http.StatusOK, `{"changes":[{"op":"create","kind":"provider","name":"p1","fields":["base_url"]}],"plan_hash":"abc123"}`)
	f.on("POST /api/config/apply", http.StatusOK, `{"changes":[{"op":"create","kind":"key","name":"k1","fields":["name"],"value":"rm_secret"}]}`)
	f.on("DELETE /api/providers/p1", http.StatusNoContent, ``)
	f.on("PATCH /api/accounts/acc1", http.StatusOK, `{"id":"acc1","provider":"codex","enabled":true,"priority":1,"status":"active","models":[],"quota":[]}`)

	calls := map[string]map[string]any{
		"remora_overview":      {},
		"remora_inspect":       {"kind": "providers"},
		"remora_logs":          {},
		"remora_stats":         {},
		"remora_alias_compile": {"name": "a1", "kind": "chat", "capabilities": []any{}, "members": []any{"p1/m1"}},
		"remora_provider_test": {"name": "p1"},
		"remora_config_export": {},
		"remora_config_plan":   {"document": "version: 1\n"},
		"remora_config_apply":  {"document": "version: 1\n", "plan_hash": "abc123"},
		"remora_delete":        {"kind": "provider", "id": "p1"},
		"remora_account":       {"op": "enable", "id": "acc1"},
	}

	cs := f.session(t)
	listed, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Tools) == 0 {
		t.Fatal("ListTools returned no tools")
	}

	seen := map[string]bool{}
	for _, tool := range listed.Tools {
		seen[tool.Name] = true
		args, ok := calls[tool.Name]
		if !ok {
			t.Errorf("tool %q has no test case in TestAllToolsOutputMatchesOutputSchema", tool.Name)
			continue
		}

		res, out := call(t, cs, tool.Name, args)
		if res.IsError {
			t.Errorf("%s returned error: %s", tool.Name, text(res))
			continue
		}
		if res.StructuredContent == nil {
			t.Errorf("%s returned nil StructuredContent", tool.Name)
			continue
		}
		if tool.OutputSchema == nil {
			continue
		}

		rawSchema, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatalf("%s: marshal OutputSchema: %v", tool.Name, err)
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(rawSchema, &schema); err != nil {
			t.Fatalf("%s: unmarshal OutputSchema: %v", tool.Name, err)
		}

		// 1. Wire schema must not reject additive properties on struct objects.
		assertNoFalseAdditionalProperties(t, tool.Name, &schema)

		// 2. Output must validate against the tool's declared OutputSchema.
		resolved, err := schema.Resolve(nil)
		if err != nil {
			t.Fatalf("%s: resolve OutputSchema: %v", tool.Name, err)
		}
		if err := resolved.Validate(out); err != nil {
			t.Errorf("%s: StructuredContent failed its OutputSchema: %v\noutput=%v\nschema=%s", tool.Name, err, out, rawSchema)
		}

		// 3. Every property present in StructuredContent must be declared in OutputSchema (strict check).
		strict := schema.CloneSchemas()
		disallowUndeclaredStructProperties(strict)
		strictResolved, err := strict.Resolve(nil)
		if err != nil {
			t.Fatalf("%s: resolve strict OutputSchema: %v", tool.Name, err)
		}
		if err := strictResolved.Validate(out); err != nil {
			t.Errorf("%s: StructuredContent has undeclared properties not in OutputSchema: %v\noutput=%v", tool.Name, err, out)
		}

		if tool.Name == "remora_overview" {
			if _, ok := schema.Properties["cost_24h"]; !ok {
				t.Errorf("remora_overview OutputSchema missing cost_24h property")
			}
			// Forward compatibility: an additive field must still validate against the declared wire schema.
			withExtra := map[string]any{}
			for k, v := range out {
				withExtra[k] = v
			}
			withExtra["future_field"] = map[string]any{"x": 1}
			if err := resolved.Validate(withExtra); err != nil {
				t.Errorf("remora_overview OutputSchema rejected additive field: %v", err)
			}
		}
	}

	for name := range calls {
		if !seen[name] {
			t.Errorf("test table has unknown tool %q not returned by ListTools", name)
		}
	}
}

func assertNoFalseAdditionalProperties(t *testing.T, path string, s *jsonschema.Schema) {
	t.Helper()
	if s == nil {
		return
	}
	if s.AdditionalProperties != nil {
		if isFalseSchema(s.AdditionalProperties) {
			t.Errorf("%s: schema sets additionalProperties: false, which breaks additive upgrades", path)
		} else {
			assertNoFalseAdditionalProperties(t, path+".*", s.AdditionalProperties)
		}
	}
	for k, p := range s.Properties {
		assertNoFalseAdditionalProperties(t, path+"."+k, p)
	}
	assertNoFalseAdditionalProperties(t, path+"[]", s.Items)
	for k, d := range s.Defs {
		assertNoFalseAdditionalProperties(t, path+"#"+k, d)
	}
	for _, sub := range s.AnyOf {
		assertNoFalseAdditionalProperties(t, path, sub)
	}
	for _, sub := range s.OneOf {
		assertNoFalseAdditionalProperties(t, path, sub)
	}
	for _, sub := range s.AllOf {
		assertNoFalseAdditionalProperties(t, path, sub)
	}
	assertNoFalseAdditionalProperties(t, path, s.Not)
}

func disallowUndeclaredStructProperties(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	if len(s.Properties) > 0 && s.AdditionalProperties == nil {
		s.AdditionalProperties = &jsonschema.Schema{Not: &jsonschema.Schema{}}
	} else if s.AdditionalProperties != nil {
		disallowUndeclaredStructProperties(s.AdditionalProperties)
	}
	for _, p := range s.Properties {
		disallowUndeclaredStructProperties(p)
	}
	disallowUndeclaredStructProperties(s.Items)
	for _, d := range s.Defs {
		disallowUndeclaredStructProperties(d)
	}
	for _, sub := range s.AnyOf {
		disallowUndeclaredStructProperties(sub)
	}
	for _, sub := range s.OneOf {
		disallowUndeclaredStructProperties(sub)
	}
	for _, sub := range s.AllOf {
		disallowUndeclaredStructProperties(sub)
	}
	disallowUndeclaredStructProperties(s.Not)
}
