package httpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

var (
	extensionName    = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	requiresMetaPath = regexp.MustCompile(`^[a-zA-Z0-9_-]+(\.[a-zA-Z0-9_-]+)*$`)
)

func validExtensionName(s string) bool { return len(s) <= 64 && extensionName.MatchString(s) }
func validRequiresMeta(s string) bool  { return requiresMetaPath.MatchString(s) }

var (
	extensionHomeCardID     = regexp.MustCompile(`^[a-z0-9_-]+$`)
	extensionSettingGroupID = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	extensionSettingKey     = regexp.MustCompile(`^[a-zA-Z0-9_]{1,64}$`)
)

const (
	maxExtensionSettingFields = 64
)

type extensionSettingGroup struct {
	ID              string            `json:"id"`
	Title           string            `json:"title"`
	TitleI18n       map[string]string `json:"title_i18n,omitempty"`
	Description     string            `json:"description,omitempty"`
	DescriptionI18n map[string]string `json:"description_i18n,omitempty"`
}

type extensionSettingOption struct {
	Value     string            `json:"value"`
	Label     string            `json:"label"`
	LabelI18n map[string]string `json:"label_i18n,omitempty"`
}

type extensionSettingField struct {
	Key             string                   `json:"key"`
	Group           string                   `json:"group,omitempty"`
	Type            string                   `json:"type"`
	Title           string                   `json:"title"`
	TitleI18n       map[string]string        `json:"title_i18n,omitempty"`
	Description     string                   `json:"description,omitempty"`
	DescriptionI18n map[string]string        `json:"description_i18n,omitempty"`
	Scope           string                   `json:"scope,omitempty"`
	Hidden          *bool                    `json:"hidden,omitempty"`
	Default         json.RawMessage          `json:"default"`
	Control         string                   `json:"control,omitempty"`
	Options         []extensionSettingOption `json:"options,omitempty"`
	Min             *float64                 `json:"min,omitempty"`
	Max             *float64                 `json:"max,omitempty"`
	Step            *float64                 `json:"step,omitempty"`
	Unit            string                   `json:"unit,omitempty"`
	Integer         *bool                    `json:"integer,omitempty"`
	MaxLength       *int                     `json:"max_length,omitempty"`
	Placeholder     string                   `json:"placeholder,omitempty"`
	PlaceholderI18n map[string]string        `json:"placeholder_i18n,omitempty"`
}

type extensionSettings struct {
	Custom *bool                   `json:"custom,omitempty"`
	Groups []extensionSettingGroup `json:"groups,omitempty"`
	Fields []extensionSettingField `json:"fields,omitempty"`
}

type extensionView struct {
	ID          string            `json:"id"`
	Title       string            `json:"title"`
	TitleI18n   map[string]string `json:"title_i18n,omitempty"`
	Slot        string            `json:"slot,omitempty"`
	GlobalVault *bool             `json:"global_vault,omitempty"`
}
type extensionHomeCard struct {
	ID             string            `json:"id"`
	Title          string            `json:"title"`
	TitleI18n      map[string]string `json:"title_i18n,omitempty"`
	Workspaces     []string          `json:"workspaces"`
	Size           string            `json:"size,omitempty"`
	Order          *int              `json:"order,omitempty"`
	DefaultVisible *bool             `json:"default_visible,omitempty"`
	TargetView     string            `json:"target_view"`
}
type extensionCreateAction struct {
	Kind                   string            `json:"kind"`
	View                   string            `json:"view,omitempty"`
	Query                  map[string]string `json:"query,omitempty"`
	Prompt                 string            `json:"prompt,omitempty"`
	RequirePrimaryCheckout *bool             `json:"require_primary_checkout,omitempty"`
}
type extensionCreateItem struct {
	ID              string                `json:"id"`
	Title           string                `json:"title"`
	TitleI18n       map[string]string     `json:"title_i18n,omitempty"`
	Description     string                `json:"description,omitempty"`
	DescriptionI18n map[string]string     `json:"description_i18n,omitempty"`
	Group           string                `json:"group,omitempty"`
	Icon            string                `json:"icon,omitempty"`
	Workspaces      []string              `json:"workspaces"`
	Order           *int                  `json:"order,omitempty"`
	When            string                `json:"when,omitempty"`
	Action          extensionCreateAction `json:"action"`
}
type extensionService struct {
	Command []string `json:"command"`
	Health  string   `json:"health,omitempty"`
}
type extensionManifest struct {
	Scope        string                `json:"scope,omitempty"`
	GlobalVault  bool                  `json:"global_vault,omitempty"`
	RequiresMeta string                `json:"requires_meta,omitempty"`
	Schema       int                   `json:"schema"`
	Title        string                `json:"title"`
	TitleI18n    map[string]string     `json:"title_i18n,omitempty"`
	Module       string                `json:"module"`
	Styles       []string              `json:"styles,omitempty"`
	Views        []extensionView       `json:"views"`
	HomeCards    []extensionHomeCard   `json:"home_cards,omitempty"`
	CreateItems  []extensionCreateItem `json:"create_items,omitempty"`
	Settings     *extensionSettings    `json:"settings,omitempty"`
	Order        *int                  `json:"order,omitempty"`
	Service      *extensionService     `json:"service,omitempty"`
}
type extension struct {
	lifetime           context.Context
	Scope              string `json:"scope,omitempty"`
	GlobalVault        bool   `json:"global_vault,omitempty"`
	OwnerProjectID     string `json:"owner_project_id,omitempty"`
	logDir             string
	instanceKey        string
	Name               string                `json:"name"`
	Source             string                `json:"source"`
	Title              string                `json:"title,omitempty"`
	TitleI18n          map[string]string     `json:"title_i18n,omitempty"`
	Views              []extensionView       `json:"views,omitempty"`
	HomeCards          []extensionHomeCard   `json:"home_cards,omitempty"`
	CreateItems        []extensionCreateItem `json:"create_items,omitempty"`
	Settings           *extensionSettings    `json:"settings,omitempty"`
	Module             string                `json:"module,omitempty"`
	Styles             []string              `json:"styles"`
	Service            bool                  `json:"service"`
	Order              *int                  `json:"order,omitempty"`
	Version            string                `json:"version,omitempty"`
	Error              *string               `json:"error"`
	manifest           extensionManifest
	root, web, project string
	policyRoot         string
}

