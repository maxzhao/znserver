package vault

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBundlePrivatePathHardening(t *testing.T) {
	privatePaths := []string{
		".zenbundle",
		"drafts/demo/.zenbundle/review.json",
		`drafts\demo\.ZENBUNDLE\log.jsonl`,
		"artifacts/bundles",
		"artifacts/bundles/",
		"artifacts/bundles/0123456789abcdef0123456789abcdef/review.json",
		"artifacts/bundles/0123456789abcdef0123456789abcdef/meta.json",
		"/artifacts/bundles/key/review.json",
		"./artifacts/./bundles/key/review.json",
		"other/../artifacts/bundles/key/review.json",
		`ARTIFACTS\BUNDLES\key\review.json`,
		"tmp/zenbundle",
		"tmp/zenbundle/",
		"tmp/zenbundle/web-1234567890abcdef.endpoint.json",
		"tmp/zenbundle/packages-1234567890abcdef.v1.json",
		"/tmp/zenbundle/web-abc.endpoint.json",
		"./tmp/zenbundle/web-abc.endpoint.json",
		"other/../tmp/zenbundle/web-abc.endpoint.json",
		`TMP\ZenBundle\web-abc.endpoint.json`,
	}
	for _, p := range privatePaths {
		if !IsBundlePrivatePath(p) {
			t.Errorf("IsBundlePrivatePath(%q) = false, want true", p)
		}
		if !ExcludedPath(p, []string{"!artifacts/bundles/**", "!tmp/zenbundle/**", "!**/.zenbundle/**"}) {
			t.Errorf("ExcludedPath(%q) = false even with explicit re-include, want true", p)
		}
	}

	matcher := CompileExclusions([]string{"!artifacts/bundles/**", "!tmp/zenbundle/**"})
	for _, dir := range []string{"artifacts/bundles", "artifacts/bundles/abc", "tmp/zenbundle", "tmp/zenbundle/sub"} {
		if !matcher.Prunes(dir) {
			t.Errorf("Prunes(%q) = false, want true", dir)
		}
	}

	publicPaths := []string{
		"",
		".",
		"artifacts",
		"artifacts/images/hero.png",
		"artifacts/bundles-notes/doc.md",
		"notes/artifacts/bundles/doc.md",
		"tmp",
		"tmp/other/scratch.txt",
		"tmp/zenbundle-notes/doc.md",
		"notes/tmp/zenbundle/doc.md",
	}
	for _, p := range publicPaths {
		if IsBundlePrivatePath(p) {
			t.Errorf("IsBundlePrivatePath(%q) = true, want false", p)
		}
		if ExcludedPath(p, nil) {
			t.Errorf("ExcludedPath(%q, nil) = true, want false", p)
		}
	}
}

func TestVaultUnconditionallyHidesPrivateBundleState(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	write("artifacts/bundles/deadbeef/review.json", `{"v":1}`)
	write("artifacts/bundles/deadbeef/meta.json", `{"v":1,"rel_dir":"games/demo"}`)
	write("tmp/zenbundle/web-abc.endpoint.json", `{"port":1234,"nonce":"secret"}`)
	write("artifacts/public/readme.txt", "visible-artifact")
	write("tmp/public/ok.txt", "visible-tmp")

	v, err := New(root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a user clearing excludedPaths or explicitly trying to re-include private dirs.
	if _, err := v.SetSettings(VaultSettings{
		ExcludedPaths: []string{"!artifacts/bundles/**", "!tmp/zenbundle/**"},
	}); err != nil {
		t.Fatal(err)
	}

	// Direct reads must be rejected with os.ErrNotExist.
	for _, priv := range []string{
		"artifacts/bundles/deadbeef/review.json",
		"artifacts/bundles/deadbeef/meta.json",
		"tmp/zenbundle/web-abc.endpoint.json",
	} {
		if _, err := v.AssetAbsPath(priv); !os.IsNotExist(err) {
			t.Errorf("AssetAbsPath(%q) err=%v, want os.ErrNotExist", priv, err)
		}
		if !v.IsExcluded(priv) {
			t.Errorf("IsExcluded(%q) = false, want true", priv)
		}
	}

	// Symlink aliases pointing into private bundle state must also be rejected.
	if err := os.Symlink("../tmp/zenbundle/web-abc.endpoint.json", filepath.Join(root, "artifacts", "leak-endpoint.json")); err == nil {
		if _, err := v.AssetAbsPath("artifacts/leak-endpoint.json"); !os.IsNotExist(err) {
			t.Errorf("symlink to tmp/zenbundle allowed: err=%v", err)
		}
	}
	if err := os.Symlink("../artifacts/bundles/deadbeef/review.json", filepath.Join(root, "tmp", "leak-review.json")); err == nil {
		if _, err := v.AssetAbsPath("tmp/leak-review.json"); !os.IsNotExist(err) {
			t.Errorf("symlink to artifacts/bundles allowed: err=%v", err)
		}
	}

	// Normal sibling assets stay visible and private paths/symlinks never appear in ListAssets.
	for _, pub := range []string{"artifacts/public/readme.txt", "tmp/public/ok.txt"} {
		if _, err := v.AssetAbsPath(pub); err != nil {
			t.Errorf("AssetAbsPath(%q) unexpected err=%v", pub, err)
		}
	}
	assets, err := v.ListAssets()
	if err != nil {
		t.Fatal(err)
	}
	seenPublic := map[string]bool{}
	for _, a := range assets {
		if IsBundlePrivatePath(a.Path) || a.Path == "artifacts/leak-endpoint.json" || a.Path == "tmp/leak-review.json" {
			t.Errorf("private path leaked in ListAssets: %s", a.Path)
		}
		seenPublic[a.Path] = true
	}
	for _, pub := range []string{"artifacts/public/readme.txt", "tmp/public/ok.txt"} {
		if !seenPublic[pub] {
			t.Errorf("expected sibling public asset missing from ListAssets: %s", pub)
		}
	}
}
