package config

import (
	"encoding/json"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	defaultMaxAssetBytes int64 = 50 << 20 // 50 MiB
	defaultMaxNoteBytes  int64 = 10 << 20 // 10 MiB
	defaultVaultFileMode       = fs.FileMode(0o600)
	defaultVaultDirMode        = fs.FileMode(0o700)
)

const (
	AuthTokenSourceNone   = ""
	AuthTokenSourceConfig = "config"
	AuthTokenSourceEnv    = "env"
	AuthTokenSourceFile   = "file"
)

type Config struct {
	MultiProject        bool     `json:"multiProject,omitempty"`
	ProjectsFile        string   `json:"projectsFile,omitempty"`
	GlobalVaultPath     string   `json:"globalVaultPath,omitempty"`
	VaultPath           string   `json:"vaultPath"`
	DefaultVaultPath    string   `json:"-"`
	BrowseRoots         []string `json:"-"`
	AllowedOrigins      []string `json:"-"`
	Bind                string   `json:"bind"`
	BasePath            string   `json:"basePath"`
	AuthToken           string   `json:"authToken"`
	AuthTokenSource     string   `json:"-"`
	AllowUnscopedBrowse bool     `json:"-"`
	AllowInsecureNoAuth bool     `json:"-"`
	DevMode             bool     `json:"-"`
	// DisableWatcher turns off the inotify file watcher (ZENNOTES_DISABLE_WATCHER).
	// Live updates stop; the vault is still fully served. Useful where inotify is
	// restricted and can hang the process (e.g. unprivileged LXC). (#179)
	DisableWatcher bool `json:"-"`

	// Limits and security knobs.
	MaxAssetBytes int64  `json:"-"`
	MaxNoteBytes  int64  `json:"-"`
	BehindTLS     bool   `json:"-"`
	TLSCertFile   string `json:"-"`
	TLSKeyFile    string `json:"-"`
	// PersistSessions saves browser sessions to <data>/sessions.json so they
	// survive a server restart. Opt-in via ZENNOTES_PERSIST_SESSIONS.
	PersistSessions bool `json:"-"`
	// PeersFile is an optional deployment-owned JSON list of sibling servers
	// (ZENNOTES_PEERS_FILE), read on each GET /api/peers request.
	ExtensionsGlobalRoot  string      `json:"-"`
	ExtensionsGlobalRoots []string    `json:"-"`
	PeersFile             string      `json:"-"`
	SupervisorURL        string      `json:"-"`
	SupervisorToken      string      `json:"-"`
	MaxaDataDir          string      `json:"maxaDataDir,omitempty"`
	TrustedProxies       []net.IPNet `json:"-"`
	VaultFileMode        fs.FileMode `json:"-"`
	VaultDirMode         fs.FileMode `json:"-"`
}

func configFilePath() string {
	if v := os.Getenv("ZENNOTES_CONFIG_PATH"); v != "" {
		return v
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".zennotes", "server.json")
	}
	return ".zennotes-server.json"
}

// SessionsPath is where opt-in persisted browser sessions live — next to the
// host config file (e.g. /data/sessions.json alongside /data/server.json).
func SessionsPath() string {
	return filepath.Join(filepath.Dir(configFilePath()), "sessions.json")
}

// SupervisorInstancePath returns the runtime metadata path for the standalone
// maxa-supervisor daemon: ${XDG_RUNTIME_DIR:-/run/user/<uid>}/maxa-supervisor/instance.json.
func SupervisorInstancePath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		if !filepath.IsAbs(xdg) {
			return ""
		}
		return filepath.Join(filepath.Clean(xdg), "maxa-supervisor", "instance.json")
	}
	if uid := os.Getuid(); uid >= 0 {
		return filepath.Join("/run/user", strconv.Itoa(uid), "maxa-supervisor", "instance.json")
	}
	return ""
}