// Invalid entries deliberately have only the three public fields.
func (e extension) MarshalJSON() ([]byte, error) {
	if e.Error != nil {
		return json.Marshal(struct {
			Name           string  `json:"name"`
			Source         string  `json:"source"`
			Error          *string `json:"error"`
			Scope          string  `json:"scope,omitempty"`
			OwnerProjectID string  `json:"owner_project_id,omitempty"`
		}{e.Name, e.Source, e.Error, e.Scope, e.OwnerProjectID})
	}
	type plain extension
	return json.Marshal(plain(e))
}
func extensionPath(path string) bool {
	if path == "" || strings.ContainsAny(path, "\\\x00") || filepath.IsAbs(path) {
		return false
	}
	for _, p := range strings.Split(path, "/") {
		if p == ".." {
			return false
		}
	}
	return true
}
func extensionFile(web, path string) (*os.File, error) {
	if !extensionPath(path) {
		return nil, os.ErrNotExist
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(web, path))
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(web, resolved)
	if err != nil || !extensionPath(relative) {
		return nil, os.ErrNotExist
	}
	root, err := os.OpenRoot(web)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(relative)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, os.ErrNotExist
	}
	return f, nil
}
func readExtension(name, source, root, project string) extension {
	e := extension{Name: name, Source: source, project: project, Styles: []string{}}
	invalid := func(msg string) extension { e.Error = &msg; return e }
	physical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return invalid("package unavailable")
	}
	e.root = physical
	e.web = filepath.Join(physical, "web")
	resolvedWeb, webErr := filepath.EvalSymlinks(e.web)
	if webErr != nil || resolvedWeb != e.web {
		return invalid("web root must stay inside package")
	}
	// Resolve files using OpenRoot, not lexical checks followed by an unconfined open.
	rawFile, err := extensionFile(e.web, "extension.json")
	if err != nil {
		return invalid("manifest unavailable or outside web root")
	}
	raw, err := io.ReadAll(rawFile)
	rawFile.Close()
	if err != nil {
		return invalid("manifest unreadable")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&e.manifest); err != nil {
		return invalid("invalid manifest JSON or fields")
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return invalid("invalid manifest JSON")
	}
	m := &e.manifest
	if m.Scope != "" && m.Scope != "project" && m.Scope != "singleton" {
		return invalid("invalid extension scope")
	}
	if m.Schema != 1 || strings.TrimSpace(m.Title) == "" || !extensionPath(m.Module) || (filepath.Ext(m.Module) != ".js" && filepath.Ext(m.Module) != ".mjs") || len(m.Views) == 0 {
		return invalid("invalid schema, title, module or views")
	}
	// Explicit null is not an optional array/object; schema 1 accepts only declared types.
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if !extensionFields(fields, "schema", "title", "title_i18n", "module", "styles", "views", "home_cards", "create_items", "settings", "order", "service", "scope", "requires_meta", "global_vault") {
		return invalid("invalid manifest fields")
	}
	var viewFields []map[string]json.RawMessage
	_ = json.Unmarshal(fields["views"], &viewFields)
	effectiveScopeForViews := m.Scope
	if effectiveScopeForViews == "" {
		effectiveScopeForViews = "project"
	}
	for i, view := range viewFields {
		if !extensionFields(view, "id", "title", "title_i18n", "slot", "global_vault") {
			return invalid("invalid view fields")
		}
		if rawI18n, ok := view["title_i18n"]; ok && !validTitleI18n(rawI18n, m.Views[i].TitleI18n) {
			return invalid("invalid view title_i18n")
		}
		if rawSlot, ok := view["slot"]; ok {
			if bytes.Equal(bytes.TrimSpace(rawSlot), []byte("null")) {
				return invalid("invalid view slot")
			}
			slot := m.Views[i].Slot
			if slot != "tab" && slot != "sidebar" && slot != "workbench" {
				return invalid("invalid view slot")
			}
			if (slot == "sidebar" || slot == "workbench") && effectiveScopeForViews != "project" {
				return invalid(slot + " views require project scope")
			}
		}
		if rawGV, ok := view["global_vault"]; ok {
			if bytes.Equal(bytes.TrimSpace(rawGV), []byte("null")) {
				return invalid("invalid view global_vault")
			}
			if effectiveScopeForViews != "project" {
				return invalid("view global_vault is only allowed for project scope")
			}
		}
	}
	if m.Order != nil && (*m.Order < 0 || *m.Order > 10000) {
		return invalid("order must be an integer from 0 to 10000")
	}
	for _, k := range []string{"title_i18n", "styles", "home_cards", "create_items", "settings", "service", "order", "scope", "requires_meta", "global_vault"} {
		if v, ok := fields[k]; ok && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return invalid("invalid " + k)
		}
	}
	if rawI18n, ok := fields["title_i18n"]; ok && !validTitleI18n(rawI18n, m.TitleI18n) {
		return invalid("invalid title_i18n")
	}
	if _, hasGlobalVault := fields["global_vault"]; hasGlobalVault {
		effectiveScope := m.Scope
		if effectiveScope == "" {
			effectiveScope = "project"
		}
		if effectiveScope != "project" {
			return invalid("global_vault is only allowed for project scope")
		}
	}
	if _, hasRequiresMeta := fields["requires_meta"]; hasRequiresMeta {
		effectiveScope := m.Scope
		if effectiveScope == "" {
			effectiveScope = "project"
		}
		if effectiveScope != "project" {
			return invalid("requires_meta is only allowed for project scope")
		}
		if !validRequiresMeta(m.RequiresMeta) {
			return invalid("invalid requires_meta key path")
		}
	}
	seen := map[string]bool{}
	viewGlobalVault := map[string]bool{}
	for _, v := range m.Views {
		if !validExtensionName(v.ID) || seen[v.ID] || strings.TrimSpace(v.Title) == "" {
			return invalid("invalid or duplicate view")
		}
		seen[v.ID] = true
		viewGlobalVault[v.ID] = v.GlobalVault == nil || *v.GlobalVault
	}
	if rawCards, hasCards := fields["home_cards"]; hasCards {
		var cardFields []map[string]json.RawMessage
		if err := json.Unmarshal(rawCards, &cardFields); err != nil {
			return invalid("invalid home_cards")
		}
		if len(cardFields) != len(m.HomeCards) {
			return invalid("invalid home_cards")
		}
		seenCards := map[string]bool{}
		for i, card := range cardFields {
			if !extensionFields(card, "id", "title", "title_i18n", "workspaces", "size", "order", "default_visible", "target_view") {
				return invalid("invalid home_card fields")
			}
			for _, k := range []string{"title_i18n", "size", "order", "default_visible"} {
				if v, ok := card[k]; ok && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
					return invalid("invalid home_card " + k)
				}
			}
			hc := &m.HomeCards[i]
			if !extensionHomeCardID.MatchString(hc.ID) || seenCards[hc.ID] || strings.TrimSpace(hc.Title) == "" {
				return invalid("invalid or duplicate home_card")
			}
			seenCards[hc.ID] = true
			if rawI18n, ok := card["title_i18n"]; ok && !validTitleI18n(rawI18n, hc.TitleI18n) {
				return invalid("invalid home_card title_i18n")
			}
			if len(hc.Workspaces) == 0 {
				return invalid("invalid home_card workspaces")
			}
			seenWS := map[string]bool{}
			for _, ws := range hc.Workspaces {
				if ws != "global" && ws != "project" {
					return invalid("invalid home_card workspace")
				}
				if seenWS[ws] {
					return invalid("duplicate home_card workspace")
				}
				seenWS[ws] = true
				if effectiveScopeForViews == "singleton" && ws == "project" {
					return invalid("singleton home_cards cannot target project workspace")
				}
				if effectiveScopeForViews == "project" && !m.GlobalVault && ws == "global" {
					return invalid("project home_cards without global_vault cannot target global workspace")
				}
			}
			if rawSize, ok := card["size"]; ok {
				if len(bytes.TrimSpace(rawSize)) == 0 || (hc.Size != "sm" && hc.Size != "md" && hc.Size != "lg") {
					return invalid("invalid home_card size")
				}
			}
			if hc.Order != nil && (*hc.Order < 0 || *hc.Order > 10000) {
				return invalid("home_card order must be an integer from 0 to 10000")
			}
			if strings.TrimSpace(hc.TargetView) == "" || !seen[hc.TargetView] {
				return invalid("home_card target_view must match a declared view")
			}
		}
	}
	if rawCreateItems, hasCreateItems := fields["create_items"]; hasCreateItems {
		if errMsg := validateCreateItems(rawCreateItems, m.CreateItems, effectiveScopeForViews, m.GlobalVault, seen, viewGlobalVault); errMsg != "" {
			return invalid(errMsg)
		}
	}
	if rawSettings, hasSettings := fields["settings"]; hasSettings {
		if errMsg := validateExtensionSettings(rawSettings, m.Settings, effectiveScopeForViews); errMsg != "" {
			return invalid(errMsg)
		}
	}
	if m.Service != nil {
		if len(m.Service.Command) == 0 {
			return invalid("invalid service command")
		}
		for _, arg := range m.Service.Command {
			if strings.TrimSpace(arg) == "" || strings.ContainsRune(arg, 0) {
				return invalid("invalid service command")
			}
		}
		if m.Service.Health == "" {
			m.Service.Health = "/health"
		}
		var serviceFields map[string]json.RawMessage
		_ = json.Unmarshal(fields["service"], &serviceFields)
		if !extensionFields(serviceFields, "command", "health") {
			return invalid("invalid service fields")
		}
		if raw, ok := serviceFields["health"]; ok && (bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || bytes.Equal(bytes.TrimSpace(raw), []byte(`""`))) {
			return invalid("invalid service health path")
		}
		healthURL, healthErr := url.ParseRequestURI(m.Service.Health)
		if healthErr != nil || healthURL.IsAbs() || healthURL.Host != "" {
			return invalid("invalid service health path")
		}
		if !strings.HasPrefix(m.Service.Health, "/") || strings.HasPrefix(m.Service.Health, "//") || strings.ContainsAny(m.Service.Health, "#\r\n") {
			return invalid("invalid service health path")
		}
	}
	hash := sha256.New()
	hash.Write(raw)
	for i, path := range append([]string{m.Module}, m.Styles...) {
		if i > 0 && filepath.Ext(path) != ".css" {
			return invalid("invalid stylesheet path")
		}
		f, err := extensionFile(e.web, path)
		if err != nil {
			return invalid("module or stylesheet unavailable or outside web root")
		}
		st, err := f.Stat()
		f.Close()
		if err != nil {
			return invalid("module or stylesheet unreadable")
		}
		fmt.Fprintf(hash, "\x00%d\x00%d", st.Size(), st.ModTime().UnixNano())
	}
	if m.Scope == "" {
		m.Scope = "project"
	}
	e.Scope = m.Scope
	e.GlobalVault = m.GlobalVault
	e.Order = m.Order
	e.Title = m.Title
	e.TitleI18n = m.TitleI18n
	e.Views = m.Views
	e.HomeCards = m.HomeCards
	e.CreateItems = m.CreateItems
	e.Settings = m.Settings
	e.Service = m.Service != nil
	e.Version = fmt.Sprintf("%x", hash.Sum(nil))[:12]
	base := "/api/ext/" + name + "/web/"
	e.Module = base + escapeExtensionPath(m.Module)
	for _, p := range m.Styles {
		e.Styles = append(e.Styles, base+escapeExtensionPath(p))
	}
	return e
}
func discoverExtensionRoot(root, source, project string, omitted ...map[string]bool) map[string]extension {
	selected := map[string]extension{}
	if root == "" {
		return selected
	}
	entries, _ := os.ReadDir(root)
	for _, entry := range entries {
		name := entry.Name()
		if (!entry.IsDir() && entry.Type()&os.ModeSymlink == 0) || !validExtensionName(name) {
			continue
		}
		if len(omitted) > 0 && omitted[0][name] {
			continue
		}
		pkg := filepath.Join(root, name)
		if _, err := os.Lstat(filepath.Join(pkg, "web", "extension.json")); os.IsNotExist(err) {
			continue
		}
		selected[name] = readExtension(name, source, pkg, project)
	}
	return selected
}

