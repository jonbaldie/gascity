package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/supervisor"
)

var (
	supervisorCityReadyTimeout = newHook(180 * time.Second)
	supervisorCityPollInterval = newHook(100 * time.Millisecond)
)

// registerCityWithSupervisorTestHook.v lets tests intercept registration after
// the registry entry is written but before any real supervisor lifecycle runs.
// It is nil in production.
var (
	registerCityWithSupervisorTestHook = newHook[func(cityPath, commandName string, stdout, stderr io.Writer) (bool, int)](nil)
	supervisorCityErrorHook            = newHook(supervisorCityError)
	reloadSupervisorNoWaitHook         = newHook(reloadSupervisorNoWait)
)

type supervisorRegistry interface {
	List() ([]supervisor.CityEntry, error)
	Register(_ string, _ string) error
	Unregister(_ string) error
}

var newSupervisorRegistry = newHook(func() supervisorRegistry {
	return supervisor.NewRegistry(supervisor.RegistryPath())
})

func supervisorCityStartTimeout(cityPath string) time.Duration {
	timeout := supervisorCityReadyTimeout.v
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil {
		return timeout
	}
	if startup := cfg.Session.StartupTimeoutDuration(); startup > timeout {
		timeout = startup
	}
	return timeout
}

func supervisorCityStopTimeout(cityPath string) time.Duration {
	timeout := supervisorCityReadyTimeout.v
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil {
		return timeout
	}
	if shutdown := cfg.Daemon.ShutdownTimeoutDuration() + 5*time.Second; shutdown > timeout {
		timeout = shutdown
	}
	return timeout
}

func effectiveCityName(cityPath string) (string, error) {
	if err := MaterializeBuiltinPacks(cityPath); err != nil {
		return "", fmt.Errorf("materializing builtin packs: %w", err)
	}
	tomlPath := filepath.Join(cityPath, "city.toml")
	cfg, _, err := config.LoadWithIncludes(fsys.OSFS{}, tomlPath)
	if err != nil {
		return "", err
	}
	return config.EffectiveCityName(cfg, filepath.Base(filepath.Clean(cityPath))), nil
}

func registeredCityName(cityPath, nameOverride string) (string, error) {
	if alias := strings.TrimSpace(nameOverride); alias != "" {
		return alias, nil
	}
	if entry, registered, err := registeredCityEntry(cityPath); err != nil {
		return "", err
	} else if registered {
		return entry.EffectiveName(), nil
	}
	return effectiveCityName(cityPath)
}

func normalizeRegisteredCityPath(cityPath string) (string, error) {
	abs, err := filepath.Abs(cityPath)
	if err != nil {
		return "", err
	}
	if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
		abs = resolved
	}
	return normalizePathForCompare(abs), nil
}

func registeredCityEntry(cityPath string) (supervisor.CityEntry, bool, error) {
	normalized, err := normalizeRegisteredCityPath(cityPath)
	if err != nil {
		return supervisor.CityEntry{}, false, err
	}
	reg := supervisor.NewRegistry(supervisor.RegistryPath())
	entries, err := reg.List()
	if err != nil {
		return supervisor.CityEntry{}, false, err
	}
	for _, entry := range entries {
		if samePath(entry.Path, normalized) {
			return entry, true, nil
		}
	}
	return supervisor.CityEntry{}, false, nil
}

func cityUsesManagedReconciler(cityPath string) bool {
	if controllerAlive(cityPath) != 0 {
		return true
	}
	_, registered, err := registeredCityEntry(cityPath)
	if err != nil || !registered {
		return false
	}
	return supervisorAlive() != 0
}

func ensureNoStandaloneController(cityPath string) (int, error) {
	if pid := controllerAlive(cityPath); pid != 0 {
		return pid, errControllerAlreadyRunning
	}
	gcDir := filepath.Join(cityPath, ".gc")
	if fi, err := os.Stat(gcDir); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	} else if !fi.IsDir() {
		return 0, nil
	}
	lock, err := acquireControllerLock(cityPath)
	if err == nil {
		lock.Close() //nolint:errcheck // best-effort probe cleanup
		return 0, nil
	}
	if errors.Is(err, errControllerAlreadyRunning) {
		return 0, err
	}
	return 0, err
}

func registerCityWithSupervisor(cityPath string, stdout, stderr io.Writer, commandName string, showProgress bool) int {
	return registerCityWithSupervisorNamed(cityPath, "", stdout, stderr, commandName, showProgress)
}

