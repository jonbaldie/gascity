package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	gcapi "github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/api/genclient"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/spf13/cobra"
)

type eventsAPIScope struct {
	apiURL             string
	cityName           string
	cityPath           string
	explicitAPI        bool
	localOnly          bool
	localSupervisorAPI bool
}

type eventsAPIError struct {
	statusCode int
	title      string
	detail     string
}

type eventsAPITransportError struct {
	err error
}

func (e *eventsAPIError) Error() string {
	if e == nil {
		return "request failed"
	}
	if e.detail != "" {
		return e.detail
	}
	if e.title != "" {
		return e.title
	}
	if e.statusCode == 0 {
		return "request failed"
	}
	return fmt.Sprintf("API returned HTTP %d", e.statusCode)
}

func (e *eventsAPITransportError) Error() string {
	if e == nil || e.err == nil {
		return "request failed"
	}
	return fmt.Sprintf("request failed: %v", e.err)
}

func (e *eventsAPITransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

var eventsControllerAliveHook = newHook(controllerAlive)

func isSupervisorEventsScope(s eventsAPIScope) bool { return s.cityName == "" }

func eventsScopeClient(s eventsAPIScope) (*genclient.ClientWithResponses, error) {
	httpClient := &http.Client{}
	return genclient.NewClientWithResponses(
		s.apiURL,
		genclient.WithHTTPClient(httpClient),
	)
}

func newEventsCmd(stdout, stderr io.Writer) *cobra.Command {
	var apiURL string
	var typeFilter string
	var sinceFlag string
	var watchFlag bool
	var followFlag bool
	var seqFlag bool
	var timeoutFlag string
	var afterFlag uint64
	var afterCursor string
	var payloadMatch []string
	var jsonFlagDeprecated bool

	cmd := &cobra.Command{
		Use:   "events",
		Short: "Show events from the GC API",
		Long: `Show events from the GC API with optional filtering.

The API is the source of truth for both city-scoped and supervisor-scoped
events. In a city directory (or with --city), this command reflects the
city's /v0/city/{cityName}/events and /stream endpoints. Without a city in
scope, it reflects the supervisor's /v0/events and /stream endpoints.

List, watch, and follow output are always JSON Lines. Each line is one API
DTO or SSE envelope.`,
		Example: `  gc events
  gc events --type bead.created --since 1h
  gc events --watch --type convoy.closed --timeout 5m
  gc events --follow
  gc events --seq
  gc events --follow --after-cursor city-a:12,city-b:9`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runEventsCommand(eventsCommandOptions{
				apiURL: apiURL, typeFilter: typeFilter, sinceFlag: sinceFlag,
				watch: watchFlag, follow: followFlag, seq: seqFlag, timeout: timeoutFlag,
				after: afterFlag, afterCursor: afterCursor, payloadMatch: payloadMatch,
			}, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&apiURL, "api", "", "GC API server URL override (auto-discovered by default)")
	cmd.Flags().StringVar(&typeFilter, "type", "", "Filter by event type (e.g. bead.created)")
	cmd.Flags().StringVar(&sinceFlag, "since", "", "Show events since duration ago (e.g. 1h, 30m)")
	cmd.Flags().BoolVar(&watchFlag, "watch", false, "Block until matching events arrive (exits after first match or buffered replay)")
	cmd.Flags().BoolVar(&followFlag, "follow", false, "Continuously stream events as they arrive")
	cmd.Flags().BoolVar(&seqFlag, "seq", false, "Print the current head cursor and exit")
	cmd.Flags().StringVar(&timeoutFlag, "timeout", "30s", "Max wait duration for --watch (e.g. 30s, 5m)")
	cmd.Flags().Uint64Var(&afterFlag, "after", 0, "Resume from this city event sequence number (city scope only)")
	cmd.Flags().StringVar(&afterCursor, "after-cursor", "", "Resume from this supervisor event cursor (supervisor scope only)")
	cmd.Flags().StringArrayVar(&payloadMatch, "payload-match", nil, "Filter by payload field (key=value, repeatable)")
	cmd.Flags().BoolVar(&jsonFlagDeprecated, "json", false, "Deprecated: output is always JSONL. Accepted for back-compat.")
	_ = cmd.Flags().MarkDeprecated("json", "output is always JSONL; the flag is now a no-op and will be removed in a future release")
	return cmd
}

type eventsCommandOptions struct {
	apiURL       string
	typeFilter   string
	sinceFlag    string
	timeout      string
	afterCursor  string
	payloadMatch []string
	watch        bool
	follow       bool
	seq          bool
	after        uint64
}

func runEventsCommand(options eventsCommandOptions, stdout, stderr io.Writer) error {
	if options.after > 0 && strings.TrimSpace(options.afterCursor) != "" {
		fmt.Fprintln(stderr, "gc events: --after and --after-cursor are mutually exclusive") //nolint:errcheck
		return errExit
	}
	code := runEventsCommandMode(options, stdout, stderr)
	if code != 0 {
		return errExit
	}
	return nil
}

func runEventsCommandMode(options eventsCommandOptions, stdout, stderr io.Writer) int {
	if options.seq {
		return cmdEventsSeq(options.apiURL, stdout, stderr)
	}
	if options.follow {
		return cmdEventsFollow(options.apiURL, options.typeFilter, options.payloadMatch, options.after, options.afterCursor, stdout, stderr)
	}
	if options.watch {
		return cmdEventsWatch(options.apiURL, options.typeFilter, options.payloadMatch, options.after, options.afterCursor, options.timeout, stdout, stderr)
	}
	return cmdEvents(options.apiURL, options.typeFilter, options.sinceFlag, options.payloadMatch, stdout, stderr)
}

func cmdEvents(apiURLOverride, typeFilter, sinceFlag string, payloadMatchArgs []string, stdout, stderr io.Writer) int {
	if err := validateEventsSince(sinceFlag); err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}
	pm, err := parsePayloadMatch(payloadMatchArgs)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}
	scope, code := openEventsScope(apiURLOverride, stderr)
	if code != 0 {
		return code
	}
	return doEvents(scope, typeFilter, sinceFlag, pm, stdout, stderr)
}

func cmdEventsSeq(apiURLOverride string, stdout, stderr io.Writer) int {
	scope, code := openEventsScope(apiURLOverride, stderr)
	if code != 0 {
		return code
	}
	return doEventsSeq(scope, stdout, stderr)
}

func cmdEventsFollow(apiURLOverride, typeFilter string, payloadMatchArgs []string, afterSeq uint64, afterCursor string, stdout, stderr io.Writer) int {
	pm, err := parsePayloadMatch(payloadMatchArgs)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}
	scope, code := openEventsScope(apiURLOverride, stderr)
	if code != 0 {
		return code
	}
	if err := validateEventsCursor(scope, afterSeq, afterCursor); err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}
	return doEventsFollow(scope, typeFilter, pm, afterSeq, afterCursor, stdout, stderr)
}

