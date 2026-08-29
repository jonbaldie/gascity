package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/sourceworkflow"
)

// SlingOutput is the Huma response for POST /v0/sling.
// The HTTP status code varies (200 for direct sling, 201 for workflow launch),
// so we use a custom status field.
type SlingOutput struct {
	Status int `header:"_status" doc:"HTTP status code."`
	Body   slingResponse
}

// humaHandleSling is the Huma-typed handler for POST /v0/sling.
func (s *Server) humaHandleSling(ctx context.Context, input *SlingInput) (*SlingOutput, error) {
	body := slingBodyFromInput(input)

	if body.Target == "" {
		return nil, huma.Error400BadRequest("target agent or pool is required")
	}

	body.ScopeKind = strings.TrimSpace(body.ScopeKind)
	body.ScopeRef = strings.TrimSpace(body.ScopeRef)

	cfg := s.state.Config()
	body.Target = qualifySlingTarget(cfg, body.Target, slingRigContext(body))
	agentCfg, ok := findAgent(cfg, body.Target)
	if !ok {
		return nil, huma.Error404NotFound("target " + body.Target + " not found")
	}

	if err := validateSlingBody(body, agentCfg); err != nil {
		return nil, err
	}

	resp, status, code, message, conflict := s.execSling(ctx, body, agentCfg.EffectiveDefaultSlingFormula())
	if code != "" {
		return s.slingHTTPError(body, agentCfg, status, code, message, conflict)
	}

	return &SlingOutput{
		Status: status,
		Body:   *resp,
	}, nil
}

func slingBodyFromInput(input *SlingInput) slingBody {
	return slingBody{
		Rig:            input.Body.Rig,
		Target:         input.Body.Target,
		Bead:           input.Body.Bead,
		Formula:        input.Body.Formula,
		AttachedBeadID: input.Body.AttachedBeadID,
		Title:          input.Body.Title,
		Vars:           input.Body.Vars,
		ScopeKind:      input.Body.ScopeKind,
		ScopeRef:       input.Body.ScopeRef,
		Force:          input.Body.Force,
	}
}

func validateSlingBody(body slingBody, agentCfg config.Agent) error {
	if err := validateSlingContent(body); err != nil {
		return err
	}
	if err := validateSlingWorkflowOptions(body, agentCfg); err != nil {
		return err
	}
	return validateSlingScope(body, agentCfg)
}

func validateSlingContent(body slingBody) error {
	if body.Bead == "" && body.Formula == "" {
		return huma.Error400BadRequest("bead or formula is required")
	}
	if body.Bead != "" && body.Formula != "" {
		return huma.Error400BadRequest("bead and formula are mutually exclusive")
	}
	if body.Bead != "" && body.AttachedBeadID != "" {
		return huma.Error400BadRequest("bead and attached_bead_id are mutually exclusive")
	}
	return nil
}

func validateSlingWorkflowOptions(body slingBody, agentCfg config.Agent) error {
	workflowLaunchOptions := slingHasWorkflowLaunchOptions(body)
	defaultFormulaLaunch := slingUsesDefaultFormula(body, agentCfg)
	if body.Formula == "" && body.AttachedBeadID != "" {
		return huma.Error400BadRequest("formula is required when attached_bead_id is provided")
	}
	if body.Formula == "" && workflowLaunchOptions && !defaultFormulaLaunch {
		return huma.Error400BadRequest("formula or target default formula is required when vars, title, or scope are provided")
	}
	return nil
}

func slingHasWorkflowLaunchOptions(body slingBody) bool {
	return body.AttachedBeadID != "" ||
		len(body.Vars) > 0 ||
		body.Title != "" ||
		body.ScopeKind != "" ||
		body.ScopeRef != ""
}

func validateSlingScope(body slingBody, agentCfg config.Agent) error {
	if err := validateSlingScopePair(body); err != nil {
		return err
	}
	if err := validateSlingScopeKind(body.ScopeKind); err != nil {
		return err
	}
	return validateSlingRigScope(body, agentCfg)
}

func validateSlingScopePair(body slingBody) error {
	if body.ScopeKind == "" && body.ScopeRef != "" {
		return huma.Error400BadRequest("scope_kind and scope_ref must be provided together")
	}
	if body.ScopeKind != "" && body.ScopeRef == "" {
		return huma.Error400BadRequest("scope_kind and scope_ref must be provided together")
	}
	return nil
}

func validateSlingScopeKind(kind string) error {
	if kind == "" || kind == "city" || kind == "rig" {
		return nil
	}
	return huma.Error400BadRequest("scope_kind must be 'city' or 'rig'")
}

func validateSlingRigScope(body slingBody, agentCfg config.Agent) error {
	if body.ScopeKind != "rig" {
		return nil
	}
	if body.ScopeRef == "" {
		return nil
	}
	if agentCfg.Dir != body.ScopeRef {
		msg := "scope_ref " + body.ScopeRef + " conflicts with resolved target rig " + agentCfg.Dir
		if agentCfg.Dir == "" {
			msg = "scope_ref " + body.ScopeRef + " requires a rig-scoped target; resolved target " + body.Target + " is city-scoped"
		}
		return huma.Error400BadRequest(msg)
	}
	if body.Rig != "" && body.Rig != body.ScopeRef {
		return huma.Error400BadRequest("rig " + body.Rig + " conflicts with scope_ref " + body.ScopeRef)
	}
	return nil
}

func (s *Server) slingHTTPError(body slingBody, agentCfg config.Agent, status int, code, message string, conflict *sourceworkflow.ConflictError) (*SlingOutput, error) {
	if status == http.StatusNotFound {
		return nil, huma.Error404NotFound(message)
	}
	if conflict != nil && status == http.StatusConflict {
		return nil, s.slingConflictHTTPError(body, agentCfg, message, conflict)
	}
	if status >= http.StatusInternalServerError {
		return nil, huma.Error500InternalServerError(message)
	}
	if code == "missing_bead" {
		return nil, slingProblemError(slingMissingBeadProblemType, message)
	}
	if code == "cross_rig" {
		return nil, slingProblemError(slingCrossRigProblemType, message)
	}
	return nil, huma.Error400BadRequest(message)
}

func slingProblemError(problemType, message string) *huma.ErrorModel {
	return &huma.ErrorModel{
		Type:   problemType,
		Status: http.StatusBadRequest,
		Title:  http.StatusText(http.StatusBadRequest),
		Detail: message,
	}
}

func (s *Server) slingConflictHTTPError(body slingBody, agentCfg config.Agent, message string, conflict *sourceworkflow.ConflictError) *huma.ErrorModel {
	storeRef := s.slingStoreRef(body.Rig, agentCfg, slingStoreBeadID(body))
	hint := sourceWorkflowCleanupHint(conflict.SourceBeadID, storeRef)
	return &huma.ErrorModel{
		Status: http.StatusConflict,
		Title:  http.StatusText(http.StatusConflict),
		Detail: message,
		Errors: []*huma.ErrorDetail{
			{Location: "body.source_bead_id", Value: conflict.SourceBeadID},
			{Location: "body.blocking_workflow_ids", Value: conflict.WorkflowIDs},
			{Location: "body.hint", Value: hint},
		},
	}
}
