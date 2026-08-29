package worker

import (
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/events"
)

// NewSessionHandle constructs a session-backed worker handle.
func NewSessionHandle(cfg SessionHandleConfig) (*SessionHandle, error) {
	if cfg.Manager == nil {
		return nil, fmt.Errorf("%w: manager is required", ErrHandleConfig)
	}

	spec := normalizeSessionHandleSpec(cfg.Session)
	if err := validateSessionHandleSpec(spec); err != nil {
		return nil, err
	}
	searchPaths := append([]string(nil), cfg.SearchPaths...)
	adapter := sessionHandleAdapter(cfg.Adapter, searchPaths)
	recorder := sessionHandleRecorder(cfg.Recorder)

	handle := &SessionHandle{
		manager:     cfg.Manager,
		adapter:     adapter,
		recorder:    recorder,
		searchPaths: searchPaths,
		session:     spec,
		sessionID:   strings.TrimSpace(spec.ID),
	}
	markSessionHandleFields(handle)
	return handle, nil
}

func normalizeSessionHandleSpec(input SessionSpec) SessionSpec {
	spec := cloneSessionSpec(input)
	if spec.Provider == "" {
		spec.Provider = profileFamily(spec.Profile)
	}
	if spec.Command == "" {
		spec.Command = spec.Provider
	}
	if spec.Title == "" {
		spec.Title = spec.Template
	}
	spec.Metadata = normalizeSessionHandleMetadata(spec)
	return spec
}

func normalizeSessionHandleMetadata(spec SessionSpec) map[string]string {
	metadata := cloneStringMap(spec.Metadata)
	if metadata == nil {
		metadata = map[string]string{}
	}
	if strings.TrimSpace(metadata["session_origin"]) == "" {
		metadata["session_origin"] = "worker"
	}
	if spec.Profile != "" && strings.TrimSpace(metadata["worker_profile"]) == "" {
		metadata["worker_profile"] = string(spec.Profile)
	}
	applyCanonicalProfileIdentityMetadata(spec.Profile, metadata)
	return metadata
}

func validateSessionHandleSpec(spec SessionSpec) error {
	if spec.ID != "" {
		return nil
	}
	switch {
	case strings.TrimSpace(spec.Template) == "":
		return fmt.Errorf("%w: template is required", ErrHandleConfig)
	case strings.TrimSpace(spec.WorkDir) == "":
		return fmt.Errorf("%w: work_dir is required", ErrHandleConfig)
	case strings.TrimSpace(spec.Provider) == "":
		return fmt.Errorf("%w: provider is required", ErrHandleConfig)
	default:
		return nil
	}
}

func sessionHandleAdapter(adapter SessionLogAdapter, searchPaths []string) SessionLogAdapter {
	if len(adapter.SearchPaths) == 0 {
		adapter.SearchPaths = append([]string(nil), searchPaths...)
	}
	return adapter
}

func sessionHandleRecorder(recorder events.Recorder) events.Recorder {
	if recorder == nil {
		return events.Discard
	}
	return recorder
}

func applyCanonicalProfileIdentityMetadata(profile Profile, metadata map[string]string) {
	if metadata == nil {
		return
	}
	identity, ok := CanonicalProfileIdentity(profile)
	if !ok {
		return
	}
	setIfEmpty(metadata, "worker_profile_provider_family", identity.ProviderFamily)
	setIfEmpty(metadata, "worker_profile_transport_class", identity.TransportClass)
	setIfEmpty(metadata, "worker_profile_behavior_version", identity.BehaviorClaimsVersion)
	setIfEmpty(metadata, "worker_profile_transcript_adapter_version", identity.TranscriptAdapterVersion)
	setIfEmpty(metadata, "worker_profile_compatibility_version", identity.CompatibilityVersion)
	setIfEmpty(metadata, "worker_profile_certification_fingerprint", identity.CertificationFingerprint)
}

func setIfEmpty(metadata map[string]string, key, value string) {
	if strings.TrimSpace(metadata[key]) == "" && strings.TrimSpace(value) != "" {
		metadata[key] = value
	}
}
