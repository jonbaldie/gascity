package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/spf13/cobra"
)

type reloadOutcome string

const (
	reloadOutcomeApplied  reloadOutcome = "applied"
	reloadOutcomeNoChange reloadOutcome = "no_change"
	reloadOutcomeAccepted reloadOutcome = "accepted"
	reloadOutcomeFailed   reloadOutcome = "failed"
	reloadOutcomeBusy     reloadOutcome = "busy"
	reloadOutcomeTimeout  reloadOutcome = "timeout"
)

type reloadSource string

const (
	reloadSourceWatch  reloadSource = "watch"
	reloadSourceManual reloadSource = "manual"
)

var (
	controllerReloadAcceptTimeout = newHook(5 * time.Second)
	sendReloadControlRequestHook  = newHook(sendReloadControlRequest)
	reloadUnavailableMessageHook  = newHook(reloadUnavailableMessage)
	supervisorAPIBaseURLHook      = newHook(supervisorAPIBaseURL)
)

type reloadControlRequest struct {
	Wait    bool   `json:"wait"`
	Timeout string `json:"timeout,omitempty"`
}

type reloadControlReply struct {
	Outcome  reloadOutcome `json:"outcome,omitempty"`
	Message  string        `json:"message,omitempty"`
	Revision string        `json:"revision,omitempty"`
	Warnings []string      `json:"warnings,omitempty"`
	Error    string        `json:"error,omitempty"`
}

type reloadRequest struct {
	wait       bool
	timeout    time.Duration
	acceptedCh chan reloadControlReply
	doneCh     chan reloadControlReply
}

var _ = func(req *reloadRequest) {
	_ = req.wait
	_ = req.timeout
	_ = req.acceptedCh
	_ = req.doneCh
}

