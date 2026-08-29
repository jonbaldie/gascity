package main

import (
	"fmt"
	"io"
	"regexp"
	"runtime/debug"
	"strings"

	"github.com/spf13/cobra"
)

// Build metadata — injected via ldflags at build time.
// Falls back to VCS info embedded by the Go toolchain (go install, go build).
var (
	buildVersionOverride     = "dev"
	buildCommitOverride      = "unknown"
	buildDateOverride        = "unknown"
	goPseudoVersionSuffixRes = []*regexp.Regexp{
		regexp.MustCompile(`^(.*)\.0\.\d{14}-[0-9a-f]{12,}$`),
		regexp.MustCompile(`^(.*)-0\.\d{14}-[0-9a-f]{12,}$`),
		regexp.MustCompile(`^(.*)-\d{14}-[0-9a-f]{12,}$`),
	}
)

func buildMetadata() (string, string, string) {
	info, ok := debug.ReadBuildInfo()
	return resolveBuildMetadata(buildVersionOverride, buildCommitOverride, buildDateOverride, ok, info)
}

func resolveBuildMetadata(
	currentVersion string,
	currentCommit string,
	currentDate string,
	ok bool,
	info *debug.BuildInfo,
) (string, string, string) {
	currentVersion = normalizeVersion(currentVersion)
	if !ok || info == nil {
		return currentVersion, currentCommit, currentDate
	}
	currentVersion = moduleBuildVersion(currentVersion, info)
	currentCommit, currentDate, dirty := resolveVCSMetadata(currentCommit, currentDate, info.Settings)
	if dirty && currentCommit != "unknown" {
		currentCommit += "-dirty"
	}
	return currentVersion, currentCommit, currentDate
}

func moduleBuildVersion(currentVersion string, info *debug.BuildInfo) string {
	if currentVersion == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return normalizeVersion(info.Main.Version)
	}
	return currentVersion
}

func resolveVCSMetadata(currentCommit, currentDate string, settings []debug.BuildSetting) (string, string, bool) {
	var dirty bool
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			if currentCommit == "unknown" && s.Value != "" {
				currentCommit = s.Value
			}
		case "vcs.time":
			if currentDate == "unknown" && s.Value != "" {
				currentDate = s.Value
			}
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	return currentCommit, currentDate, dirty
}

func normalizeVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	if v == "" || v == "(devel)" {
		return "dev"
	}
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	for _, re := range goPseudoVersionSuffixRes {
		if m := re.FindStringSubmatch(v); len(m) == 2 {
			v = m[1]
			break
		}
	}
	if v == "" || v == "0.0.0" {
		return "dev"
	}
	return v
}

func newVersionCmd(stdout io.Writer) *cobra.Command {
	var longOutput bool
	buildVersion, buildCommit, buildDate := buildMetadata()
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print gc version",
		Long: `Print the gc version string.

Use --long to include git commit and build date metadata.`,
		Args: cobra.NoArgs,
		Run: func(_ *cobra.Command, _ []string) {
			if longOutput {
				fmt.Fprintf(stdout, "%s (commit: %s, built: %s)\n", buildVersion, buildCommit, buildDate) //nolint:errcheck // best-effort stdout
				return
			}
			fmt.Fprintf(stdout, "%s\n", buildVersion) //nolint:errcheck // best-effort stdout
		},
	}
	cmd.Flags().BoolVarP(&longOutput, "long", "l", false, "Include git commit and build date metadata")
	return cmd
}