func supervisorAlreadyManagesCity(cityPath string) bool {
	running, _, known := supervisorCityRunningHook.v(cityPath)
	return known && running
}

func registerCityWithSupervisorNamed(cityPath, nameOverride string, stdout, stderr io.Writer, commandName string, showProgress bool) int {
	cityPath = normalizePathForCompare(cityPath)
	name, ok := prepareSupervisorCityRegistration(cityPath, nameOverride, stderr, commandName)
	if !ok {
		return 1
	}

	// Test hook: intercept before writing to the real registry so tests
	// don't pollute the production cities.toml.
	if registerCityWithSupervisorTestHook.v != nil {
		if handled, code := registerCityWithSupervisorTestHook.v(cityPath, commandName, stdout, stderr); handled {
			return code
		}
	}

	entry, err := registerSupervisorCityEntry(cityPath, name)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", commandName, err) //nolint:errcheck // best-effort stderr
		return 1
	}
	fmt.Fprintf(stdout, "Registered city '%s' (%s)\n", entry.EffectiveName(), entry.Path) //nolint:errcheck // best-effort stdout

	if ensureSupervisorRunningHook.v(stdout, stderr) != 0 {
		keepRegisteredCity(entry, stderr, commandName, "supervisor did not start")
		return 1
	}
	if reloadRegisteredSupervisorCity(entry, stdout, stderr, commandName) != 0 {
		return 1
	}
	return waitForRegisteredSupervisorCity(cityPath, entry, showProgress, stdout, stderr, commandName)
}

func prepareSupervisorCityRegistration(cityPath, nameOverride string, stderr io.Writer, commandName string) (string, bool) {
	if !supervisorAlreadyManagesCity(cityPath) {
		if pid, err := ensureNoStandaloneController(cityPath); err != nil {
			if errors.Is(err, errControllerAlreadyRunning) {
				writeStandaloneControllerConflict(stderr, commandName, cityPath, pid)
			} else {
				fmt.Fprintf(stderr, "%s: probing standalone controller: %v\n", commandName, err) //nolint:errcheck // best-effort stderr
			}
			return "", false
		}
	}
	if err := ensureLegacyNamedPacksCached(cityPath); err != nil {
		fmt.Fprintf(stderr, "%s: fetching packs: %v\n", commandName, err) //nolint:errcheck // best-effort stderr
		return "", false
	}
	if err := MaterializeBuiltinPacks(cityPath); err != nil {
		fmt.Fprintf(stderr, "%s: materializing builtin packs: %v\n", commandName, err) //nolint:errcheck // best-effort stderr
		return "", false
	}
	name, err := registeredCityName(cityPath, nameOverride)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", commandName, err) //nolint:errcheck // best-effort stderr
		return "", false
	}
	return name, true
}

func registerSupervisorCityEntry(cityPath, name string) (supervisor.CityEntry, error) {
	reg := supervisor.NewRegistry(supervisor.RegistryPath())
	if err := reg.Register(cityPath, name); err != nil {
		return supervisor.CityEntry{}, err
	}
	entry, _, err := registeredCityEntry(cityPath)
	return entry, err
}

func reloadRegisteredSupervisorCity(entry supervisor.CityEntry, stdout, stderr io.Writer, commandName string) int {
	if reloadSupervisorHook.v(io.Discard, io.Discard) == 0 {
		return 0
	}
	// The supervisor may be a zombie. Wait for it to exit, then retry once.
	deadline := time.Now().Add(10 * time.Second)
	for supervisorAliveHook.v() != 0 && time.Now().Before(deadline) {
		time.Sleep(250 * time.Millisecond)
	}
	if ensureSupervisorRunningHook.v(stdout, stderr) != 0 {
		keepRegisteredCity(entry, stderr, commandName, "supervisor did not start after retry")
		return 1
	}
	if reloadSupervisorHook.v(stdout, stderr) != 0 {
		keepRegisteredCity(entry, stderr, commandName, "reconcile failed")
		return 1
	}
	return 0
}

