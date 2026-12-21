package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"golang.org/x/crypto/ssh"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/raesene/baremetalvmm/internal/config"
	webfs "github.com/raesene/baremetalvmm/web"
)

type VersionInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
}

type Server struct {
	cfg          *config.Config
	configPath   string
	password     string
	listenAddr   string
	sessions     *sessionStore
	loginLimiter *rateLimiter
	templates    map[string]*template.Template
	router       chi.Router
	sseBroker    *SSEBroker
	apiKey       string
	version      VersionInfo
	updates      *updateChecker
	stats        *statsHub
	guests       *guestPool

	maxUploadBytes int64
}

func NewServer(cfg *config.Config, configPath, password, listenAddr string, ver VersionInfo) (*Server, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("failed to generate API key: %w", err)
	}

	s := &Server{
		cfg:          cfg,
		configPath:   configPath,
		password:     password,
		listenAddr:   listenAddr,
		sessions:     newSessionStore(),
		loginLimiter: newRateLimiter(),
		sseBroker:    NewSSEBroker(),
		apiKey:       hex.EncodeToString(b),
		version:      ver,
		updates:      newUpdateChecker(ver.Version),
		stats:        newStatsHub(),

		maxUploadBytes: DefaultMaxUploadBytes,
	}

	s.guests = newGuestPool(func() ([]ssh.AuthMethod, error) { return findSSHAuth(s.cfg.GetPaths().SSH) })

	s.updates.artifacts = func() int {
		releases, err := s.availableReleases(updateCheckInterval)
		if err != nil {
			log.Printf("artifact update check: %v", err)
		}
		return len(s.imageManager().Updates(releases))
	}

	if err := s.loadTemplates(); err != nil {
		return nil, fmt.Errorf("failed to load templates: %w", err)
	}

	s.setupRouter()
	return s, nil
}

func (s *Server) loadTemplates() error {
	tmplFS, err := fs.Sub(webfs.Assets, "templates")
	if err != nil {
		return err
	}

	funcMap := template.FuncMap{
		"join":  strings.Join,
		"upper": strings.ToUpper,
		"divFloat": func(a int64, b int64) float64 {
			return float64(a) / float64(b)
		},
		"humanBytes": humanBytes,
	}

	s.templates = make(map[string]*template.Template)

	pages := []string{
		"dashboard.html",
		"vms.html",
		"vm_create.html",
		"vm_detail.html",
		"port_forwards.html",
		"clusters.html",
		"cluster_create.html",
		"images.html",
		"api_key.html",
		"config.html",
	}

	for _, page := range pages {
		// vm_row.html is shared so full-page renders and HTMX row swaps match.
		t, err := template.New("").Funcs(funcMap).ParseFS(tmplFS, "layout.html", "vm_row.html", page)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", page, err)
		}
		s.templates[page] = t
	}

	// Standalone templates (no layout)
	for _, name := range []string{"login.html", "vm_row.html", "vm_terminal.html", "vm_files.html"} {
		t, err := template.New("").Funcs(funcMap).ParseFS(tmplFS, name)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", name, err)
		}
		s.templates[name] = t
	}

	return nil
}