func cmdEventsWatch(apiURLOverride, typeFilter string, payloadMatchArgs []string, afterSeq uint64, afterCursor, timeoutFlag string, stdout, stderr io.Writer) int {
	timeout, err := time.ParseDuration(timeoutFlag)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: invalid --timeout %q: %v\n", timeoutFlag, err) //nolint:errcheck
		return 1
	}
	pm, err := parsePayloadMatch(payloadMatchArgs)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}
	scope, code := openEventsScope(apiURLOverride, stderr)
	if code != 0 {
		return code
	}
	if err := validateEventsCursor(scope, afterSeq, afterCursor); err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}
	return doEventsWatch(scope, typeFilter, pm, afterSeq, afterCursor, timeout, stdout, stderr)
}

func openEventsScope(apiURLOverride string, stderr io.Writer) (eventsAPIScope, int) {
	scope, err := resolveEventsScope(apiURLOverride)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return eventsAPIScope{}, 1
	}
	return scope, 0
}

func resolveEventsScope(apiURLOverride string) (eventsAPIScope, error) {
	cityPath, cfg, err := resolveDashboardContext()
	if err != nil {
		return eventsAPIScope{}, err
	}

	cityName := resolvedEventsCityName(cityPath, cfg)
	if override := strings.TrimSpace(apiURLOverride); override != "" {
		localSupervisorAPI := matchesLocalSupervisorAPI(override)
		cityName = resolvedExplicitEventsCityName(override, cityPath, cityName)
		return eventsAPIScope{
			apiURL:             strings.TrimRight(override, "/"),
			cityName:           cityName,
			cityPath:           cityPath,
			explicitAPI:        true,
			localSupervisorAPI: localSupervisorAPI,
		}, nil
	}

	if supervisorAliveHook.v() != 0 {
		cityName = resolvedManagedEventsCityName(cityPath, cityName)
		baseURL, err := supervisorAPIBaseURL()
		if err != nil {
			return eventsAPIScope{}, err
		}
		return eventsAPIScope{
			apiURL:   strings.TrimRight(baseURL, "/"),
			cityName: cityName,
			cityPath: cityPath,
		}, nil
	}

	if cityPath == "" {
		return eventsAPIScope{}, fmt.Errorf(
			"could not auto-discover the supervisor API; start the supervisor with %q or pass --api explicitly",
			"gc supervisor start",
		)
	}
	// Standalone-controller mode: the controller's API now serves
	// supervisor-shaped /v0/city/{cityName}/... routes, so `gc events`
	// can target it directly. Fall through to auto-discovery instead
	// of rejecting.
	if hasStandaloneDashboardAPI(cfg) {
		if eventsControllerAliveHook.v(cityPath) == 0 {
			return eventsAPIScope{
				cityName:  cityName,
				cityPath:  cityPath,
				localOnly: true,
			}, nil
		}
		return eventsAPIScope{
			apiURL:   strings.TrimRight(standaloneAPIBaseURL(cfg), "/"),
			cityName: cityName,
			cityPath: cityPath,
		}, nil
	}
	return eventsAPIScope{}, fmt.Errorf(
		"could not auto-discover the supervisor API for %q; start the supervisor with %q or pass --api explicitly",
		cityPath,
		"gc supervisor start",
	)
}

func resolvedExplicitEventsCityName(apiURLOverride, cityPath, fallback string) string {
	if !matchesLocalSupervisorAPI(apiURLOverride) {
		return fallback
	}
	return resolvedManagedEventsCityName(cityPath, fallback)
}

func matchesLocalSupervisorAPI(apiURLOverride string) bool {
	baseURL, err := supervisorAPIBaseURL()
	if err != nil {
		return false
	}
	return sameEventsAPIEndpoint(baseURL, apiURLOverride)
}

func sameEventsAPIEndpoint(a, b string) bool {
	left, err := url.Parse(strings.TrimSpace(a))
	if err != nil {
		return false
	}
	right, err := url.Parse(strings.TrimSpace(b))
	if err != nil {
		return false
	}
	if !strings.EqualFold(left.Scheme, right.Scheme) {
		return false
	}
	if normalizedURLPort(left) != normalizedURLPort(right) {
		return false
	}
	if !sameEventsAPIHost(left.Hostname(), right.Hostname()) {
		return false
	}
	return strings.TrimRight(left.EscapedPath(), "/") == strings.TrimRight(right.EscapedPath(), "/")
}

func normalizedURLPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	default:
		return "80"
	}
}

func sameEventsAPIHost(a, b string) bool {
	a = strings.ToLower(strings.Trim(a, "[]"))
	b = strings.ToLower(strings.Trim(b, "[]"))
	if a == b {
		return true
	}
	return isLoopbackEventsHost(a) && isLoopbackEventsHost(b)
}

func isLoopbackEventsHost(host string) bool {
	switch host {
	case "127.0.0.1", "localhost", "::1":
		return true
	default:
		return false
	}
}

func resolvedManagedEventsCityName(cityPath, fallback string) string {
	if strings.TrimSpace(cityPath) == "" {
		return fallback
	}
	entry, registered, err := registeredCityEntry(cityPath)
	if err != nil || !registered {
		return fallback
	}
	if name := strings.TrimSpace(entry.EffectiveName()); name != "" {
		return name
	}
	return fallback
}

func resolvedEventsCityName(cityPath string, cfg *config.City) string {
	return loadedCityName(cfg, cityPath)
}

func validateEventsCursor(scope eventsAPIScope, afterSeq uint64, afterCursor string) error {
	if isSupervisorEventsScope(scope) && afterSeq > 0 {
		return fmt.Errorf("--after is only valid when a city is in scope; use --after-cursor for supervisor events")
	}
	if !isSupervisorEventsScope(scope) && strings.TrimSpace(afterCursor) != "" {
		return fmt.Errorf("--after-cursor is only valid in supervisor scope")
	}
	return nil
}

func validateEventsSince(sinceFlag string) error {
	if strings.TrimSpace(sinceFlag) == "" {
		return nil
	}
	if _, err := time.ParseDuration(sinceFlag); err != nil {
		return fmt.Errorf("invalid --since %q: %w", sinceFlag, err)
	}
	return nil
}

func doEvents(scope eventsAPIScope, typeFilter, sinceFlag string, payloadMatch map[string][]string, stdout, stderr io.Writer) int {
	if scope.localOnly {
		fallback, _, fallbackErr := readLocalCityEvents(scope, stoppedCityLocalFallbackError(scope), typeFilter, sinceFlag, stderr)
		if fallbackErr != nil {
			fmt.Fprintf(stderr, "gc events: %v\n", fallbackErr) //nolint:errcheck
			return 1
		}
		fallback = filterCityEvents(fallback, 0, typeFilter, payloadMatch)
		return printJSONLines(fallback, stdout, stderr)
	}

	client, err := eventsScopeClient(scope)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if isSupervisorEventsScope(scope) {
		items, err := fetchSupervisorEvents(ctx, client, typeFilter, sinceFlag)
		if err != nil {
			fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
			return 1
		}
		items = filterSupervisorEvents(items, typeFilter, payloadMatch)
		return printJSONLines(items, stdout, stderr)
	}

	items, err := fetchCityEvents(ctx, client, scope.cityName, typeFilter, sinceFlag)
	if err != nil {
		if fallback, ok, fallbackErr := readLocalCityEvents(scope, err, typeFilter, sinceFlag, stderr); ok {
			if fallbackErr != nil {
				fmt.Fprintf(stderr, "gc events: %v\n", fallbackErr) //nolint:errcheck
				return 1
			}
			fallback = filterCityEvents(fallback, 0, typeFilter, payloadMatch)
			return printJSONLines(fallback, stdout, stderr)
		}
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}
	items = filterCityEvents(items, 0, typeFilter, payloadMatch)
	return printJSONLines(items, stdout, stderr)
}

