package supervise

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestBifrostEngineLogRetentionDays(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.LogRetentionDays = 21

	if _, err := BifrostEngine(cfg, testCreds); err != nil {
		t.Fatalf("BifrostEngine: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "bifrost", "config.json")) //nolint:gosec // G304: path under t.TempDir().
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Client struct {
			LogRetentionDays int `json:"log_retention_days"`
		} `json:"client"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode config.json: %v", err)
	}
	if doc.Client.LogRetentionDays != 21 {
		t.Errorf("client.log_retention_days = %d, want 21", doc.Client.LogRetentionDays)
	}
}
