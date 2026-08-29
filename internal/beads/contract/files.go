// Package contract owns canonical beads/Dolt config and connection resolution.
package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/fsys"
	"gopkg.in/yaml.v3"
)

// EndpointOrigin describes who owns a scope's endpoint definition.
type EndpointOrigin string

// Canonical endpoint origin values.
const (
	EndpointOriginManagedCity   EndpointOrigin = "managed_city"
	EndpointOriginCityCanonical EndpointOrigin = "city_canonical"
	EndpointOriginInheritedCity EndpointOrigin = "inherited_city"
	EndpointOriginExplicit      EndpointOrigin = "explicit"
)

// EndpointStatus records whether a canonical external endpoint has been validated.
type EndpointStatus string

// Canonical endpoint status values.
const (
	EndpointStatusVerified   EndpointStatus = "verified"
	EndpointStatusUnverified EndpointStatus = "unverified"
)

// ConfigState is the canonical endpoint-bearing subset of .beads/config.yaml.
type ConfigState struct {
	IssuePrefix    string
	EndpointOrigin EndpointOrigin
	EndpointStatus EndpointStatus
	DoltHost       string
	DoltPort       string
	DoltUser       string
}

// MetadataState is the canonical subset of .beads/metadata.json used by GC.
type MetadataState struct {
	Database     string
	Backend      string
	DoltMode     string
	DoltDatabase string
}

var deprecatedMetadataKeys = []string{
	"dolt_host",
	"dolt_user",
	"dolt_password",
	"dolt_server_host",
	"dolt_server_port",
	"dolt_server_user",
	"dolt_port",
}

var deprecatedConfigKeys = []string{
	"dolt.password",
	"dolt_port",
	"dolt_server_port",
}

type configParseError struct {
	path string
	err  error
}

func (e *configParseError) Error() string {
	return fmt.Sprintf("parse config %s: %v", e.path, e.err)
}

func (e *configParseError) Unwrap() error {
	return e.err
}

// ReadIssuePrefix reads the canonical issue prefix from config when present.
func ReadIssuePrefix(fs fsys.FS, path string) (string, bool, error) {
	doc, err := readConfigDoc(fs, path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		if prefix, ok := scanConfigLineValue(fs, path, "issue_prefix:", "issue-prefix:"); ok {
			return prefix, true, nil
		}
		return "", false, err
	}
	if prefix, ok := configStringValue(mappingRoot(doc), "issue_prefix", "issue-prefix"); ok {
		return prefix, true, nil
	}
	return "", false, nil
}

// ReadAutoStartDisabled reports whether dolt.auto-start is disabled in config.
func ReadAutoStartDisabled(fs fsys.FS, path string) (bool, error) {
	doc, err := readConfigDoc(fs, path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		if value, ok := scanConfigLineValue(fs, path, "dolt.auto-start:"); ok {
			return value == "false", nil
		}
		return false, err
	}
	if value, ok := configStringValue(mappingRoot(doc), "dolt.auto-start"); ok {
		return value == "false", nil
	}
	return false, nil
}

// ReadEndpointStatus reads gc.endpoint_status when present.
func ReadEndpointStatus(fs fsys.FS, path string) (EndpointStatus, bool, error) {
	doc, err := readConfigDoc(fs, path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		if data, readErr := fs.ReadFile(path); readErr == nil {
			if value, ok := scanConfigLineValueFromData(data, "gc.endpoint_status:"); ok {
				status := EndpointStatus(value)
				switch status {
				case EndpointStatusVerified, EndpointStatusUnverified:
					return status, true, nil
				}
				return "", false, nil
			}
		}
		return "", false, err
	}
	if value, ok := configStringValue(mappingRoot(doc), "gc.endpoint_status"); ok {
		status := EndpointStatus(value)
		switch status {
		case EndpointStatusVerified, EndpointStatusUnverified:
			return status, true, nil
		}
	}
	return "", false, nil
}

// ReadConfigState reads canonical endpoint config from .beads/config.yaml.
func ReadConfigState(fs fsys.FS, path string) (ConfigState, bool, error) {
	doc, err := readConfigDoc(fs, path)
	if err != nil {
		if os.IsNotExist(err) {
			return ConfigState{}, false, nil
		}
		data, readErr := fs.ReadFile(path)
		if readErr != nil {
			return ConfigState{}, false, err
		}
		return readConfigStateFromData(data), true, nil
	}
	return readConfigStateFromRoot(mappingRoot(doc)), true, nil
}