func doEventsSeq(scope eventsAPIScope, stdout, stderr io.Writer) int {
	if scope.localOnly {
		return printLocalCityHeadIndex(scope, stdout, stderr)
	}

	client, err := eventsScopeClient(scope)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if isSupervisorEventsScope(scope) {
		return printSupervisorHeadCursor(ctx, client, stdout, stderr)
	}
	return printCityHeadIndex(ctx, client, scope, stdout, stderr)
}

func printLocalCityHeadIndex(scope eventsAPIScope, stdout, stderr io.Writer) int {
	fallback, _, fallbackErr := readLocalCityHeadIndex(scope, stoppedCityLocalFallbackError(scope))
	if fallbackErr != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", fallbackErr) //nolint:errcheck
		return 1
	}
	fmt.Fprintln(stdout, fallback) //nolint:errcheck
	return 0
}

func printSupervisorHeadCursor(ctx context.Context, client *genclient.ClientWithResponses, stdout, stderr io.Writer) int {
	cursor, err := fetchSupervisorHeadCursor(ctx, client)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}
	if cursor == "" {
		cursor = "0"
	}
	fmt.Fprintln(stdout, cursor) //nolint:errcheck
	return 0
}

func printCityHeadIndex(ctx context.Context, client *genclient.ClientWithResponses, scope eventsAPIScope, stdout, stderr io.Writer) int {
	index, err := fetchCityHeadIndex(ctx, client, scope.cityName)
	if err == nil {
		fmt.Fprintln(stdout, index) //nolint:errcheck
		return 0
	}
	fallback, ok, fallbackErr := readLocalCityHeadIndex(scope, err)
	if ok {
		if fallbackErr != nil {
			fmt.Fprintf(stderr, "gc events: %v\n", fallbackErr) //nolint:errcheck
			return 1
		}
		fmt.Fprintln(stdout, fallback) //nolint:errcheck
		return 0
	}
	fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
	return 1
}

func readLocalCityEvents(scope eventsAPIScope, apiErr error, typeFilter, sinceFlag string, warningWriter io.Writer) ([]genclient.WireEvent, bool, error) {
	if !shouldUseLocalCityEventsFallback(scope, apiErr) {
		return nil, false, nil
	}
	filter := events.Filter{Type: strings.TrimSpace(typeFilter)}
	if cutoff, err := eventsSinceCutoff(sinceFlag); err != nil {
		return nil, true, err
	} else if !cutoff.IsZero() {
		filter.Since = cutoff
	}
	all, err := events.ReadFiltered(filepath.Join(scope.cityPath, ".gc", "events.jsonl"), filter)
	if err != nil {
		return nil, true, fmt.Errorf("reading local city events: %w", err)
	}
	items := make([]genclient.WireEvent, 0, len(all))
	for _, item := range all {
		items = append(items, localWireEvent(item, warningWriter))
	}
	return items, true, nil
}

func readLocalCityHeadIndex(scope eventsAPIScope, apiErr error) (string, bool, error) {
	if !shouldUseLocalCityEventsFallback(scope, apiErr) {
		return "", false, nil
	}
	seq, err := events.ReadLatestSeq(filepath.Join(scope.cityPath, ".gc", "events.jsonl"))
	if err != nil {
		return "", true, fmt.Errorf("reading local city event head: %w", err)
	}
	return strconv.FormatUint(seq, 10), true, nil
}

func shouldUseLocalCityEventsFallback(scope eventsAPIScope, apiErr error) bool {
	if strings.TrimSpace(scope.cityPath) == "" || apiErr == nil {
		return false
	}
	if scope.explicitAPI && !scope.localSupervisorAPI {
		return false
	}
	var problem *eventsAPIError
	if errors.As(apiErr, &problem) {
		if problem.statusCode != http.StatusNotFound {
			return false
		}
		return gcapi.IsCityNotFoundOrNotRunningDetail(problem.detail)
	}
	if scope.explicitAPI && scope.localSupervisorAPI {
		var transport *eventsAPITransportError
		return errors.As(apiErr, &transport)
	}
	return false
}

func printStreamingCityAPIRequirement(mode string, stderr io.Writer) {
	_, _ = fmt.Fprintf(
		stderr,
		"gc events: %s requires a running city API; local fallback only supports `gc events` and `gc events --seq` when the city is stopped\n",
		mode,
	)
}

func requireStreamingCityAPI(ctx context.Context, client *genclient.ClientWithResponses, scope eventsAPIScope, mode string, stderr io.Writer) (string, bool) {
	head, err := fetchCityHeadIndex(ctx, client, scope.cityName)
	if err == nil {
		return head, true
	}
	if shouldUseLocalCityEventsFallback(scope, err) {
		printStreamingCityAPIRequirement(mode, stderr)
		return "", false
	}
	fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
	return "", false
}

func requireStreamingCityEventsReachable(ctx context.Context, client *genclient.ClientWithResponses, scope eventsAPIScope, mode string, stderr io.Writer) bool {
	if err := probeCityEventsReachable(ctx, client, scope.cityName); err != nil {
		if shouldUseLocalCityEventsFallback(scope, err) {
			printStreamingCityAPIRequirement(mode, stderr)
			return false
		}
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return false
	}
	return true
}

func stoppedCityLocalFallbackError(scope eventsAPIScope) error {
	return &eventsAPIError{
		statusCode: http.StatusNotFound,
		detail:     gcapi.CityNotFoundOrNotRunningDetail(scope.cityName),
	}
}

func eventsSinceCutoff(sinceFlag string) (time.Time, error) {
	sinceFlag = strings.TrimSpace(sinceFlag)
	if sinceFlag == "" {
		return time.Time{}, nil
	}
	d, err := time.ParseDuration(sinceFlag)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid --since %q: %w", sinceFlag, err)
	}
	return time.Now().Add(-d), nil
}

