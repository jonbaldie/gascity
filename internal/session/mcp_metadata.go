package session

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/gastownhall/gascity/internal/runtime"
)

const (
	// MCPIdentityMetadataKey stores the stable identity used to materialize
	// MCP templates for a session.
	MCPIdentityMetadataKey = "mcp_identity"
	// MCPServersSnapshotMetadataKey stores the normalized ACP session/new MCP
	// server snapshot used to resume sessions when the current catalog cannot
	// be materialized.
	MCPServersSnapshotMetadataKey = "mcp_servers_snapshot"

	redactedMCPSnapshotValue = "__redacted__"
)

// EncodeMCPServersSnapshot returns the normalized metadata value for a
// session's persisted ACP session/new MCP server snapshot.
func EncodeMCPServersSnapshot(servers []runtime.MCPServerConfig) (string, error) {
	normalized := normalizeMCPServersSnapshotForMetadata(servers)
	if len(normalized) == 0 {
		return "", nil
	}
	data, err := json.Marshal(normalized)
	if err != nil {
		return "", fmt.Errorf("marshal MCP server snapshot: %w", err)
	}
	return string(data), nil
}

// DecodeMCPServersSnapshot parses a persisted ACP session/new MCP server
// snapshot from session metadata.
func DecodeMCPServersSnapshot(raw string) ([]runtime.MCPServerConfig, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var servers []runtime.MCPServerConfig
	if err := json.Unmarshal([]byte(raw), &servers); err != nil {
		return nil, fmt.Errorf("unmarshal MCP server snapshot: %w", err)
	}
	return runtime.NormalizeMCPServerConfigs(servers), nil
}

// StoredMCPSnapshotContainsRedactions reports whether a decoded persisted MCP
// snapshot contains redacted secret placeholders.
func StoredMCPSnapshotContainsRedactions(servers []runtime.MCPServerConfig) bool {
	for _, server := range servers {
		if snapshotMapContainsRedactions(server.Env) ||
			snapshotMapContainsRedactions(server.Headers) ||
			snapshotArgsContainRedactions(server.Args) ||
			strings.Contains(server.URL, redactedMCPSnapshotValue) {
			return true
		}
	}
	return false
}

// SanitizeStoredMCPSnapshotForResume strips redacted secret placeholders from
// a stored MCP snapshot while preserving any non-secret fields that can still
// help degraded resume reconstruct MCP hints.
func SanitizeStoredMCPSnapshotForResume(servers []runtime.MCPServerConfig) []runtime.MCPServerConfig {
	if len(servers) == 0 {
		return nil
	}
	normalized := runtime.NormalizeMCPServerConfigs(servers)
	for i := range normalized {
		normalized[i].Args = sanitizeStoredMCPMetadataArgs(normalized[i].Args)
		normalized[i].Env = sanitizeStoredMCPMetadataMap(normalized[i].Env)
		normalized[i].URL = sanitizeStoredMCPMetadataURL(normalized[i].URL)
		normalized[i].Headers = sanitizeStoredMCPMetadataMap(normalized[i].Headers)
	}
	return runtime.NormalizeMCPServerConfigs(normalized)
}

// WithStoredMCPMetadata returns a metadata map augmented with the stable MCP
// identity and normalized ACP session/new snapshot for the session.
func WithStoredMCPMetadata(meta map[string]string, identity string, servers []runtime.MCPServerConfig) (map[string]string, error) {
	if meta == nil {
		meta = make(map[string]string)
	}
	identity = strings.TrimSpace(identity)
	if identity != "" {
		meta[MCPIdentityMetadataKey] = identity
	}
	snapshot, err := EncodeMCPServersSnapshot(servers)
	if err != nil {
		return nil, err
	}
	if snapshot != "" {
		meta[MCPServersSnapshotMetadataKey] = snapshot
	} else if _, ok := meta[MCPServersSnapshotMetadataKey]; ok {
		meta[MCPServersSnapshotMetadataKey] = ""
	}
	return meta, nil
}

func normalizeMCPServersSnapshotForMetadata(servers []runtime.MCPServerConfig) []runtime.MCPServerConfig {
	normalized := runtime.NormalizeMCPServerConfigs(servers)
	for i := range normalized {
		normalized[i].Args = redactMCPMetadataArgs(normalized[i].Args)
		normalized[i].Env = redactMCPMetadataMap(normalized[i].Env)
		normalized[i].URL = redactMCPMetadataURL(normalized[i].URL)
		normalized[i].Headers = redactMCPMetadataMap(normalized[i].Headers)
	}
	return normalized
}

func redactMCPMetadataArgs(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, 0, len(args))
	redactNext := false
	for _, arg := range args {
		redacted, next := redactMCPMetadataArg(arg, redactNext)
		out = append(out, redacted)
		redactNext = next
	}
	return out
}