// ScopeHasEndpointAuthority reports whether a scope config carries endpoint authority.
func ScopeHasEndpointAuthority(fs fsys.FS, scopeRoot string) bool {
	cfg, ok, err := ReadConfigState(fs, filepath.Join(scopeRoot, ".beads", "config.yaml"))
	if err != nil || !ok {
		return false
	}
	return ConfigHasEndpointAuthority(cfg)
}

// ReadDoltDatabase reads the pinned dolt_database from metadata.json.
func ReadDoltDatabase(fs fsys.FS, path string) (string, bool, error) {
	data, err := fs.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", false, nil
	}
	if value := trimmedString(meta["dolt_database"]); value != "" {
		return value, true, nil
	}
	return "", false, nil
}

// EnsureCanonicalConfig rewrites config.yaml into canonical GC-managed form.
func EnsureCanonicalConfig(fs fsys.FS, path string, state ConfigState) (bool, error) {
	doc, missing, err := loadCanonicalConfig(fs, path)
	if err != nil {
		if isConfigParseError(err) {
			return ensureCanonicalConfigFallback(fs, path, state)
		}
		return false, err
	}

	root := mappingRoot(doc)
	changed := missing
	changed = applyCanonicalIdentity(root, state) || changed
	changed = applyCanonicalEndpoint(root, state) || changed
	changed = applyCanonicalDolt(root, state) || changed
	changed = deleteKeys(root, deprecatedConfigKeys...) || changed
	return writeCanonicalConfigDocument(fs, path, doc, changed)
}

func loadCanonicalConfig(fs fsys.FS, path string) (*yaml.Node, bool, error) {
	doc, err := readConfigDoc(fs, path)
	if err == nil {
		return doc, false, nil
	}
	if os.IsNotExist(err) {
		return newConfigDoc(), true, nil
	}
	return nil, false, err
}

func applyCanonicalIdentity(root *yaml.Node, state ConfigState) bool {
	existingPrefix, _ := configStringValue(root, "issue_prefix", "issue-prefix")
	prefix := strings.TrimSpace(state.IssuePrefix)
	if prefix == "" {
		prefix = existingPrefix
	}

	changed := false
	if prefix != "" {
		changed = setString(root, "issue_prefix", prefix) || changed
		changed = setString(root, "issue-prefix", prefix) || changed
	}
	changed = setBool(root, "dolt.auto-start", false) || changed
	return changed
}

func applyCanonicalEndpoint(root *yaml.Node, state ConfigState) bool {
	changed := false
	if state.EndpointOrigin != "" {
		changed = setString(root, "gc.endpoint_origin", string(state.EndpointOrigin)) || changed
	}
	if state.EndpointStatus != "" {
		changed = setString(root, "gc.endpoint_status", string(state.EndpointStatus)) || changed
	}
	return changed
}

func applyCanonicalDolt(root *yaml.Node, state ConfigState) bool {
	changed := applyCanonicalDoltString(root, "dolt.host", state.DoltHost)
	changed = applyCanonicalDoltPort(root, state.DoltPort) || changed
	changed = applyCanonicalDoltString(root, "dolt.user", state.DoltUser) || changed
	return changed
}

func applyCanonicalDoltString(root *yaml.Node, key, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return deleteKeys(root, key)
	}
	return setString(root, key, value)
}

func applyCanonicalDoltPort(root *yaml.Node, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return deleteKeys(root, "dolt.port")
	}
	return setPort(root, "dolt.port", value)
}

func writeCanonicalConfigDocument(fs fsys.FS, path string, doc *yaml.Node, changed bool) (bool, error) {
	if !changed {
		return false, nil
	}

	encoded, err := marshalConfigDoc(doc)
	if err != nil {
		return false, err
	}
	return true, fs.WriteFile(path, encoded, 0o644)
}

