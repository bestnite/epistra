package api

import (
	"bytes"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
)

// spaContentSecurityPolicy allows same-origin scripts, inline styles required
// by the theme bootstrap and rich-text editor, data/blob images plus explicit HTTPS fetches used
// for reader-approved remote images, and blocks framing and plugins.
const spaContentSecurityPolicy = "default-src 'self'; script-src 'self' 'sha256-4bGciJudKaj/js/enHVsrwTO9XaESitiyD2c/C3O29g='; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self' https:; frame-ancestors 'none'; base-uri 'self'; form-action 'self'; object-src 'none'"

// serveSPA serves existing embedded assets directly and falls back to
// index.html only for browser navigations to non-asset routes. API paths,
// /open links, directory listings and unknown file extensions never fall back.
func (s *Server) serveSPA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeAPIJSON(w, http.StatusNotFound, &ErrorEnvelope{
			Status: http.StatusNotFound,
			Title:  "not_found",
			Code:   "not_found",
			Detail: "not found",
		})
		return
	}

	rawPath := r.URL.Path
	// Normalize with a rooted clean path so traversal segments cannot escape
	// the embedded filesystem and leading slashes map to fs.FS relative paths.
	clean := path.Clean("/" + rawPath)
	rel := strings.TrimPrefix(clean, "/")
	if rel == "." || rel == "/" {
		rel = ""
	}
	if strings.HasPrefix(rel, "../") || rel == ".." || strings.ContainsRune(rel, 0) {
		s.spaNotFound(w, r)
		return
	}

	if s.assets != nil && rel != "" {
		info, err := fs.Stat(s.assets, rel)
		switch {
		case err == nil && info != nil && !info.IsDir():
			s.serveAsset(w, r, rel, info)
			return
		case err == nil && info != nil && info.IsDir():
			// Never serve directory listings; an existing directory without an
			// index file is not an SPA route.
			s.spaNotFound(w, r)
			return
		}
		// Missing path: paths with a file extension are missing assets and must
		// never return index.html.
		if path.Ext(rel) != "" {
			s.spaNotFound(w, r)
			return
		}
	}

	if s.assets == nil || !acceptsHTML(r.Header.Get("Accept")) {
		s.spaNotFound(w, r)
		return
	}
	f, err := s.assets.Open("index.html")
	if err != nil {
		s.spaNotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		s.spaNotFound(w, r)
		return
	}
	data, err := fs.ReadFile(s.assets, "index.html")
	if err != nil {
		s.spaNotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// Disallow response body transforms so Cloudflare does not inject its
	// JavaScript Detections and Web Analytics scripts into the strict-CSP SPA.
	h.Set("Cache-Control", "no-cache, no-transform, must-revalidate")
	h.Set("Content-Security-Policy", spaContentSecurityPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	http.ServeContent(w, r, "index.html", info.ModTime(), bytes.NewReader(data))
}

func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request, rel string, info fs.FileInfo) {
	data, err := fs.ReadFile(s.assets, rel)
	if err != nil {
		s.spaNotFound(w, r)
		return
	}
	h := w.Header()
	if ct := contentTypeFor(rel); ct != "" {
		h.Set("Content-Type", ct)
	}
	if rel == "sw.js" {
		// The service worker script must revalidate so a rebuilt worker can
		// replace the installed one without a stale browser cache.
		h.Set("Cache-Control", "no-cache, must-revalidate")
	} else if strings.HasPrefix(rel, "assets/") {
		// Vite build outputs content-hashed filenames under assets/.
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "public, max-age=3600, must-revalidate")
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	http.ServeContent(w, r, info.Name(), info.ModTime(), bytes.NewReader(data))
}

func (s *Server) spaNotFound(w http.ResponseWriter, r *http.Request) {
	writeAPIJSON(w, http.StatusNotFound, &ErrorEnvelope{
		Status: http.StatusNotFound,
		Title:  "not_found",
		Code:   "not_found",
		Detail: "not found",
	})
}

func acceptsHTML(accept string) bool {
	return strings.Contains(strings.ToLower(accept), "text/html")
}

func contentTypeFor(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".html":
		return "text/html; charset=utf-8"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".webmanifest":
		return "application/manifest+json"
	case ".txt":
		return "text/plain; charset=utf-8"
	}
	if ct := mime.TypeByExtension(strings.ToLower(path.Ext(name))); ct != "" {
		return ct
	}
	return "application/octet-stream"
}