func waitForRegisteredSupervisorCity(cityPath string, entry supervisor.CityEntry, showProgress bool, stdout, stderr io.Writer, commandName string) int {
	if supervisorAliveHook.v() == 0 {
		return 0
	}
	if showProgress {
		logInitProgress(stdout, 8, "Waiting for supervisor to start city")
	} else if stdout != nil {
		fmt.Fprintln(stdout, "Waiting for supervisor to start city...") //nolint:errcheck // best-effort stdout
	}
	err := waitForSupervisorCity(cityPath, true, supervisorCityStartTimeout(cityPath), stdout)
	if err != nil {
		if retried, retriedErr := retrySupervisorCityStartAfterControllerLock(cityPath, stdout, stderr, err); retried {
			if retriedErr == nil {
				return 0
			}
			err = retriedErr
		}
		keepRegisteredCity(entry, stderr, commandName, err.Error())
		fmt.Fprintf(stderr, "%s: check 'gc supervisor logs' for details\n", commandName) //nolint:errcheck // best-effort stderr
		return 1
	}
	return 0
}

// registerCityForAPI is the registry-write portion of async
// POST /v0/city. It records the city in the supervisor registry but
// intentionally does NOT wait for readiness. Callers are responsible
// for emitting any lifecycle events they need before waking the
// reconciler, so event ordering stays deterministic.
func registerCityForAPI(cityPath, nameOverride string) error {
	cityPath = normalizePathForCompare(cityPath)
	name, err := registeredCityName(cityPath, nameOverride)
	if err != nil {
		return err
	}
	reg := newSupervisorRegistry.v()
	if err := reg.Register(cityPath, name); err != nil {
		return err
	}
	return nil
}

// reloadSupervisorNoWait sends a "reload" command to the supervisor
// socket without waiting for the reply. Used by registerCityForAPI
// so the async POST /v0/city handler doesn't block on the
// reconciler tick.
func reloadSupervisorNoWait() {
	sockPath, _ := runningSupervisorSocket()
	if sockPath == "" {
		return
	}
	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		return
	}
	defer conn.Close() //nolint:errcheck // best-effort
	_ = conn.SetWriteDeadline(time.Now().Add(1 * time.Second))
	_, _ = conn.Write([]byte("reload\n"))
}

func retrySupervisorCityStartAfterControllerLock(cityPath string, stdout, stderr io.Writer, startErr error) (bool, error) {
	if startErr == nil || !strings.Contains(startErr.Error(), "city failed to start: controller lock: controller already running") {
		return false, startErr
	}
	if err := waitForSupervisorControllerStopHook.v(cityPath, supervisorCityStopTimeout(cityPath)); err != nil {
		return true, errors.Join(startErr, fmt.Errorf("previous controller did not finish stopping: %w", err))
	}
	if err := bumpSupervisorCityConfigModTime(cityPath); err != nil {
		return true, errors.Join(startErr, fmt.Errorf("retry trigger failed: %w", err))
	}
	if reloadSupervisorHook.v(stdout, stderr) != 0 {
		return true, fmt.Errorf("%w; reconcile retry failed", startErr)
	}
	if err := waitForSupervisorCity(cityPath, true, supervisorCityStartTimeout(cityPath), stdout); err != nil {
		return true, err
	}
	return true, nil
}

func bumpSupervisorCityConfigModTime(cityPath string) error {
	tomlPath := filepath.Join(cityPath, "city.toml")
	info, err := os.Stat(tomlPath)
	if err != nil {
		return err
	}
	next := time.Now()
	if !next.After(info.ModTime()) {
		next = info.ModTime().Add(time.Second)
	}
	return os.Chtimes(tomlPath, next, next)
}

func writeStandaloneControllerConflict(stderr io.Writer, commandName, cityPath string, pid int) {
	pidSuffix := ""
	authority := "standalone controller"
	if pid != 0 {
		pidSuffix = fmt.Sprintf(" (PID %d)", pid)
		authority = fmt.Sprintf("standalone controller PID %d", pid)
	}
	nextCommand := "gc stop " + shellQuotePath(cityPath) + " && " + supervisorRetryCommand(commandName, cityPath)
	_, _ = fmt.Fprintf(stderr,
		"%s: standalone controller already running for %s%s; supervisor cannot manage this city until it stops\n",
		commandName, shellQuotePath(cityPath), pidSuffix)
	fmt.Fprintf(stderr, "%s: Authority: %s\n", commandName, authority) //nolint:errcheck // best-effort stderr
	fmt.Fprintf(stderr, "%s: Next: %s\n", commandName, nextCommand)    //nolint:errcheck // best-effort stderr
}

func supervisorRetryCommand(commandName, cityPath string) string {
	quotedPath := shellQuotePath(cityPath)
	switch strings.TrimSpace(commandName) {
	case "gc register":
		return "gc register " + quotedPath
	default:
		return "gc start " + quotedPath
	}
}

