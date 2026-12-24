package httpserver

import (
	"net/http"
	"net/url"
	"path"
	"path/filepath"

	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/go-chi/chi/v5"
)

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func hostBrandAssetURL(basePath, slug, kind string, asset *vault.BrandAsset) any {
	if asset == nil {
		return nil
	}
	return basePath + "/api/projects/" + url.PathEscape(slug) + "/brand/" + kind + "?v=" + url.QueryEscape(asset.Version)
}

func singleBrandAssetURL(prefix, kind string, asset *vault.BrandAsset) any {
	if asset == nil {
		return nil
	}
	return prefix + "/" + kind + "?v=" + url.QueryEscape(asset.Version)
}

func (h *multiProjectHost) brandCache() *vault.BrandCache {
	h.mu.Lock()
	if h.brands == nil {
		h.brands = vault.NewBrandCache()
	}
	bc := h.brands
	h.mu.Unlock()
	return bc
}

func (h *multiProjectHost) brandForRoot(vaultDir string) vault.ProjectBrand {
	return h.brandCache().Get(vaultDir)
}

func (s *Server) vaultBrand(vaultDir string) vault.ProjectBrand {
	s.mu.Lock()
	if s.brands == nil {
		s.brands = vault.NewBrandCache()
	}
	bc := s.brands
	s.mu.Unlock()
	return bc.Get(vaultDir)
}

func serveVaultBrandAsset(w http.ResponseWriter, r *http.Request, vaultDir, kind string) {
	if kind != vault.BrandKindIcon && kind != vault.BrandKindPreview {
		http.NotFound(w, r)
		return
	}
	f, asset, err := vault.OpenBrandAsset(vaultDir, kind)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	h := w.Header()
	h.Set("Content-Type", asset.MIME)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("ETag", `"`+asset.Version+`"`)
	if v := r.URL.Query().Get("v"); v != "" && v == asset.Version {
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "private, no-cache")
	}
	http.ServeContent(w, r, path.Base(asset.RelPath), asset.ModTime, f)
}

func (s *Server) hostProjectBrandAsset(w http.ResponseWriter, r *http.Request) {
	kind := chi.URLParam(r, "kind")
	if kind != vault.BrandKindIcon && kind != vault.BrandKindPreview {
		http.NotFound(w, r)
		return
	}
	_ = s.host.reload()
	slug := chi.URLParam(r, "slug")
	s.host.mu.Lock()
	var e *projectEntry
	for _, candidate := range s.host.entries {
		if candidate.Slug == slug {
			e = candidate
			break
		}
	}
	if e == nil || !e.Enabled || projectAvailable(e) != "" {
		s.host.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	vaultDir := filepath.Join(e.ProjectRoot, ".maxa")
	s.host.mu.Unlock()
	serveVaultBrandAsset(w, r, vaultDir, kind)
}

func (s *Server) projectBrandAsset(w http.ResponseWriter, r *http.Request) {
	kind := chi.URLParam(r, "kind")
	v := s.currentVault()
	if v == nil {
		http.NotFound(w, r)
		return
	}
	serveVaultBrandAsset(w, r, v.Root(), kind)
}
