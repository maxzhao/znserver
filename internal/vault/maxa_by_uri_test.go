package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMaxaURINormalizationRules(t *testing.T) {
	cases := []struct {
		name      string
		slug      string
		raw       string
		wantCanon string
		wantExtra []string
		wantQuery []string
		wantOK    bool
	}{
		{
			name:      "file strips fragment line reveal tree",
			slug:      "alpha",
			raw:       "MAXA://p/alpha/file/lua/maxa/init.lua?line=10-20&reveal=1&tree=main#L10-L20",
			wantCanon: "maxa://file/lua/maxa/init.lua",
			wantQuery: []string{"maxa://file/lua/maxa/init.lua"},
			wantOK:    true,
		},
		{
			name:      "file keeps cross-project scope and encoding",
			slug:      "alpha",
			raw:       "maxa://p/beta/file/src/my%20file.ts#L5",
			wantCanon: "maxa://p/beta/file/src/my%20file.ts",
			wantQuery: []string{"maxa://p/beta/file/src/my%20file.ts"},
			wantOK:    true,
		},
		{
			name:      "git commit lowercases sha and omits code plane",
			slug:      "alpha",
			raw:       "maxa://git/commit/3EE3FEB80?plane=code",
			wantCanon: "maxa://git/commit/3ee3feb80",
			wantQuery: []string{"maxa://git/commit/3ee3feb80"},
			wantOK:    true,
		},
		{
			name:      "git commit preserves vault plane",
			slug:      "alpha",
			raw:       "maxa://p/alpha/git/commit/3EE3FEB80?plane=vault",
			wantCanon: "maxa://git/commit/3ee3feb80?plane=vault",
			wantQuery: []string{"maxa://git/commit/3ee3feb80?plane=vault"},
			wantOK:    true,
		},
		{
			name:      "git diff commit adds secondary commit ref key",
			slug:      "alpha",
			raw:       "maxa://git/diff/src/app.ts?scope=commit&ref=3EE3FEB80&plane=vault",
			wantCanon: "maxa://git/diff/src/app.ts?plane=vault",
			wantExtra: []string{"maxa://git/commit/3ee3feb80?plane=vault"},
			wantQuery: []string{"maxa://git/diff/src/app.ts?plane=vault"},
			wantOK:    true,
		},
		{
			name:      "git diff code commit omits plane on both keys",
			slug:      "alpha",
			raw:       "maxa://git/diff/src/app.ts?scope=commit&ref=ABCD1234",
			wantCanon: "maxa://git/diff/src/app.ts",
			wantExtra: []string{"maxa://git/commit/abcd1234"},
			wantQuery: []string{"maxa://git/diff/src/app.ts"},
			wantOK:    true,
		},
		{
			name:      "task with tag merges untagged base on query",
			slug:      "alpha",
			raw:       "maxa://task/38?tag=master&view=gantt",
			wantCanon: "maxa://task/38?tag=master",
			wantQuery: []string{"maxa://task/38?tag=master", "maxa://task/38"},
			wantOK:    true,
		},
		{
			name:      "task without tag only queries untagged base",
			slug:      "alpha",
			raw:       "maxa://task/38?view=board",
			wantCanon: "maxa://task/38",
			wantQuery: []string{"maxa://task/38"},
			wantOK:    true,
		},
		{
			name:      "pipeline strips phase and tab",
			slug:      "alpha",
			raw:       "maxa://p/alpha/pipeline/launch-v2?phase=P3&tab=timeline",
			wantCanon: "maxa://pipeline/launch-v2",
			wantQuery: []string{"maxa://pipeline/launch-v2"},
			wantOK:    true,
		},
		{
			name:      "cron strips run and preserves global scope in project",
			slug:      "alpha",
			raw:       "maxa://global/cron/global%3Adaily-brief?run=run_42",
			wantCanon: "maxa://global/cron/global:daily-brief",
			wantQuery: []string{"maxa://global/cron/global:daily-brief"},
			wantOK:    true,
		},
		{
			name:      "cron strips global scope in global vault",
			slug:      "global",
			raw:       "maxa://global/cron/global:daily-brief?run=run_42",
			wantCanon: "maxa://cron/global:daily-brief",
			wantQuery: []string{"maxa://cron/global:daily-brief"},
			wantOK:    true,
		},
		{
			name:      "app strips trailing slash and query",
			slug:      "alpha",
			raw:       "maxa://app/.maxa/drafts/board-01/?foo=bar",
			wantCanon: "maxa://app/.maxa/drafts/board-01",
			wantQuery: []string{"maxa://app/.maxa/drafts/board-01"},
			wantOK:    true,
		},
		{
			name:      "chat strips msg req pane draft",
			slug:      "alpha",
			raw:       "maxa://chat/web%3Ameeting%3Aa%3A1?msg=m1&req=r1&pane=side&draft=hi",
			wantCanon: "maxa://chat/web:meeting:a:1",
			wantQuery: []string{"maxa://chat/web:meeting:a:1"},
			wantOK:    true,
		},
		{
			name:      "ext keeps item and strips q tab view",
			slug:      "alpha",
			raw:       "maxa://ext/global:mdxcn/catalog?item=callout&q=box&tab=docs&view=grid",
			wantCanon: "maxa://ext/global:mdxcn/catalog?item=callout",
			wantQuery: []string{"maxa://ext/global:mdxcn/catalog?item=callout"},
			wantOK:    true,
		},
		{
			name:      "ext canonicalizes zenbundle packages to apps",
			slug:      "alpha",
			raw:       "maxa://ext/zenbundle/packages?item=demo&tab=info",
			wantCanon: "maxa://ext/zenbundle/apps?item=demo",
			wantQuery: []string{"maxa://ext/zenbundle/apps?item=demo"},
			wantOK:    true,
		},
		{
			name:      "note strips fragment and self scope",
			slug:      "alpha",
			raw:       "maxa://p/alpha/note/specs/a%20b.md#Heading",
			wantCanon: "maxa://note/specs/a%20b.md",
			wantQuery: []string{"maxa://note/specs/a%20b.md"},
			wantOK:    true,
		},
		{name: "reject empty", slug: "alpha", raw: "", wantOK: false},
		{name: "reject http scheme", slug: "alpha", raw: "https://example.com/a", wantOK: false},
		{name: "reject whitespace", slug: "alpha", raw: "maxa://task/38 foo", wantOK: false},
		{name: "reject control char", slug: "alpha", raw: "maxa://task/38\x07", wantOK: false},
		{name: "reject too long", slug: "alpha", raw: "maxa://task/" + strings.Repeat("a", maxMaxaURILen), wantOK: false},
		{name: "reject file traversal", slug: "alpha", raw: "maxa://file/../secret", wantOK: false},
		{name: "reject file git", slug: "alpha", raw: "maxa://file/.git/config", wantOK: false},
		{name: "reject bad commit sha", slug: "alpha", raw: "maxa://git/commit/xyz", wantOK: false},
		{name: "reject bad git plane", slug: "alpha", raw: "maxa://git/commit/3ee3feb80?plane=other", wantOK: false},
		{name: "reject pipeline trailing slash", slug: "alpha", raw: "maxa://pipeline/launch-v2/", wantOK: false},
		{name: "reject p/global", slug: "global", raw: "maxa://p/global/task/1", wantOK: false},
		{name: "reject unsupported approvals", slug: "alpha", raw: "maxa://approvals?tab=unread", wantOK: false},
		{name: "reject bare workspace", slug: "alpha", raw: "maxa://p/alpha", wantOK: false},
		{name: "reject forbidden app sensitive dir", slug: "alpha", raw: "maxa://app/.maxa/tmp/demo", wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := normalizeMaxaURI(tc.raw, tc.slug)
			if ok != tc.wantOK {
				t.Fatalf("normalizeMaxaURI(%q, %q) ok=%v, want %v (got=%+v)", tc.raw, tc.slug, ok, tc.wantOK, got)
			}
			if !ok {
				return
			}
			if got.canonical != tc.wantCanon {
				t.Fatalf("canonical = %q, want %q", got.canonical, tc.wantCanon)
			}
			if strings.Join(got.extraKeys, "|") != strings.Join(tc.wantExtra, "|") {
				t.Fatalf("extraKeys = %v, want %v", got.extraKeys, tc.wantExtra)
			}
			if strings.Join(got.queryKeys, "|") != strings.Join(tc.wantQuery, "|") {
				t.Fatalf("queryKeys = %v, want %v", got.queryKeys, tc.wantQuery)
			}
		})
	}
}