// EnsureCanonicalMetadata rewrites metadata.json into canonical GC-managed form.
func EnsureCanonicalMetadata(fs fsys.FS, path string, state MetadataState) (bool, error) {
	meta, err := readMetadataDocument(fs, path)
	if err != nil {
		return false, err
	}
	changed := applyMetadataDefaults(meta, state)
	changed = removeDeprecatedMetadataKeys(meta) || changed
	if !changed {
		return false, nil
	}

	encoded, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return false, err
	}
	encoded = append(encoded, '\n')
	return true, fs.WriteFile(path, encoded, 0o644)
}

func readMetadataDocument(fs fsys.FS, path string) (map[string]any, error) {
	meta := map[string]any{}
	data, err := fs.ReadFile(path)
	if os.IsNotExist(err) {
		return meta, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return map[string]any{}, nil
	}
	return meta, nil
}

func applyMetadataDefaults(meta map[string]any, state MetadataState) bool {
	changed := false
	for key, want := range map[string]string{
		"database":      strings.TrimSpace(state.Database),
		"backend":       strings.TrimSpace(state.Backend),
		"dolt_mode":     strings.TrimSpace(state.DoltMode),
		"dolt_database": strings.TrimSpace(state.DoltDatabase),
	} {
		if want != "" && trimmedString(meta[key]) != want {
			meta[key] = want
			changed = true
		}
	}
	return changed
}

func removeDeprecatedMetadataKeys(meta map[string]any) bool {
	changed := false
	for _, key := range deprecatedMetadataKeys {
		if _, found := meta[key]; found {
			delete(meta, key)
			changed = true
		}
	}
	return changed
}

func ensureCanonicalConfigFallback(fs fsys.FS, path string, state ConfigState) (bool, error) {
	data, err := fs.ReadFile(path)
	if err != nil {
		return false, err
	}

	prefix := fallbackConfigPrefix(data, state)
	replacements := fallbackConfigReplacements(state, prefix)
	deletions := fallbackConfigDeletions(state)
	out, seen, changed := rewriteFallbackConfigLines(data, replacements, deletions)
	out, appended := appendFallbackConfigKeys(out, seen, replacements)
	changed = changed || appended
	if !changed {
		return false, nil
	}
	out = ensureFallbackConfigTrailingLine(out)
	return true, fs.WriteFile(path, []byte(strings.Join(out, "\n")), 0o644)
}

func fallbackConfigPrefix(data []byte, state ConfigState) string {
	prefix := strings.TrimSpace(state.IssuePrefix)
	if prefix != "" {
		return prefix
	}
	existing, _ := scanConfigLineValueFromData(data, "issue_prefix:", "issue-prefix:")
	return existing
}

func fallbackConfigReplacements(state ConfigState, prefix string) map[string]string {
	replacements := map[string]string{
		"dolt.auto-start": "dolt.auto-start: false",
	}
	if prefix != "" {
		replacements["issue_prefix"] = "issue_prefix: " + prefix
		replacements["issue-prefix"] = "issue-prefix: " + prefix
	}
	if state.EndpointOrigin != "" {
		replacements["gc.endpoint_origin"] = "gc.endpoint_origin: " + string(state.EndpointOrigin)
	}
	if state.EndpointStatus != "" {
		replacements["gc.endpoint_status"] = "gc.endpoint_status: " + string(state.EndpointStatus)
	}
	addFallbackDoltReplacement(replacements, "dolt.host", state.DoltHost)
	addFallbackDoltReplacement(replacements, "dolt.port", state.DoltPort)
	addFallbackDoltReplacement(replacements, "dolt.user", state.DoltUser)
	return replacements
}

func addFallbackDoltReplacement(replacements map[string]string, key, value string) {
	value = strings.TrimSpace(value)
	if value != "" {
		replacements[key] = key + ": " + value
	}
}

func fallbackConfigDeletions(state ConfigState) map[string]struct{} {
	deletions := map[string]struct{}{
		"dolt.password":    {},
		"dolt_port":        {},
		"dolt_server_port": {},
	}
	addFallbackDoltDeletion(deletions, "dolt.host", state.DoltHost)
	addFallbackDoltDeletion(deletions, "dolt.port", state.DoltPort)
	addFallbackDoltDeletion(deletions, "dolt.user", state.DoltUser)
	return deletions
}

func addFallbackDoltDeletion(deletions map[string]struct{}, key, value string) {
	if strings.TrimSpace(value) == "" {
		deletions[key] = struct{}{}
	}
}