func keepRegisteredCity(entry supervisor.CityEntry, stderr io.Writer, commandName, reason string) {
	fmt.Fprintf(stderr, "%s: %s; keeping registration for '%s' so the supervisor can retry automatically\n", //nolint:errcheck // best-effort stderr
		commandName, reason, entry.EffectiveName())
}

func waitForSupervisorCity(cityPath string, wantRunning bool, timeout time.Duration, stdout io.Writer) error {
	deadline := time.Now().Add(timeout)
	var lastStatus string
	for {
		status, done, err := supervisorCityWaitState(cityPath, wantRunning)
		if done || err != nil {
			return err
		}
		if stdout != nil && status != "" && status != lastStatus {
			fmt.Fprintf(stdout, "  %s\n", statusDisplayText(status)) //nolint:errcheck // best-effort stdout
			lastStatus = status
		}
		if time.Now().After(deadline) {
			if wantRunning {
				return fmt.Errorf("city did not become ready under supervisor")
			}
			return fmt.Errorf("city did not stop under supervisor")
		}
		time.Sleep(supervisorCityPollInterval.v)
	}
}

func supervisorCityWaitState(cityPath string, wantRunning bool) (string, bool, error) {
	running, status, known := supervisorCityRunningHook.v(cityPath)
	if known {
		return supervisorCityKnownWaitState(cityPath, wantRunning, running, status)
	}
	return supervisorCityUnknownWaitState(wantRunning, status)
}

func supervisorCityKnownWaitState(cityPath string, wantRunning, running bool, status string) (string, bool, error) {
	if running == wantRunning {
		return status, true, nil
	}
	if !wantRunning {
		return status, true, fmt.Errorf("city is still running under supervisor")
	}
	if status == "init_failed" {
		// Surface an init failure immediately instead of polling until timeout.
		if errMsg := supervisorCityErrorHook.v(cityPath); errMsg != "" {
			return status, true, fmt.Errorf("city failed to start: %s", errMsg)
		}
		return status, true, fmt.Errorf("city failed to start under supervisor")
	}
	return status, false, nil
}

func supervisorCityUnknownWaitState(wantRunning bool, status string) (string, bool, error) {
	if !wantRunning {
		return status, true, nil
	}
	if supervisorAliveHook.v() == 0 {
		return status, true, fmt.Errorf("supervisor stopped before city became ready")
	}
	return status, false, nil
}

// supervisorCityError fetches the error message for a city from the supervisor API.
func supervisorCityError(cityPath string) string {
	baseURL, err := supervisorAPIBaseURL()
	if err != nil {
		return ""
	}
	client := api.NewClient(baseURL)
	cities, err := client.ListCities()
	if err != nil {
		return ""
	}
	normalized, err := normalizeRegisteredCityPath(cityPath)
	if err != nil {
		return ""
	}
	for _, city := range cities {
		path, pathErr := normalizeRegisteredCityPath(city.Path)
		if pathErr == nil && path == normalized {
			return city.Error
		}
	}
	return ""
}

// statusDisplayText maps an init status string to a human-readable display line.
func statusDisplayText(status string) string {
	switch status {
	case "loading_config":
		return "Loading configuration..."
	case "starting_bead_store":
		return "Starting bead store..."
	case "resolving_formulas":
		return "Resolving formulas..."
	case "adopting_sessions":
		return "Adopting sessions..."
	case "starting_agents":
		return "Starting agents..."
	default:
		return status + "..."
	}
}

func unregisterCityFromSupervisor(cityPath string, stdout, stderr io.Writer, commandName string) (bool, int) {
	cityPath = normalizePathForCompare(cityPath)
	entry, registered, err := registeredCityEntry(cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", commandName, err) //nolint:errcheck // best-effort stderr
		return false, 1
	}
	if !registered {
		return false, 0
	}

	reg := supervisor.NewRegistry(supervisor.RegistryPath())
	if err := reg.Unregister(cityPath); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", commandName, err) //nolint:errcheck // best-effort stderr
		return true, 1
	}

	fmt.Fprintf(stdout, "Unregistered city '%s' (%s)\n", entry.EffectiveName(), entry.Path) //nolint:errcheck // best-effort stdout

	// If the city directory is gone, there's nothing to wait on or restore.
	// Skip the supervisor-side probes that would otherwise spew
	// "probing standalone controller" + "restore failed" on a missing path
	// (the unregister itself already succeeded; the supervisor's next
	// reconcile will drop the dead city).
	if _, statErr := os.Stat(cityPath); errors.Is(statErr, os.ErrNotExist) {
		return unregisterMissingCity(stdout, stderr)
	}

	if supervisorAliveHook.v() != 0 {
		return waitForUnregisteredCity(cityPath, entry, reg, stdout, stderr, commandName)
	}
	return true, 0
}