func Load() Config {
	cfg := Config{
		Bind:          "127.0.0.1:7878",
		MaxAssetBytes: defaultMaxAssetBytes,
		MaxNoteBytes:  defaultMaxNoteBytes,
		VaultFileMode: defaultVaultFileMode,
		VaultDirMode:  defaultVaultDirMode,
	}
	if raw, err := os.ReadFile(configFilePath()); err == nil {
		var stored Config
		if json.Unmarshal(raw, &stored) == nil {
			cfg.MultiProject = stored.MultiProject
			cfg.ProjectsFile = stored.ProjectsFile
			if stored.GlobalVaultPath != "" {
				cfg.GlobalVaultPath = cleanExpandedPath(stored.GlobalVaultPath)
			}
			if stored.VaultPath != "" {
				cfg.VaultPath = stored.VaultPath
			}
			if stored.Bind != "" {
				cfg.Bind = stored.Bind
			}
			if stored.BasePath != "" {
				cfg.BasePath = stored.BasePath
			}
			if stored.AuthToken != "" {
				cfg.AuthToken = stored.AuthToken
				cfg.AuthTokenSource = AuthTokenSourceConfig
			}
			if stored.MaxaDataDir != "" {
				cfg.MaxaDataDir = stored.MaxaDataDir
			}
		}
	}
	if v := os.Getenv("ZENNOTES_VAULT_PATH"); v != "" {
		cfg.VaultPath = v
	}
	if v := os.Getenv("ZENNOTES_DEFAULT_VAULT_PATH"); v != "" {
		cfg.DefaultVaultPath = v
	}
	cfg.BrowseRoots = parseListEnv("ZENNOTES_BROWSE_ROOTS")
	cfg.AllowedOrigins = parseListEnv("ZENNOTES_ALLOWED_ORIGINS")
	if v := os.Getenv("ZENNOTES_BIND"); v != "" {
		cfg.Bind = v
	}
	if v := os.Getenv("ZENNOTES_BASE_PATH"); v != "" {
		cfg.BasePath = v
	}
	cfg.BasePath = NormalizeBasePath(cfg.BasePath)
	if v := os.Getenv("ZENNOTES_AUTH_TOKEN"); v != "" {
		cfg.AuthToken = v
		cfg.AuthTokenSource = AuthTokenSourceEnv
	} else if path := os.Getenv("ZENNOTES_AUTH_TOKEN_FILE"); path != "" {
		// The token comes from a file (the Docker/Kubernetes "*_FILE" secrets
		// convention). A set-but-unreadable or empty file is a misconfiguration
		// the user meant to work — surface it clearly instead of silently
		// falling through to the generic "missing ZENNOTES_AUTH_TOKEN" error.
		if raw, err := os.ReadFile(path); err != nil {
			log.Printf("config: ZENNOTES_AUTH_TOKEN_FILE is set to %q but it could not be read: %v", path, err)
		} else if token := strings.TrimSpace(string(raw)); token == "" {
			log.Printf("config: ZENNOTES_AUTH_TOKEN_FILE %q is empty — no auth token loaded", path)
		} else {
			cfg.AuthToken = token
			cfg.AuthTokenSource = AuthTokenSourceFile
		}
	}
	if v := os.Getenv("ZENNOTES_MULTI_PROJECT"); v != "" {
		cfg.MultiProject = envEnabled("ZENNOTES_MULTI_PROJECT")
	}
	if v := os.Getenv("ZENNOTES_PROJECTS_FILE"); v != "" {
		cfg.ProjectsFile = v
	}
	if v := strings.TrimSpace(os.Getenv("ZENNOTES_GLOBAL_VAULT_PATH")); v != "" {
		cfg.GlobalVaultPath = cleanExpandedPath(v)
	}
	cfg.AllowUnscopedBrowse = envEnabled("ZENNOTES_ALLOW_UNSCOPED_BROWSE")
	cfg.AllowInsecureNoAuth = envEnabled("ZENNOTES_ALLOW_INSECURE_NOAUTH")
	cfg.DevMode = envEnabled("ZENNOTES_DEV")
	cfg.DisableWatcher = envEnabled("ZENNOTES_DISABLE_WATCHER")
	cfg.BehindTLS = envEnabled("ZENNOTES_BEHIND_TLS")
	cfg.TLSCertFile = os.Getenv("ZENNOTES_TLS_CERT_FILE")
	cfg.TLSKeyFile = os.Getenv("ZENNOTES_TLS_KEY_FILE")
	cfg.PersistSessions = envEnabled("ZENNOTES_PERSIST_SESSIONS")
	cfg.PeersFile = strings.TrimSpace(os.Getenv("ZENNOTES_PEERS_FILE"))
	cfg.ExtensionsGlobalRoot = strings.TrimSpace(os.Getenv("ZENNOTES_EXTENSIONS_GLOBAL_ROOT"))
	cfg.ExtensionsGlobalRoots = parsePathListEnv("ZENNOTES_EXTENSIONS_GLOBAL_ROOTS")
	cfg.SupervisorURL = strings.TrimSpace(os.Getenv("ZENNOTES_SUPERVISOR_URL"))
	cfg.SupervisorToken = strings.TrimSpace(os.Getenv("ZENNOTES_SUPERVISOR_TOKEN"))
	if v := strings.TrimSpace(os.Getenv("ZENNOTES_MAXA_DATA_DIR")); v != "" {
		cfg.MaxaDataDir = v
	} else if v := strings.TrimSpace(os.Getenv("MAXA_DATA_DIR")); v != "" {
		cfg.MaxaDataDir = v
	}
	cfg.TrustedProxies = parseCIDRListEnv("ZENNOTES_TRUSTED_PROXIES")
	if v := parseInt64Env("ZENNOTES_MAX_ASSET_BYTES"); v > 0 {
		cfg.MaxAssetBytes = v
	}
	if v := parseInt64Env("ZENNOTES_MAX_NOTE_BYTES"); v > 0 {
		cfg.MaxNoteBytes = v
	}
	if m, ok := parseFileModeEnv("ZENNOTES_VAULT_FILE_MODE"); ok {
		cfg.VaultFileMode = m
	}
	if m, ok := parseFileModeEnv("ZENNOTES_VAULT_DIR_MODE"); ok {
		cfg.VaultDirMode = m
	}
	if cfg.VaultPath == "" && !cfg.MultiProject {
		if cfg.DefaultVaultPath != "" {
			cfg.VaultPath = cfg.DefaultVaultPath
		} else {
			if home, err := os.UserHomeDir(); err == nil {
				cfg.VaultPath = filepath.Join(home, "ZenNotesVault")
			} else {
				cfg.VaultPath = "./vault"
			}
		}
	}
	return cfg
}