func rewriteFallbackConfigLines(data []byte, replacements map[string]string, deletions map[string]struct{}) ([]string, map[string]bool, bool) {
	lines := strings.Split(string(data), "\n")
	out := make([]string, 0, len(lines)+len(replacements))
	seen := make(map[string]bool, len(replacements))
	changed := false
	for _, line := range lines {
		key, _, ok := topLevelConfigLine(line)
		if !ok {
			out = append(out, line)
			continue
		}
		if _, drop := deletions[key]; drop {
			changed = true
			continue
		}
		want, manage := replacements[key]
		if !manage {
			out = append(out, line)
			continue
		}
		if seen[key] {
			changed = true
			continue
		}
		seen[key] = true
		if strings.TrimSpace(line) != want {
			line = want
			changed = true
		}
		out = append(out, line)
	}
	return out, seen, changed
}

func appendFallbackConfigKeys(out []string, seen map[string]bool, replacements map[string]string) ([]string, bool) {
	changed := false
	for _, key := range []string{
		"issue_prefix",
		"issue-prefix",
		"dolt.auto-start",
		"gc.endpoint_origin",
		"gc.endpoint_status",
		"dolt.host",
		"dolt.port",
		"dolt.user",
	} {
		want, ok := replacements[key]
		if !ok || seen[key] {
			continue
		}
		out = append(out, want)
		changed = true
	}
	return out, changed
}

func ensureFallbackConfigTrailingLine(lines []string) []string {
	if len(lines) == 0 || strings.TrimSpace(lines[len(lines)-1]) != "" {
		return append(lines, "")
	}
	return lines
}

func isConfigParseError(err error) bool {
	var target *configParseError
	return errors.As(err, &target)
}

func newConfigDoc() *yaml.Node {
	return &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
}

func readConfigDoc(fs fsys.FS, path string) (*yaml.Node, error) {
	data, err := fs.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return newConfigDoc(), nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, &configParseError{path: path, err: err}
	}
	if len(doc.Content) == 0 {
		return newConfigDoc(), nil
	}
	if doc.Content[0].Kind != yaml.MappingNode {
		return nil, &configParseError{path: path, err: fmt.Errorf("root must be a mapping")}
	}
	return &doc, nil
}

func marshalConfigDoc(doc *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func mappingRoot(doc *yaml.Node) *yaml.Node {
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		return doc.Content[0]
	}
	return doc
}

func configStringValue(root *yaml.Node, keys ...string) (string, bool) {
	for _, key := range keys {
		if node := findValue(root, key); node != nil {
			if value := strings.TrimSpace(node.Value); value != "" {
				return value, true
			}
		}
	}
	return "", false
}

func scanConfigLineValue(fs fsys.FS, path string, prefixes ...string) (string, bool) {
	data, err := fs.ReadFile(path)
	if err != nil {
		return "", false
	}
	return scanConfigLineValueFromData(data, prefixes...)
}

func scanConfigLineValueFromData(data []byte, prefixes ...string) (string, bool) {
	for _, line := range strings.Split(string(data), string(rune(10))) {
		key, value, ok := topLevelConfigLine(line)
		if !ok {
			continue
		}
		candidate := key + ":"
		for _, prefix := range prefixes {
			if candidate == prefix && value != "" {
				return value, true
			}
		}
	}
	return "", false
}

func readConfigStateFromData(data []byte) ConfigState {
	return ConfigState{
		IssuePrefix:    scanConfigValueFromData(data, "issue_prefix:", "issue-prefix:"),
		EndpointOrigin: endpointOriginValue(scanConfigValueFromData(data, "gc.endpoint_origin:")),
		EndpointStatus: endpointStatusValue(scanConfigValueFromData(data, "gc.endpoint_status:")),
		DoltHost:       scanConfigValueFromData(data, "dolt.host:"),
		DoltPort:       scanConfigValueFromData(data, "dolt.port:"),
		DoltUser:       scanConfigValueFromData(data, "dolt.user:"),
	}
}