func newReloadCmd(stdout, stderr io.Writer) *cobra.Command {
	var async bool
	var timeoutValue string
	cmd := &cobra.Command{
		Use:   "reload [path]",
		Short: "Reload the current city's config without restarting the city/controller",
		Long: `Force the current city controller to re-read effective config and
process one reload tick without restarting the city/controller.

Reload may fetch configured remote packs before recomputing effective
config. Existing per-session restarts may still happen if normal config
drift rules require them.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			timeoutChanged := cmd.Flags().Changed("timeout")
			if cmdReload(args, async, timeoutValue, timeoutChanged, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&async, "async", false, "Return after the controller accepts the reload request")
	cmd.Flags().StringVar(&timeoutValue, "timeout", "5m", "How long to wait for reload completion")
	return cmd
}

func parseReloadControlRequest(async bool, timeoutValue string, timeoutChanged bool) (reloadControlRequest, error) {
	if async {
		if timeoutChanged {
			return reloadControlRequest{}, errors.New("--async and --timeout cannot be used together")
		}
		return reloadControlRequest{}, nil
	}
	timeout, err := time.ParseDuration(timeoutValue)
	if err != nil {
		return reloadControlRequest{}, fmt.Errorf("invalid --timeout %q: %w", timeoutValue, err)
	}
	if timeout <= 0 {
		return reloadControlRequest{}, errors.New("--timeout must be greater than 0")
	}
	return reloadControlRequest{Wait: true, Timeout: timeout.String()}, nil
}

func reportReloadRequestError(cityPath string, err error, stderr io.Writer) int {
	if isControllerUnavailableError(err) {
		if msg := reloadUnavailableMessageHook.v(cityPath); msg != "" {
			fmt.Fprintf(stderr, "gc reload: %s: %v\n", msg, err) //nolint:errcheck // best-effort stderr
			return 1
		}
	}
	fmt.Fprintf(stderr, "gc reload: %v\n", err) //nolint:errcheck // best-effort stderr
	return 1
}

func writeReloadWarnings(warnings []string, stderr io.Writer) {
	for _, warning := range warnings {
		fmt.Fprintf(stderr, "gc reload: warning: %s\n", warning) //nolint:errcheck // best-effort stderr
	}
}

func reportReloadSuccess(reply reloadControlReply, stdout, stderr io.Writer) int {
	if message := strings.TrimSpace(reply.Message); message != "" {
		fmt.Fprintln(stdout, message) //nolint:errcheck // best-effort stdout
	}
	writeReloadWarnings(reply.Warnings, stderr)
	return 0
}

func reportReloadFailure(reply reloadControlReply, stderr io.Writer) int {
	writeReloadWarnings(reply.Warnings, stderr)
	switch {
	case strings.TrimSpace(reply.Error) != "":
		fmt.Fprintln(stderr, strings.TrimSpace(reply.Error)) //nolint:errcheck // best-effort stderr
	case strings.TrimSpace(reply.Message) != "":
		fmt.Fprintln(stderr, strings.TrimSpace(reply.Message)) //nolint:errcheck // best-effort stderr
	default:
		fmt.Fprintln(stderr, "gc reload: reload failed") //nolint:errcheck // best-effort stderr
	}
	return 1
}

func reportReloadBusy(reply reloadControlReply, stderr io.Writer) int {
	if message := strings.TrimSpace(reply.Message); message != "" {
		fmt.Fprintln(stderr, message) //nolint:errcheck // best-effort stderr
		return 1
	}
	fmt.Fprintf(stderr, "gc reload: %s\n", reply.Outcome) //nolint:errcheck // best-effort stderr
	return 1
}

func reportReloadReply(reply reloadControlReply, stdout, stderr io.Writer) int {
	switch reply.Outcome {
	case reloadOutcomeAccepted, reloadOutcomeApplied, reloadOutcomeNoChange:
		return reportReloadSuccess(reply, stdout, stderr)
	case reloadOutcomeFailed:
		return reportReloadFailure(reply, stderr)
	case reloadOutcomeBusy, reloadOutcomeTimeout:
		return reportReloadBusy(reply, stderr)
	default:
		fmt.Fprintf(stderr, "gc reload: unexpected controller outcome %q\n", reply.Outcome) //nolint:errcheck // best-effort stderr
		return 1
	}
}

func cmdReload(args []string, async bool, timeoutValue string, timeoutChanged bool, stdout, stderr io.Writer) int {
	cityPath, err := resolveCommandCity(args)
	if err != nil {
		fmt.Fprintf(stderr, "gc reload: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	req, err := parseReloadControlRequest(async, timeoutValue, timeoutChanged)
	if err != nil {
		fmt.Fprintf(stderr, "gc reload: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	reply, err := sendReloadControlRequestHook.v(cityPath, req)
	if err != nil {
		return reportReloadRequestError(cityPath, err, stderr)
	}
	return reportReloadReply(reply, stdout, stderr)
}

func isControllerUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errControllerUnavailable) || errors.Is(err, errControllerUnresponsive)
}

func sendReloadControlRequest(cityPath string, req reloadControlRequest) (reloadControlReply, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return reloadControlReply{}, fmt.Errorf("marshaling request: %w", err)
	}
	readTimeout := 15 * time.Second
	if req.Wait && req.Timeout != "" {
		timeout, err := time.ParseDuration(req.Timeout)
		if err != nil {
			return reloadControlReply{}, fmt.Errorf("parsing request timeout: %w", err)
		}
		readTimeout = controllerReloadAcceptTimeout.v + timeout + 10*time.Second
	}
	resp, err := sendControllerCommandWithReadTimeout(cityPath, "reload:"+string(data), readTimeout)
	if err != nil {
		return reloadControlReply{}, err
	}
	var reply reloadControlReply
	if err := json.Unmarshal(resp, &reply); err != nil {
		return reloadControlReply{}, fmt.Errorf("parsing response: %w", err)
	}
	return reply, nil
}

func reloadUnavailableMessage(cityPath string) string {
	info, ok := supervisorCityInfo(cityPath)
	if !ok {
		return ""
	}
	switch {
	case info.Running:
		return "controller is running but not responding"
	case info.Status == "init_failed" && strings.TrimSpace(info.Error) != "":
		return fmt.Sprintf("city failed to start under supervisor: %s", strings.TrimSpace(info.Error))
	case info.Status == "init_failed":
		return "city failed to start under supervisor"
	case strings.TrimSpace(info.Status) != "":
		return fmt.Sprintf("city is still starting under supervisor (%s)", controllerSupervisorStatusText(info.Status))
	default:
		return "city controller is not running"
	}
}

func supervisorCityInfo(cityPath string) (api.CityInfo, bool) {
	entry, registered, err := registeredCityEntry(cityPath)
	if err != nil || !registered || supervisorAliveHook.v() == 0 {
		return api.CityInfo{}, false
	}
	baseURL, err := supervisorAPIBaseURLHook.v()
	if err != nil {
		return api.CityInfo{}, false
	}
	client := api.NewClient(baseURL)
	cities, err := client.ListCities()
	if err != nil {
		return api.CityInfo{}, false
	}
	for _, city := range cities {
		if samePath(city.Path, entry.Path) {
			return city, true
		}
	}
	return api.CityInfo{}, false
}