func SaveHost(cfg Config) error {
	target := configFilePath()
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(target, out, 0o600)
}

func LegacyVaultConfigPath(vaultRoot string) string {
	return filepath.Join(vaultRoot, ".zennotes", "server.json")
}

func LegacyVaultConfigExists(vaultRoot string) bool {
	_, err := os.Stat(LegacyVaultConfigPath(vaultRoot))
	return err == nil
}

// NormalizeBasePath coerces a raw base-path string into the form the
// server uses everywhere: empty (meaning "serve at root") or a path that
// starts with `/` and has no trailing slash, e.g. "/zennotes". Multiple
// adjacent slashes are collapsed.
func NormalizeBasePath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "/" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	// Collapse repeated slashes ("/foo//bar" → "/foo/bar").
	for strings.Contains(trimmed, "//") {
		trimmed = strings.ReplaceAll(trimmed, "//", "/")
	}
	trimmed = strings.TrimRight(trimmed, "/")
	if trimmed == "" {
		return ""
	}
	return trimmed
}

// EffectiveExtensionsGlobalRoots returns ordered extension roots (highest priority first),
// falling back to the legacy single-root ExtensionsGlobalRoot setting.
func (c Config) EffectiveExtensionsGlobalRoots() []string {
	if len(c.ExtensionsGlobalRoots) > 0 {
		out := make([]string, 0, len(c.ExtensionsGlobalRoots))
		seen := map[string]bool{}
		for _, raw := range c.ExtensionsGlobalRoots {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" || seen[trimmed] {
				continue
			}
			seen[trimmed] = true
			out = append(out, trimmed)
		}
		if len(out) > 0 {
			return out
		}
	}
	if trimmed := strings.TrimSpace(c.ExtensionsGlobalRoot); trimmed != "" {
		return []string{trimmed}
	}
	return nil
}

