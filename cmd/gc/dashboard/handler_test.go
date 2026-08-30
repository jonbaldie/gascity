package dashboard

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestInjectSupervisorURL verifies the meta-tag placeholder gets
// replaced with the real URL on page load. This is the only dynamic
// bit the Go static server owns.
func TestInjectSupervisorURL(t *testing.T) {
	cases := []struct {
		name string
		url  string
		orig string
		want string
	}{
		{
			name: "localhost non-selfclose",
			url:  "http://127.0.0.1:8372",
			orig: `<meta name="supervisor-url" content="">`,
			want: `<meta name="supervisor-url" content="http://127.0.0.1:8372">`,
		},
		{
			name: "vite self-closed form",
			url:  "http://127.0.0.1:8372",
			orig: `<meta name="supervisor-url" content="" />`,
			want: `<meta name="supervisor-url" content="http://127.0.0.1:8372">`,
		},
		{
			name: "html-escape in URL",
			url:  `http://example.com/?q="x"&y=<z>`,
			orig: `<meta name="supervisor-url" content="">`,
			want: `<meta name="supervisor-url" content="http://example.com/?q=&quot;x&quot;&amp;y=&lt;z&gt;">`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := string(injectSupervisorURL([]byte(tc.orig), tc.url))
			if got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// TestStaticHandlerServesIndex confirms the handler injects the URL
// into the served index and that dashboard.js is reachable.
func TestStaticHandlerServesIndex(t *testing.T) {
	h, err := NewStaticHandler("http://127.0.0.1:8372")
	if err != nil {
		t.Fatalf("NewStaticHandler: %v", err)
	}

	// Index.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `<meta name="supervisor-url" content="http://127.0.0.1:8372">`) {
		t.Errorf("index missing injected supervisor-url meta; body:\n%s", body)
	}

	// Bundle.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard.js: %d", rec.Code)
	}
	if rec.Body.Len() == 0 {
		t.Error("dashboard.js was empty")
	}

	// Unknown path falls back to index.html so the SPA's
	// client-side router (such as it is) can handle unknown
	// routes.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/some/unknown/deep/path", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("fallback GET: %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("fallback Content-Type = %q", got)
	}
	if !strings.Contains(rec.Body.String(), `<meta name="supervisor-url"`) {
		t.Errorf("fallback did not serve SPA index")
	}
}

func TestStaticHandlerReservedPathsReturnNotFound(t *testing.T) {
	h, err := NewStaticHandler("http://127.0.0.1:8372")
	if err != nil {
		t.Fatalf("NewStaticHandler: %v", err)
	}
	for _, path := range []string{"/api/status", "/v0/agents", "/debug/pprof", "/health", "/healthz/live"} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET %s: status %d, want %d", path, rec.Code, http.StatusNotFound)
			}
			if strings.Contains(rec.Body.String(), "supervisor-url") {
				t.Fatalf("GET %s returned the SPA index", path)
			}
		})
	}
}

func TestStaticHandlerServesIndexHeadersAndMissingPlaceholder(t *testing.T) {
	h, err := NewStaticHandler("")
	if err != nil {
		t.Fatalf("NewStaticHandler: %v", err)
	}
	for _, path := range []string{"/", "/index.html"} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: status %d", path, rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
				t.Errorf("GET %s Content-Type = %q", path, got)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-cache, no-store, must-revalidate" {
				t.Errorf("GET %s Cache-Control = %q", path, got)
			}
		})
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard.css", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-cache, no-store, must-revalidate" {
		t.Fatalf("GET /dashboard.css: status=%d cache-control=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}

	original := []byte("<html><body>no placeholder</body></html>")
	got := injectSupervisorURL(original, "http://example.test")
	if !bytes.Equal(got, original) {
		t.Fatalf("injectSupervisorURL changed input without a placeholder: %q", got)
	}
	compact := []byte(`<meta name="supervisor-url" content=""/>`)
	if got := string(injectSupervisorURL(compact, "http://example.test")); got != `<meta name="supervisor-url" content="http://example.test">` {
		t.Fatalf("compact placeholder result = %q", got)
	}
	multiple := append(append([]byte{}, compact...), compact...)
	wantMultiple := `<meta name="supervisor-url" content="http://example.test">` + string(compact)
	if got := string(injectSupervisorURL(multiple, "http://example.test")); got != wantMultiple {
		t.Fatalf("multiple placeholder result = %q, want %q", got, wantMultiple)
	}
}

func TestStaticHandlerAcceptsClientLogs(t *testing.T) {
	h, err := NewStaticHandler("http://127.0.0.1:8372")
	if err != nil {
		t.Fatalf("NewStaticHandler: %v", err)
	}

	var logs bytes.Buffer
	oldWriter := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/__client-log", strings.NewReader(`{
		"ts":"2026-04-17T16:00:00Z",
		"level":"error",
		"scope":"mail",
		"message":"Compose failed",
		"details":{"reason":"missing recipient"},
		"url":"http://localhost:8080/?city=mc-city",
		"city":"mc-city"
	}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /__client-log: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logs.String(), `client[error]`) {
		t.Fatalf("client log output missing level: %s", logs.String())
	}
	if !strings.Contains(logs.String(), `scope=mail`) {
		t.Fatalf("client log output missing scope: %s", logs.String())
	}
	if !strings.Contains(logs.String(), `"reason":"missing recipient"`) {
		t.Fatalf("client log output missing details: %s", logs.String())
	}
}

