package vault

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func maxaSlugVault(t *testing.T, slug string) *Vault {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".zennotes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".zennotes/vault.json"), []byte(`{"primaryNotesLocation":"root"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := New(root, Options{WorkspaceSlug: slug})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Close)
	_ = os.Remove(filepath.Join(root, "Welcome.md"))
	return v
}

func orphanSet(idx *LinkIndex) map[string]bool {
	out := map[string]bool{}
	for _, o := range idx.Orphans() {
		out[o["path"]] = true
	}
	return out
}

func TestMaxaDeepLinksOutgoingBacklinksOrphansAndFiltering(t *testing.T) {
	v := maxaSlugVault(t, "alpha")
	maxaPut(t, v, "specs/target.md", "---\naliases: [target-alias]\n---\n# Heading 1\n")
	maxaPut(t, v, "specs/no-ext.md", "No ext target")
	maxaPut(t, v, "specs/中文 笔记.md", "# 架构\n")
	maxaPut(t, v, "pipelines/deploy-v2.md", "# Deploy v2\n")
	maxaPut(t, v, "sub/only-here.md", "Only in sub")
	maxaPut(t, v, "orphan.md", "Nobody links here")
	maxaPut(t, v, "source.md", strings.Join([]string{
		"---",
		"title: '[ignored](maxa://note/specs/target.md)'",
		"---",
		"[unscoped](maxa://note/specs/target.md#Heading%201)",
		"[self-scoped](maxa://p/alpha/note/specs/target.md#Heading%201)",
		"[no-ext](maxa://note/specs/no-ext)",
		"[cjk](maxa://note/specs/%E4%B8%AD%E6%96%87%20%E7%AC%94%E8%AE%B0.md#%E6%9E%B6%E6%9E%84)",
		"[pipe](maxa://pipeline/deploy-v2?phase=P2&tab=stages)",
		"[pipe-scoped](maxa://p/alpha/pipeline/deploy-v2?phase=P3)",
		"[pipe-missing](maxa://pipeline/not-yet?phase=P1)",
		"[note-missing](maxa://note/specs/missing.md)",
		"[exact-only](maxa://note/only-here.md)",
		"[alias-no-fuzzy](maxa://note/target-alias)",
		"[other-proj](maxa://p/beta/note/specs/target.md)",
		"[other-pipe](maxa://p/beta/pipeline/deploy-v2)",
		"[global-note](maxa://global/note/reports/weekly.md)",
		"[global-pipe](maxa://global/pipeline/daily)",
		"[file](maxa://file/lua/maxa/init.lua#L10-L20)",
		"[commit](maxa://git/commit/3ee3feb80)",
		"[diff](maxa://git/diff/src/app.ts?scope=commit&ref=3ee3feb80)",
		"[task](maxa://task/38?tag=master)",
		"[chat](maxa://chat/web%3Asess%3A1?msg=m1)",
		"[cron](maxa://cron/daily?run=r1)",
		"[app](maxa://app/.maxa/drafts/demo)",
		"[approvals](maxa://approvals?tab=unread)",
		"[ext](maxa://ext/signal-radar/radar?item=1)",
		"[forb-tmp](maxa://note/tmp/secret.md)",
		"[forb-git](maxa://note/.git/config)",
		"[forb-hist](maxa://note/history/a.md)",
		"[forb-upload](maxa://note/upload/a.md)",
		"[forb-trash](maxa://note/trash/a.md)",
		"[forb-dotdot](maxa://note/specs/%2e%2e/a.md)",
		"[forb-encslash](maxa://note/specs%2ftarget.md)",
		"[forb-encback](maxa://note/specs%5ctarget.md)",
		"[forb-query](maxa://note/specs/target.md?x=1)",
		"[forb-pipe-frag](maxa://pipeline/deploy-v2#P1)",
		"[forb-pipe-query](maxa://pipeline/deploy-v2?bad=1)",
		"[forb-pipe-slug](maxa://pipeline/BAD_SLUG)",
		"`[inline-code](maxa://note/specs/target.md)`",
		"```md",
		"[fenced](maxa://note/specs/target.md)",
		"```",
	}, "\n"))

	idx, err := v.Links()
	if err != nil {
		t.Fatal(err)
	}
	outgoing := idx.Outgoing("source.md")
	// Expected: 4 resolved maxa-note + 2 resolved maxa-pipeline + 3 missing maxa-note.
	// Missing maxa-pipeline, cross-project, non-note, forbidden, and code-masked links are omitted.
	if len(outgoing) != 9 {
		t.Fatalf("got %d outgoing refs: %+v", len(outgoing), outgoing)
	}
	wantOutgoing := []struct {
		kind, status, path, anchor string
	}{
		{"maxa-note", "resolved", "specs/target.md", "#Heading 1"},
		{"maxa-note", "resolved", "specs/target.md", "#Heading 1"},
		{"maxa-note", "resolved", "specs/no-ext.md", ""},
		{"maxa-note", "resolved", "specs/中文 笔记.md", "#架构"},
		{"maxa-pipeline", "resolved", "pipelines/deploy-v2.md", ""},
		{"maxa-pipeline", "resolved", "pipelines/deploy-v2.md", ""},
		{"maxa-note", "missing", "", ""},
		{"maxa-note", "missing", "", ""},
		{"maxa-note", "missing", "", ""},
	}
	for i, w := range wantOutgoing {
		got := outgoing[i]
		gotPath := ""
		if got.Path != nil {
			gotPath = *got.Path
		}
		if got.Kind != w.kind || got.Status != w.status || gotPath != w.path || got.Anchor != w.anchor {
			t.Fatalf("outgoing[%d] = %+v (path=%q), want %+v", i, got, gotPath, w)
		}
	}

	if bl := idx.Backlinks("specs/target.md"); len(bl) != 2 {
		t.Fatalf("specs/target.md backlinks = %+v, want 2", bl)
	}
	if bl := idx.Backlinks("specs/no-ext.md"); len(bl) != 1 {
		t.Fatalf("specs/no-ext.md backlinks = %+v, want 1", bl)
	}
	if bl := idx.Backlinks("specs/中文 笔记.md"); len(bl) != 1 {
		t.Fatalf("specs/中文 笔记.md backlinks = %+v, want 1", bl)
	}
	if bl := idx.Backlinks("pipelines/deploy-v2.md"); len(bl) != 2 {
		t.Fatalf("pipelines/deploy-v2.md backlinks = %+v, want 2", bl)
	}

	unresolved := idx.Unresolved()
	if len(unresolved) != 3 {
		t.Fatalf("unresolved = %+v, want 3 (only missing maxa-note)", unresolved)
	}
	for _, r := range unresolved {
		if r.Kind != "maxa-note" {
			t.Fatalf("unexpected unresolved kind: %+v", r)
		}
	}

	orphans := orphanSet(idx)
	for _, linked := range []string{"specs/target.md", "specs/no-ext.md", "specs/中文 笔记.md", "pipelines/deploy-v2.md"} {
		if orphans[linked] {
			t.Fatalf("%s should not be an orphan", linked)
		}
	}
	if !orphans["orphan.md"] || !orphans["sub/only-here.md"] {
		t.Fatalf("expected orphan.md and sub/only-here.md in orphans, got %v", orphans)
	}

	// Creating pipelines/not-yet.md resolves the previously omitted maxa-pipeline
	// reference without needing to touch source.md.
	maxaPut(t, v, "pipelines/not-yet.md", "# Not yet\n")
	idx, err = v.Links()
	if err != nil {
		t.Fatal(err)
	}
	if bl := idx.Backlinks("pipelines/not-yet.md"); len(bl) != 1 || bl[0].Kind != "maxa-pipeline" {
		t.Fatalf("newly created pipeline backlinks = %+v, want 1 maxa-pipeline", bl)
	}
}