func localWireEvent(e events.Event, warningWriter io.Writer) genclient.WireEvent {
	item := genclient.WireEvent{
		Actor: e.Actor,
		Seq:   int64(e.Seq),
		Ts:    e.Ts,
		Type:  e.Type,
	}
	if e.Subject != "" {
		item.Subject = &e.Subject
	}
	if e.Message != "" {
		item.Message = &e.Message
	}
	if len(e.Payload) > 0 && string(e.Payload) != "null" {
		var payload genclient.EventPayload
		if err := payload.UnmarshalJSON(e.Payload); err == nil {
			item.Payload = &payload
		} else if warningWriter != nil {
			fmt.Fprintf(warningWriter, "gc events: warning: decoding local event payload for seq %d type %s: %v\n", e.Seq, e.Type, err) //nolint:errcheck // best-effort stderr
		}
	}
	return item
}

func doEventsFollow(scope eventsAPIScope, typeFilter string, payloadMatch map[string][]string, afterSeq uint64, afterCursor string, stdout, stderr io.Writer) int {
	if scope.localOnly {
		printStreamingCityAPIRequirement("--follow", stderr)
		return 1
	}

	client, err := eventsScopeClient(scope)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}

	ctx := context.Background()
	if isSupervisorEventsScope(scope) {
		return followSupervisorEvents(ctx, client, afterCursor, typeFilter, payloadMatch, stdout, stderr)
	}
	return followCityEvents(ctx, client, scope, afterSeq, typeFilter, payloadMatch, stdout, stderr)
}

func followSupervisorEvents(ctx context.Context, client *genclient.ClientWithResponses, afterCursor, typeFilter string, payloadMatch map[string][]string, stdout, stderr io.Writer) int {
	cursor := strings.TrimSpace(afterCursor)
	if cursor == "" {
		var err error
		cursor, err = fetchSupervisorHeadCursor(ctx, client)
		if err != nil {
			fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
			return 1
		}
	}
	return streamSupervisorEvents(ctx, client, cursor, typeFilter, payloadMatch, false, stdout, stderr)
}

func followCityEvents(ctx context.Context, client *genclient.ClientWithResponses, scope eventsAPIScope, afterSeq uint64, typeFilter string, payloadMatch map[string][]string, stdout, stderr io.Writer) int {
	resumeSeq, ok := resolveCityFollowStart(ctx, client, scope, afterSeq, stderr)
	if !ok {
		return 1
	}
	return streamCityEvents(ctx, client, scope.cityName, resumeSeq, typeFilter, payloadMatch, false, stdout, stderr)
}

func resolveCityFollowStart(ctx context.Context, client *genclient.ClientWithResponses, scope eventsAPIScope, afterSeq uint64, stderr io.Writer) (uint64, bool) {
	if afterSeq > 0 {
		return afterSeq, requireStreamingCityEventsReachable(ctx, client, scope, "--follow", stderr)
	}
	head, ok := requireStreamingCityAPI(ctx, client, scope, "--follow", stderr)
	if !ok {
		return 0, false
	}
	resumeSeq, err := strconv.ParseUint(head, 10, 64)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: invalid X-GC-Index %q\n", head) //nolint:errcheck
		return 0, false
	}
	return resumeSeq, true
}

func doEventsWatch(scope eventsAPIScope, typeFilter string, payloadMatch map[string][]string, afterSeq uint64, afterCursor string, timeout time.Duration, stdout, stderr io.Writer) int {
	if scope.localOnly {
		printStreamingCityAPIRequirement("--watch", stderr)
		return 1
	}

	client, err := eventsScopeClient(scope)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if isSupervisorEventsScope(scope) {
		return watchSupervisorEvents(ctx, client, afterCursor, typeFilter, payloadMatch, stdout, stderr)
	}
	return watchCityEvents(ctx, client, scope, afterSeq, typeFilter, payloadMatch, stdout, stderr)
}

func watchSupervisorEvents(ctx context.Context, client *genclient.ClientWithResponses, afterCursor, typeFilter string, payloadMatch map[string][]string, stdout, stderr io.Writer) int {
	cursor := strings.TrimSpace(afterCursor)
	if cursor == "" {
		var err error
		cursor, err = fetchSupervisorHeadCursor(ctx, client)
		if err != nil {
			fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
			return 1
		}
		return streamSupervisorEvents(ctx, client, cursor, typeFilter, payloadMatch, true, stdout, stderr)
	}
	return watchSupervisorBufferedEvents(ctx, client, cursor, typeFilter, payloadMatch, stdout, stderr)
}

func watchSupervisorBufferedEvents(ctx context.Context, client *genclient.ClientWithResponses, cursor, typeFilter string, payloadMatch map[string][]string, stdout, stderr io.Writer) int {
	items, err := fetchSupervisorEvents(ctx, client, "", "")
	if err != nil {
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}
	matches := filterSupervisorEventsAfterCursor(items, cursor, typeFilter, payloadMatch)
	if len(matches) == 0 {
		return streamSupervisorEvents(ctx, client, cursor, typeFilter, payloadMatch, true, stdout, stderr)
	}
	return printJSONLines(taggedEnvelopesFor(matches), stdout, stderr)
}

func watchCityEvents(ctx context.Context, client *genclient.ClientWithResponses, scope eventsAPIScope, afterSeq uint64, typeFilter string, payloadMatch map[string][]string, stdout, stderr io.Writer) int {
	if afterSeq > 0 {
		return watchCityBufferedEvents(ctx, client, scope, afterSeq, typeFilter, payloadMatch, stdout, stderr)
	}
	resumeSeq, ok := resolveCityWatchStart(ctx, client, scope, stderr)
	if !ok {
		return 1
	}
	return streamCityEvents(ctx, client, scope.cityName, resumeSeq, typeFilter, payloadMatch, true, stdout, stderr)
}

func resolveCityWatchStart(ctx context.Context, client *genclient.ClientWithResponses, scope eventsAPIScope, stderr io.Writer) (uint64, bool) {
	head, ok := requireStreamingCityAPI(ctx, client, scope, "--watch", stderr)
	if !ok {
		return 0, false
	}
	resumeSeq, err := strconv.ParseUint(head, 10, 64)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: invalid X-GC-Index %q\n", head) //nolint:errcheck
		return 0, false
	}
	return resumeSeq, true
}

func watchCityBufferedEvents(ctx context.Context, client *genclient.ClientWithResponses, scope eventsAPIScope, afterSeq uint64, typeFilter string, payloadMatch map[string][]string, stdout, stderr io.Writer) int {
	items, err := fetchCityEvents(ctx, client, scope.cityName, "", "")
	if err != nil {
		if shouldUseLocalCityEventsFallback(scope, err) {
			printStreamingCityAPIRequirement("--watch", stderr)
			return 1
		}
		fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
		return 1
	}
	matches := filterCityEvents(items, afterSeq, typeFilter, payloadMatch)
	if len(matches) > 0 {
		return printJSONLines(cityEnvelopesFor(matches), stdout, stderr)
	}
	return streamCityEvents(ctx, client, scope.cityName, afterSeq, typeFilter, payloadMatch, true, stdout, stderr)
}