func TestClientLogRejectsInvalidRequestsAndAppliesDefaults(t *testing.T) {
	h, err := NewStaticHandler("http://127.0.0.1:8372")
	if err != nil {
		t.Fatalf("NewStaticHandler: %v", err)
	}
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, "/__client-log", strings.NewReader(`{}`)))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s /__client-log: status %d", method, rec.Code)
			}
			if got := rec.Header().Get("Allow"); got != http.MethodPost {
				t.Errorf("Allow = %q, want POST", got)
			}
		})
	}

	var decodeLogs bytes.Buffer
	oldWriter := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(&decodeLogs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	for _, body := range []string{"not json", `{ "message": "   " }`} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/__client-log", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("invalid body %q: status %d, want %d", body, rec.Code, http.StatusBadRequest)
		}
	}
	if !strings.Contains(decodeLogs.String(), "client log decode failed") {
		t.Errorf("decode failure was not logged: %s", decodeLogs.String())
	}

	var logs bytes.Buffer
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/__client-log", strings.NewReader(`{"level":"  ","scope":"\t","ts":" ","message":"hello"}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("default client log: status %d", rec.Code)
	}
	line := logs.String()
	for _, want := range []string{"client[info]", "scope=client", "details=null", "msg=\"hello\"", "ts="} {
		if !strings.Contains(line, want) {
			t.Errorf("default log missing %q: %s", want, line)
		}
	}
	tsStart := strings.Index(line, "ts=")
	if tsStart < 0 {
		t.Fatalf("default log has no parseable timestamp: %q", line)
	}
	tsEnd := strings.Index(line[tsStart:], " scope=")
	if tsEnd < 0 {
		t.Fatalf("default log has no parseable timestamp: %q", line)
	}
	tsValue := line[tsStart+len("ts=") : tsStart+tsEnd]
	if _, err := time.Parse(time.RFC3339Nano, tsValue); err != nil {
		t.Fatalf("default timestamp %q is invalid: %v", tsValue, err)
	}

	tooLarge := fmt.Sprintf(`{"message":"%s"}`, strings.Repeat("x", maxClientLogBody))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/__client-log", strings.NewReader(tooLarge)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized client log: status %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestRawJSONDetailsAndLogRequest(t *testing.T) {
	for _, tt := range []struct {
		name string
		in   string
		want string
	}{
		{name: "nil", want: "null"},
		{name: "whitespace", in: " \t\n", want: "null"},
		{name: "single byte", in: "x", want: "x"},
		{name: "json", in: "  {\"ok\":true} ", want: "{\"ok\":true}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := rawJSONDetails([]byte(tt.in)); got != tt.want {
				t.Fatalf("rawJSONDetails(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}

	var logs bytes.Buffer
	oldWriter := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	called := false
	h := logRequest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusAccepted)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/dashboard", nil))
	if !called || rec.Code != http.StatusAccepted {
		t.Fatalf("middleware did not call next: called=%v status=%d", called, rec.Code)
	}
	if !strings.Contains(logs.String(), "dashboard: PATCH /dashboard") {
		t.Fatalf("middleware log = %q", logs.String())
	}

	body := &closeTrackingBody{Reader: strings.NewReader(`{"message":"direct"}`)}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/__client-log", nil)
	req.Body = body
	handleClientLog(rec, req)
	if rec.Code != http.StatusNoContent || !body.closed {
		t.Fatalf("direct handler: status=%d body-closed=%v", rec.Code, body.closed)
	}
}

type closeTrackingBody struct {
	io.Reader
	closed bool
}

func (b *closeTrackingBody) Close() error {
	b.closed = true
	return nil
}