// discoverExtensionRoots scans ordered roots (index 0 = highest priority, e.g. user:builtin),
// so earlier roots deterministically override later ones by package name.
func discoverExtensionRoots(roots []string, source, project string, omitted ...map[string]bool) map[string]extension {
	selected := map[string]extension{}
	for i := len(roots) - 1; i >= 0; i-- {
		for name, ext := range discoverExtensionRoot(roots[i], source, project, omitted...) {
			selected[name] = ext
		}
	}
	return selected
}
func extensionError(e extension, msg string) extension { e.Error = &msg; return e }
func readVaultMetaDoc(vaultRoot string) *yaml.Node {
	root, err := os.OpenRoot(vaultRoot)
	if err != nil {
		return nil
	}
	defer root.Close()
	info, err := root.Lstat("_meta.yaml")
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	raw, err := root.ReadFile("_meta.yaml")
	if err != nil {
		return nil
	}
	doc, err := activityMetadata(raw)
	if err != nil {
		return nil
	}
	return doc
}
func metaHasNonEmptyString(doc *yaml.Node, path string) bool {
	if doc == nil || !validRequiresMeta(path) {
		return false
	}
	cur := doc
	for _, seg := range strings.Split(path, ".") {
		next, err := metadataValue(cur, seg)
		if err != nil || next == nil {
			return false
		}
		cur = next
	}
	return cur.Kind == yaml.ScalarNode && cur.ShortTag() == "!!str" && strings.TrimSpace(cur.Value) != ""
}
func (s *Server) discoverExtensions() ([]extension, error) {
	if s.host != nil && s.projectID == "" {
		return s.host.globalExtensions()
	}
	cfg := s.currentConfig()
	vaultRoot := s.currentVault().Root()
	// Preserve the configured Maxa ownership before resolving aliases. A moved
	// or symlinked .maxa must fail closed, not turn into an unmanaged Vault.
	controlled := cfg.MultiProject || filepath.Base(filepath.Clean(vaultRoot)) == ".maxa"
	project := filepath.Dir(vaultRoot)
	if physical, err := filepath.EvalSymlinks(project); err == nil {
		project = physical
	}
	if physical, err := filepath.EvalSymlinks(vaultRoot); err == nil {
		vaultRoot = physical
	}
	if !controlled {
		project = filepath.Dir(vaultRoot)
	}
	exported := map[string]bool{}
	if cfg.MultiProject {
		s.host.mu.Lock()
		if s.host.registry.MotherProjectID == s.projectID {
			for _, name := range s.host.registry.SingletonExports {
				exported[name] = true
			}
		}
		s.host.mu.Unlock()
	}
	var policy appliedAbilityPolicy
	policyRoot := ""
	if controlled {
		policyRoot = project
		var err error
		policy, err = s.extensions.reconcilePolicy(project)
		if err != nil {
			return nil, err
		}
	}
	omitted := map[string]bool{}
	for _, name := range policy.Disabled {
		omitted[name] = true
	}
	for name := range exported {
		omitted[name] = true
	}
	selected := discoverExtensionRoots(cfg.EffectiveExtensionsGlobalRoots(), "global", project, omitted)
	if cfg.MultiProject {
		for name, e := range selected {
			if e.Scope == "singleton" || exported[name] {
				delete(selected, name)
			}
		}
	}
	for name, e := range discoverExtensionRoot(filepath.Join(vaultRoot, "abilities"), "project", project, omitted) {
		// Export identity, not the mutable manifest, owns this namespace until
		// an explicit revoke. A damaged/changed export cannot become project-local.
		if exported[name] {
			continue
		}
		if cfg.MultiProject && e.Scope == "singleton" {
			e = extensionError(e, "project singleton is not an explicitly exported mother-project extension")
		}
		selected[name] = e
	}
	var (
		metaLoaded bool
		metaDoc    *yaml.Node
	)
	metaSatisfied := func(path string) bool {
		if !metaLoaded {
			metaLoaded = true
			metaDoc = readVaultMetaDoc(vaultRoot)
		}
		return metaHasNonEmptyString(metaDoc, path)
	}
	out := make([]extension, 0, len(selected))
	for _, e := range selected {
		e.policyRoot = policyRoot
		if !cfg.MultiProject && e.Scope == "singleton" {
			e = extensionError(e, "singleton requires a multi-project host")
		}
		if e.Error == nil && e.Scope == "project" && e.manifest.RequiresMeta != "" && !metaSatisfied(e.manifest.RequiresMeta) {
			continue
		}
		e.instanceKey = "project\x00" + s.projectID + "\x00" + e.Name
		e.lifetime = s.runtimeCtx
		if !cfg.MultiProject {
			e.instanceKey = project + "\x00" + e.Name
		}
		// Legacy URLs deliberately keep their established base-relative shape.
		if cfg.MultiProject {
			e = s.extensionURLs(e)
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
func (s *Server) extensionURLs(e extension) extension {
	base := s.workspaceBase() + "/api/ext/" + e.Name + "/web/"
	if e.Error == nil {
		e.Module = base + escapeExtensionPath(e.manifest.Module)
		e.Styles = []string{}
		for _, p := range e.manifest.Styles {
			e.Styles = append(e.Styles, base+escapeExtensionPath(p))
		}
	}
	return e
}
func (h *multiProjectHost) globalExtensions() ([]extension, error) {
	_ = h.reload()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return []extension{}, nil
	}
	owner := h.entries[h.registry.MotherProjectID]
	var policy appliedAbilityPolicy
	var policyErr error
	omitted := map[string]bool{}
	if len(h.registry.SingletonExports) > 0 && owner != nil && projectAvailable(owner) == "" {
		policy, policyErr = h.server.extensions.reconcilePolicy(owner.ProjectRoot)
		for _, name := range h.registry.SingletonExports {
			if policyErr != nil || policy.prohibits(name) {
				// The selected mother identity owns even a forbidden name. Never
				// reveal a same-name global source or its manifest errors.
				omitted[name] = true
			}
		}
	}
	globalVaultRoot := ""
	if gv := h.server.currentVault(); gv != nil {
		globalVaultRoot = gv.Root()
	}
	selected := discoverExtensionRoots(h.server.Config.EffectiveExtensionsGlobalRoots(), "global", "", omitted)
	for name, e := range selected {
		isGlobalVaultExt := globalVaultRoot != "" && e.GlobalVault
		if e.Scope != "singleton" && !isGlobalVaultExt && e.Error == nil {
			delete(selected, name)
			continue
		}
		if isGlobalVaultExt && e.Scope != "singleton" && e.Error == nil {
			filteredViews := make([]extensionView, 0, len(e.Views))
			allowedViews := map[string]bool{}
			for _, v := range e.Views {
				if v.GlobalVault != nil && !*v.GlobalVault {
					continue
				}
				filteredViews = append(filteredViews, v)
				allowedViews[v.ID] = true
			}
			if len(filteredViews) == 0 {
				delete(selected, name)
				continue
			}
			e.Views = filteredViews
			if len(e.CreateItems) > 0 {
				filteredItems := make([]extensionCreateItem, 0, len(e.CreateItems))
				for _, item := range e.CreateItems {
					if !containsName(item.Workspaces, "global") {
						continue
					}
					if item.Action.View != "" && !allowedViews[item.Action.View] {
						continue
					}
					filteredItems = append(filteredItems, item)
				}
				if len(filteredItems) == 0 {
					e.CreateItems = nil
				} else {
					e.CreateItems = filteredItems
				}
			}
			selected[name] = e
		}
	}
	for _, name := range h.registry.SingletonExports {
		if omitted[name] {
			continue
		}
		e := extension{Name: name, Source: "project", Scope: "singleton", OwnerProjectID: h.registry.MotherProjectID}
		if owner == nil || projectAvailable(owner) != "" {
			e = extensionError(e, "mother project unavailable")
		} else {
			e = readExtension(name, "project", filepath.Join(owner.ProjectRoot, ".maxa", "abilities", name), owner.ProjectRoot)
			e.OwnerProjectID = owner.ProjectID
			e.policyRoot = owner.ProjectRoot
			if e.Error == nil && e.Scope != "singleton" {
				e = extensionError(e, "exported extension must declare singleton scope")
			}
		}
		if old, ok := selected[name]; ok {
			e = extensionError(e, "singleton source conflict")
			_ = old
		}
		selected[name] = e
	}
	out := make([]extension, 0, len(selected))
	for _, e := range selected {
		isGlobalVaultExt := e.Error == nil && globalVaultRoot != "" && e.GlobalVault && e.Scope != "singleton"
		if isGlobalVaultExt {
			e.project = globalVaultRoot
			e.policyRoot = ""
			e.instanceKey = "global_vault\x00" + e.Name
		} else {
			e.instanceKey = "singleton\x00" + e.Name
		}
		e.logDir = filepath.Join(filepath.Dir(h.server.Config.ProjectsFile), "web-extensions")
		if e.Error == nil && e.Source == "global" && e.Scope == "singleton" && e.manifest.Service != nil {
			for _, arg := range e.manifest.Service.Command {
				if strings.Contains(arg, "{project_root}") {
					e = extensionError(e, "global singleton cannot use {project_root}")
					break
				}
			}
		}
		if e.Error != nil {
			h.revokeSingletonLocked(e.Name)
		} else {
			identity := e.Source + "\x00" + e.OwnerProjectID + "\x00" + e.project + "\x00" + e.root + "\x00" + e.Version
			lease, ok := h.singletons[e.Name]
			if ok && lease.identity != identity {
				h.revokeSingletonLocked(e.Name)
				ok = false
			}
			if !ok {
				ctx, cancel := context.WithCancel(context.Background())
				lease = singletonLease{identity: identity, instanceKey: e.instanceKey, ctx: ctx, cancel: cancel}
				h.singletons[e.Name] = lease
			}
			e.lifetime = lease.ctx
		}
		out = append(out, h.server.extensionURLs(e))
	}
	for name := range h.singletons {
		if _, ok := selected[name]; !ok {
			h.revokeSingletonLocked(name)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, policyErr
}

// Live registry edits reject new export mistakes without replacing the last
// effective snapshot. A package becoming invalid afterwards remains an error.
func (h *multiProjectHost) validateExportUpdate(reg ProjectRegistry, entries map[string]*projectEntry) error {
	global := discoverExtensionRoots(h.server.Config.EffectiveExtensionsGlobalRoots(), "global", "")
	owner := entries[reg.MotherProjectID]
	for _, name := range reg.SingletonExports {
		if containsName(h.registry.SingletonExports, name) && h.registry.MotherProjectID == reg.MotherProjectID {
			continue
		}
		if e, ok := global[name]; ok && (e.Scope == "singleton" || e.Error != nil) {
			return fmt.Errorf("singleton source conflict: %s", name)
		}
		if owner == nil || projectAvailable(owner) != "" {
			return fmt.Errorf("mother project unavailable")
		}
		e := readExtension(name, "project", filepath.Join(owner.ProjectRoot, ".maxa", "abilities", name), owner.ProjectRoot)
		if e.Error != nil || e.Scope != "singleton" {
			return fmt.Errorf("invalid singleton export: %s", name)
		}
	}
	return nil
}
func (s *Server) listExtensions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	extensions, err := s.discoverExtensions()
	if err != nil {
		if s.host != nil && s.projectID == "" {
			// A broken mother policy does not remove unrelated global singletons.
			writeJSON(w, 200, map[string]any{"extensions": extensions, "errors": []string{err.Error()}})
		} else {
			writeJSON(w, 503, map[string]any{"extensions": []extension{}, "error": err.Error()})
		}
		return
	}
	writeJSON(w, 200, map[string]any{"extensions": extensions})
}
func (s *Server) selectedExtension(name string) (extension, error) {
	extensions, err := s.discoverExtensions()
	for _, e := range extensions {
		if e.Name == name && e.Error == nil {
			if policyErr := checkExtensionPolicy(e); policyErr != nil {
				if e.policyRoot != "" {
					_, _ = s.extensions.reconcilePolicy(e.policyRoot)
				}
				return extension{}, policyErr
			}
			return e, nil
		}
	}
	if err != nil {
		return extension{}, err
	}
	return extension{}, os.ErrNotExist
}
func extensionUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if errors.Is(err, errExtensionPolicy) {
		writeJSON(w, 503, map[string]string{"error": err.Error()})
		return
	}
	http.NotFound(w, r)
}
func (s *Server) extensionStatic(w http.ResponseWriter, r *http.Request) {
	e, err := s.selectedExtension(chi.URLParam(r, "name"))
	if err != nil {
		extensionUnavailable(w, r, err)
		return
	}
	path, err := extensionRoutePath(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f, err := extensionFile(e.web, path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".mjs") {
		w.Header().Set("Content-Type", "text/javascript")
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, path, st.ModTime(), f)
}

func escapeExtensionPath(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func validateCreateItems(rawCreateItems json.RawMessage, items []extensionCreateItem, effectiveScope string, globalVault bool, declaredViews map[string]bool, viewGlobalVault map[string]bool) string {
	var itemFields []map[string]json.RawMessage
	if err := json.Unmarshal(rawCreateItems, &itemFields); err != nil {
		return "invalid create_items"
	}
	if len(itemFields) != len(items) {
		return "invalid create_items"
	}
	seenItems := map[string]bool{}
	for i, item := range itemFields {
		if !extensionFields(item, "id", "title", "title_i18n", "description", "description_i18n", "group", "icon", "workspaces", "order", "when", "action") {
			return "invalid create_item fields"
		}
		for _, k := range []string{"id", "title", "title_i18n", "description", "description_i18n", "group", "icon", "workspaces", "order", "when", "action"} {
			if v, ok := item[k]; ok && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				return "invalid create_item " + k
			}
		}
		ci := &items[i]
		if !validExtensionName(ci.ID) || seenItems[ci.ID] || strings.TrimSpace(ci.Title) == "" {
			return "invalid or duplicate create_item"
		}
		seenItems[ci.ID] = true
		if rawI18n, ok := item["title_i18n"]; ok && !validTitleI18n(rawI18n, ci.TitleI18n) {
			return "invalid create_item title_i18n"
		}
		if rawDescI18n, ok := item["description_i18n"]; ok && !validTitleI18n(rawDescI18n, ci.DescriptionI18n) {
			return "invalid create_item description_i18n"
		}
		if _, ok := item["group"]; ok {
			switch ci.Group {
			case "collaboration", "knowledge", "automation", "project", "domain":
			default:
				return "invalid create_item group"
			}
		} else {
			ci.Group = "domain"
		}
		if _, ok := item["icon"]; ok {
			if strings.TrimSpace(ci.Icon) == "" || !declaredViews[ci.Icon] {
				return "create_item icon must match a declared view"
			}
		}
		if len(ci.Workspaces) == 0 {
			return "invalid create_item workspaces"
		}
		seenWS := map[string]bool{}
		targetsGlobal := false
		for _, ws := range ci.Workspaces {
			if ws != "global" && ws != "project" {
				return "invalid create_item workspace"
			}
			if seenWS[ws] {
				return "duplicate create_item workspace"
			}
			seenWS[ws] = true
			if ws == "global" {
				targetsGlobal = true
			}
			if effectiveScope == "singleton" && ws == "project" {
				return "singleton create_items cannot target project workspace"
			}
			if effectiveScope == "project" && !globalVault && ws == "global" {
				return "project create_items without global_vault cannot target global workspace"
			}
		}
		if _, ok := item["order"]; ok {
			if ci.Order == nil || *ci.Order < 0 || *ci.Order > 10000 {
				return "create_item order must be an integer from 0 to 10000"
			}
		} else {
			defaultOrder := 1000
			ci.Order = &defaultOrder
		}
		if _, ok := item["when"]; ok {
			switch ci.When {
			case "always", "writable", "git_repo":
			default:
				return "invalid create_item when"
			}
		} else {
			ci.When = "writable"
		}
		rawAction, hasAction := item["action"]
		if !hasAction {
			return "invalid create_item action"
		}
		var actionFields map[string]json.RawMessage
		if err := json.Unmarshal(rawAction, &actionFields); err != nil || actionFields == nil {
			return "invalid create_item action"
		}
		if rawKind, ok := actionFields["kind"]; !ok || bytes.Equal(bytes.TrimSpace(rawKind), []byte("null")) {
			return "invalid create_item action kind"
		}
		switch ci.Action.Kind {
		case "open_view":
			if !extensionFields(actionFields, "kind", "view", "query") {
				return "invalid create_item action fields"
			}
			for _, k := range []string{"view", "query"} {
				if v, ok := actionFields[k]; ok && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
					return "invalid create_item action " + k
				}
			}
			if strings.TrimSpace(ci.Action.View) == "" || !declaredViews[ci.Action.View] {
				return "create_item action view must match a declared view"
			}
			if rawQuery, ok := actionFields["query"]; ok && !validQueryMap(rawQuery, ci.Action.Query) {
				return "invalid create_item action query"
			}
		case "chat_draft":
			if !extensionFields(actionFields, "kind", "prompt", "require_primary_checkout", "view", "query") {
				return "invalid create_item action fields"
			}
			for _, k := range []string{"prompt", "require_primary_checkout", "view", "query"} {
				if v, ok := actionFields[k]; ok && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
					return "invalid create_item action " + k
				}
			}
			if strings.TrimSpace(ci.Action.Prompt) == "" {
				return "invalid create_item action prompt"
			}
			if _, ok := actionFields["view"]; ok {
				if strings.TrimSpace(ci.Action.View) == "" || !declaredViews[ci.Action.View] {
					return "create_item action view must match a declared view"
				}
			}
			if rawQuery, ok := actionFields["query"]; ok {
				if !validQueryMap(rawQuery, ci.Action.Query) {
					return "invalid create_item action query"
				}
				if strings.TrimSpace(ci.Action.View) == "" {
					return "create_item action query requires view"
				}
			}
		default:
			return "invalid create_item action kind"
		}
		if effectiveScope == "project" && globalVault && targetsGlobal && ci.Action.View != "" && !viewGlobalVault[ci.Action.View] {
			return "global create_item cannot target a view with global_vault=false"
		}
	}
	return ""
}

func validQueryMap(raw json.RawMessage, query map[string]string) bool {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || query == nil {
		return false
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil || rawMap == nil {
		return false
	}
	for k, v := range rawMap {
		if strings.TrimSpace(k) == "" || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return false
		}
	}
	return true
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func validateExtensionSettings(rawSettings json.RawMessage, settings *extensionSettings, effectiveScope string) string {
	if isJSONNull(rawSettings) || settings == nil {
		return "invalid settings"
	}
	var topFields map[string]json.RawMessage
	if err := json.Unmarshal(rawSettings, &topFields); err != nil || topFields == nil {
		return "invalid settings"
	}
	if !extensionFields(topFields, "custom", "groups", "fields") {
		return "invalid settings fields"
	}
	for _, k := range []string{"custom", "groups", "fields"} {
		if v, ok := topFields[k]; ok && isJSONNull(v) {
			return "invalid settings " + k
		}
	}

	seenGroups := map[string]bool{}
	if rawGroups, hasGroups := topFields["groups"]; hasGroups {
		var groupMaps []map[string]json.RawMessage
		if err := json.Unmarshal(rawGroups, &groupMaps); err != nil || groupMaps == nil {
			return "invalid settings groups"
		}
		if len(groupMaps) != len(settings.Groups) {
			return "invalid settings groups"
		}
		for i, gm := range groupMaps {
			if !extensionFields(gm, "id", "title", "title_i18n", "description", "description_i18n") {
				return "invalid settings group fields"
			}
			for _, k := range []string{"id", "title", "title_i18n", "description", "description_i18n"} {
				if v, ok := gm[k]; ok && isJSONNull(v) {
					return "invalid settings group " + k
				}
			}
			g := &settings.Groups[i]
			if !extensionSettingGroupID.MatchString(g.ID) || seenGroups[g.ID] || strings.TrimSpace(g.Title) == "" {
				return "invalid or duplicate settings group"
			}
			seenGroups[g.ID] = true
			if rawI18n, ok := gm["title_i18n"]; ok && !validTitleI18n(rawI18n, g.TitleI18n) {
				return "invalid settings group title_i18n"
			}
			if rawDescI18n, ok := gm["description_i18n"]; ok && !validTitleI18n(rawDescI18n, g.DescriptionI18n) {
				return "invalid settings group description_i18n"
			}
		}
	}

	if rawFields, hasFields := topFields["fields"]; hasFields {
		var fieldMaps []map[string]json.RawMessage
		if err := json.Unmarshal(rawFields, &fieldMaps); err != nil || fieldMaps == nil {
			return "invalid settings fields"
		}
		if len(fieldMaps) > maxExtensionSettingFields {
			return "settings fields exceed maximum of 64"
		}
		if len(fieldMaps) != len(settings.Fields) {
			return "invalid settings fields"
		}
		seenKeys := map[string]bool{}
		for i, fm := range fieldMaps {
			if fm == nil {
				return "invalid settings field"
			}
			for k, v := range fm {
				if isJSONNull(v) {
					return "invalid settings field " + k
				}
			}
			f := &settings.Fields[i]
			allowedKeys := []string{"key", "group", "type", "title", "title_i18n", "description", "description_i18n", "scope", "hidden", "default"}
			switch f.Type {
			case "boolean", "json":
			case "select":
				allowedKeys = append(allowedKeys, "control", "options")
			case "number", "range":
				allowedKeys = append(allowedKeys, "min", "max", "step", "unit", "integer")
			case "string", "text":
				allowedKeys = append(allowedKeys, "max_length", "placeholder", "placeholder_i18n")
			default:
				return "invalid settings field type"
			}
			if !extensionFields(fm, allowedKeys...) {
				return "invalid settings field keys"
			}
			if !extensionSettingKey.MatchString(f.Key) || seenKeys[f.Key] || strings.TrimSpace(f.Title) == "" {
				return "invalid or duplicate settings field"
			}
			seenKeys[f.Key] = true
			if _, ok := fm["group"]; ok {
				if strings.TrimSpace(f.Group) == "" || !seenGroups[f.Group] {
					return "settings field group must match a declared group"
				}
			}
			if rawI18n, ok := fm["title_i18n"]; ok && !validTitleI18n(rawI18n, f.TitleI18n) {
				return "invalid settings field title_i18n"
			}
			if rawDescI18n, ok := fm["description_i18n"]; ok && !validTitleI18n(rawDescI18n, f.DescriptionI18n) {
				return "invalid settings field description_i18n"
			}
			if rawPhI18n, ok := fm["placeholder_i18n"]; ok && !validTitleI18n(rawPhI18n, f.PlaceholderI18n) {
				return "invalid settings field placeholder_i18n"
			}
			if _, hasScope := fm["scope"]; hasScope {
				switch f.Scope {
				case "both", "global", "project":
				default:
					return "invalid settings field scope"
				}
				if effectiveScope == "singleton" && f.Scope != "global" {
					return "singleton extension settings only allow global scope"
				}
			} else if effectiveScope == "singleton" {
				f.Scope = "global"
			} else {
				f.Scope = "both"
			}
			rawDef, hasDef := fm["default"]
			if !hasDef || isJSONNull(rawDef) {
				return "settings field default is required"
			}
			trimmedDef := bytes.TrimSpace(rawDef)
			if errMsg := validateSettingFieldByType(f, fm, trimmedDef); errMsg != "" {
				return errMsg
			}
		}
	}
	return ""
}

func validateSettingFieldByType(f *extensionSettingField, fm map[string]json.RawMessage, trimmedDef []byte) string {
	switch f.Type {
	case "boolean":
		if !bytes.Equal(trimmedDef, []byte("true")) && !bytes.Equal(trimmedDef, []byte("false")) {
			return "settings boolean default must be a boolean"
		}
	case "select":
		if _, hasControl := fm["control"]; hasControl {
			if f.Control != "select" && f.Control != "segmented" {
				return "invalid settings select control"
			}
		}
		rawOpts, hasOpts := fm["options"]
		if !hasOpts {
			return "settings select options are required"
		}
		var optMaps []map[string]json.RawMessage
		if err := json.Unmarshal(rawOpts, &optMaps); err != nil || optMaps == nil || len(optMaps) == 0 || len(optMaps) != len(f.Options) {
			return "invalid settings select options"
		}
		seenOptVals := map[string]bool{}
		for j, om := range optMaps {
			if !extensionFields(om, "value", "label", "label_i18n") {
				return "invalid settings option fields"
			}
			for _, k := range []string{"value", "label", "label_i18n"} {
				if v, ok := om[k]; ok && isJSONNull(v) {
					return "invalid settings option " + k
				}
			}
			opt := &f.Options[j]
			if strings.TrimSpace(opt.Value) == "" || seenOptVals[opt.Value] || strings.TrimSpace(opt.Label) == "" {
				return "invalid or duplicate settings select option"
			}
			seenOptVals[opt.Value] = true
			if rawI18n, ok := om["label_i18n"]; ok && !validTitleI18n(rawI18n, opt.LabelI18n) {
				return "invalid settings option label_i18n"
			}
		}
		if len(trimmedDef) == 0 || trimmedDef[0] != '"' {
			return "settings select default must be a string"
		}
		var defVal string
		if err := json.Unmarshal(trimmedDef, &defVal); err != nil || !seenOptVals[defVal] {
			return "settings select default must match an option value"
		}
	case "number", "range":
		integerOnly := f.Integer != nil && *f.Integer
		if f.Min != nil && (math.IsNaN(*f.Min) || math.IsInf(*f.Min, 0)) {
			return "invalid settings field min"
		}
		if f.Min != nil && integerOnly && math.Trunc(*f.Min) != *f.Min {
			return "settings field min must be a whole number when integer is true"
		}
		if f.Max != nil && (math.IsNaN(*f.Max) || math.IsInf(*f.Max, 0)) {
			return "invalid settings field max"
		}
		if f.Max != nil && integerOnly && math.Trunc(*f.Max) != *f.Max {
			return "settings field max must be a whole number when integer is true"
		}
		if f.Min != nil && f.Max != nil {
			if f.Type == "range" && *f.Min >= *f.Max {
				return "settings field min must be strictly less than max for range"
			}
			if *f.Min > *f.Max {
				return "settings field min must not exceed max"
			}
		}
		if f.Step != nil && (math.IsNaN(*f.Step) || math.IsInf(*f.Step, 0) || *f.Step <= 0) {
			return "settings field step must be positive"
		}
		if f.Step != nil && integerOnly && math.Trunc(*f.Step) != *f.Step {
			return "settings field step must be a whole number when integer is true"
		}
		defNum, ok := parseStrictJSONNumber(trimmedDef)
		if !ok {
			return "settings numeric default must be a finite number"
		}
		if integerOnly && math.Trunc(defNum) != defNum {
			return "settings integer default must be a whole number"
		}
		if f.Min != nil && defNum < *f.Min {
			return "settings numeric default must be >= min"
		}
		if f.Max != nil && defNum > *f.Max {
			return "settings numeric default must be <= max"
		}
	case "string", "text":
		if f.MaxLength != nil && *f.MaxLength <= 0 {
			return "settings max_length must be positive"
		}
		if len(trimmedDef) == 0 || trimmedDef[0] != '"' {
			return "settings string default must be a string"
		}
		var defStr string
		if err := json.Unmarshal(trimmedDef, &defStr); err != nil {
			return "settings string default must be a string"
		}
		if f.MaxLength != nil && utf8.RuneCountInString(defStr) > *f.MaxLength {
			return "settings string default exceeds max_length"
		}
		if len(trimmedDef) > maxExtSettingValueBytes {
			return "settings default exceeds 4 KiB limit"
		}
	case "json":
		if len(trimmedDef) == 0 || (trimmedDef[0] != '{' && trimmedDef[0] != '[') {
			return "settings json default must be an object or array"
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmedDef); err != nil {
			return "invalid settings json default"
		}
		if compact.Len() > maxExtSettingValueBytes {
			return "settings json default exceeds 4 KiB limit"
		}
	}
	return ""
}

func parseStrictJSONNumber(trimmed []byte) (float64, bool) {
	if len(trimmed) == 0 || (trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9')) {
		return 0, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var n json.Number
	if err := dec.Decode(&n); err != nil {
		return 0, false
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return 0, false
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func validTitleI18n(raw json.RawMessage, labels map[string]string) bool {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || labels == nil {
		return false
	}
	for k, v := range labels {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return false
		}
	}
	return true
}

func extensionFields(fields map[string]json.RawMessage, allowed ...string) bool {
	if fields == nil {
		return false
	}
	for key := range fields {
		found := false
		for _, name := range allowed {
			if key == name {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
func extensionRoutePath(r *http.Request) (string, error) {
	path := chi.URLParam(r, "*")
	if r.URL.RawPath != "" {
		return url.PathUnescape(path)
	}
	return path, nil
}