func probeCityEventsReachable(ctx context.Context, client *genclient.ClientWithResponses, cityName string) error {
	limit := int64(1)
	resp, err := client.GetV0CityByCityNameEventsWithResponse(ctx, cityName, &genclient.GetV0CityByCityNameEventsParams{
		Limit: &limit,
	})
	if err != nil {
		return &eventsAPITransportError{err: err}
	}
	return eventsListError(resp.StatusCode(), resp.ApplicationproblemJSONDefault)
}

func fetchCityEvents(ctx context.Context, client *genclient.ClientWithResponses, cityName, typeFilter, sinceFlag string) ([]genclient.WireEvent, error) {
	var all []genclient.WireEvent
	var cursor *string
	for {
		page, next, done, err := fetchCityEventsPage(ctx, client, cityName, typeFilter, sinceFlag, cursor)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if done {
			return all, nil
		}
		cursor = next
	}
}

func fetchCityEventsPage(ctx context.Context, client *genclient.ClientWithResponses, cityName, typeFilter, sinceFlag string, cursor *string) ([]genclient.WireEvent, *string, bool, error) {
	params := cityEventsParams(cursor, typeFilter, sinceFlag)
	resp, err := client.GetV0CityByCityNameEventsWithResponse(ctx, cityName, params)
	if err != nil {
		return nil, nil, false, &eventsAPITransportError{err: err}
	}
	if err := eventsListError(resp.StatusCode(), resp.ApplicationproblemJSONDefault); err != nil {
		return nil, nil, false, err
	}
	if resp.JSON200 == nil || resp.JSON200.Items == nil {
		return nil, nil, true, nil
	}
	next := resp.JSON200.NextCursor
	done := next == nil || strings.TrimSpace(*next) == ""
	return *resp.JSON200.Items, next, done, nil
}

func cityEventsParams(cursor *string, typeFilter, sinceFlag string) *genclient.GetV0CityByCityNameEventsParams {
	limit := int64(500)
	params := &genclient.GetV0CityByCityNameEventsParams{Cursor: cursor, Limit: &limit}
	if strings.TrimSpace(typeFilter) != "" {
		params.Type = &typeFilter
	}
	if strings.TrimSpace(sinceFlag) != "" {
		params.Since = &sinceFlag
	}
	return params
}

func fetchCityHeadIndex(ctx context.Context, client *genclient.ClientWithResponses, cityName string) (string, error) {
	limit := int64(1)
	resp, err := client.GetV0CityByCityNameEventsWithResponse(ctx, cityName, &genclient.GetV0CityByCityNameEventsParams{
		Limit: &limit,
	})
	if err != nil {
		return "", &eventsAPITransportError{err: err}
	}
	if err := eventsListError(resp.StatusCode(), resp.ApplicationproblemJSONDefault); err != nil {
		return "", err
	}
	if resp.HTTPResponse == nil {
		return "0", nil
	}
	index := strings.TrimSpace(resp.HTTPResponse.Header.Get("X-GC-Index"))
	if index == "" {
		return "", fmt.Errorf("missing X-GC-Index header")
	}
	return index, nil
}

func fetchSupervisorEvents(ctx context.Context, client *genclient.ClientWithResponses, typeFilter, sinceFlag string) ([]genclient.WireTaggedEvent, error) {
	return fetchSupervisorEventsWithLimit(ctx, client, typeFilter, sinceFlag, 0)
}

// fetchSupervisorEventsWithLimit is like fetchSupervisorEvents but applies
// a server-side result cap when limit > 0. The supervisor returns the
// most recent `limit` events. Used by fetchSupervisorHeadCursor so
// computing the head cursor is a cheap round-trip instead of downloading
// every event in the supervisor's history.
func fetchSupervisorEventsWithLimit(ctx context.Context, client *genclient.ClientWithResponses, typeFilter, sinceFlag string, limit int64) ([]genclient.WireTaggedEvent, error) {
	params := &genclient.GetV0EventsParams{}
	if strings.TrimSpace(typeFilter) != "" {
		params.Type = &typeFilter
	}
	if strings.TrimSpace(sinceFlag) != "" {
		params.Since = &sinceFlag
	}
	if limit > 0 {
		params.Limit = &limit
	}
	resp, err := client.GetV0EventsWithResponse(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	if err := eventsListError(resp.StatusCode(), resp.ApplicationproblemJSONDefault); err != nil {
		return nil, err
	}
	if resp.JSON200 == nil || resp.JSON200.Items == nil {
		return []genclient.WireTaggedEvent{}, nil
	}
	return *resp.JSON200.Items, nil
}

// fetchSupervisorHeadCursor asks the supervisor for its current head
// cursor. The cursor is composite: `{city: max_seq, ...}` — one seq per
// city. To compute it correctly we need at least one event per city, so
// fetching with Limit=1 would be wrong (it would only yield the single
// most recent event, dropping every other city from the cursor).
//
// Until the supervisor exposes a dedicated head-cursor endpoint, we
// fetch events with a modest tail limit and let supervisorCursorFor
// extract per-city maxima. The tail bound keeps the bootstrap cheap on
// long-running supervisors without losing the per-city cursor coverage
// needed for reconnects. Callers that cannot tolerate missing a city
// that has been quiet for the tail window should rely on the composite
// cursor's forward-only semantics — the supervisor stream will replay
// that city's events from seq 0 on a reconnect.
const supervisorHeadCursorLimit = 256

func fetchSupervisorHeadCursor(ctx context.Context, client *genclient.ClientWithResponses) (string, error) {
	items, err := fetchSupervisorEventsWithLimit(ctx, client, "", "", supervisorHeadCursorLimit)
	if err != nil {
		return "", err
	}
	return supervisorCursorFor(items), nil
}

func eventsListError(statusCode int, problem *genclient.ErrorModel) error {
	if statusCode >= 200 && statusCode < 300 {
		return nil
	}

	err := &eventsAPIError{statusCode: statusCode}
	if problem != nil {
		if problem.Detail != nil {
			err.detail = strings.TrimSpace(*problem.Detail)
		}
		if problem.Title != nil {
			err.title = strings.TrimSpace(*problem.Title)
		}
	}
	return err
}

func printJSONLines(items any, stdout, stderr io.Writer) int {
	switch typed := items.(type) {
	case []genclient.WireEvent:
		return printJSONLineSlice(stdout, stderr, typed)
	case []genclient.WireTaggedEvent:
		return printJSONLineSlice(stdout, stderr, typed)
	case []genclient.EventStreamEnvelope:
		return printJSONLineSlice(stdout, stderr, typed)
	case []genclient.TaggedEventStreamEnvelope:
		return printJSONLineSlice(stdout, stderr, typed)
	default:
		return printJSONLineValue(stdout, stderr, typed)
	}
}

func printJSONLineSlice[T any](stdout, stderr io.Writer, items []T) int {
	for _, item := range items {
		if code := printJSONLineValue(stdout, stderr, item); code != 0 {
			return code
		}
	}
	return 0
}

func printJSONLineValue(stdout, stderr io.Writer, value any) int {
	if err := writeJSONLValue(stdout, value); err != nil {
		fmt.Fprintf(stderr, "gc events: marshal: %v\n", err) //nolint:errcheck
		return 1
	}
	return 0
}

func writeJSONLValue(stdout io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(data))
	return err
}

