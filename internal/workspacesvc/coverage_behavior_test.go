package workspacesvc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/supervisor"
)

func TestManagerListSortsStatusesAndGetReportsMissing(t *testing.T) {
	m := NewManager(&testRuntime{})
	m.entries["zeta"] = &entry{status: Status{ServiceName: "zeta"}}
	m.entries["alpha"] = &entry{status: Status{ServiceName: "alpha"}}

	got := m.List()
	if len(got) != 2 || got[0].ServiceName != "alpha" || got[1].ServiceName != "zeta" {
		t.Fatalf("List() = %#v, want alpha then zeta", got)
	}
	if status, ok := m.Get("alpha"); !ok || status.ServiceName != "alpha" {
		t.Fatalf("Get(alpha) = (%#v, %v), want alpha status", status, ok)
	}
	if _, ok := m.Get("missing"); ok {
		t.Fatal("Get(missing) reported a service")
	}
}

func TestManagerRestartWorkflowAndErrors(t *testing.T) {
	cfg := &config.City{}
	cfg.Services = []config.Service{{
		Name:     "health",
		Workflow: config.ServiceWorkflowConfig{Contract: HealthzWorkflowContract},
	}}
	rt := &testRuntime{
		cityPath: t.TempDir(),
		cityName: "demo",
		cfg:      cfg,
		sp:       runtime.NewFake(),
	}
	m := NewManager(rt)
	if err := m.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if err := m.Restart("health"); err != nil {
		t.Fatalf("Restart(health): %v", err)
	}
	status, ok := m.Get("health")
	if !ok || status.LocalState != "ready" {
		t.Fatalf("health status after restart = (%#v, %v), want ready", status, ok)
	}
	if err := m.Restart("missing"); !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("Restart(missing) = %v, want ErrServiceNotFound", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := m.Restart("health"); err == nil || err.Error() != "manager is closed" {
		t.Fatalf("Restart after Close = %v, want manager is closed", err)
	}
}

func TestDirectBaseURLBoundaries(t *testing.T) {
	tests := []struct {
		name string
		cfg  *config.City
		want string
	}{
		{name: "nil", want: ""},
		{name: "no port", cfg: &config.City{}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := directBaseURL(tt.cfg); got != tt.want {
				t.Fatalf("directBaseURL() = %q, want %q", got, tt.want)
			}
		})
	}
	wildcard := &config.City{}
	wildcard.API.Bind = "0.0.0.0"
	wildcard.API.Port = 8080
	if got := directBaseURL(wildcard); got != "" {
		t.Fatalf("directBaseURL(wildcard) = %q, want empty", got)
	}
	loopback := &config.City{}
	loopback.API.Bind = "127.0.0.1"
	loopback.API.Port = 8080
	if got := directBaseURL(loopback); got != "http://127.0.0.1:8080" {
		t.Fatalf("directBaseURL(loopback) = %q, want loopback URL", got)
	}
}

func TestPublicationDomainReasons(t *testing.T) {
	for _, tt := range []struct {
		visibility string
		want       string
	}{
		{visibility: "public", want: "publication_public_base_domain_missing"},
		{visibility: "tenant", want: "publication_tenant_base_domain_missing"},
		{visibility: "private", want: "publication_domain_missing"},
	} {
		if got := missingPublicationDomainReason(tt.visibility); got != tt.want {
			t.Errorf("missingPublicationDomainReason(%q) = %q, want %q", tt.visibility, got, tt.want)
		}
	}
	pub := supervisor.PublicationConfig{Provider: "hosted", TenantSlug: "acme"}
	for _, visibility := range []string{"public", "tenant"} {
		if got := hostedPublicationUnavailableReason(pub, visibility); got == "" {
			t.Errorf("hostedPublicationUnavailableReason(%q) returned empty reason", visibility)
		}
	}
}

func TestHealthzWorkflowTickCloseAndHTTPBranches(t *testing.T) {
	h := &healthzWorkflow{cityName: "demo", svcName: "health", contract: HealthzWorkflowContract}
	h.Tick(context.Background(), time.Now())
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
		req := httptest.NewRequest(method, "/healthz", nil)
		rec := httptest.NewRecorder()
		if !h.HandleHTTP(rec, req, "/healthz") {
			t.Fatalf("HandleHTTP(%s) = false", method)
		}
	}
	if h.HandleHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/other", nil), "/other") {
		t.Fatal("HandleHTTP(other) = true, want false")
	}
}

func TestServiceSubpathBranches(t *testing.T) {
	for _, tt := range []struct {
		name string
		path string
		want string
		ok   bool
	}{
		{name: "empty name", path: "/svc/", want: "", ok: false},
		{name: "mount root", path: "/svc/health", want: "/", ok: true},
		{name: "nested path", path: "/svc/health/hooks", want: "/hooks", ok: true},
		{name: "similar name", path: "/svc/healthy", want: "", ok: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := serviceSubpath(tt.path, "health")
			if got != tt.want || ok != tt.ok {
				t.Fatalf("serviceSubpath(%q, health) = (%q, %v), want (%q, %v)", tt.path, got, ok, tt.want, tt.ok)
			}
		})
	}
	if got, ok := serviceSubpath("/svc/health", ""); got != "" || ok {
		t.Fatalf("serviceSubpath with empty name = (%q, %v), want empty and false", got, ok)
	}
}

func TestRemoveStalePublishedServiceMetadata(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"current.json", "stale.json", "leftover.json.tmp.123", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("metadata"), 0o640); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0o750); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}

	if err := removeStalePublishedServiceMetadata(dir, map[string]struct{}{"current": {}}); err != nil {
		t.Fatalf("removeStalePublishedServiceMetadata: %v", err)
	}
	for _, tt := range []struct {
		name   string
		exists bool
	}{
		{name: "current.json", exists: true},
		{name: "stale.json", exists: false},
		{name: "leftover.json.tmp.123", exists: false},
		{name: "notes.txt", exists: true},
		{name: "nested", exists: true},
	} {
		_, err := os.Stat(filepath.Join(dir, tt.name))
		if tt.exists && err != nil {
			t.Errorf("%s missing after cleanup: %v", tt.name, err)
		}
		if !tt.exists && !os.IsNotExist(err) {
			t.Errorf("%s still exists after cleanup, stat error: %v", tt.name, err)
		}
	}
}

func TestProxyProcessHelperMessages(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want string
	}{
		{want: "process_exited"},
		{err: errors.New("boom"), want: "process exited: boom"},
	} {
		if got := processExitReason(tt.err); got != tt.want {
			t.Errorf("processExitReason(%v) = %q, want %q", tt.err, got, tt.want)
		}
	}
	for _, tt := range []struct {
		reason string
		want   string
	}{
		{want: "service unavailable"},
		{reason: "starting", want: "service unavailable: starting"},
	} {
		if got := serviceUnavailableMessage(tt.reason); got != tt.want {
			t.Errorf("serviceUnavailableMessage(%q) = %q, want %q", tt.reason, got, tt.want)
		}
	}
}