func TestMaxaURIByKeyIndexQueriesMergingAndIncrementalRefresh(t *testing.T) {
	v := maxaSlugVault(t, "alpha")
	longPrefix := strings.Repeat("长文本上下文", 45)
	maxaPut(t, v, "a.md", strings.Join([]string{
		"---",
		"title: Note A",
		"aliases: []",
		"---",
		"See [Init](maxa://file/lua/maxa/init.lua#L10-L20) and duplicate [Init](maxa://file/lua/maxa/init.lua#L10-L20)",
		"Tagged [T38](maxa://task/38?tag=master&view=gantt)",
		"OtherTag [T38](maxa://task/38?tag=other)",
		"Pipe [P2](maxa://pipeline/launch-v2?phase=P2&tab=stages)",
		"Diff [D](maxa://git/diff/src/app.ts?scope=commit&ref=3EE3FEB80&plane=vault)",
		"CodeCommit [C](maxa://git/commit/3EE3FEB80?plane=code)",
		"Cross [Other](maxa://p/beta/task/38?tag=master)",
		"`[CodeIgnored](maxa://task/38)`",
		"```md",
		"[FenceIgnored](maxa://task/38)",
		"```",
		longPrefix + " [App](maxa://app/.maxa/drafts/demo)",
	}, "\n"))
	maxaPut(t, v, "b.md", strings.Join([]string{
		"Untagged [T38](maxa://task/38?view=board)",
		"PipeSelf [P4](maxa://p/alpha/pipeline/launch-v2?phase=P4)",
		"VaultCommit [VC](maxa://p/alpha/git/commit/3ee3feb80?plane=vault)",
		"FileQuery [Init](maxa://p/alpha/file/lua/maxa/init.lua?line=5&reveal=1)",
		"Chat [S](maxa://chat/web%3Ameeting%3A1?msg=m1&pane=side)",
		"Cron [J](maxa://cron/global%3Adaily?run=r9)",
		"Ext [E](maxa://ext/global:mdxcn/catalog?item=callout&q=abc)",
	}, "\n"))

	idx, err := v.Links()
	if err != nil {
		t.Fatal(err)
	}
	// Non-note maxa:// URIs must never pollute the note-graph collections.
	if len(idx.Unresolved()) != 0 {
		t.Fatalf("expected 0 unresolved note refs, got %+v", idx.Unresolved())
	}
	if len(idx.Outgoing("a.md")) != 0 || len(idx.Outgoing("b.md")) != 0 {
		t.Fatalf("expected non-note maxa:// refs excluded from Outgoing, got a=%+v b=%+v", idx.Outgoing("a.md"), idx.Outgoing("b.md"))
	}

	// File lookup deduplicates identical (source, line, raw) and merges self scope.
	fileRes, err := idx.ReferencesByURI("maxa://file/lua/maxa/init.lua?line=99#L99")
	if err != nil {
		t.Fatal(err)
	}
	if fileRes.Canonical != "maxa://file/lua/maxa/init.lua" || fileRes.Count != 2 {
		t.Fatalf("fileRes = %+v", fileRes)
	}
	if fileRes.References[0].Source != "a.md" || fileRes.References[0].Title != "Note A" || fileRes.References[0].Line != 5 {
		t.Fatalf("unexpected fileRes[0]: %+v", fileRes.References[0])
	}
	if fileRes.References[1].Source != "b.md" || fileRes.References[1].Title != "b" || fileRes.References[1].Line != 4 {
		t.Fatalf("unexpected fileRes[1]: %+v", fileRes.References[1])
	}

	// Task lookup with ?tag=master merges untagged references and excludes tag=other and beta.
	taskRes, err := idx.ReferencesByURI("maxa://p/alpha/task/38?tag=master")
	if err != nil {
		t.Fatal(err)
	}
	if taskRes.Canonical != "maxa://task/38?tag=master" || taskRes.Count != 2 {
		t.Fatalf("taskRes = %+v", taskRes)
	}
	if taskRes.References[0].Source != "a.md" || taskRes.References[1].Source != "b.md" {
		t.Fatalf("taskRes order = %+v", taskRes.References)
	}
	// Querying without tag only hits untagged reference.
	untaggedRes, err := idx.ReferencesByURI("maxa://task/38")
	if err != nil {
		t.Fatal(err)
	}
	if untaggedRes.Count != 1 || untaggedRes.References[0].Source != "b.md" {
		t.Fatalf("untaggedRes = %+v", untaggedRes)
	}

	// Cross-project beta task does not collide with alpha.
	betaTaskRes, err := idx.ReferencesByURI("maxa://p/beta/task/38?tag=master")
	if err != nil {
		t.Fatal(err)
	}
	if betaTaskRes.Count != 1 || betaTaskRes.References[0].Source != "a.md" {
		t.Fatalf("betaTaskRes = %+v", betaTaskRes)
	}

	// Pipeline lookup matches references to any phase/tab.
	pipeRes, err := idx.ReferencesByURI("maxa://pipeline/launch-v2?phase=P1")
	if err != nil {
		t.Fatal(err)
	}
	if pipeRes.Canonical != "maxa://pipeline/launch-v2" || pipeRes.Count != 2 {
		t.Fatalf("pipeRes = %+v", pipeRes)
	}

	// git/diff with scope=commit&ref=...&plane=vault is also indexed under vault commit key.
	vaultCommitRes, err := idx.ReferencesByURI("maxa://git/commit/3ee3feb80?plane=vault")
	if err != nil {
		t.Fatal(err)
	}
	if vaultCommitRes.Count != 2 || vaultCommitRes.References[0].Source != "a.md" || vaultCommitRes.References[1].Source != "b.md" {
		t.Fatalf("vaultCommitRes = %+v", vaultCommitRes)
	}
	codeCommitRes, err := idx.ReferencesByURI("maxa://git/commit/3ee3feb80")
	if err != nil {
		t.Fatal(err)
	}
	if codeCommitRes.Count != 1 || codeCommitRes.References[0].Source != "a.md" {
		t.Fatalf("codeCommitRes = %+v", codeCommitRes)
	}

	// Long line context is safely rune-truncated.
	appRes, err := idx.ReferencesByURI("maxa://app/.maxa/drafts/demo/")
	if err != nil {
		t.Fatal(err)
	}
	if appRes.Count != 1 || !utf8.ValidString(appRes.References[0].Context) || utf8.RuneCountInString(appRes.References[0].Context) > maxMaxaContextRunes {
		t.Fatalf("appRes context invalid: %+v", appRes)
	}
	if !strings.HasSuffix(appRes.References[0].Context, "…") {
		t.Fatalf("expected truncated context ellipsis, got %q", appRes.References[0].Context)
	}

	// Chat, cron, ext normalization lookups.
	for _, tc := range []struct {
		uri, canon string
	}{
		{"maxa://chat/web:meeting:1?msg=m9", "maxa://chat/web:meeting:1"},
		{"maxa://cron/global:daily?run=r1", "maxa://cron/global:daily"},
		{"maxa://ext/global:mdxcn/catalog?item=callout&q=z", "maxa://ext/global:mdxcn/catalog?item=callout"},
	} {
		res, err := idx.ReferencesByURI(tc.uri)
		if err != nil {
			t.Fatalf("%s: %v", tc.uri, err)
		}
		if res.Canonical != tc.canon || res.Count != 1 || res.References[0].Source != "b.md" {
			t.Fatalf("%s -> %+v", tc.uri, res)
		}
	}

	// Invalid query returns ErrInvalidMaxaURI.
	if _, err := idx.ReferencesByURI("https://example.com"); !errors.Is(err, ErrInvalidMaxaURI) {
		t.Fatalf("expected ErrInvalidMaxaURI, got %v", err)
	}

	// Incremental disk edit updates inverted index without leaving stale hits.
	absB := filepath.Join(v.root, "b.md")
	if err := os.WriteFile(absB, []byte("Updated without links"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := v.Links()
	if err != nil {
		t.Fatal(err)
	}
	pipeAfter, err := after.ReferencesByURI("maxa://pipeline/launch-v2")
	if err != nil {
		t.Fatal(err)
	}
	if pipeAfter.Count != 1 || pipeAfter.References[0].Source != "a.md" {
		t.Fatalf("stale inverted index after edit: %+v", pipeAfter)
	}
	// Earlier snapshot stays immutable.
	if len(idx.MaxaURIByKey["maxa://pipeline/launch-v2"]) != 2 {
		t.Fatalf("refresh mutated earlier snapshot")
	}
}
