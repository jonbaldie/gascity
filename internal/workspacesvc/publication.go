package workspacesvc

import (
	"strings"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/supervisor"
)

type publicationRefs struct {
	refs   map[string]supervisor.PublishedServiceRef
	exists bool
	err    error
}

func derivePublishedURL(pubCfg supervisor.PublicationConfig, refs publicationRefs, svc config.Service) (string, string) {
	visibility := config.PublicationVisibilityOrDefault(svc)
	if visibility == "private" {
		return "", ""
	}
	if refs.err != nil {
		return "", "publication_metadata_invalid"
	}
	if url, ok := authoritativePublishedURL(refs, svc.Name, visibility); ok {
		return url, "route_active"
	}
	if reason := publicationUnavailableReason(pubCfg, refs, visibility); reason != "" {
		return "", reason
	}
	return "", "publication_platform_url_missing"
}

func authoritativePublishedURL(refs publicationRefs, serviceName, visibility string) (string, bool) {
	ref, ok := refs.refs[serviceName]
	if !ok || ref.URL == "" {
		return "", false
	}
	if ref.Visibility != "" && ref.Visibility != visibility {
		return "", false
	}
	return ref.URL, true
}

func publicationUnavailableReason(pubCfg supervisor.PublicationConfig, refs publicationRefs, visibility string) string {
	provider := supervisor.ProviderOrDefault(pubCfg)
	if refs.exists && provider == "hosted" {
		return "publication_platform_url_missing"
	}
	if provider == "" {
		return "publication_requires_supervisor"
	}
	if provider != "hosted" {
		return "publication_provider_unsupported"
	}
	return hostedPublicationUnavailableReason(pubCfg, visibility)
}

func hostedPublicationUnavailableReason(pubCfg supervisor.PublicationConfig, visibility string) string {
	tenantSlug := normalizeRouteLabel(pubCfg.TenantSlug, "")
	if tenantSlug == "" {
		return "publication_tenant_slug_missing"
	}
	baseDomain := supervisor.BaseDomainForVisibility(pubCfg, visibility)
	if baseDomain == "" {
		return missingPublicationDomainReason(visibility)
	}
	if visibility == "tenant" && strings.TrimSpace(pubCfg.TenantAuth.PolicyRef) == "" {
		return "publication_tenant_auth_policy_missing"
	}
	return ""
}

func missingPublicationDomainReason(visibility string) string {
	switch visibility {
	case "public":
		return "publication_public_base_domain_missing"
	case "tenant":
		return "publication_tenant_base_domain_missing"
	default:
		return "publication_domain_missing"
	}
}

func normalizeRouteLabel(value, fallback string) string {
	return config.NormalizePublicationLabel(value, fallback)
}