func filterCityEvents(items []genclient.WireEvent, afterSeq uint64, typeFilter string, payloadMatch map[string][]string) []genclient.WireEvent {
	if len(items) == 0 {
		return []genclient.WireEvent{}
	}
	out := make([]genclient.WireEvent, 0, len(items))
	for _, item := range items {
		if uint64(item.Seq) <= afterSeq {
			continue
		}
		if typeFilter != "" && item.Type != typeFilter {
			continue
		}
		if !matchPayload(item.Payload, payloadMatch) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func filterSupervisorEvents(items []genclient.WireTaggedEvent, typeFilter string, payloadMatch map[string][]string) []genclient.WireTaggedEvent {
	if len(items) == 0 {
		return []genclient.WireTaggedEvent{}
	}
	out := make([]genclient.WireTaggedEvent, 0, len(items))
	for _, item := range items {
		if typeFilter != "" && item.Type != typeFilter {
			continue
		}
		if !matchPayload(item.Payload, payloadMatch) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func filterSupervisorEventsAfterCursor(items []genclient.WireTaggedEvent, cursor, typeFilter string, payloadMatch map[string][]string) []genclient.WireTaggedEvent {
	cursors := events.ParseCursor(cursor)
	out := make([]genclient.WireTaggedEvent, 0, len(items))
	for _, item := range items {
		if uint64(item.Seq) <= cursors[item.City] {
			continue
		}
		if typeFilter != "" && item.Type != typeFilter {
			continue
		}
		if !matchPayload(item.Payload, payloadMatch) {
			continue
		}
		out = append(out, item)
	}
	return out
}

// Reconnect backoff schedule for --follow streams. Short enough to
// resume quickly after a supervisor restart, capped so repeated
// failures do not DOS the server from many clients at once. The
// schedule resets after a stream session that delivered at least
// one frame.
const (
	streamReconnectInitial = 1 * time.Second
	streamReconnectMax     = 30 * time.Second
)

// streamReconnectBackoff returns the next delay given the current
// attempt count (0 = first retry). Doubles up to streamReconnectMax.
func streamReconnectBackoff(attempt int) time.Duration {
	d := streamReconnectInitial
	for i := 0; i < attempt; i++ {
		d *= 2
		if d >= streamReconnectMax {
			return streamReconnectMax
		}
	}
	return d
}

func streamCityEvents(ctx context.Context, client *genclient.ClientWithResponses, cityName string, afterSeq uint64, typeFilter string, payloadMatch map[string][]string, stopAfterMatch bool, stdout, stderr io.Writer) int {
	resumeSeq := afterSeq
	attempt := 0
	for {
		exitCode, newSeq, reconnect := streamCityEventsOnce(ctx, client, cityName, resumeSeq, typeFilter, payloadMatch, stopAfterMatch, stdout, stderr)
		if !reconnect {
			return exitCode
		}
		// Delivered a frame this session? Reset backoff so a long-lived
		// connection that finally drops retries quickly, not at max.
		if newSeq > resumeSeq {
			resumeSeq = newSeq
			attempt = 0
		}
		// Clean EOF in follow mode → reconnect with the latest seq,
		// backing off exponentially so we don't DOS a down supervisor.
		delay := streamReconnectBackoff(attempt)
		attempt++
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(delay):
		}
	}
}

// streamCityEventsOnce runs one connection lifetime of the city events
// stream. Returns (exitCode, lastSeenSeq, reconnect). When reconnect is
// true, the caller should retry with lastSeenSeq. reconnect is true only
// when stopAfterMatch is false and the stream ended cleanly (EOF).
func streamCityEventsOnce(ctx context.Context, client *genclient.ClientWithResponses, cityName string, afterSeq uint64, typeFilter string, payloadMatch map[string][]string, stopAfterMatch bool, stdout, stderr io.Writer) (int, uint64, bool) {
	after := strconv.FormatUint(afterSeq, 10)
	resp, err := client.StreamEvents(ctx, cityName, &genclient.StreamEventsParams{AfterSeq: &after})
	if err != nil {
		return cityStreamConnectError(ctx, err, afterSeq, stopAfterMatch, stderr)
	}
	if resp.StatusCode != http.StatusOK {
		return printStreamError(resp, stderr), afterSeq, false
	}
	defer resp.Body.Close() //nolint:errcheck
	return readCityEventStream(ctx, resp.Body, afterSeq, typeFilter, payloadMatch, stopAfterMatch, stdout, stderr)
}

func cityStreamConnectError(ctx context.Context, err error, afterSeq uint64, stopAfterMatch bool, stderr io.Writer) (int, uint64, bool) {
	if ctx.Err() == context.DeadlineExceeded {
		return 0, afterSeq, false
	}
	if !stopAfterMatch {
		fmt.Fprintf(stderr, "gc events: connect failed, retrying: %v\n", err) //nolint:errcheck
		return 0, afterSeq, true
	}
	fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
	return 1, afterSeq, false
}

func readCityEventStream(ctx context.Context, body io.Reader, afterSeq uint64, typeFilter string, payloadMatch map[string][]string, stopAfterMatch bool, stdout, stderr io.Writer) (int, uint64, bool) {
	lastSeq := afterSeq
	decoder := newSSEDecoder(body)
	for {
		frame, err := decoder.Next()
		if err != nil {
			return cityStreamReadError(ctx, err, lastSeq, stopAfterMatch, stderr)
		}
		result := consumeCityStreamFrame(frame, lastSeq, typeFilter, payloadMatch, stopAfterMatch, stdout, stderr)
		lastSeq = result.lastSeq
		if result.done {
			return result.exitCode, result.lastSeq, result.reconnect
		}
	}
}

func cityStreamReadError(ctx context.Context, err error, lastSeq uint64, stopAfterMatch bool, stderr io.Writer) (int, uint64, bool) {
	if ctx.Err() == context.DeadlineExceeded {
		return 0, lastSeq, false
	}
	if errors.Is(err, io.EOF) {
		if stopAfterMatch {
			fmt.Fprintln(stderr, "gc events: stream ended before a matching event arrived") //nolint:errcheck
			return 1, lastSeq, false
		}
		return 0, lastSeq, true
	}
	fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
	return 1, lastSeq, false
}

type cityStreamFrameResult struct {
	exitCode  int
	lastSeq   uint64
	reconnect bool
	done      bool
}

func consumeCityStreamFrame(frame sseFrame, lastSeq uint64, typeFilter string, payloadMatch map[string][]string, stopAfterMatch bool, stdout, stderr io.Writer) cityStreamFrameResult {
	result := cityStreamFrameResult{lastSeq: lastSeq}
	if cityStreamFrameIgnored(frame) {
		return result
	}
	envelope, err := decodeCityStreamEnvelope(frame.Data)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: decode: %v\n", err) //nolint:errcheck
		result.exitCode, result.done = 1, true
		return result
	}
	result.lastSeq = nextCityStreamSeq(result.lastSeq, envelope)
	if !cityStreamMatches(envelope, typeFilter, payloadMatch) {
		return result
	}
	if err := writeJSONLValue(stdout, envelope); err != nil {
		fmt.Fprintf(stderr, "gc events: marshal: %v\n", err) //nolint:errcheck
		result.exitCode, result.done = 1, true
		return result
	}
	if stopAfterMatch {
		result.done = true
	}
	return result
}

func cityStreamFrameIgnored(frame sseFrame) bool {
	if frame.Event == "heartbeat" || strings.TrimSpace(frame.Data) == "" {
		return true
	}
	return frame.Event != "" && frame.Event != "event"
}

func decodeCityStreamEnvelope(data string) (genclient.EventStreamEnvelope, error) {
	var envelope genclient.EventStreamEnvelope
	err := json.Unmarshal([]byte(data), &envelope)
	return envelope, err
}

func nextCityStreamSeq(lastSeq uint64, envelope genclient.EventStreamEnvelope) uint64 {
	if envelope.Seq > 0 && uint64(envelope.Seq) > lastSeq {
		return uint64(envelope.Seq)
	}
	return lastSeq
}

func cityStreamMatches(envelope genclient.EventStreamEnvelope, typeFilter string, payloadMatch map[string][]string) bool {
	if typeFilter != "" && envelope.Type != typeFilter {
		return false
	}
	return matchPayload(envelope.Payload, payloadMatch)
}

func streamSupervisorEvents(ctx context.Context, client *genclient.ClientWithResponses, afterCursor, typeFilter string, payloadMatch map[string][]string, stopAfterMatch bool, stdout, stderr io.Writer) int {
	cursor := afterCursor
	attempt := 0
	for {
		exitCode, newCursor, reconnect := streamSupervisorEventsOnce(ctx, client, cursor, typeFilter, payloadMatch, stopAfterMatch, stdout, stderr)
		if !reconnect {
			return exitCode
		}
		// Reset backoff when we advanced the cursor this session.
		if newCursor != "" && newCursor != cursor {
			cursor = newCursor
			attempt = 0
		}
		delay := streamReconnectBackoff(attempt)
		attempt++
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(delay):
		}
	}
}

func streamSupervisorEventsOnce(ctx context.Context, client *genclient.ClientWithResponses, afterCursor, typeFilter string, payloadMatch map[string][]string, stopAfterMatch bool, stdout, stderr io.Writer) (int, string, bool) {
	params := supervisorStreamParams(afterCursor)
	resp, err := client.StreamSupervisorEvents(ctx, params)
	if err != nil {
		return supervisorStreamConnectError(ctx, err, afterCursor, stopAfterMatch, stderr)
	}
	if resp.StatusCode != http.StatusOK {
		return printStreamError(resp, stderr), afterCursor, false
	}
	defer resp.Body.Close() //nolint:errcheck
	return readSupervisorEventStream(ctx, resp.Body, afterCursor, typeFilter, payloadMatch, stopAfterMatch, stdout, stderr)
}

func supervisorStreamParams(afterCursor string) *genclient.StreamSupervisorEventsParams {
	params := &genclient.StreamSupervisorEventsParams{}
	if strings.TrimSpace(afterCursor) != "" {
		params.AfterCursor = &afterCursor
	}
	return params
}

func supervisorStreamConnectError(ctx context.Context, err error, afterCursor string, stopAfterMatch bool, stderr io.Writer) (int, string, bool) {
	if ctx.Err() == context.DeadlineExceeded {
		return 0, afterCursor, false
	}
	if !stopAfterMatch {
		fmt.Fprintf(stderr, "gc events: connect failed, retrying: %v\n", err) //nolint:errcheck
		return 0, afterCursor, true
	}
	fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
	return 1, afterCursor, false
}

type supervisorStreamState struct {
	lastCursor string
	cursors    map[string]uint64
}

func newSupervisorStreamState(afterCursor string) supervisorStreamState {
	return supervisorStreamState{lastCursor: afterCursor, cursors: events.ParseCursor(afterCursor)}
}

func readSupervisorEventStream(ctx context.Context, body io.Reader, afterCursor, typeFilter string, payloadMatch map[string][]string, stopAfterMatch bool, stdout, stderr io.Writer) (int, string, bool) {
	state := newSupervisorStreamState(afterCursor)
	decoder := newSSEDecoder(body)
	for {
		frame, err := decoder.Next()
		if err != nil {
			return supervisorStreamReadError(ctx, err, state.lastCursor, stopAfterMatch, stderr)
		}
		result := consumeSupervisorStreamFrame(frame, &state, typeFilter, payloadMatch, stopAfterMatch, stdout, stderr)
		if result.done {
			return result.exitCode, state.lastCursor, false
		}
	}
}

func supervisorStreamReadError(ctx context.Context, err error, lastCursor string, stopAfterMatch bool, stderr io.Writer) (int, string, bool) {
	if ctx.Err() == context.DeadlineExceeded {
		return 0, lastCursor, false
	}
	if errors.Is(err, io.EOF) {
		if stopAfterMatch {
			fmt.Fprintln(stderr, "gc events: stream ended before a matching event arrived") //nolint:errcheck
			return 1, lastCursor, false
		}
		return 0, lastCursor, true
	}
	fmt.Fprintf(stderr, "gc events: %v\n", err) //nolint:errcheck
	return 1, lastCursor, false
}

type supervisorStreamFrameResult struct {
	exitCode int
	done     bool
}

func consumeSupervisorStreamFrame(frame sseFrame, state *supervisorStreamState, typeFilter string, payloadMatch map[string][]string, stopAfterMatch bool, stdout, stderr io.Writer) supervisorStreamFrameResult {
	if supervisorStreamFrameIgnored(frame) {
		if supervisorStreamFrameUpdatesCursor(frame) {
			updateSupervisorStreamCursor(state, frame.ID)
		}
		return supervisorStreamFrameResult{}
	}
	envelope, err := decodeSupervisorStreamEnvelope(frame.Data)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: decode: %v\n", err) //nolint:errcheck
		return supervisorStreamFrameResult{exitCode: 1, done: true}
	}
	updateSupervisorEnvelopeCursor(state, envelope)
	if !supervisorStreamMatches(envelope, typeFilter, payloadMatch) {
		return supervisorStreamFrameResult{}
	}
	if err := writeJSONLValue(stdout, envelope); err != nil {
		fmt.Fprintf(stderr, "gc events: marshal: %v\n", err) //nolint:errcheck
		return supervisorStreamFrameResult{exitCode: 1, done: true}
	}
	return supervisorStreamFrameResult{done: stopAfterMatch}
}

