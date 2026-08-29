package api

import "github.com/gastownhall/gascity/internal/runtime"

// sessionStreamEventMap is the event map for the session SSE stream.
// Extracted so it can be referenced from the scoped registration site
// without re-defining the shape.
func sessionStreamEventMap() map[string]any {
	return map[string]any{
		"turn":      SessionStreamMessageEvent{},
		"message":   SessionStreamRawMessageEvent{},
		"activity":  SessionActivityEvent{},
		"pending":   runtime.PendingInteraction{},
		"heartbeat": HeartbeatEvent{},
	}
}

// registerCityRoutes registers per-city Huma operations at their
// user-facing scoped paths ("/v0/city/{cityName}/..."). Called from
// NewSupervisorMux after registerSupervisorRoutes.
//
// All entries use the cityGet/Post/Patch/Delete/Put/Register plus
// sseCityPrecheck/sseCityStream helpers from city_scope.go, which
// embed the /v0/city/{cityName} prefix and wrap each handler with
// per-request city resolution.
func (sm *SupervisorMux) registerCityRoutes() {
	registerCityCoreRoutes(sm)
	registerCityAgentRoutes(sm)
	registerCityProviderRoutes(sm)
	registerCityRigRoutes(sm)
	registerCityPatchRoutes(sm)
	registerCityBeadRoutes(sm)
	registerCityMailRoutes(sm)
	registerCityConvoyRoutes(sm)
	registerCityOrderAndFormulaRoutes(sm)
	registerCityServiceAndSessionRoutes(sm)
	registerCityStreamRoutes(sm)
	registerCityExtMsgRoutes(sm)
}