func TestMaxaDeepLinksGlobalAndEmptySlugScopes(t *testing.T) {
	gv := maxaSlugVault(t, "global")
	maxaPut(t, gv, "reports/weekly.md", "# Weekly\n")
	maxaPut(t, gv, "pipelines/global-flow.md", "# Flow\n")
	maxaPut(t, gv, "index.md", strings.Join([]string{
		"[g-note](maxa://global/note/reports/weekly.md#Summary)",
		"[g-pipe](maxa://global/pipeline/global-flow?tab=timeline)",
		"[p-global-rejected](maxa://p/global/note/reports/weekly.md)",
		"[proj-rejected](maxa://p/alpha/note/reports/weekly.md)",
	}, "\n"))
	idx, err := gv.Links()
	if err != nil {
		t.Fatal(err)
	}
	if out := idx.Outgoing("index.md"); len(out) != 2 {
		t.Fatalf("global outgoing = %+v, want 2", out)
	}
	if len(idx.Backlinks("reports/weekly.md")) != 1 || len(idx.Backlinks("pipelines/global-flow.md")) != 1 {
		t.Fatalf("global backlinks mismatch: %+v", idx.References)
	}

	// Single-project mode (empty WorkspaceSlug) accepts unscoped only.
	sv := maxaSlugVault(t, "")
	maxaPut(t, sv, "a.md", "A")
	maxaPut(t, sv, "b.md", "[unscoped](maxa://note/a.md) [scoped](maxa://p/alpha/note/a.md) [global](maxa://global/note/a.md)")
	sidx, err := sv.Links()
	if err != nil {
		t.Fatal(err)
	}
	if out := sidx.Outgoing("b.md"); len(out) != 1 || out[0].Kind != "maxa-note" {
		t.Fatalf("empty-slug outgoing = %+v, want 1 unscoped maxa-note", out)
	}
}

