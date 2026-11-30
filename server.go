package main

import (
	"embed"
	"html/template"
	"log"
	"net/http"
	"strconv"
)

//go:embed templates/*.html
var templates embed.FS

// The logos and favicon, served by the service so pages load nothing from
// other sites
//
//go:embed assets
var assets embed.FS

var pages = template.Must(template.ParseFS(templates, "templates/*.html"))

// Page is what the templates show.
type Page struct {
	Workspace    string
	ContactEmail string
	SignInURL    string
	// InviteURL is the shared invite link the page gives out, if one is
	// active
	InviteURL string
}

// Server gives out the workspace's shared invite link, which admins set with
// the slash command Command handles, if set.
type Server struct {
	Page    Page
	Invites *Invites
	Command http.Handler
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /health", s.healthz)
	if s.Command != nil {
		// Slack's servers post slash commands here
		mux.Handle("POST /slack/commands", s.Command)
	}
	mux.Handle("GET /assets/{file}", cacheFor(86400, http.FileServerFS(assets)))
	// slackin's badge, which READMEs embed; this one has no member count
	mux.Handle("GET /badge.svg", cacheFor(86400, http.HandlerFunc(badge)))
	return securityHeaders(mux)
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	page := s.Page
	if l, active := s.Invites.Current(); active {
		page.InviteURL = l.URL
	}
	s.render(w, http.StatusOK, "index.html", page)
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("ok\n"))
}

func (s *Server) render(w http.ResponseWriter, status int, name string, page Page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The link changes; a cached page would give out an expired one
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := pages.ExecuteTemplate(w, name, page); err != nil {
		log.Printf("rendering %s: %v", name, err)
	}
}

func badge(w http.ResponseWriter, r *http.Request) {
	http.ServeFileFS(w, r, assets, "assets/badge.svg")
}

func cacheFor(seconds int, next http.Handler) http.Handler {
	value := "public, max-age=" + strconv.Itoa(seconds)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", value)
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; form-action 'none'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		// The load balancer redirects http to https; browsers then stay on https
		h.Set("Strict-Transport-Security", "max-age=31536000")
		next.ServeHTTP(w, r)
	})
}