func unregisterMissingCity(stdout, stderr io.Writer) (bool, int) {
	if supervisorAliveHook.v() != 0 && reloadSupervisorHook.v(stdout, stderr) != 0 {
		return true, 1
	}
	return true, 0
}

func waitForUnregisteredCity(cityPath string, entry supervisor.CityEntry, reg supervisorRegistry, stdout, stderr io.Writer, commandName string) (bool, int) {
	if reloadSupervisorHook.v(stdout, stderr) != 0 {
		return true, restoreUnregisteredCity(reg, entry, stderr, commandName, nil, true)
	}
	if err := waitForSupervisorCity(cityPath, false, supervisorCityReadyTimeout.v, nil); err != nil {
		return true, restoreUnregisteredCity(reg, entry, stderr, commandName, err, false)
	}
	if err := waitForSupervisorControllerStopHook.v(cityPath, supervisorCityStopTimeout(cityPath)); err != nil {
		return true, restoreUnregisteredCity(reg, entry, stderr, commandName, err, false)
	}
	return true, 0
}

func restoreUnregisteredCity(reg supervisorRegistry, entry supervisor.CityEntry, stderr io.Writer, commandName string, waitErr error, reloadFailed bool) int {
	reErr := reg.Register(entry.Path, entry.EffectiveName())
	if reloadFailed {
		if reErr != nil {
			fmt.Fprintf(stderr, "%s: reconcile failed and restore failed for '%s': %v\n", commandName, entry.EffectiveName(), reErr) //nolint:errcheck
		} else {
			fmt.Fprintf(stderr, "%s: reconcile failed; restored registration for '%s'\n", commandName, entry.EffectiveName()) //nolint:errcheck
		}
		return 1
	}
	if reErr != nil {
		fmt.Fprintf(stderr, "%s: %v; restore failed for '%s': %v\n", commandName, waitErr, entry.EffectiveName(), reErr) //nolint:errcheck
	} else {
		fmt.Fprintf(stderr, "%s: %v; restored registration for '%s'\n", commandName, waitErr, entry.EffectiveName()) //nolint:errcheck
	}
	return 1
}

var waitForSupervisorControllerStopHook = newHook(waitForStandaloneControllerStop)

func supervisorAPIBaseURL() (string, error) {
	cfg, err := supervisor.LoadConfig(supervisor.ConfigPath())
	if err != nil {
		return "", err
	}
	bind := cfg.Supervisor.BindOrDefault()
	switch bind {
	case "0.0.0.0":
		bind = "127.0.0.1"
	case "::", "[::]":
		bind = "::1"
	}
	return fmt.Sprintf("http://%s", net.JoinHostPort(bind, strconv.Itoa(cfg.Supervisor.PortOrDefault()))), nil
}

var supervisorCityRunningHook = newHook(supervisorCityRunning)

func supervisorCityAPIClient(cityPath string) *api.Client {
	entry, registered, err := registeredCityEntry(cityPath)
	if err != nil || !registered || supervisorAliveHook.v() == 0 {
		return nil
	}
	if running, _, known := supervisorCityRunningHook.v(cityPath); !known || !running {
		return nil
	}
	baseURL, err := supervisorAPIBaseURL()
	if err != nil {
		return nil
	}
	return api.NewCityScopedClient(baseURL, entry.EffectiveName())
}

func supervisorCityRunning(cityPath string) (running bool, status string, known bool) {
	if supervisorAliveHook.v() == 0 {
		return false, "", false
	}
	baseURL, err := supervisorAPIBaseURL()
	if err != nil {
		return false, "", false
	}
	client := api.NewClient(baseURL)
	cities, err := client.ListCities()
	if err != nil {
		return false, "", false
	}
	normalized, err := normalizeRegisteredCityPath(cityPath)
	if err != nil {
		return false, "", false
	}
	for _, city := range cities {
		path, pathErr := normalizeRegisteredCityPath(city.Path)
		if pathErr == nil && path == normalized {
			return city.Running, city.Status, true
		}
	}
	return false, "", false
}
