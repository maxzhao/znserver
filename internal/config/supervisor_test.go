package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestSupervisorConfigEnvAndNotPersisted(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "server.json")
	t.Setenv("ZENNOTES_CONFIG_PATH", cfgPath)
	t.Setenv("ZENNOTES_AUTH_TOKEN", "auth")
	t.Setenv("ZENNOTES_SUPERVISOR_URL", " http://127.0.0.1:8787 ")
	t.Setenv("ZENNOTES_SUPERVISOR_TOKEN", " secret-sup-token ")

	cfg := Load()
	if cfg.SupervisorURL != "http://127.0.0.1:8787" {
		t.Fatalf("SupervisorURL = %q, want http://127.0.0.1:8787", cfg.SupervisorURL)
	}
	if cfg.SupervisorToken != "secret-sup-token" {
		t.Fatalf("SupervisorToken = %q, want secret-sup-token", cfg.SupervisorToken)
	}
	if err := SaveHost(cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if _, ok := saved["SupervisorToken"]; ok {
		t.Fatalf("SupervisorToken must not be persisted: %s", raw)
	}
	if _, ok := saved["SupervisorURL"]; ok {
		t.Fatalf("SupervisorURL must not be persisted: %s", raw)
	}
}

func TestSupervisorInstancePath(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	want := filepath.Join(runtimeDir, "maxa-supervisor", "instance.json")
	if got := SupervisorInstancePath(); got != want {
		t.Fatalf("SupervisorInstancePath() = %q, want %q", got, want)
	}

	t.Setenv("XDG_RUNTIME_DIR", "relative/path")
	if got := SupervisorInstancePath(); got != "" {
		t.Fatalf("relative XDG_RUNTIME_DIR returned %q, want empty", got)
	}

	t.Setenv("XDG_RUNTIME_DIR", "")
	if uid := os.Getuid(); uid >= 0 {
		wantFallback := filepath.Join("/run/user", strconv.Itoa(uid), "maxa-supervisor", "instance.json")
		if got := SupervisorInstancePath(); got != wantFallback {
			t.Fatalf("SupervisorInstancePath() fallback = %q, want %q", got, wantFallback)
		}
	}
}
