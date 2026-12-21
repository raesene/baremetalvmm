package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// fullServer returns a server with its router, over a fresh data dir.
func fullServer(t *testing.T) (*Server, *config.Config) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	if err := cfg.EnsureDirectories(); err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(cfg, filepath.Join(t.TempDir(), "config.json"), "correct-horse", "127.0.0.1:0", VersionInfo{Version: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	return s, cfg
}

func (s *Server) serveForm(path string, form url.Values, change func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	change(req)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

func (s *Server) serveAPI(path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.apiKey)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

func TestLoginRateLimitIgnoresForwardedHeaders(t *testing.T) {
	for _, header := range []string{"X-Forwarded-For", "X-Real-IP", "True-Client-IP"} {
		s, _ := fullServer(t)
		blocked := 0
		for i := range 10 {
			rec := s.serveForm("/login", url.Values{"password": {"wrong"}}, func(r *http.Request) {
				r.Header.Set(header, fmt.Sprintf("10.0.0.%d", i))
			})
			if strings.Contains(rec.Body.String(), "Too many login attempts") {
				blocked++
			}
		}
		if blocked != 5 {
			t.Errorf("varying %s: %d of 10 attempts blocked, want 5", header, blocked)
		}
	}
}

func TestConfigUpdateValidates(t *testing.T) {
	s, cfg := fullServer(t)
	before := *cfg
	token := s.sessions.create()
	post := func(change func(url.Values)) string {
		form := url.Values{
			"csrf_token":  {s.sessions.csrfToken(token)},
			"data_dir":    {before.DataDir},
			"bridge_name": {"vmm-br0"},
			"subnet":      {"172.20.0.0/16"},
			"gateway":     {"172.20.0.1"},
		}
		change(form)
		return s.serveForm("/config", form, func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "vmm_session", Value: token})
		}).Body.String()
	}

	for field, bad := range map[string]string{
		"data_dir": "", "subnet": "nonsense", "gateway": "10.0.0.1", "bridge_name": "",
		"default_dns": "not-an-ip", "default_cpus": "64", "default_memory": "1", "default_disk": "1",
	} {
		if body := post(func(f url.Values) { f.Set(field, bad) }); strings.Contains(body, "Configuration saved") {
			t.Errorf("%s=%q was saved", field, bad)
		}
		if *cfg != before {
			t.Fatalf("%s=%q changed the live config: %+v", field, bad, *cfg)
		}
		if _, err := os.Stat(s.configPath); !os.IsNotExist(err) {
			t.Fatalf("%s=%q wrote the config file (%v)", field, bad, err)
		}
	}

	if body := post(func(url.Values) {}); !strings.Contains(body, "Configuration saved") {
		t.Error("valid config was not saved")
	}
	saved, err := config.Load(s.configPath)
	if err != nil || saved.Subnet != "172.20.0.0/16" || cfg.Subnet != saved.Subnet {
		t.Errorf("saved %+v (%v), live subnet %s", saved, err, cfg.Subnet)
	}
}

// Creating a cluster must not take over a VM that has one of its names.
func TestClusterCreateRefusesExistingVMs(t *testing.T) {
	for _, taken := range []string{"foo-control-plane", "foo-worker-1", "foo-admin"} {
		t.Run(taken, func(t *testing.T) {
			s, cfg := fullServer(t)
			paths := cfg.GetPaths()
			for _, img := range []string{"k8s-1.37.1", "security-rootfs"} {
				if err := os.WriteFile(filepath.Join(paths.Rootfs, img+".ext4"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			mine := vm.NewVM(taken)
			if err := mine.Save(paths.VMs); err != nil {
				t.Fatal(err)
			}

			rec := s.serveAPI("/api/v1/clusters", `{"name":"foo","workers":1,"image":"k8s-1.37.1","admin_workstation":true}`)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), taken) {
				t.Errorf("API: got %d %s", rec.Code, rec.Body)
			}

			token := s.sessions.create()
			form := url.Values{"csrf_token": {s.sessions.csrfToken(token)}, "name": {"foo"}, "workers": {"1"}, "image": {"k8s-1.37.1"}, "admin_workstation": {"on"}}
			rec = s.serveForm("/clusters", form, func(r *http.Request) {
				r.AddCookie(&http.Cookie{Name: "vmm_session", Value: token})
			})
			if !strings.Contains(rec.Body.String(), "already exists") {
				t.Errorf("form: got %d without the reason", rec.Code)
			}

			if got, err := vm.Load(paths.VMs, taken); err != nil || got.ID != mine.ID {
				t.Errorf("existing VM replaced: %+v %v", got, err)
			}
			if entries, _ := os.ReadDir(paths.Clusters); len(entries) != 0 {
				t.Errorf("cluster record left behind: %v", entries)
			}
		})
	}
}

func TestAPIVMCreateChecksImageAndKernel(t *testing.T) {
	s, _ := fullServer(t)
	for _, body := range []string{
		`{"name":"v1","image":"missing"}`,
		`{"name":"v1","kernel":"missing"}`,
		`{"name":"v1","image":"../../etc/x"}`,
		`{"name":"v1","kernel":"../rootfs"}`,
	} {
		if rec := s.serveAPI("/api/v1/vms", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d %s", body, rec.Code, rec.Body)
		}
	}
	rec := s.serveAPI("/api/v1/vms", `{"name":"v1"}`)
	if rec.Code != http.StatusCreated || rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("create: got %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}
