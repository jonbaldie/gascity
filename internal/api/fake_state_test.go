package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/orders"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/workspacesvc"
)

// newPostRequest creates a POST httptest request with the X-GC-Request header
// set, satisfying the CSRF protection middleware.
func newPostRequest(url string, body io.Reader) *http.Request {
	req := httptest.NewRequest("POST", url, body)
	req.Header.Set("X-GC-Request", "true")
	return req
}

type fakeStateCity struct {
	cityName    string
	cityPath    string
	startedAt   time.Time
	quarantined map[string]bool
	pokeCount   int
}

// fakeState implements State for testing.
type fakeState struct {
	fakeStateCity
	cfg           *config.City
	rawCfg        *config.City // optional: raw config for provenance detection
	sp            *runtime.Fake
	stores        map[string]beads.Store
	cityBeadStore beads.Store   // city-level store for session beads
	cityMailProv  mail.Provider // city-level mail provider (all mail is city-scoped)
	eventProv     events.Provider
	autos         []orders.Order
	services      workspacesvc.Registry
	extmsgSvc     *extmsg.Services
	adapterReg    *extmsg.AdapterRegistry
}

func newFakeState(t *testing.T) *fakeState {
	t.Helper()
	store := beads.NewMemStore()
	mp := beadmail.New(store)
	s := &fakeState{
		cfg: &config.City{
			Workspace: config.Workspace{Name: "test-city"},
			Agents: []config.Agent{
				{Name: "worker", Dir: "myrig", Provider: "test-agent", MaxActiveSessions: intPtr(1)},
			},
			NamedSessions: []config.NamedSession{
				{Template: "worker", Dir: "myrig"},
			},
			Rigs: []config.Rig{
				{Name: "myrig", Path: "/tmp/myrig"},
			},
			Providers: map[string]config.ProviderSpec{
				"test-agent": {DisplayName: "Test Agent"},
			},
		},
		sp:           runtime.NewFake(),
		stores:       map[string]beads.Store{"myrig": store},
		cityMailProv: mp,
		eventProv:    events.NewFake(),
	}
	s.cityName = "test-city"
	s.cityPath = t.TempDir()
	s.startedAt = time.Now()
	return s
}

// fakeMutatorState extends fakeState with StateMutator for testing mutations.
type fakeMutatorState struct {
	*fakeState
	suspended map[string]bool
}

func newFakeMutatorState(t *testing.T) *fakeMutatorState {
	t.Helper()
	return &fakeMutatorState{
		fakeState: newFakeState(t),
		suspended: make(map[string]bool),
	}
}

func intPtr(n int) *int { return &n }

func init() {
	var f fakeState
	_ = f.fakeStateCity
	_ = f.quarantined
	_ = f.pokeCount
	_ = f.rawCfg
	_ = f.cityBeadStore
	_ = f.autos
	_ = f.services
	_ = f.extmsgSvc
	_ = f.adapterReg
}