func supervisorStreamFrameIgnored(frame sseFrame) bool {
	if frame.Event == "heartbeat" || strings.TrimSpace(frame.Data) == "" {
		return true
	}
	return frame.Event != "" && frame.Event != "tagged_event"
}

func supervisorStreamFrameUpdatesCursor(frame sseFrame) bool {
	return frame.Event == "heartbeat" || strings.TrimSpace(frame.Data) == ""
}

func updateSupervisorStreamCursor(state *supervisorStreamState, cursor string) {
	if strings.TrimSpace(cursor) == "" {
		return
	}
	state.lastCursor = cursor
	state.cursors = events.ParseCursor(cursor)
}

func decodeSupervisorStreamEnvelope(data string) (genclient.TaggedEventStreamEnvelope, error) {
	var envelope genclient.TaggedEventStreamEnvelope
	err := json.Unmarshal([]byte(data), &envelope)
	return envelope, err
}

func updateSupervisorEnvelopeCursor(state *supervisorStreamState, envelope genclient.TaggedEventStreamEnvelope) {
	if envelope.City == "" || envelope.Seq <= 0 {
		return
	}
	if state.cursors == nil {
		state.cursors = map[string]uint64{}
	}
	if uint64(envelope.Seq) > state.cursors[envelope.City] {
		state.cursors[envelope.City] = uint64(envelope.Seq)
	}
	state.lastCursor = events.FormatCursor(state.cursors)
}