func readConfigStateFromRoot(root *yaml.Node) ConfigState {
	return ConfigState{
		IssuePrefix:    configValue(root, "issue_prefix", "issue-prefix"),
		EndpointOrigin: endpointOriginValue(configValue(root, "gc.endpoint_origin")),
		EndpointStatus: endpointStatusValue(configValue(root, "gc.endpoint_status")),
		DoltHost:       configValue(root, "dolt.host"),
		DoltPort:       configValue(root, "dolt.port"),
		DoltUser:       configValue(root, "dolt.user"),
	}
}

func configValue(root *yaml.Node, keys ...string) string {
	value, _ := configStringValue(root, keys...)
	return value
}

func scanConfigValueFromData(data []byte, prefixes ...string) string {
	value, _ := scanConfigLineValueFromData(data, prefixes...)
	return value
}

func topLevelConfigLine(line string) (key, value string, ok bool) {
	if strings.TrimSpace(line) == "" {
		return "", "", false
	}
	if strings.TrimLeft(line, " 	") != line {
		return "", "", false
	}
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "#") {
		return "", "", false
	}
	key, value, ok = strings.Cut(trimmed, ":")
	if !ok {
		return "", "", false
	}
	return strings.TrimSpace(key), strings.TrimSpace(value), true
}

func endpointOriginValue(value string) EndpointOrigin {
	origin := EndpointOrigin(strings.TrimSpace(value))
	switch origin {
	case EndpointOriginManagedCity, EndpointOriginCityCanonical, EndpointOriginInheritedCity, EndpointOriginExplicit:
		return origin
	default:
		return ""
	}
}

func endpointStatusValue(value string) EndpointStatus {
	status := EndpointStatus(strings.TrimSpace(value))
	switch status {
	case EndpointStatusVerified, EndpointStatusUnverified:
		return status
	default:
		return ""
	}
}

func findValue(root *yaml.Node, key string) *yaml.Node {
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}
	contentLength := len(root.Content)
	for i := 0; i+1 < contentLength; i += 2 {
		if root.Content[i].Value == key {
			return root.Content[i+1]
		}
	}
	return nil
}

func setString(root *yaml.Node, key, value string) bool {
	return setScalar(root, key, value, "!!str")
}

func setBool(root *yaml.Node, key string, value bool) bool {
	if value {
		return setScalar(root, key, "true", "!!bool")
	}
	return setScalar(root, key, "false", "!!bool")
}

func setPort(root *yaml.Node, key, value string) bool {
	if _, err := strconv.Atoi(value); err == nil {
		return setScalar(root, key, value, "!!int")
	}
	return setScalar(root, key, value, "!!str")
}

func setScalar(root *yaml.Node, key, value, tag string) bool {
	if root == nil || root.Kind != yaml.MappingNode {
		return false
	}
	out := make([]*yaml.Node, 0, len(root.Content))
	seen := false
	changed := false
	contentLength := len(root.Content)
	for i := 0; i+1 < contentLength; i += 2 {
		if root.Content[i].Value != key {
			out = append(out, root.Content[i], root.Content[i+1])
			continue
		}
		if seen {
			changed = true
			continue
		}
		seen = true
		current, replaced := replacementScalar(root.Content[i+1], value, tag)
		changed = changed || replaced
		out = append(out, root.Content[i], current)
	}
	if seen {
		if changed {
			root.Content = out
		}
		return changed
	}
	root.Content = append(root.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value},
	)
	return true
}

func replacementScalar(current *yaml.Node, value, tag string) (*yaml.Node, bool) {
	if current.Kind == yaml.ScalarNode && current.Value == value && current.Tag == tag {
		return current, false
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value}, true
}

func deleteKeys(root *yaml.Node, keys ...string) bool {
	if root == nil || root.Kind != yaml.MappingNode || len(keys) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	out := make([]*yaml.Node, 0, len(root.Content))
	changed := false
	contentLength := len(root.Content)
	for i := 0; i+1 < contentLength; i += 2 {
		if _, ok := set[root.Content[i].Value]; ok {
			changed = true
			continue
		}
		out = append(out, root.Content[i], root.Content[i+1])
	}
	if changed {
		root.Content = out
	}
	return changed
}

func trimmedString(value any) string {
	trimmed := strings.TrimSpace(fmt.Sprint(value))
	if trimmed == "<nil>" {
		return ""
	}
	return trimmed
}
