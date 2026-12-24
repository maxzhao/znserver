package vault

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	testPNGBytes  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	testJPEGBytes = []byte{0xff, 0xd8, 0xff, 0xe0, 0, 16, 'J', 'F', 'I', 'F', 0}
	testWebPBytes = []byte("RIFF\x10\x00\x00\x00WEBPVP8 ")
)

func writeBrandFile(t *testing.T, vaultDir, rel string, data []byte) string {
	t.Helper()
	full := filepath.Join(vaultDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return full
}

func TestValidateBrandRelPath(t *testing.T) {
	valid := []string{"icon.png", "brand/logo.webp", "a/b/cover.JPG", "x.jpeg"}
	for _, rel := range valid {
		if got, mime, ok := ValidateBrandRelPath(rel); !ok || got != rel || mime == "" {
			t.Fatalf("expected valid %q, got ok=%v got=%q mime=%q", rel, ok, got, mime)
		}
	}
	invalid := []string{
		"",
		" icon.png",
		"icon.png ",
		"/abs.png",
		"~/icon.png",
		"brand\\icon.png",
		"brand:icon.png",
		"icon\n.png",
		"./icon.png",
		"../icon.png",
		"brand/../icon.png",
		"brand//icon.png",
		"_meta.yaml",
		".git/icon.png",
		".zennotes/icon.png",
		"history/icon.png",
		"tmp/icon.png",
		"brand/.zenbundle/icon.png",
		"artifacts/bundles/icon.png",
		"tmp/zenbundle/icon.png",
		"icon.svg",
		"icon.svgz",
		"icon.gif",
		"icon.html",
	}
	for _, rel := range invalid {
		if _, _, ok := ValidateBrandRelPath(rel); ok {
			t.Fatalf("expected invalid path %q", rel)
		}
	}
}

func TestProjectBrandDefaultsExplicitAndSecurity(t *testing.T) {
	t.Run("default probes without meta file", func(t *testing.T) {
		v := filepath.Join(t.TempDir(), ".maxa")
		writeBrandFile(t, v, "icon.png", testPNGBytes)
		writeBrandFile(t, v, "preview.png", testPNGBytes)
		brand := ReadProjectBrand(v)
		if brand.Alias != "" || brand.Icon == nil || brand.Icon.RelPath != "icon.png" || brand.Preview == nil || brand.Preview.RelPath != "preview.png" {
			t.Fatalf("unexpected brand: %+v", brand)
		}
	})

	t.Run("explicit missing or null does not fall back to default", func(t *testing.T) {
		v := filepath.Join(t.TempDir(), ".maxa")
		writeBrandFile(t, v, "icon.png", testPNGBytes)
		writeBrandFile(t, v, "preview.png", testPNGBytes)
		writeBrandFile(t, v, "_meta.yaml", []byte("name: demo\nalias: \"演示项目\"\nicon: \"brand/missing.png\"\npreview: null\n"))
		brand := ReadProjectBrand(v)
		if brand.Name != "demo" || brand.Alias != "演示项目" {
			t.Fatalf("unexpected labels: %+v", brand)
		}
		if brand.Icon != nil || brand.Preview != nil {
			t.Fatalf("expected no fallback on explicit missing/null, got icon=%+v preview=%+v", brand.Icon, brand.Preview)
		}
	})

	t.Run("explicit custom jpeg and webp", func(t *testing.T) {
		v := filepath.Join(t.TempDir(), ".maxa")
		writeBrandFile(t, v, "brand/app.webp", testWebPBytes)
		writeBrandFile(t, v, "brand/cover.jpeg", testJPEGBytes)
		writeBrandFile(t, v, "_meta.yaml", []byte("name: demo\nalias: \"  Demo Alias  \"\nicon: \"brand/app.webp\"\npreview: \"brand/cover.jpeg\"\n"))
		brand := ReadProjectBrand(v)
		if brand.Alias != "Demo Alias" {
			t.Fatalf("unexpected alias %q", brand.Alias)
		}
		if brand.Icon == nil || brand.Icon.MIME != "image/webp" {
			t.Fatalf("unexpected icon: %+v", brand.Icon)
		}
		if brand.Preview == nil || brand.Preview.MIME != "image/jpeg" {
			t.Fatalf("unexpected preview: %+v", brand.Preview)
		}
	})

	t.Run("magic byte mismatch and svg rejected", func(t *testing.T) {
		v := filepath.Join(t.TempDir(), ".maxa")
		writeBrandFile(t, v, "icon.png", []byte("<svg xmlns='http://www.w3.org/2000/svg'></svg>"))
		writeBrandFile(t, v, "brand/real.svg", []byte("<svg></svg>"))
		writeBrandFile(t, v, "_meta.yaml", []byte("name: demo\npreview: \"brand/real.svg\"\n"))
		brand := ReadProjectBrand(v)
		if brand.Icon != nil || brand.Preview != nil {
			t.Fatalf("expected fake png and svg rejected, got %+v", brand)
		}
	})

	t.Run("symlink file and symlink dir rejected", func(t *testing.T) {
		outside := t.TempDir()
		extImg := filepath.Join(outside, "ext.png")
		if err := os.WriteFile(extImg, testPNGBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		v := filepath.Join(t.TempDir(), ".maxa")
		if err := os.MkdirAll(v, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extImg, filepath.Join(v, "icon.png")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(v, "brand")); err != nil {
			t.Fatal(err)
		}
		writeBrandFile(t, v, "_meta.yaml", []byte("name: demo\npreview: \"brand/ext.png\"\n"))
		brand := ReadProjectBrand(v)
		if brand.Icon != nil || brand.Preview != nil {
			t.Fatalf("expected symlinks rejected, got %+v", brand)
		}
	})

	t.Run("size limits and label limits enforced", func(t *testing.T) {
		v := filepath.Join(t.TempDir(), ".maxa")
		tooBigIcon := append(bytes.Clone(testPNGBytes), make([]byte, MaxBrandIconBytes)...)
		writeBrandFile(t, v, "icon.png", tooBigIcon)
		longAlias := strings.Repeat("a", 65)
		writeBrandFile(t, v, "_meta.yaml", []byte("name: demo\nalias: \""+longAlias+"\"\n"))
		brand := ReadProjectBrand(v)
		if brand.Alias != "" || brand.Icon != nil {
			t.Fatalf("expected oversized icon and alias rejected, got %+v", brand)
		}
		emoji33 := strings.Repeat("😀", 33) // 66 UTF-16 code units
		writeBrandFile(t, v, "_meta.yaml", []byte("name: demo\nalias: \""+emoji33+"\"\n"))
		if b2 := ReadProjectBrand(v); b2.Alias != "" {
			t.Fatalf("expected >64 UTF-16 code unit alias rejected, got %q", b2.Alias)
		}
	})

	t.Run("invalid meta duplicate keys and multi doc rejected", func(t *testing.T) {
		v := filepath.Join(t.TempDir(), ".maxa")
		writeBrandFile(t, v, "icon.png", testPNGBytes)
		writeBrandFile(t, v, "_meta.yaml", []byte("alias: one\nalias: two\n"))
		if b := ReadProjectBrand(v); b.Alias != "" || b.Icon != nil {
			t.Fatalf("expected duplicate alias rejected, got %+v", b)
		}
		writeBrandFile(t, v, "_meta.yaml", []byte("name: one\n---\nname: two\n"))
		if b := ReadProjectBrand(v); b.Name != "" || b.Icon != nil {
			t.Fatalf("expected multi-doc rejected, got %+v", b)
		}
	})

	t.Run("cache invalidates on meta and asset replacement", func(t *testing.T) {
		v := filepath.Join(t.TempDir(), ".maxa")
		writeBrandFile(t, v, "_meta.yaml", []byte("name: demo\nalias: \"First\"\n"))
		iconPath := writeBrandFile(t, v, "icon.png", testPNGBytes)
		cache := NewBrandCache()
		b1 := cache.Get(v)
		if b1.Alias != "First" || b1.Icon == nil {
			t.Fatalf("unexpected b1: %+v", b1)
		}
		// Replace icon atomically with different size and newer mtime.
		newData := append(bytes.Clone(testPNGBytes), []byte("extra-bytes")...)
		tmp := iconPath + ".tmp"
		if err := os.WriteFile(tmp, newData, 0o600); err != nil {
			t.Fatal(err)
		}
		later := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(tmp, later, later)
		if err := os.Rename(tmp, iconPath); err != nil {
			t.Fatal(err)
		}
		b2 := cache.Get(v)
		if b2.Icon == nil || b2.Icon.Version == b1.Icon.Version {
			t.Fatalf("expected icon version refresh: b1=%+v b2=%+v", b1.Icon, b2.Icon)
		}
		// Update alias.
		metaPath := filepath.Join(v, "_meta.yaml")
		tmpMeta := metaPath + ".tmp"
		if err := os.WriteFile(tmpMeta, []byte("name: demo\nalias: \"Second\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(tmpMeta, later, later)
		if err := os.Rename(tmpMeta, metaPath); err != nil {
			t.Fatal(err)
		}
		b3 := cache.Get(v)
		if b3.Alias != "Second" {
			t.Fatalf("expected updated alias Second, got %q", b3.Alias)
		}
		// Remove icon.
		if err := os.Remove(iconPath); err != nil {
			t.Fatal(err)
		}
		b4 := cache.Get(v)
		if b4.Icon != nil {
			t.Fatalf("expected nil icon after removal, got %+v", b4.Icon)
		}
	})
}