func (s *Server) setupRouter() {
	r := chi.NewRouter()

	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	// No middleware.RealIP: it trusts X-Forwarded-For from any client, which
	// would let one get past the login rate limit by varying the header.
	r.Use(s.securityHeaders)

	// Static files
	staticFS, _ := fs.Sub(webfs.Assets, "static")
	r.Handle("/static/*", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	// Public routes
	r.Get("/login", s.handleLoginPage)
	r.Post("/login", s.handleLogin)

	// Health check (no auth)
	r.Get("/api/v1/health", s.handleAPIHealth)

	// Authenticated routes
	r.Group(func(r chi.Router) {
		r.Use(s.authMiddleware)
		r.Use(s.csrfMiddleware)

		r.Get("/", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
		})
		r.Post("/logout", s.handleLogout)

		// Dashboard
		r.Get("/dashboard", s.handleDashboard)

		// SSE events
		r.Get("/events", s.handleSSE)

		// WebSocket terminal
		r.Get("/ws/vms/{name}/terminal", s.handleTerminalWS)

		// API key page
		r.Get("/api-key", s.handleAPIKeyPage)

		// VM HTML routes
		r.Get("/vms", s.handleVMList)
		r.Get("/vms/new", s.handleVMCreateForm)
		r.Post("/vms", s.handleVMCreate)
		r.Get("/vms/{name}", s.handleVMDetail)
		r.Post("/vms/{name}/start", s.handleVMStart)
		r.Post("/vms/{name}/stop", s.handleVMStop)
		r.Post("/vms/{name}/resources", s.handleVMResize)
		r.Get("/vms/{name}/terminal", s.handleTerminalPage)
		r.Delete("/vms/{name}", s.handleVMDelete)
		r.Post("/vms/{name}/delete", s.handleVMDeletePost)
		r.Post("/vms/{name}/snapshots", s.handleSnapshotCreate)
		r.Post("/vms/{name}/snapshots/{snapshot}/restore", s.handleSnapshotRestore)
		r.Post("/vms/{name}/snapshots/{snapshot}/delete", s.handleSnapshotDelete)
		r.Post("/vms/{name}/port-forwards", s.handlePortForwardAdd)
		r.Post("/vms/{name}/port-forwards/delete", s.handlePortForwardRemove)
		r.Post("/vms/{name}/port-forwards/apply", s.handlePortForwardApply)
		r.Get("/port-forwards", s.handlePortForwards)
		r.Get("/vms/{name}/files", s.handleFilesList)
		r.Get("/vms/{name}/files/download", s.handleFileDownload)
		r.Post("/vms/{name}/files/upload", s.handleFileUpload)

		// Image management HTML routes
		r.Get("/images", s.handleImages)
		r.Post("/images/kernels/delete", s.handleKernelDelete)
		r.Post("/images/rootfs/delete", s.handleRootfsDelete)
		r.Post("/images/kernels/download", s.handleKernelDownload)
		r.Post("/images/rootfs/download", s.handleRootfsDownload)

		// Config HTML routes
		r.Get("/config", s.handleConfigPage)
		r.Post("/config", s.handleConfigUpdate)
		r.Post("/config/restart", s.handleServiceRestart)

		// Cluster HTML routes
		r.Get("/clusters", s.handleClusterList)
		r.Get("/clusters/new", s.handleClusterCreateForm)
		r.Post("/clusters", s.handleClusterCreate)
		r.Delete("/clusters/{name}", s.handleClusterDelete)
		r.Post("/clusters/{name}/delete", s.handleClusterDeletePost)

		// JSON API
		r.Route("/api/v1", func(r chi.Router) {
			r.Get("/vms", s.handleAPIVMList)
			r.Post("/vms", s.handleAPIVMCreate)
			r.Get("/vms/{name}", s.handleAPIVMDetail)
			r.Patch("/vms/{name}", s.handleAPIVMUpdate)
			r.Get("/vms/{name}/stats", s.handleAPIVMStats)
			r.Get("/vms/{name}/guest-stats", s.handleAPIVMGuestStats)
			r.Get("/stats", s.handleAPIStats)
			r.Post("/vms/{name}/start", s.handleAPIVMStart)
			r.Post("/vms/{name}/stop", s.handleAPIVMStop)
			r.Delete("/vms/{name}", s.handleAPIVMDelete)
			r.Get("/vms/{name}/snapshots", s.handleAPISnapshotList)
			r.Post("/vms/{name}/snapshots", s.handleAPISnapshotCreate)
			r.Post("/vms/{name}/snapshots/{snapshot}/restore", s.handleAPISnapshotRestore)
			r.Delete("/vms/{name}/snapshots/{snapshot}", s.handleAPISnapshotDelete)
			r.Get("/port-forwards", s.handleAPIPortForwards)
			r.Get("/vms/{name}/port-forwards", s.handleAPIVMPortForwards)
			r.Post("/vms/{name}/port-forwards", s.handleAPIPortForwardAdd)
			r.Delete("/vms/{name}/port-forwards", s.handleAPIPortForwardRemove)
			r.Get("/vms/{name}/files", s.handleAPIFilesList)
			r.Get("/vms/{name}/files/content", s.handleAPIFileDownload)
			r.Put("/vms/{name}/files/content", s.handleAPIFileUpload)

			r.Get("/clusters", s.handleAPIClusterList)
			r.Post("/clusters", s.handleAPIClusterCreate)
			r.Delete("/clusters/{name}", s.handleAPIClusterDelete)

			r.Get("/images", s.handleAPIImageList)
			r.Delete("/images/kernels", s.handleAPIKernelDelete)
			r.Delete("/images/rootfs", s.handleAPIRootfsDelete)
		})
	})

	s.router = r
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' https://cdn.jsdelivr.net; style-src 'self' https://cdn.jsdelivr.net 'unsafe-inline'; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleAPIKeyPage(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, r, "api_key.html", "api-key", map[string]interface{}{
		"APIKey":     s.apiKey,
		"ListenAddr": s.listenAddr,
	})
}

func (s *Server) Run() error {
	go s.sseBroker.Start(s.cfg)
	go s.updates.run()
	go s.runStats()

	srv := &http.Server{
		Addr:              s.listenAddr,
		Handler:           s.router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout is not set globally because SSE and WebSocket
		// connections are long-lived and would be killed by it.
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("VMM Web UI listening on %s", s.listenAddr)
		errCh <- srv.ListenAndServe()
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Println("Shutting down...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func (s *Server) renderTemplate(w http.ResponseWriter, name string, data map[string]interface{}) {
	t, ok := s.templates[name]
	if !ok {
		log.Printf("template %q not found", name)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	if err := t.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("template error: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *Server) renderPage(w http.ResponseWriter, r *http.Request, name string, active string, data map[string]interface{}) {
	data["Active"] = active
	if u := s.updates.available(); u != nil {
		data["Update"] = u
	}
	data["ArtifactUpdates"] = s.updates.artifactUpdates()

	if cookie, err := r.Cookie("vmm_session"); err == nil {
		data["CSRFToken"] = s.sessions.csrfToken(cookie.Value)
	}

	t, ok := s.templates[name]
	if !ok {
		log.Printf("template %q not found", name)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	if err := t.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("template error: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}
