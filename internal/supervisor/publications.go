package supervisor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PublicationStoreVersion is the current schema version of the publication store file.
const PublicationStoreVersion = 1

// PublicationStore is the machine-managed authoritative mapping from workspace
// services to externally routable published URLs.
type PublicationStore struct {
	Version int                           `json:"version"`
	Cities  map[string]PublicationCityRef `json:"cities,omitempty"`
}

// PublicationCityRef holds the published service references for a single city.
type PublicationCityRef struct {
	Services []PublishedServiceRef `json:"services,omitempty"`
}

// PublishedServiceRef describes a single published service within a city.
type PublishedServiceRef struct {
	ServiceName string `json:"service_name"`
	Visibility  string `json:"visibility,omitempty"`
	URL         string `json:"url,omitempty"`
}

// LoadCityPublicationRefs reads the publication store at path and returns the service
// references for the given cityPath. The bool indicates whether the store file was found.
func LoadCityPublicationRefs(path, cityPath string) (map[string]PublishedServiceRef, bool, error) {
	if strings.TrimSpace(path) == "" {
		return nil, false, nil
	}
	store, found, err := loadPublicationStore(path)
	if err != nil || !found {
		return nil, found, err
	}
	city, found := publicationCityRef(store, cityPath)
	if !found {
		return map[string]PublishedServiceRef{}, true, nil
	}
	return normalizedPublishedServiceRefs(city), true, nil
}

func loadPublicationStore(path string) (PublicationStore, bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return PublicationStore{}, false, nil
	}
	if err != nil {
		return PublicationStore{}, true, err
	}
	var store PublicationStore
	if err := json.Unmarshal(data, &store); err != nil {
		return PublicationStore{}, true, fmt.Errorf("decode publication store: %w", err)
	}
	if store.Version != PublicationStoreVersion {
		return PublicationStore{}, true, fmt.Errorf("unsupported publication store version %d", store.Version)
	}
	return store, true, nil
}

func publicationCityRef(store PublicationStore, cityPath string) (PublicationCityRef, bool) {
	cityKey := filepath.Clean(cityPath)
	for rawKey, candidate := range store.Cities {
		if filepath.Clean(rawKey) == cityKey {
			return candidate, true
		}
	}
	return PublicationCityRef{}, false
}

func normalizedPublishedServiceRefs(city PublicationCityRef) map[string]PublishedServiceRef {
	refs := make(map[string]PublishedServiceRef, len(city.Services))
	for _, item := range city.Services {
		name := strings.TrimSpace(item.ServiceName)
		if name == "" {
			continue
		}
		item.ServiceName = name
		item.Visibility = strings.TrimSpace(strings.ToLower(item.Visibility))
		item.URL = strings.TrimSpace(item.URL)
		refs[name] = item
	}
	return refs
}