func redactMCPMetadataArg(arg string, redactNext bool) (string, bool) {
	if redactNext || isSensitiveMCPMetadataValue(arg) {
		return redactedMCPSnapshotValue, false
	}
	if redactedURL := redactMCPMetadataURL(arg); redactedURL != arg {
		return redactedURL, false
	}
	if key, value, ok := strings.Cut(arg, "="); ok && isSensitiveMCPMetadataToken(key) {
		if strings.TrimSpace(value) == "" {
			return key + "=", false
		}
		return key + "=" + redactedMCPSnapshotValue, false
	}
	if isSensitiveMCPMetadataToken(arg) && strings.HasPrefix(strings.TrimSpace(arg), "-") {
		return arg, true
	}
	return arg, false
}

func redactMCPMetadataMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key := range in {
		out[key] = redactedMCPSnapshotValue
	}
	return out
}

func redactMCPMetadataURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	changed := false
	if parsed.User != nil {
		if _, hasPassword := parsed.User.Password(); hasPassword {
			parsed.User = url.UserPassword(redactedMCPSnapshotValue, redactedMCPSnapshotValue)
		} else {
			parsed.User = url.User(redactedMCPSnapshotValue)
		}
		changed = true
	}
	if query := parsed.Query(); len(query) > 0 {
		for key := range query {
			query.Set(key, redactedMCPSnapshotValue)
		}
		parsed.RawQuery = query.Encode()
		changed = true
	}
	if !changed {
		return raw
	}
	return parsed.String()
}

func snapshotMapContainsRedactions(in map[string]string) bool {
	for _, value := range in {
		if value == redactedMCPSnapshotValue {
			return true
		}
	}
	return false
}

func snapshotArgsContainRedactions(args []string) bool {
	for _, arg := range args {
		if strings.Contains(arg, redactedMCPSnapshotValue) {
			return true
		}
	}
	return false
}

func sanitizeStoredMCPMetadataArgs(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, 0, len(args))
	argCount := len(args)
	for i := 0; i < argCount; i++ {
		arg, skipNext := sanitizeStoredMCPMetadataArg(args, i)
		if arg != "" {
			out = append(out, arg)
		}
		i += skipNext
	}
	return out
}

func sanitizeStoredMCPMetadataArg(args []string, index int) (string, int) {
	arg := args[index]
	if isRedactedMCPMetadataFlag(args, index) {
		return "", 1
	}
	if !strings.Contains(arg, redactedMCPSnapshotValue) {
		return arg, 0
	}
	if isRedactedMCPMetadataAssignment(arg) {
		return "", 0
	}
	if sanitizedURL := sanitizeStoredMCPMetadataURL(arg); sanitizedURL != "" && sanitizedURL != arg {
		return sanitizedURL, 0
	}
	return "", 0
}

func isRedactedMCPMetadataFlag(args []string, index int) bool {
	if index+1 >= len(args) || !strings.Contains(args[index+1], redactedMCPSnapshotValue) {
		return false
	}
	arg := strings.TrimSpace(args[index])
	return strings.HasPrefix(arg, "-") && isSensitiveMCPMetadataToken(arg)
}

func isRedactedMCPMetadataAssignment(arg string) bool {
	key, value, ok := strings.Cut(arg, "=")
	return ok && isSensitiveMCPMetadataToken(key) && strings.Contains(value, redactedMCPSnapshotValue)
}

func sanitizeStoredMCPMetadataMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string)
	for key, value := range in {
		if strings.Contains(value, redactedMCPSnapshotValue) {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeStoredMCPMetadataURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, redactedMCPSnapshotValue) {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	removeRedactedMCPURLUser(parsed)
	removeRedactedMCPURLQueryValues(parsed)
	sanitized := parsed.String()
	if strings.Contains(sanitized, redactedMCPSnapshotValue) {
		return ""
	}
	return sanitized
}

func removeRedactedMCPURLUser(parsed *url.URL) {
	if parsed.User != nil && strings.Contains(parsed.User.String(), redactedMCPSnapshotValue) {
		parsed.User = nil
	}
}

func removeRedactedMCPURLQueryValues(parsed *url.URL) {
	query := parsed.Query()
	for key, values := range query {
		filtered := nonRedactedMCPURLQueryValues(values)
		if len(filtered) == 0 {
			query.Del(key)
			continue
		}
		query[key] = filtered
	}
	parsed.RawQuery = query.Encode()
}

func nonRedactedMCPURLQueryValues(values []string) []string {
	filtered := values[:0]
	for _, value := range values {
		if !strings.Contains(value, redactedMCPSnapshotValue) {
			filtered = append(filtered, value)
		}
	}
	return filtered
}

func isSensitiveMCPMetadataToken(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, token := range []string{
		"token", "secret", "password", "passwd", "authorization", "auth", "bearer", "cookie", "api-key", "apikey",
	} {
		if strings.Contains(value, token) {
			return true
		}
	}
	return false
}

func isSensitiveMCPMetadataValue(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(value, "authorization:") ||
		strings.HasPrefix(value, "bearer ") ||
		strings.HasPrefix(value, "basic ") ||
		strings.HasPrefix(value, "token ")
}