func supervisorStreamMatches(envelope genclient.TaggedEventStreamEnvelope, typeFilter string, payloadMatch map[string][]string) bool {
	if typeFilter != "" && envelope.Type != typeFilter {
		return false
	}
	return matchPayload(envelope.Payload, payloadMatch)
}

func printStreamError(resp *http.Response, stderr io.Writer) int {
	defer resp.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Fprintf(stderr, "gc events: HTTP %d\n", resp.StatusCode) //nolint:errcheck
		return 1
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "json") {
		var problem genclient.ErrorModel
		if err := json.Unmarshal(body, &problem); err == nil {
			if problem.Detail != nil && strings.TrimSpace(*problem.Detail) != "" {
				fmt.Fprintf(stderr, "gc events: %s\n", strings.TrimSpace(*problem.Detail)) //nolint:errcheck
				return 1
			}
		}
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	fmt.Fprintf(stderr, "gc events: %s\n", msg) //nolint:errcheck
	return 1
}

type sseFrame struct {
	Data  string
	Event string
	ID    string
}

type sseDecoder struct {
	scanner *bufio.Scanner
}

func newSSEDecoder(r io.Reader) *sseDecoder {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	return &sseDecoder{scanner: scanner}
}

func (d *sseDecoder) Next() (sseFrame, error) {
	var frame sseFrame
	var sawField bool

	for d.scanner.Scan() {
		if d.consumeSSELine(&frame, &sawField) {
			return frame, nil
		}
	}

	if err := d.scanner.Err(); err != nil {
		return sseFrame{}, err
	}
	if sawField {
		return frame, nil
	}
	return sseFrame{}, io.EOF
}

func (d *sseDecoder) consumeSSELine(frame *sseFrame, sawField *bool) bool {
	line := d.scanner.Text()
	if line == "" {
		return *sawField
	}
	if strings.HasPrefix(line, ":") {
		return false
	}
	field, value, found := strings.Cut(line, ":")
	if !found {
		return false
	}
	applySSEField(frame, field, strings.TrimPrefix(value, " "), sawField)
	return false
}

func applySSEField(frame *sseFrame, field, value string, sawField *bool) {
	switch field {
	case "event":
		frame.Event = value
		*sawField = true
	case "id":
		frame.ID = value
		*sawField = true
	case "data":
		if frame.Data != "" {
			frame.Data += "\n"
		}
		frame.Data += value
		*sawField = true
	}
}

func supervisorCursorFor(items []genclient.WireTaggedEvent) string {
	if len(items) == 0 {
		return ""
	}
	cursors := make(map[string]uint64, len(items))
	for _, item := range items {
		if uint64(item.Seq) > cursors[item.City] {
			cursors[item.City] = uint64(item.Seq)
		}
	}
	return events.FormatCursor(cursors)
}

// cityEnvelopesFor wraps list-endpoint WireEvents into stream-shape
// envelopes so `gc events --list` and `gc events --follow` produce
// identical JSONL output. The only structural difference between the
// two shapes is the optional Workflow projection that the stream
// attaches to bead events; list results omit it.
func cityEnvelopesFor(items []genclient.WireEvent) []genclient.EventStreamEnvelope {
	out := make([]genclient.EventStreamEnvelope, 0, len(items))
	for _, item := range items {
		out = append(out, genclient.EventStreamEnvelope{
			Actor:   item.Actor,
			Message: item.Message,
			Payload: item.Payload,
			Seq:     item.Seq,
			Subject: item.Subject,
			Ts:      item.Ts,
			Type:    item.Type,
		})
	}
	return out
}

// taggedEnvelopesFor is the supervisor-scope analog of cityEnvelopesFor,
// preserving the City tag for the aggregated events stream.
func taggedEnvelopesFor(items []genclient.WireTaggedEvent) []genclient.TaggedEventStreamEnvelope {
	out := make([]genclient.TaggedEventStreamEnvelope, 0, len(items))
	for _, item := range items {
		out = append(out, genclient.TaggedEventStreamEnvelope{
			Actor:   item.Actor,
			City:    item.City,
			Message: item.Message,
			Payload: item.Payload,
			Seq:     item.Seq,
			Subject: item.Subject,
			Ts:      item.Ts,
			Type:    item.Type,
		})
	}
	return out
}

func matchPayload(payload any, payloadMatch map[string][]string) bool {
	if len(payloadMatch) == 0 {
		return true
	}
	if payload == nil {
		return false
	}

	switch typed := payload.(type) {
	case json.RawMessage:
		var obj map[string]any
		if err := json.Unmarshal(typed, &obj); err != nil {
			return false
		}
		return matchPayloadObject(obj, payloadMatch)
	case map[string]any:
		return matchPayloadObject(typed, payloadMatch)
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return false
		}
		var obj map[string]any
		if err := json.Unmarshal(data, &obj); err != nil {
			return false
		}
		return matchPayloadObject(obj, payloadMatch)
	}
}

func matchPayloadObject(obj map[string]any, payloadMatch map[string][]string) bool {
	for key, wants := range payloadMatch {
		value, ok := obj[key]
		if !ok {
			return false
		}
		got := payloadValueString(value)
		matched := false
		for _, want := range wants {
			if got == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func payloadValueString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case float64:
		if typed == float64(int64(typed)) {
			return strconv.FormatInt(int64(typed), 10)
		}
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(typed)
	case nil:
		return "null"
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return fmt.Sprint(typed)
		}
		return string(data)
	}
}

func parsePayloadMatch(args []string) (map[string][]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	m := make(map[string][]string, len(args))
	for _, arg := range args {
		i := strings.IndexByte(arg, '=')
		if i < 1 {
			return nil, fmt.Errorf("invalid --payload-match %q: expected key=value", arg)
		}
		key, value := arg[:i], arg[i+1:]
		m[key] = append(m[key], value)
	}
	return m, nil
}
