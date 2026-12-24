package vault

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestVaultSettingsViewAndAtlasRoundTrip(t *testing.T) {
	root := t.TempDir()
	v, err := New(root, Options{})
	if err != nil {
		t.Fatal(err)
	}

	// Absent Atlas / View must stay nil so unconfigured vaults do not get empty stubs.
	initial, err := v.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if initial.View != nil || initial.Atlas != nil {
		t.Fatalf("expected nil View/Atlas on fresh vault, got view=%+v atlas=%+v", initial.View, initial.Atlas)
	}

	// Explicit empty ExcludedPresets ([]string{}) must survive JSON round-trip as
	// non-nil empty slice, distinct from nil ("unset").
	f := false
	tr := true
	saved, err := v.SetSettings(VaultSettings{
		PrimaryNotesLocation: PrimaryNotesRoot,
		View: &VaultViewSettings{
			NoteSortOrder:        "title-asc",
			AssetSortOrder:       "used-desc",
			GroupByKind:          &f,
			TasksViewMode:        "kanban",
			KanbanGroupBy:        "status",
			KanbanFolderRoot:     "Projects",
			KanbanColumnTitles:   map[string]string{"status:todo": "To Do"},
			KanbanColumnOrder:    map[string][]string{"status": {"todo", "done"}},
			KanbanCardOrder:      map[string][]string{"status:todo": {"a.md\x000"}},
			KanbanStatuses:       []string{},
			AutoReveal:           &f,
			SystemFolderLabels:   map[string]any{"inbox": "Knowledge"},
			UnifiedSidebar:       &tr,
			SidebarNoteLabelMode: "filename",
		},
		Atlas: &AtlasVaultSettings{
			ExcludedPresets:   []string{},
			ExcludeGlobs:      []string{" archive/** ", "archive/**", ""},
			HideIsolatedNodes: &tr,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if saved.View == nil || saved.View.SidebarNoteLabelMode != "filename" {
		t.Fatalf("saved view missing sidebarNoteLabelMode: %+v", saved.View)
	}
	if saved.View.AutoReveal == nil || *saved.View.AutoReveal != false {
		t.Fatalf("saved view lost explicit false autoReveal: %+v", saved.View)
	}
	if saved.View.KanbanStatuses == nil || len(saved.View.KanbanStatuses) != 0 {
		t.Fatalf("saved view lost explicit empty kanbanStatuses: %#v", saved.View.KanbanStatuses)
	}
	if saved.Atlas == nil || saved.Atlas.ExcludedPresets == nil || len(saved.Atlas.ExcludedPresets) != 0 {
		t.Fatalf("saved atlas lost explicit empty excludedPresets slice: %+v", saved.Atlas)
	}
	if !reflect.DeepEqual(saved.Atlas.ExcludeGlobs, []string{"archive/**"}) {
		t.Fatalf("saved atlas excludeGlobs = %#v, want [archive/**]", saved.Atlas.ExcludeGlobs)
	}

	raw, err := os.ReadFile(v.settingsPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"excludedPresets": []`) {
		t.Fatalf("vault.json did not persist explicit empty excludedPresets array:\n%s", raw)
	}

	// Mutating returned slices/maps must not poison settingsCache.
	saved.Atlas.ExcludeGlobs[0] = "mutated/**"
	saved.View.KanbanColumnTitles["status:todo"] = "Mutated"

	reloaded, err := v.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Atlas == nil || reloaded.Atlas.ExcludedPresets == nil || len(reloaded.Atlas.ExcludedPresets) != 0 {
		t.Fatalf("reloaded atlas lost non-nil empty excludedPresets: %+v", reloaded.Atlas)
	}
	if !reflect.DeepEqual(reloaded.Atlas.ExcludeGlobs, []string{"archive/**"}) {
		t.Fatalf("cache was mutated via returned slice: %#v", reloaded.Atlas.ExcludeGlobs)
	}
	if reloaded.View == nil || reloaded.View.KanbanColumnTitles["status:todo"] != "To Do" {
		t.Fatalf("cache was mutated via returned view map: %+v", reloaded.View)
	}
	if reloaded.View.SidebarNoteLabelMode != "filename" {
		t.Fatalf("reloaded view lost sidebarNoteLabelMode: %+v", reloaded.View)
	}

	// Atlas with nil ExcludedPresets and only HideIsolatedNodes omits excludedPresets.
	onlyHide, err := v.SetSettings(VaultSettings{
		PrimaryNotesLocation: PrimaryNotesRoot,
		Atlas: &AtlasVaultSettings{
			ExcludedPresets:   nil,
			HideIsolatedNodes: &f,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if onlyHide.Atlas == nil || onlyHide.Atlas.ExcludedPresets != nil {
		t.Fatalf("unset excludedPresets became non-nil: %+v", onlyHide.Atlas)
	}
	raw, _ = os.ReadFile(v.settingsPath())
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	atlasMap, ok := decoded["atlas"].(map[string]any)
	if !ok {
		t.Fatalf("missing atlas object in vault.json: %s", raw)
	}
	if _, exists := atlasMap["excludedPresets"]; exists {
		t.Fatalf("unset excludedPresets should be omitted from JSON: %s", raw)
	}
}

func TestMermaidFirstClassDocumentsAndIsolation(t *testing.T) {
	v := maxaVault(t)

	mmdBody := "%%{init: {'theme': 'dark'}}%%\n%% title: Checkout Flow\nflowchart TD\n    A[[Subprocess]] --> B[Done]\n    style A fill:#f9f,stroke:#333\n    %% - [ ] comment task should be ignored\n"
	mermaidBody := "sequenceDiagram\n    Alice->>Bob: Hello #tag [[Target]]\n"

	if _, err := v.WriteNote("flows/checkout.mmd", mmdBody); err != nil {
		t.Fatal(err)
	}
	if _, err := v.WriteNote("flows/auth.mermaid", mermaidBody); err != nil {
		t.Fatal(err)
	}
	if _, err := v.WriteNote("Subprocess.md", "# Subprocess\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.WriteNote("Index.md", "See [[checkout.mmd]] and [[auth.mermaid]].\n"); err != nil {
		t.Fatal(err)
	}

	notes, err := v.ListNotes()
	if err != nil {
		t.Fatal(err)
	}
	mmdMeta, ok := findNoteMeta(notes, "flows/checkout.mmd")
	if !ok {
		t.Fatalf("checkout.mmd missing from ListNotes")
	}
	if mmdMeta.Type != "mermaid" {
		t.Errorf("mmd Type = %q, want mermaid", mmdMeta.Type)
	}
	if mmdMeta.Title != "checkout" {
		t.Errorf("mmd Title = %q, want stem checkout", mmdMeta.Title)
	}
	if mmdMeta.DisplayTitle != "Checkout Flow" {
		t.Errorf("mmd DisplayTitle = %q, want Checkout Flow", mmdMeta.DisplayTitle)
	}
	if len(mmdMeta.Tags) != 0 || len(mmdMeta.Wikilinks) != 0 || len(mmdMeta.AssetEmbeds) != 0 || mmdMeta.HasAttachments {
		t.Fatalf("mmd leaked markdown metadata: %+v", mmdMeta)
	}

	authMeta, ok := findNoteMeta(notes, "flows/auth.mermaid")
	if !ok {
		t.Fatalf("auth.mermaid missing from ListNotes")
	}
	if authMeta.Type != "mermaid" || authMeta.Title != "auth" || authMeta.DisplayTitle != "auth" {
		t.Fatalf("unexpected auth.mermaid meta: %+v", authMeta)
	}

	// Not listed as assets and rejected by asset operations.
	assets, err := v.ListAssets()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range assets {
		if strings.HasSuffix(a.Path, ".mmd") || strings.HasSuffix(a.Path, ".mermaid") {
			t.Fatalf("ListAssets leaked mermaid document: %s", a.Path)
		}
	}
	for _, forbidden := range []string{"flows/checkout.mmd", "flows/auth.mermaid"} {
		if _, err := v.RenameAsset(forbidden, "other.png"); err == nil {
			t.Errorf("RenameAsset accepted note file %s", forbidden)
		}
		if _, err := v.DeleteAsset(forbidden); err == nil {
			t.Errorf("DeleteAsset accepted note file %s", forbidden)
		}
	}
	if _, err := v.RenameAsset("flows/checkout.mmd", "x.mmd"); err == nil {
		t.Error("RenameAsset accepted .mmd")
	}
	if _, err := cleanAssetFilename("sketch.excalidraw"); err == nil {
		t.Error("cleanAssetFilename accepted .excalidraw")
	}
	if _, err := cleanAssetFilename("board.canvas"); err == nil {
		t.Error("cleanAssetFilename accepted .canvas")
	}
	if _, err := cleanAssetFilename("flow.mermaid"); err == nil {
		t.Error("cleanAssetFilename accepted .mermaid")
	}

	// Tasks scanner skips mermaid; full-text search indexes mermaid.
	tasks, err := v.ScanTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Fatalf("ScanTasks leaked tasks from mermaid: %+v", tasks)
	}
	matches, err := v.SearchText("Subprocess")
	if err != nil {
		t.Fatal(err)
	}
	sawMmdMatch := false
	for _, m := range matches {
		if m.Path == "flows/checkout.mmd" {
			sawMmdMatch = true
			if m.Title != "Checkout Flow" {
				t.Errorf("SearchText title = %q, want Checkout Flow", m.Title)
			}
		}
	}
	if !sawMmdMatch {
		t.Fatalf("SearchText missed flows/checkout.mmd: %+v", matches)
	}

	// Renaming Subprocess.md must NOT rewrite `A[[Subprocess]]` inside checkout.mmd!
	renameSub, err := v.RenameNote("Subprocess.md", "RenamedSub")
	if err != nil {
		t.Fatal(err)
	}
	for _, changed := range renameSub.ChangedFiles {
		if changed == "flows/checkout.mmd" {
			t.Fatalf("RenameNote rewrote syntax inside mermaid file")
		}
	}
	mmdAfter, err := v.ReadNote("flows/checkout.mmd")
	if err != nil {
		t.Fatal(err)
	}
	if mmdAfter.Body != mmdBody {
		t.Fatalf("mermaid body altered by markdown note rename:\n%s", mmdAfter.Body)
	}

	// Link index resolves inbound [[checkout.mmd]] and rewrites on mermaid rename!
	idx, err := v.Links()
	if err != nil {
		t.Fatal(err)
	}
	if got := idx.Backlinks("flows/checkout.mmd"); len(got) != 1 || got[0].Source != "Index.md" {
		t.Fatalf("backlinks to checkout.mmd = %+v", got)
	}
	if got := idx.Outgoing("flows/checkout.mmd"); len(got) != 0 {
		t.Fatalf("mermaid should have no outgoing markdown refs, got %+v", got)
	}

	renamedMmd, err := v.RenameNote("flows/checkout.mmd", "payment-flow")
	if err != nil {
		t.Fatal(err)
	}
	if renamedMmd.Path != "flows/payment-flow.mmd" {
		t.Fatalf("renamed path = %q, want flows/payment-flow.mmd", renamedMmd.Path)
	}
	indexAfter, err := v.ReadNote("Index.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(indexAfter.Body, "[[payment-flow.mmd]]") {
		t.Fatalf("Index.md did not update link to renamed .mmd: %q", indexAfter.Body)
	}

	// Move / Archive / Trash / Duplicate preserve .mermaid extension too.
	archived, err := v.ArchiveNote("flows/auth.mermaid")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(archived.Path, ".mermaid") {
		t.Fatalf("archive changed .mermaid extension: %q", archived.Path)
	}
	dup, err := v.DuplicateNote(archived.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(dup.Path, ".mermaid") {
		t.Fatalf("duplicate changed .mermaid extension: %q", dup.Path)
	}

	// CreateMermaid creates a .mmd diagram with valid seed body.
	created, err := v.CreateMermaid(FolderInbox, "Architecture", "diagrams")
	if err != nil {
		t.Fatal(err)
	}
	if created.Path != "diagrams/Architecture.mmd" || created.Type != "mermaid" {
		t.Fatalf("CreateMermaid = %+v", created)
	}
}

func TestQueryAssetsCacheFilteringSortingAndPagination(t *testing.T) {
	v := maxaVault(t)

	writeAsset(t, v.root, "assets/img2.png", "12")
	writeAsset(t, v.root, "assets/img10.png", "1234567890")
	writeAsset(t, v.root, "assets/diagram.svg", "<svg/>")
	writeAsset(t, v.root, "assets/spec.pdf", "%PDF-1.4")
	writeAsset(t, v.root, "assets/voice.mp3", "MP3DATA")
	writeAsset(t, v.root, "assets/clip.mp4", "MP4")
	writeAsset(t, v.root, "assets/data.csv", "a,b\n1,2\n")
	writeAsset(t, v.root, "a/dup.png", "dup1")
	writeAsset(t, v.root, "b/dup.png", "dup2")

	// Set distinct modtimes for deterministic updated sorting.
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	order := []string{
		"assets/img2.png",
		"assets/img10.png",
		"assets/diagram.svg",
		"assets/spec.pdf",
		"assets/voice.mp3",
		"assets/clip.mp4",
		"assets/data.csv",
		"a/dup.png",
		"b/dup.png",
	}
	for i, rel := range order {
		ts := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(filepath.Join(v.root, filepath.FromSlash(rel)), ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	// Notes referencing assets:
	// - img2.png referenced by NoteA (twice) and NoteB (markdown vault-rel from nested dir) -> usedCount 2
	// - spec.pdf referenced by NoteA and Board.canvas -> usedCount 2
	// - voice.mp3 referenced by NoteB (bare unique basename) -> usedCount 1
	// - dup.png bare embed in NoteA is ambiguous -> 0 for both a/dup.png and b/dup.png
	// - clip.mp4 referenced ONLY in trash -> usedCount 0
	maxaPut(t, v, "NoteA.md", "![[assets/img2.png]] ![[img2.png]] ![[spec.pdf]] ![[dup.png]]\n")
	maxaPut(t, v, "nested/NoteB.md", "![img](assets/img2.png) [audio](voice.mp3)\n")
	maxaPut(t, v, "Board.canvas", `{"nodes":[{"id":"1","type":"file","file":"assets/spec.pdf"}],"edges":[]}`)
	maxaPut(t, v, "trash/Trashed.md", "![[assets/clip.mp4]]\n")

	// Natural sort by name asc + pagination (limit=3).
	var collected []string
	cursor := ""
	for page := 0; page < 5; page++ {
		res, err := v.QueryAssets(AssetQueryOptions{
			Cursor: cursor,
			Limit:  3,
			Sort:   "name",
			Order:  "asc",
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Total != 9 {
			t.Fatalf("total = %d, want 9", res.Total)
		}
		if res.CountsByKind["image"] != 5 || res.CountsByKind["pdf"] != 1 || res.CountsByKind["audio"] != 1 || res.CountsByKind["video"] != 1 || res.CountsByKind["file"] != 1 || res.CountsByKind["svg"] != 1 {
			t.Fatalf("unexpected countsByKind: %+v", res.CountsByKind)
		}
		for _, item := range res.Items {
			collected = append(collected, item.Path)
		}
		if res.NextCursor == nil {
			break
		}
		cursor = *res.NextCursor
	}
	wantNameOrder := []string{
		"assets/clip.mp4",
		"assets/data.csv",
		"assets/diagram.svg",
		"a/dup.png",
		"b/dup.png",
		"assets/img2.png",
		"assets/img10.png",
		"assets/spec.pdf",
		"assets/voice.mp3",
	}
	if !reflect.DeepEqual(collected, wantNameOrder) {
		t.Fatalf("paginated natural name order =\n%v\nwant\n%v", collected, wantNameOrder)
	}

	// Filter by kind=pdf,audio and verify countsByKind still reflects all non-kind-filtered matches.
	filtered, err := v.QueryAssets(AssetQueryOptions{
		Kinds: []string{"pdf,audio"},
		Sort:  "used",
		Order: "desc",
	})
	if err != nil {
		t.Fatal(err)
	}
	if filtered.Total != 2 || len(filtered.Items) != 2 {
		t.Fatalf("filtered = %+v", filtered)
	}
	if filtered.Items[0].Path != "assets/spec.pdf" || filtered.Items[0].UsedCount != 2 || !reflect.DeepEqual(filtered.Items[0].UsedIn, []string{"Board.canvas", "NoteA.md"}) {
		t.Fatalf("first item = %+v, want spec.pdf with usedCount 2 and sorted usedIn", filtered.Items[0])
	}
	if filtered.Items[1].Path != "assets/voice.mp3" || filtered.Items[1].UsedCount != 1 || !reflect.DeepEqual(filtered.Items[1].UsedIn, []string{"nested/NoteB.md"}) {
		t.Fatalf("second item = %+v, want voice.mp3 with usedCount 1 and usedIn", filtered.Items[1])
	}
	if filtered.CountsByKind["image"] != 5 || filtered.CountsByKind["svg"] != 1 {
		t.Fatalf("countsByKind should stay unfiltered by kind: %+v", filtered.CountsByKind)
	}

	svgOnly, err := v.QueryAssets(AssetQueryOptions{Kinds: []string{"svg"}})
	if err != nil {
		t.Fatal(err)
	}
	if svgOnly.Total != 1 || len(svgOnly.Items) != 1 || svgOnly.Items[0].Path != "assets/diagram.svg" {
		t.Fatalf("svgOnly = %+v", svgOnly)
	}

	// Search by query + external disk edit detection without watcher.
	writeAsset(t, v.root, "assets/extra.png", "NEW")
	afterDrop, err := v.QueryAssets(AssetQueryOptions{Query: "extra"})
	if err != nil {
		t.Fatal(err)
	}
	if afterDrop.Total != 1 || len(afterDrop.Items) != 1 || afterDrop.Items[0].Path != "assets/extra.png" {
		t.Fatalf("external asset drop not reflected: %+v", afterDrop)
	}

	// Non-media asset referenced via vault-relative markdown link inside a nested note.
	writeAsset(t, v.root, "assets/report.docx", "DOCX")
	maxaPut(t, v, "specs/alpha-design.md", "See [Word报告](assets/report.docx)\n")
	docxRes, err := v.QueryAssets(AssetQueryOptions{Query: "report.docx"})
	if err != nil {
		t.Fatal(err)
	}
	if len(docxRes.Items) != 1 || docxRes.Items[0].UsedCount != 1 || !reflect.DeepEqual(docxRes.Items[0].UsedIn, []string{"specs/alpha-design.md"}) {
		t.Fatalf("report.docx QueryAssets = %+v", docxRes.Items)
	}

	// Also verify ListAssets shares UsedCount and UsedIn from linkSnapshot.
	allAssets, err := v.ListAssets()
	if err != nil {
		t.Fatal(err)
	}
	foundImg2 := false
	foundDocx := false
	for _, a := range allAssets {
		if a.Path == "assets/img2.png" {
			foundImg2 = true
			if a.UsedCount != 2 || !reflect.DeepEqual(a.UsedIn, []string{"NoteA.md", "nested/NoteB.md"}) {
				t.Fatalf("ListAssets img2 = %+v", a)
			}
		}
		if a.Path == "assets/report.docx" {
			foundDocx = true
			if a.UsedCount != 1 || !reflect.DeepEqual(a.UsedIn, []string{"specs/alpha-design.md"}) {
				t.Fatalf("ListAssets report.docx = %+v", a)
			}
		}
	}
	if !foundImg2 || !foundDocx {
		t.Fatalf("ListAssets missing expected assets: img2=%v docx=%v", foundImg2, foundDocx)
	}
}
