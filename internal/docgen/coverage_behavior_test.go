package docgen

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/invopop/jsonschema"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

type failAtWriter struct {
	failAt int
	writes int
	err    error
}

func (w *failAtWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.failAt {
		return 0, w.err
	}
	return len(p), nil
}

func TestEscapeMDXTextEscapesMarkupCharacters(t *testing.T) {
	if got := escapeMDXText("a <b> {value}"); got != "a &lt;b&gt; &#123;value&#125;" {
		t.Fatalf("escapeMDXText() = %q", got)
	}
}

func TestRenderMarkdownHandlesEmptyDefinitionsAndHeaderVariants(t *testing.T) {
	for _, schema := range []*jsonschema.Schema{
		{},
		{Title: "Title", Description: "Description"},
	} {
		var buf bytes.Buffer
		if err := RenderMarkdown(&buf, schema); err != nil {
			t.Fatalf("RenderMarkdown() error: %v", err)
		}
		if !strings.Contains(buf.String(), "Auto-generated") {
			t.Fatalf("RenderMarkdown() omitted generated marker: %q", buf.String())
		}
	}
}

func TestRenderMarkdownPropagatesWriterErrors(t *testing.T) {
	want := errors.New("write failed")
	if err := RenderMarkdown(failingWriter{err: want}, &jsonschema.Schema{}); !errors.Is(err, want) {
		t.Fatalf("RenderMarkdown() error = %v, want %v", err, want)
	}
}

func TestRenderMarkdownChecksEveryWriterResult(t *testing.T) {
	definitions := jsonschema.Definitions{}
	for _, name := range []string{"Root", "Child"} {
		def := &jsonschema.Schema{Description: "description", Properties: jsonschema.NewProperties()}
		def.Properties.Set("field", &jsonschema.Schema{Type: "string", Description: "field"})
		definitions[name] = def
	}
	schema := &jsonschema.Schema{Title: "Title", Description: "description", Ref: "#/$defs/Root", Definitions: definitions}
	want := errors.New("write failed")
	for failAt := 1; failAt <= 20; failAt++ {
		w := &failAtWriter{failAt: failAt, err: want}
		err := RenderMarkdown(w, schema)
		if w.writes >= failAt && !errors.Is(err, want) {
			t.Errorf("RenderMarkdown(failAt=%d) error = %v, want %v", failAt, err, want)
		}
	}
}

func TestRootAndSortedDefinitionNames(t *testing.T) {
	schema := &jsonschema.Schema{
		Ref: "#/$defs/Root",
		Definitions: jsonschema.Definitions{
			"Zed": {}, "Alpha": {}, "Root": {},
		},
	}
	if got := rootDefinitionName(schema); got != "Root" {
		t.Fatalf("rootDefinitionName() = %q, want Root", got)
	}
	if got := sortedDefinitionNames(schema, "Root"); !reflect.DeepEqual(got, []string{"Root", "Alpha", "Zed"}) {
		t.Fatalf("sortedDefinitionNames() = %#v", got)
	}
	if got := rootDefinitionName(&jsonschema.Schema{}); got != "" {
		t.Fatalf("rootDefinitionName(no ref) = %q, want empty", got)
	}
}

func TestRenderMarkdownDefinitionSkipsEmptyDefinitions(t *testing.T) {
	var buf bytes.Buffer
	for _, def := range []*jsonschema.Schema{nil, {}, {Description: "without properties"}} {
		if err := renderMarkdownDefinition(&buf, "Empty", def); err != nil {
			t.Fatalf("renderMarkdownDefinition() error: %v", err)
		}
	}
}

