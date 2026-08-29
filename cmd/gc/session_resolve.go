// session_resolve.go provides CLI-level session resolution.
// The core resolution logic lives in internal/session.ResolveSessionID.
package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
)

// resolveSessionID delegates to session.ResolveSessionID.
func resolveSessionID(store beads.Store, identifier string) (string, error) {
	return session.ResolveSessionID(store, identifier)
}

func resolveSessionIDAllowClosed(store beads.Store, identifier string) (string, error) {
	return session.ResolveSessionIDAllowClosed(store, identifier)
}

type namedSessionResolveOptions struct {
	allowClosed         bool
	materialize         bool
	materializeMetadata map[string]string
}

const templateTargetPrefix = "template:"

type templateTarget struct {
	template   string
	forceFresh bool
}

var errNamedSessionConflict = errors.New("configured named session conflict")

func resolveConfiguredNamedSessionID(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	identifier string,
	opts namedSessionResolveOptions,
) (string, bool, error) {
	if !configuredNamedSessionInputsValid(cfg, store) {
		return "", false, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	cityName, spec, ok, err := configuredNamedSessionTarget(cityPath, cfg, identifier)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	candidates, err := session.NamedSessionResolutionCandidates(store, spec)
	if err != nil {
		return "", true, err
	}
	if id, matched, err := resolveConfiguredNamedSessionCandidates(cityPath, cfg, store, cityName, identifier, spec, candidates, opts); matched || err != nil {
		return id, true, err
	}
	if !opts.materialize {
		return "", false, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	id, err := ensureSessionIDForTemplateWithOptions(cityPath, cfg, store, spec.Identity, io.Discard, ensureSessionForTemplateOptions{
		materializeMetadata: opts.materializeMetadata,
	})
	return id, true, err
}

func configuredNamedSessionInputsValid(cfg *config.City, store beads.Store) bool {
	return cfg != nil && store != nil
}

func resolveConfiguredNamedSessionCandidates(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	cityName string,
	identifier string,
	spec namedSessionSpec,
	candidates []beads.Bead,
	opts namedSessionResolveOptions,
) (string, bool, error) {
	if bead, ok := session.FindCanonicalNamedSessionBead(candidates, spec); ok {
		return bead.ID, true, nil
	}
	// When materializing, check for a closed bead with this identity and
	// reopen it (preserves bead ID for reference continuity).
	if id, ok := reopenConfiguredNamedSessionID(cityPath, cfg, store, cityName, spec, opts); ok {
		return id, true, nil
	}
	if bead, conflict := session.FindNamedSessionConflict(candidates, spec); conflict {
		return "", true, fmt.Errorf("%w: %q conflicts with configured named session %q via live bead %s", errNamedSessionConflict, identifier, spec.Identity, bead.ID)
	}
	return "", false, nil
}

func configuredNamedSessionTarget(cityPath string, cfg *config.City, identifier string) (string, namedSessionSpec, bool, error) {
	cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
	spec, ok, err := findNamedSessionSpecForTarget(cfg, cityName, identifier)
	return cityName, spec, ok, err
}

func reopenConfiguredNamedSessionID(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	cityName string,
	spec namedSessionSpec,
	opts namedSessionResolveOptions,
) (string, bool) {
	if !opts.materialize {
		return "", false
	}
	bead, ok := reopenClosedConfiguredNamedSessionBead(reopenNamedSessionRequest{
		cityPath: cityPath, store: store, cfg: cfg, cityName: cityName,
		identity: spec.Identity, sessionName: spec.SessionName, state: "stopped",
		now: time.Now().UTC(), extraMeta: opts.materializeMetadata, stderr: io.Discard,
	})
	if !ok {
		return "", false
	}
	return bead.ID, true
}

func resolveSessionIDWithConfig(cityPath string, cfg *config.City, store beads.Store, identifier string) (string, error) {
	return resolveSessionIDWithOptions(cityPath, cfg, store, identifier, namedSessionResolveOptions{})
}

func resolveSessionIDAllowClosedWithConfig(cityPath string, cfg *config.City, store beads.Store, identifier string) (string, error) {
	return resolveSessionIDWithOptions(cityPath, cfg, store, identifier, namedSessionResolveOptions{allowClosed: true})
}

func resolveSessionIDMaterializingNamed(cityPath string, cfg *config.City, store beads.Store, identifier string) (string, error) {
	return resolveSessionIDWithOptions(cityPath, cfg, store, identifier, namedSessionResolveOptions{materialize: true})
}

func resolveSessionIDMaterializingNamedWithMetadata(cityPath string, cfg *config.City, store beads.Store, identifier string, metadata map[string]string) (string, error) {
	return resolveSessionIDWithOptions(cityPath, cfg, store, identifier, namedSessionResolveOptions{
		materialize:         true,
		materializeMetadata: metadata,
	})
}

func parseTemplateTarget(identifier string) (templateTarget, bool) {
	identifier = strings.TrimSpace(identifier)
	if !strings.HasPrefix(identifier, templateTargetPrefix) {
		return templateTarget{}, false
	}
	name := normalizeNamedSessionTarget(strings.TrimSpace(strings.TrimPrefix(identifier, templateTargetPrefix)))
	if name == "" {
		return templateTarget{}, false
	}
	return templateTarget{
		template:   name,
		forceFresh: true,
	}, true
}

func resolveSessionIDWithOptions(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	identifier string,
	opts namedSessionResolveOptions,
) (string, error) {
	if store == nil {
		return "", fmt.Errorf("session store unavailable")
	}
	if _, ok := parseTemplateTarget(identifier); ok {
		return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	if id, err := resolveSessionIDFromCandidates(
		func() (string, error) { return session.ResolveSessionIDByExactID(store, identifier) },
		func() (string, error) {
			return resolveConfiguredNamedSessionForLookup(cityPath, cfg, store, identifier, opts)
		},
		func() (string, error) { return resolveLegacySessionIDWithConfig(store, cfg, identifier) },
		func() (string, error) { return resolveOpenQualifiedAliasBasename(store, identifier) },
	); err == nil {
		return id, nil
	} else if !errors.Is(err, session.ErrSessionNotFound) {
		return "", err
	}
	if opts.allowClosed {
		if id, err := resolveClosedSessionIDWithConfig(cityPath, cfg, store, identifier); err == nil {
			return id, nil
		} else if !errors.Is(err, session.ErrSessionNotFound) {
			return "", err
		}
	}
	return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
}

func resolveConfiguredNamedSessionForLookup(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	identifier string,
	opts namedSessionResolveOptions,
) (string, error) {
	id, matched, err := resolveConfiguredNamedSessionID(cityPath, cfg, store, identifier, opts)
	if err == nil {
		return id, nil
	}
	if matched || !errors.Is(err, session.ErrSessionNotFound) {
		return "", fmt.Errorf("resolving configured named session %q: %w", identifier, err)
	}
	return "", err
}

func resolveSessionIDFromCandidates(resolvers ...func() (string, error)) (string, error) {
	for _, resolve := range resolvers {
		id, err := resolve()
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, session.ErrSessionNotFound) {
			return "", err
		}
	}
	return "", session.ErrSessionNotFound
}

func resolveLegacySessionIDWithConfig(store beads.Store, cfg *config.City, identifier string) (string, error) {
	id, err := session.ResolveSessionID(store, identifier)
	if err != nil || cfg == nil {
		return id, err
	}
	bead, err := store.Get(id)
	if err != nil || !isNamedSessionBead(bead) {
		return id, nil
	}
	identity := namedSessionIdentity(bead)
	if identity != "" && config.FindNamedSession(cfg, identity) == nil {
		return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	return id, nil
}

func resolveClosedSessionIDWithConfig(cityPath string, cfg *config.City, store beads.Store, identifier string) (string, error) {
	if cfg != nil {
		cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
		if _, ok, err := findNamedSessionSpecForTarget(cfg, cityName, identifier); err != nil {
			return "", err
		} else if ok {
			return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
		}
	}
	return session.ResolveSessionIDAllowClosed(store, identifier)
}

func resolveOpenQualifiedAliasBasename(store beads.Store, identifier string) (string, error) {
	identifier = strings.TrimSpace(identifier)
	if store == nil || identifier == "" || strings.Contains(identifier, "/") {
		return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	matches, err := openQualifiedAliasBasenameMatches(store, identifier)
	if err != nil {
		return "", err
	}
	return resolveAliasBasenameMatches(identifier, matches)
}

func openQualifiedAliasBasenameMatches(store beads.Store, identifier string) ([]beads.Bead, error) {
	all, err := store.List(beads.ListQuery{Label: session.LabelSession})
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}
	matches := make([]beads.Bead, 0, 1)
	for _, b := range all {
		if !session.IsSessionBeadOrRepairable(b) || b.Status == "closed" {
			continue
		}
		session.RepairEmptyType(store, &b)
		alias := strings.TrimSpace(b.Metadata["alias"])
		if alias == "" || !strings.Contains(alias, "/") || session.TargetBasename(alias) != identifier {
			continue
		}
		matches = append(matches, b)
	}
	return matches, nil
}

func resolveAliasBasenameMatches(identifier string, matches []beads.Bead) (string, error) {
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	case 1:
		return matches[0].ID, nil
	default:
		labels := make([]string, 0, len(matches))
		for _, match := range matches {
			labels = append(labels, fmt.Sprintf("%s (%s)", match.ID, strings.TrimSpace(match.Metadata["alias"])))
		}
		return "", fmt.Errorf("%w: %q matches %d sessions: %s", session.ErrAmbiguous, identifier, len(matches), strings.Join(labels, ", "))
	}
}