func TestMaxaDeepLinksRenameMoveAndFolderRewrites(t *testing.T) {
	v := maxaSlugVault(t, "alpha")
	maxaPut(t, v, "specs/my target.md", "Target")
	maxaPut(t, v, "pipelines/old-pipe.md", "Pipe")
	maxaPut(t, v, "source.md", strings.Join([]string{
		"[unscoped](maxa://note/specs/my%20target.md#Sec%201)",
		"[scoped](maxa://p/alpha/note/specs/my%20target.md#Sec%201)",
		"[upper](MAXA://note/specs/my%20target.md#End)",
		"[pipe](maxa://pipeline/old-pipe?phase=P2&tab=stages)",
		"[pipe-scoped](maxa://p/alpha/pipeline/old-pipe?phase=P3)",
	}, "\n"))

	// Rename target note: preserve scheme/scope prefix and #anchor, encode new path.
	meta, err := v.RenameNote("specs/my target.md", "renamed target")
	if err != nil {
		t.Fatal(err)
	}
	if len(meta.ChangedFiles) != 1 || meta.ChangedFiles[0] != "source.md" {
		t.Fatalf("changedFiles = %v, want [source.md]", meta.ChangedFiles)
	}
	got, _ := v.ReadNote("source.md")
	want := strings.Join([]string{
		"[unscoped](maxa://note/specs/renamed%20target.md#Sec%201)",
		"[scoped](maxa://p/alpha/note/specs/renamed%20target.md#Sec%201)",
		"[upper](MAXA://note/specs/renamed%20target.md#End)",
		"[pipe](maxa://pipeline/old-pipe?phase=P2&tab=stages)",
		"[pipe-scoped](maxa://p/alpha/pipeline/old-pipe?phase=P3)",
	}, "\n")
	if got.Body != want {
		t.Fatalf("after note rename:\n got:\n%s\nwant:\n%s", got.Body, want)
	}

	// Move source note while targets stay unchanged: maxa:// links remain untouched.
	moved, err := v.MoveNote("source.md", FolderInbox, "moved")
	if err != nil {
		t.Fatal(err)
	}
	if len(moved.ChangedFiles) != 0 {
		t.Fatalf("source-only move should not rewrite maxa:// links, got %v", moved.ChangedFiles)
	}
	got, _ = v.ReadNote("moved/source.md")
	if got.Body != want {
		t.Fatalf("source-only move mutated body:\n got:\n%s\nwant:\n%s", got.Body, want)
	}

	// Rename folder containing target note.
	_, changed, err := v.RenameFolderWithReferences(FolderInbox, "specs", "docs")
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 1 || changed[0] != "moved/source.md" {
		t.Fatalf("folder rename changed = %v", changed)
	}
	got, _ = v.ReadNote("moved/source.md")
	if !strings.Contains(got.Body, "maxa://note/docs/renamed%20target.md#Sec%201") ||
		!strings.Contains(got.Body, "maxa://p/alpha/note/docs/renamed%20target.md#Sec%201") {
		t.Fatalf("folder rename did not preserve prefix: %s", got.Body)
	}

	// Rename pipeline within pipelines/ with a valid slug: preserve prefix and query.
	pMeta, err := v.RenameNote("pipelines/old-pipe.md", "new-pipe")
	if err != nil {
		t.Fatal(err)
	}
	if len(pMeta.ChangedFiles) != 1 || pMeta.ChangedFiles[0] != "moved/source.md" {
		t.Fatalf("pipeline rename changed = %v", pMeta.ChangedFiles)
	}
	got, _ = v.ReadNote("moved/source.md")
	if !strings.Contains(got.Body, "maxa://pipeline/new-pipe?phase=P2&tab=stages") ||
		!strings.Contains(got.Body, "maxa://p/alpha/pipeline/new-pipe?phase=P3") {
		t.Fatalf("pipeline rename did not preserve prefix/query: %s", got.Body)
	}

	// Renaming pipeline to a non-slug stem leaves maxa://pipeline/ untouched.
	bodyBefore := got.Body
	_, err = v.RenameNote("pipelines/new-pipe.md", "Uppercase Pipe")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = v.ReadNote("moved/source.md")
	if got.Body != bodyBefore {
		t.Fatalf("non-slug pipeline rename corrupted link:\n got:\n%s\nwant:\n%s", got.Body, bodyBefore)
	}

	// Moving a pipeline outside pipelines/ leaves maxa://pipeline/ untouched.
	maxaPut(t, v, "pipelines/leave-me.md", "Leave")
	maxaPut(t, v, "ref-leave.md", "[p](maxa://pipeline/leave-me?phase=P1)")
	_, err = v.MoveNote("pipelines/leave-me.md", FolderArchive, "")
	if err != nil {
		t.Fatal(err)
	}
	refLeave, _ := v.ReadNote("ref-leave.md")
	if refLeave.Body != "[p](maxa://pipeline/leave-me?phase=P1)" {
		t.Fatalf("moving pipeline outside pipelines/ corrupted link: %s", refLeave.Body)
	}

	// Verify global prefix preservation on rename.
	gv := maxaSlugVault(t, "global")
	maxaPut(t, gv, "reports/old.md", "Old report")
	maxaPut(t, gv, "home.md", "[r](maxa://global/note/reports/old.md#Summary)")
	if _, err := gv.RenameNote("reports/old.md", "new"); err != nil {
		t.Fatal(err)
	}
	home, _ := gv.ReadNote("home.md")
	if home.Body != "[r](maxa://global/note/reports/new.md#Summary)" {
		t.Fatalf("global rename = %q", home.Body)
	}
}