func parsePathListEnv(name string) []string {
	raw := os.Getenv(name)
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, string(os.PathListSeparator))
	values := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		cleaned := cleanExpandedPath(trimmed)
		if seen[cleaned] {
			continue
		}
		seen[cleaned] = true
		values = append(values, cleaned)
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

func parseListEnv(name string) []string {
	raw := os.Getenv(name)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			values = append(values, trimmed)
		}
	}
	return values
}

func parseCIDRListEnv(name string) []net.IPNet {
	parts := parseListEnv(name)
	if len(parts) == 0 {
		return nil
	}
	out := make([]net.IPNet, 0, len(parts))
	for _, p := range parts {
		if !strings.Contains(p, "/") {
			if ip := net.ParseIP(p); ip != nil {
				bits := 32
				if ip.To4() == nil {
					bits = 128
				}
				out = append(out, net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
				continue
			}
		}
		if _, n, err := net.ParseCIDR(p); err == nil {
			out = append(out, *n)
		}
	}
	return out
}

func parseInt64Env(name string) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseFileModeEnv(name string) (fs.FileMode, bool) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, false
	}
	if !strings.HasPrefix(raw, "0") {
		raw = "0" + raw
	}
	v, err := strconv.ParseUint(raw, 8, 32)
	if err != nil {
		return 0, false
	}
	return fs.FileMode(v), true
}

func envEnabled(name string) bool {
	raw := strings.TrimSpace(strings.ToLower(os.Getenv(name)))
	return raw == "1" || raw == "true" || raw == "yes" || raw == "on"
}

// ResolveMaxaDataDir resolves the Maxa data directory using strict precedence:
// explicit (--data-dir / Config.MaxaDataDir) > ZENNOTES_MAXA_DATA_DIR >
// MAXA_DATA_DIR > ${XDG_DATA_HOME:-~/.local/share}/${NVIM_APPNAME:-nvim}/maxa.
func ResolveMaxaDataDir(explicit string) string {
	candidates := []string{
		strings.TrimSpace(explicit),
		strings.TrimSpace(os.Getenv("ZENNOTES_MAXA_DATA_DIR")),
		strings.TrimSpace(os.Getenv("MAXA_DATA_DIR")),
	}
	for _, raw := range candidates {
		if raw != "" {
			return cleanExpandedPath(raw)
		}
	}
	xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME"))
	var base string
	if xdg != "" {
		base = cleanExpandedPath(xdg)
	} else if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		base = filepath.Join(home, ".local", "share")
	} else {
		base = filepath.Join(".", ".local", "share")
	}
	appName := strings.TrimSpace(os.Getenv("NVIM_APPNAME"))
	if appName == "" {
		appName = "nvim"
	}
	return cleanExpandedPath(filepath.Join(base, appName, "maxa"))
}

func cleanExpandedPath(raw string) string {
	expanded := os.ExpandEnv(strings.TrimSpace(raw))
	if expanded == "~" || strings.HasPrefix(expanded, "~/") || strings.HasPrefix(expanded, "~\\") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if expanded == "~" {
				expanded = home
			} else {
				expanded = filepath.Join(home, expanded[2:])
			}
		}
	}
	if abs, err := filepath.Abs(expanded); err == nil {
		return abs
	}
	return filepath.Clean(expanded)
}
