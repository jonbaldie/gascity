package materialize

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/template"

	"github.com/BurntSushi/toml"
)

var validMCPServerName = regexp.MustCompile(`^[a-z0-9-]+$`)

// MCPTransport identifies the neutral transport type supported by the MCP
// catalog and provider projections.
type MCPTransport string

const (
	// MCPTransportStdio is a stdio-launched MCP server.
	MCPTransportStdio MCPTransport = "stdio"
	// MCPTransportHTTP is a streamable HTTP MCP server.
	MCPTransportHTTP MCPTransport = "http"
	// MCPTransportSSE is an SSE-connected MCP server.
	MCPTransportSSE MCPTransport = "sse"
)

// MCPServer is the canonical neutral MCP model after parsing,
// template expansion, transport validation, and relative path
// resolution.
type MCPServer struct {
	Name        string
	Description string
	Transport   MCPTransport
	Command     string
	Args        []string
	Env         map[string]string
	URL         string
	Headers     map[string]string
	SourceFile  string
	SourceDir   string
	Template    bool
	Layer       string
	Origin      string
}

// MCPShadow records a same-name replacement across precedence layers.
type MCPShadow struct {
	Name       string
	Winner     string
	Loser      string
	WinnerFile string
	LoserFile  string
}

// MCPCatalog is a precedence-resolved MCP server set.
type MCPCatalog struct {
	Servers  []MCPServer
	Shadows  []MCPShadow
	ByName   map[string]MCPServer
	ByLayer  map[string][]MCPServer
	RawOrder []string
}

// MCPKV is a canonical map entry used for deterministic equality and hashing.
type MCPKV struct {
	Key   string
	Value string
}

// NormalizedMCPServer is the deterministic behavioral form used for equality
// and drift hashing. Metadata and source provenance are intentionally excluded.
type NormalizedMCPServer struct {
	Name      string
	Transport MCPTransport
	Command   string
	Args      []string
	Env       []MCPKV
	URL       string
	Headers   []MCPKV
}

type rawMCPServer struct {
	Name        string            `toml:"name"`
	Description string            `toml:"description"`
	Command     string            `toml:"command"`
	Args        []string          `toml:"args"`
	Env         map[string]string `toml:"env"`
	URL         string            `toml:"url"`
	Headers     map[string]string `toml:"headers"`
}

// MCPDirSource identifies one directory contributing MCP definitions.
// Sources are merged in the order supplied: later entries win.
type MCPDirSource struct {
	Dir    string
	Label  string
	Origin string
}

// MCPIdentityForFilename returns the logical server name for a supported MCP
// filename. Supported names are "<name>.toml" and "<name>.template.toml".
func MCPIdentityForFilename(name string) (string, bool) {
	switch {
	case strings.HasSuffix(name, ".template.toml"):
		return strings.TrimSuffix(name, ".template.toml"), true
	case strings.HasSuffix(name, ".toml"):
		return strings.TrimSuffix(name, ".toml"), true
	default:
		return "", false
	}
}

// LoadMCPDir parses every MCP definition in dir. Hidden files and unsupported
// extensions are ignored. Duplicate logical names within one directory are a
// hard error.
func LoadMCPDir(dir, label string, templateData map[string]string) ([]MCPServer, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading mcp dir %q: %w", dir, err)
	}

	seen := make(map[string]string, len(entries))
	servers := make([]MCPServer, 0, len(entries))
	for _, entry := range entries {
		server, included, err := loadMCPDirEntry(dir, label, templateData, seen, entry)
		if err != nil {
			return nil, err
		}
		if included {
			servers = append(servers, server)
		}
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].Name < servers[j].Name })
	return servers, nil
}

func loadMCPDirEntry(dir, label string, templateData map[string]string, seen map[string]string, entry os.DirEntry) (MCPServer, bool, error) {
	if entry.IsDir() {
		return MCPServer{}, false, nil
	}
	name := entry.Name()
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return MCPServer{}, false, nil
	}
	identity, ok := MCPIdentityForFilename(name)
	if !ok {
		return MCPServer{}, false, nil
	}
	if previous, duplicate := seen[identity]; duplicate {
		return MCPServer{}, false, fmt.Errorf("mcp directory %q: duplicate logical server %q via %q and %q", dir, identity, previous, name)
	}
	seen[identity] = name
	server, err := loadMCPFile(filepath.Join(dir, name), label, templateData)
	if err != nil {
		return MCPServer{}, false, err
	}
	if label != "" {
		server.Origin = label
	}
	return server, true, nil
}

