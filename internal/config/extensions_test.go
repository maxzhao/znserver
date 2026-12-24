package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExtensionsGlobalRootEnvironment(t *testing.T) {
	t.Setenv("ZENNOTES_CONFIG_PATH", filepath.Join(t.TempDir(), "server.json"))
	t.Setenv("ZENNOTES_AUTH_TOKEN", "")
	t.Setenv("ZENNOTES_AUTH_TOKEN_FILE", "")
	t.Setenv("ZENNOTES_EXTENSIONS_GLOBAL_ROOTS", "")
	for _, value := range []string{"", "/extensions"} {
		t.Setenv("ZENNOTES_EXTENSIONS_GLOBAL_ROOT", value)
		if got := Load().ExtensionsGlobalRoot; got != value {
			t.Fatalf("global root %q, want %q", got, value)
		}
	}
}

func TestExtensionsGlobalRootsAndGlobalVaultPath(t *testing.T) {
	t.Setenv("ZENNOTES_CONFIG_PATH", filepath.Join(t.TempDir(), "server.json"))
	t.Setenv("ZENNOTES_AUTH_TOKEN", "")
	t.Setenv("ZENNOTES_AUTH_TOKEN_FILE", "")
	userRoot := filepath.Join(t.TempDir(), "user-abilities")
	builtinRoot := filepath.Join(t.TempDir(), "builtin-abilities")
	globalVault := filepath.Join(t.TempDir(), "global-maxa")
	t.Setenv("ZENNOTES_EXTENSIONS_GLOBAL_ROOT", builtinRoot)
	t.Setenv("ZENNOTES_EXTENSIONS_GLOBAL_ROOTS", userRoot+string(os.PathListSeparator)+builtinRoot+string(os.PathListSeparator)+userRoot)
	t.Setenv("ZENNOTES_GLOBAL_VAULT_PATH", globalVault)

	cfg := Load()
	if cfg.GlobalVaultPath != globalVault {
		t.Fatalf("GlobalVaultPath = %q, want %q", cfg.GlobalVaultPath, globalVault)
	}
	roots := cfg.EffectiveExtensionsGlobalRoots()
	if len(roots) != 2 || roots[0] != userRoot || roots[1] != builtinRoot {
		t.Fatalf("EffectiveExtensionsGlobalRoots = %v, want [%q %q]", roots, userRoot, builtinRoot)
	}

	// Fallback to legacy single root when ZENNOTES_EXTENSIONS_GLOBAL_ROOTS is empty.
	t.Setenv("ZENNOTES_EXTENSIONS_GLOBAL_ROOTS", "")
	fallback := Load().EffectiveExtensionsGlobalRoots()
	if len(fallback) != 1 || fallback[0] != builtinRoot {
		t.Fatalf("fallback roots = %v, want [%q]", fallback, builtinRoot)
	}
}

func TestMultiProjectConfigOptIn(t *testing.T) {
	private := t.TempDir()
	t.Setenv("ZENNOTES_CONFIG_PATH", filepath.Join(private, "server.json"))
	t.Setenv("ZENNOTES_AUTH_TOKEN", "")
	t.Setenv("ZENNOTES_AUTH_TOKEN_FILE", "")
	t.Setenv("ZENNOTES_VAULT_PATH", "")
	t.Setenv("ZENNOTES_DEFAULT_VAULT_PATH", "")
	t.Setenv("ZENNOTES_MULTI_PROJECT", "1")
	t.Setenv("ZENNOTES_PROJECTS_FILE", filepath.Join(private, "projects.json"))
	cfg := Load()
	if !cfg.MultiProject || cfg.ProjectsFile != filepath.Join(private, "projects.json") || cfg.VaultPath != "" {
		t.Fatalf("unexpected mode/config: multi=%v path=%q vault=%q", cfg.MultiProject, cfg.ProjectsFile, cfg.VaultPath)
	}
	t.Setenv("ZENNOTES_MULTI_PROJECT", "")
	t.Setenv("ZENNOTES_PROJECTS_FILE", "")
	if err := SaveHost(cfg); err != nil {
		t.Fatal(err)
	}
	loaded := Load()
	if !loaded.MultiProject || loaded.ProjectsFile != cfg.ProjectsFile || loaded.VaultPath != "" {
		t.Fatal("host mode did not persist")
	}
	t.Setenv("ZENNOTES_MULTI_PROJECT", "0")
	if cfg := Load(); cfg.MultiProject || cfg.VaultPath == "" {
		t.Fatal("legacy opt-out lost default Vault")
	}
	if _, err := os.Stat(filepath.Join(private, "projects.json")); !os.IsNotExist(err) {
		t.Fatal("Load created registry")
	}
}