func TestRequiredFieldSetAndSchemaTypeString(t *testing.T) {
	if got := requiredFieldSet([]string{"name", "id"}); !reflect.DeepEqual(got, map[string]bool{"name": true, "id": true}) {
		t.Fatalf("requiredFieldSet() = %#v", got)
	}
	item := &jsonschema.Schema{Type: "string"}
	refItem := &jsonschema.Schema{Ref: "#/$defs/Agent"}
	tests := []struct {
		name string
		prop *jsonschema.Schema
		want string
	}{
		{name: "ref", prop: &jsonschema.Schema{Ref: "#/$defs/Agent"}, want: "Agent"},
		{name: "array ref", prop: &jsonschema.Schema{Type: "array", Items: refItem}, want: "[]Agent"},
		{name: "array type", prop: &jsonschema.Schema{Type: "array", Items: item}, want: "[]string"},
		{name: "array empty", prop: &jsonschema.Schema{Type: "array"}, want: "array"},
		{name: "map ref", prop: &jsonschema.Schema{Type: "object", AdditionalProperties: refItem}, want: "map[string]Agent"},
		{name: "map type", prop: &jsonschema.Schema{Type: "object", AdditionalProperties: item}, want: "map[string]string"},
		{name: "object", prop: &jsonschema.Schema{Type: "object"}, want: "object"},
		{name: "plain", prop: &jsonschema.Schema{Type: "string"}, want: "string"},
		{name: "any", prop: &jsonschema.Schema{}, want: "any"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := schemaTypeString(tt.prop); got != tt.want {
				t.Fatalf("schemaTypeString() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFormatDefaultAndDescription(t *testing.T) {
	if got := formatDefault(&jsonschema.Schema{}); got != "" {
		t.Fatalf("formatDefault(nil default) = %q", got)
	}
	if got := formatDefault(&jsonschema.Schema{Default: 3}); got != "`3`" {
		t.Fatalf("formatDefault() = %q, want `3`", got)
	}
	prop := &jsonschema.Schema{
		Description: "line one\nline two <tag> {value} | cell",
		Enum:        []any{"one", 2},
	}
	want := "line one line two &lt;tag&gt; &#123;value&#125; \\| cell Enum: `one`, `2`"
	if got := formatDescription(prop); got != want {
		t.Fatalf("formatDescription() = %q, want %q", got, want)
	}
	if got := formatDescription(&jsonschema.Schema{Enum: []any{"only"}}); got != "Enum: `only`" {
		t.Fatalf("formatDescription(enum only) = %q", got)
	}
}

func TestWriteMarkdownReportsFilesystemErrors(t *testing.T) {
	if err := WriteMarkdown(filepath.Join(t.TempDir(), "missing", "schema.md"), &jsonschema.Schema{}); err == nil {
		t.Fatal("WriteMarkdown() error = nil, want create error")
	}
	dir := t.TempDir()
	if err := WriteMarkdown(dir, &jsonschema.Schema{}); err == nil {
		t.Fatal("WriteMarkdown(directory) error = nil, want rename error")
	}
}

func TestCLIRenderHelpersHandleBranches(t *testing.T) {
	if got := isZeroDefault("false", "bool"); !got {
		t.Fatal("false bool should be a zero default")
	}
	for _, typ := range []string{"int", "int32", "int64", "uint", "uint32", "uint64", "float32", "float64"} {
		if !isZeroDefault("0", typ) {
			t.Errorf("zero numeric type %q was not recognized", typ)
		}
	}
	if !isZeroDefault("[]", "stringSlice") || !isZeroDefault("[]", "stringArray") || !isZeroDefault("", "string") || !isZeroDefault("", "unknown") {
		t.Fatal("zero defaults were not recognized")
	}
	if isZeroDefault("true", "bool") || isZeroDefault("1", "int") || isZeroDefault("x", "string") || isZeroDefault("x", "unknown") {
		t.Fatal("non-zero defaults were recognized as zero")
	}

	flagSet := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flagSet.StringP("name", "n", "default", "usage | pipe")
	flagSet.Bool("hidden", false, "hidden")
	_ = flagSet.MarkHidden("hidden")
	flag := flagSet.Lookup("name")
	info := newFlagInfo(flag)
	if info.Name != "`-n`, `--name`" || info.Default != "`default`" || !strings.Contains(info.Desc, "\\|") {
		t.Fatalf("newFlagInfo() = %#v", info)
	}
}

func TestRenderCLIMarkdownHandlesFallbacksAndNoChildren(t *testing.T) {
	root := &cobra.Command{Use: "app", Short: "short <value> {x}"}
	var buf bytes.Buffer
	if err := RenderCLIMarkdown(&buf, root); err != nil {
		t.Fatalf("RenderCLIMarkdown() error: %v", err)
	}
	if !strings.Contains(buf.String(), "short &lt;value&gt; &#123;x&#125;") {
		t.Fatalf("fallback short description was not escaped: %q", buf.String())
	}
	if err := renderCommandExample(&buf, ""); err != nil {
		t.Fatalf("empty example error: %v", err)
	}
	if err := renderFlagsTable(&buf, pflag.NewFlagSet("empty", pflag.ContinueOnError)); err != nil {
		t.Fatalf("empty flags error: %v", err)
	}
	if err := renderSubcommandsTable(&buf, root); err != nil {
		t.Fatalf("empty subcommands error: %v", err)
	}
}

func TestRenderCLIMarkdownPropagatesWriterErrors(t *testing.T) {
	want := errors.New("write failed")
	if err := RenderCLIMarkdown(failingWriter{err: want}, &cobra.Command{Use: "app"}); !errors.Is(err, want) {
		t.Fatalf("RenderCLIMarkdown() error = %v, want %v", err, want)
	}
	if err := writeFlagTable(failingWriter{err: want}, []flagInfo{{Name: "flag"}}); !errors.Is(err, want) {
		t.Fatalf("writeFlagTable() error = %v, want %v", err, want)
	}
}

func TestRenderCLIChecksEveryWriterResult(t *testing.T) {
	root := &cobra.Command{Use: "app", Long: "long description", Example: "app example"}
	root.PersistentFlags().String("global", "value", "global")
	child := &cobra.Command{Use: "child", Long: "child description", Example: "app child"}
	child.Flags().String("local", "value", "local")
	child.AddCommand(&cobra.Command{Use: "leaf", Short: "leaf"})
	root.AddCommand(child)
	want := errors.New("write failed")
	for failAt := 1; failAt <= 40; failAt++ {
		w := &failAtWriter{failAt: failAt, err: want}
		err := RenderCLIMarkdown(w, root)
		if w.writes >= failAt && !errors.Is(err, want) {
			t.Errorf("RenderCLIMarkdown(failAt=%d) error = %v, want %v", failAt, err, want)
		}
	}
}

func TestTableWritersCheckEveryWriterResult(t *testing.T) {
	want := errors.New("write failed")
	for failAt := 1; failAt <= 5; failAt++ {
		w := &failAtWriter{failAt: failAt, err: want}
		err := writeFlagTable(w, []flagInfo{{Name: "flag", Type: "string", Default: "default", Desc: "description"}})
		if w.writes >= failAt && !errors.Is(err, want) {
			t.Errorf("writeFlagTable(failAt=%d) error = %v, want %v", failAt, err, want)
		}
	}
	for failAt := 1; failAt <= 4; failAt++ {
		w := &failAtWriter{failAt: failAt, err: want}
		err := writeMarkdownTableHeader(w)
		if w.writes >= failAt && !errors.Is(err, want) {
			t.Errorf("writeMarkdownTableHeader(failAt=%d) error = %v, want %v", failAt, err, want)
		}
	}
}

func TestRenderCLIMarkdownWritesExamplesAndSubcommandAnchors(t *testing.T) {
	root := &cobra.Command{Use: "app"}
	child := &cobra.Command{Use: "Do Thing", Short: "do <thing>"}
	root.AddCommand(child)
	var buf bytes.Buffer
	if err := renderCommandExample(&buf, "  app thing  "); err != nil {
		t.Fatalf("renderCommandExample() error: %v", err)
	}
	if !strings.Contains(buf.String(), "app thing") {
		t.Fatalf("example was not trimmed: %q", buf.String())
	}
	buf.Reset()
	if err := renderSubcommandsTable(&buf, root); err != nil {
		t.Fatalf("renderSubcommandsTable() error: %v", err)
	}
	if !strings.Contains(buf.String(), "#app-do") || !strings.Contains(buf.String(), "do &lt;thing&gt;") {
		t.Fatalf("subcommand table = %q", buf.String())
	}
}

func TestWriteCLIMarkdownReportsFilesystemErrors(t *testing.T) {
	if err := WriteCLIMarkdown(filepath.Join(t.TempDir(), "missing", "cli.md"), &cobra.Command{Use: "app"}); err == nil {
		t.Fatal("WriteCLIMarkdown() error = nil, want create error")
	}
	dir := t.TempDir()
	if err := WriteCLIMarkdown(dir, &cobra.Command{Use: "app"}); err == nil {
		t.Fatal("WriteCLIMarkdown(directory) error = nil, want rename error")
	}
}

func TestRenderMarkdownDefinitionWritesPropertiesInOrder(t *testing.T) {
	def := &jsonschema.Schema{Description: "Description", Properties: jsonschema.NewProperties()}
	def.Properties.Set("required", &jsonschema.Schema{Type: "string"})
	def.Properties.Set("optional", &jsonschema.Schema{Type: "integer", Default: 1})
	def.Required = []string{"required"}
	var buf bytes.Buffer
	if err := renderMarkdownDefinition(&buf, "Example", def); err != nil {
		t.Fatalf("renderMarkdownDefinition() error: %v", err)
	}
	md := buf.String()
	if !strings.Contains(md, "Description") || !strings.Contains(md, "| `required` | string | **yes**") || !strings.Contains(md, "| `optional` | integer |  | `1` |") {
		t.Fatalf("renderMarkdownDefinition() = %q", md)
	}
}

func TestRenderMarkdownPropagatesDefinitionWriterError(t *testing.T) {
	def := &jsonschema.Schema{Properties: jsonschema.NewProperties()}
	def.Properties.Set("field", &jsonschema.Schema{Type: "string"})
	want := errors.New("definition write failed")
	if err := renderMarkdownDefinition(failingWriter{err: want}, "Example", def); !errors.Is(err, want) {
		t.Fatalf("renderMarkdownDefinition() error = %v, want %v", err, want)
	}
}

func TestWriteMarkdownUsesAtomicOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "schema.md")
	if err := WriteMarkdown(path, &jsonschema.Schema{Title: "Title"}); err != nil {
		t.Fatalf("WriteMarkdown() error: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte("# Title\n")) || !bytes.HasSuffix(data, []byte("\n")) {
		t.Fatalf("WriteMarkdown() output = %q", data)
	}
}

func TestCLIRenderCommandDescriptionAndFlagsErrors(t *testing.T) {
	want := errors.New("write failed")
	if err := renderCommandDescription(failingWriter{err: want}, &cobra.Command{Use: "app", Short: "short"}); !errors.Is(err, want) {
		t.Fatalf("renderCommandDescription() error = %v, want %v", err, want)
	}
	if err := renderCommandExample(failingWriter{err: want}, "example"); !errors.Is(err, want) {
		t.Fatalf("renderCommandExample() error = %v, want %v", err, want)
	}
	cmd := &cobra.Command{Use: "app"}
	cmd.Flags().String("visible", "", "visible")
	if err := renderFlagsTable(failingWriter{err: want}, cmd.LocalNonPersistentFlags()); !errors.Is(err, want) {
		t.Fatalf("renderFlagsTable() error = %v, want %v", err, want)
	}
	cmd.AddCommand(&cobra.Command{Use: "child", Short: "child"})
	if err := renderSubcommandsTable(failingWriter{err: want}, cmd); !errors.Is(err, want) {
		t.Fatalf("renderSubcommandsTable() error = %v, want %v", err, want)
	}
}

func TestRenderMarkdownUsesDefinitionsRootFirst(t *testing.T) {
	schema := &jsonschema.Schema{Ref: "#/$defs/Root", Definitions: jsonschema.Definitions{
		"Child": {Properties: jsonschema.NewProperties()},
		"Root":  {Properties: jsonschema.NewProperties()},
	}}
	var buf bytes.Buffer
	if err := RenderMarkdown(&buf, schema); err != nil {
		t.Fatalf("RenderMarkdown() error: %v", err)
	}
	if strings.Index(buf.String(), "## Root") > strings.Index(buf.String(), "## Child") {
		t.Fatalf("root definition was not first: %q", buf.String())
	}
}

func TestRenderCLIMarkdownGlobalFlags(t *testing.T) {
	root := &cobra.Command{Use: "app"}
	root.PersistentFlags().String("global", "value", "global flag")
	var buf bytes.Buffer
	if err := renderGlobalFlags(&buf, root); err != nil {
		t.Fatalf("renderGlobalFlags() error: %v", err)
	}
	if !strings.Contains(buf.String(), "Global Flags") || !strings.Contains(buf.String(), "global") {
		t.Fatalf("renderGlobalFlags() = %q", buf.String())
	}
	if err := renderGlobalFlags(io.Discard, &cobra.Command{Use: "empty"}); err != nil {
		t.Fatalf("empty renderGlobalFlags() error: %v", err)
	}
}