// MergeMCPDirs loads and overlays MCP definitions from low to high precedence.
// Later directories win on same-name collisions.
func MergeMCPDirs(sources []MCPDirSource, templateData map[string]string) (MCPCatalog, error) {
	out := MCPCatalog{
		ByName:  make(map[string]MCPServer),
		ByLayer: make(map[string][]MCPServer),
	}
	for _, source := range sources {
		if err := mergeMCPSource(&out, source, templateData); err != nil {
			return MCPCatalog{}, err
		}
	}
	finalizeMCPCatalog(&out)
	return out, nil
}

func mergeMCPSource(catalog *MCPCatalog, source MCPDirSource, templateData map[string]string) error {
	servers, err := LoadMCPDir(source.Dir, source.Label, templateData)
	if err != nil {
		return err
	}
	for i := range servers {
		if strings.TrimSpace(source.Origin) != "" {
			servers[i].Origin = source.Origin
		}
	}
	for _, server := range servers {
		addMCPServer(catalog, server)
	}
	return nil
}

func addMCPServer(catalog *MCPCatalog, server MCPServer) {
	if prior, exists := catalog.ByName[server.Name]; exists {
		catalog.Shadows = append(catalog.Shadows, MCPShadow{
			Name:       server.Name,
			Winner:     shadowOrigin(server),
			Loser:      shadowOrigin(prior),
			WinnerFile: server.SourceFile,
			LoserFile:  prior.SourceFile,
		})
	}
	catalog.ByName[server.Name] = server
	catalog.RawOrder = append(catalog.RawOrder, server.Name)
}

func finalizeMCPCatalog(catalog *MCPCatalog) {
	names := make([]string, 0, len(catalog.ByName))
	for name := range catalog.ByName {
		names = append(names, name)
	}
	sort.Strings(names)
	catalog.Servers = make([]MCPServer, 0, len(names))
	for _, name := range names {
		server := catalog.ByName[name]
		catalog.Servers = append(catalog.Servers, server)
		catalog.ByLayer[server.Layer] = append(catalog.ByLayer[server.Layer], server)
	}
	sort.Slice(catalog.Shadows, func(i, j int) bool {
		return compareMCPShadows(catalog.Shadows[i], catalog.Shadows[j])
	})
}

func compareMCPShadows(left, right MCPShadow) bool {
	if left.Name != right.Name {
		return left.Name < right.Name
	}
	if left.Winner != right.Winner {
		return left.Winner < right.Winner
	}
	return left.Loser < right.Loser
}

// NormalizeMCPServer returns the deterministic behavioral representation used
// for equality and hashing.
func NormalizeMCPServer(server MCPServer) NormalizedMCPServer {
	n := NormalizedMCPServer{
		Name:      server.Name,
		Transport: server.Transport,
		Command:   server.Command,
		URL:       server.URL,
	}
	if len(server.Args) > 0 {
		n.Args = append([]string(nil), server.Args...)
	}
	if len(server.Env) > 0 {
		n.Env = normalizeMCPMap(server.Env)
	}
	if len(server.Headers) > 0 {
		n.Headers = normalizeMCPMap(server.Headers)
	}
	return n
}

func shadowOrigin(server MCPServer) string {
	if strings.TrimSpace(server.Origin) != "" {
		return server.Origin
	}
	return server.Layer
}

func loadMCPFile(path, label string, templateData map[string]string) (MCPServer, error) {
	data, isTemplate, err := loadMCPFileData(path, templateData)
	if err != nil {
		return MCPServer{}, err
	}
	raw, identity, err := decodeMCPDefinition(path, data)
	if err != nil {
		return MCPServer{}, err
	}
	command, url, err := validatedMCPTransport(path, raw)
	if err != nil {
		return MCPServer{}, err
	}
	return materializedMCPServer(path, label, isTemplate, raw, identity, command, url)
}

func loadMCPFileData(path string, templateData map[string]string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("reading %s: %w", path, err)
	}
	isTemplate := strings.HasSuffix(path, ".template.toml")
	if !isTemplate {
		return data, false, nil
	}
	data, err = expandMCPTemplate(data, templateData)
	if err != nil {
		return nil, false, fmt.Errorf("expanding %s: %w", path, err)
	}
	return data, true, nil
}

func decodeMCPDefinition(path string, data []byte) (rawMCPServer, string, error) {
	var raw rawMCPServer
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return rawMCPServer{}, "", fmt.Errorf("parsing %s: %w", path, err)
	}
	identity, ok := MCPIdentityForFilename(filepath.Base(path))
	if !ok {
		return rawMCPServer{}, "", fmt.Errorf("unsupported MCP filename %q", path)
	}
	if strings.TrimSpace(raw.Name) != identity {
		return rawMCPServer{}, "", fmt.Errorf("%s: name %q must match filename stem %q", path, raw.Name, identity)
	}
	if !validMCPServerName.MatchString(identity) {
		return rawMCPServer{}, "", fmt.Errorf("%s: invalid server name %q", path, identity)
	}
	return raw, identity, nil
}

func validatedMCPTransport(path string, raw rawMCPServer) (string, string, error) {
	command := strings.TrimSpace(raw.Command)
	url := strings.TrimSpace(raw.URL)
	if err := validateMCPTransportValues(path, command, url); err != nil {
		return "", "", err
	}
	if err := validateMCPTransportFields(path, raw, command, url); err != nil {
		return "", "", err
	}
	return command, url, nil
}

func validateMCPTransportValues(path, command, url string) error {
	if command == "" && url == "" {
		return fmt.Errorf("%s: exactly one of command or url must be set", path)
	}
	if command != "" && url != "" {
		return fmt.Errorf("%s: command and url are mutually exclusive", path)
	}
	return nil
}

func validateMCPTransportFields(path string, raw rawMCPServer, command, url string) error {
	if command != "" && len(raw.Headers) > 0 {
		return fmt.Errorf("%s: stdio server may not set headers", path)
	}
	if url != "" && (len(raw.Args) > 0 || len(raw.Env) > 0) {
		return fmt.Errorf("%s: http server may not set args or env", path)
	}
	return nil
}

func materializedMCPServer(path, label string, isTemplate bool, raw rawMCPServer, identity, command, url string) (MCPServer, error) {
	server := MCPServer{
		Name:        identity,
		Description: strings.TrimSpace(raw.Description),
		Args:        append([]string(nil), raw.Args...),
		Env:         cloneStringMap(raw.Env),
		Headers:     cloneStringMap(raw.Headers),
		SourceFile:  path,
		SourceDir:   filepath.Dir(path),
		Template:    isTemplate,
		Layer:       label,
		Origin:      label,
	}
	if command != "" {
		server.Transport = MCPTransportStdio
		server.Command = resolveMCPCommand(command, filepath.Dir(path))
		return server, nil
	}
	server.Transport = MCPTransportHTTP
	server.URL = url
	return server, nil
}

func expandMCPTemplate(data []byte, templateData map[string]string) ([]byte, error) {
	tmpl, err := template.New("mcp").Option("missingkey=error").Parse(string(data))
	if err != nil {
		return nil, err
	}
	if templateData == nil {
		templateData = map[string]string{}
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, templateData); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func resolveMCPCommand(command, dir string) string {
	if strings.TrimSpace(command) == "" {
		return ""
	}
	if filepath.IsAbs(command) {
		return filepath.Clean(command)
	}
	if !strings.ContainsAny(command, `/\`) {
		return command
	}
	if abs, err := filepath.Abs(filepath.Join(dir, command)); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(filepath.Join(dir, command))
}

func normalizeMCPMap(in map[string]string) []MCPKV {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for key := range in {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]MCPKV, 0, len(keys))
	for _, key := range keys {
		out = append(out, MCPKV{Key: key, Value: in[key]})
	}
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
