package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type managedDoltStartReport struct {
	Ready        bool
	PID          int
	Port         int
	AddressInUse bool
	Attempts     int
}

func startManagedDoltProcess(cityPath, host, port, user, logLevel string, timeout time.Duration) (managedDoltStartReport, error) {
	return startManagedDoltProcessWithOptions(cityPath, host, port, user, logLevel, timeout, true)
}

type managedDoltStartOptions struct {
	cityPath string
	host     string
	user     string
	logLevel string
	timeout  time.Duration
	publish  bool
	port     int
	layout   managedDoltRuntimeLayout
}

type managedDoltProcess struct {
	cmd       *exec.Cmd
	logOffset int64
}

type managedDoltAttemptResult struct {
	report   managedDoltStartReport
	nextPort int
	retry    bool
}

func newManagedDoltStartOptions(cityPath, host, port, user, logLevel string, timeout time.Duration, publish bool) (managedDoltStartOptions, error) {
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		return managedDoltStartOptions{}, err
	}
	portNum, err := strconv.Atoi(strings.TrimSpace(port))
	if err != nil || portNum <= 0 {
		return managedDoltStartOptions{}, fmt.Errorf("invalid port %q", port)
	}
	if strings.TrimSpace(host) == "" {
		host = "0.0.0.0"
	}
	if strings.TrimSpace(user) == "" {
		user = "root"
	}
	if strings.TrimSpace(logLevel) == "" {
		logLevel = "warning"
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return managedDoltStartOptions{
		cityPath: cityPath,
		host:     host,
		user:     user,
		logLevel: logLevel,
		timeout:  timeout,
		publish:  publish,
		port:     portNum,
		layout:   layout,
	}, nil
}

func startManagedDoltProcessWithOptions(cityPath, host, port, user, logLevel string, timeout time.Duration, publish bool) (managedDoltStartReport, error) {
	options, err := newManagedDoltStartOptions(cityPath, host, port, user, logLevel, timeout, publish)
	if err != nil {
		return managedDoltStartReport{}, err
	}

	report := managedDoltStartReport{}
	currentPort := options.port
	for attempt := 1; attempt <= 5; attempt++ {
		attemptResult, attemptErr := runManagedDoltAttempt(options, report, attempt, currentPort)
		report = attemptResult.report
		if attemptErr != nil {
			return report, attemptErr
		}
		if !attemptResult.retry {
			return report, nil
		}
		currentPort = attemptResult.nextPort
	}

	return report, fmt.Errorf("dolt server could not find a free port after repeated address-in-use failures (last port %d)", report.Port)
}

func launchManagedDoltProcess(options managedDoltStartOptions, currentPort int) (managedDoltProcess, error) {
	if err := managedDoltPreflightCleanupFn.v(options.cityPath); err != nil {
		return managedDoltProcess{}, err
	}
	if err := writeManagedDoltConfigFile(options.layout.ConfigFile, options.host, strconv.Itoa(currentPort), options.layout.DataDir, options.logLevel); err != nil {
		return managedDoltProcess{}, err
	}
	logOffset, err := managedDoltLogSize(options.layout.LogFile)
	if err != nil {
		return managedDoltProcess{}, err
	}
	cmd, err := startManagedDoltCommand(options)
	if err != nil {
		return managedDoltProcess{}, err
	}
	if err := persistManagedDoltProcessState(options, currentPort, cmd.Process.Pid); err != nil {
		return managedDoltProcess{}, err
	}
	return managedDoltProcess{cmd: cmd, logOffset: logOffset}, nil
}

func startManagedDoltCommand(options managedDoltStartOptions) (*exec.Cmd, error) {
	logFile, err := os.OpenFile(options.layout.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	cmd := exec.Command("dolt", "sql-server", "--config", options.layout.ConfigFile)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = doltServerEnv(os.Environ())
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start dolt sql-server: %w", err)
	}
	_ = logFile.Close()
	return cmd, nil
}

func persistManagedDoltProcessState(options managedDoltStartOptions, port, pid int) error {
	if err := os.MkdirAll(filepath.Dir(options.layout.PIDFile), 0o755); err != nil {
		_ = terminateManagedDoltPID(pid)
		return fmt.Errorf("create pid dir: %w", err)
	}
	if err := os.WriteFile(options.layout.PIDFile, []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		_ = terminateManagedDoltPID(pid)
		return fmt.Errorf("write pid file: %w", err)
	}
	if err := writeDoltRuntimeStateFile(options.layout.StateFile, doltRuntimeState{
		Running:   true,
		PID:       pid,
		Port:      port,
		DataDir:   options.layout.DataDir,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		_ = terminateManagedDoltPID(pid)
		_ = os.Remove(options.layout.PIDFile)
		return fmt.Errorf("write provider state: %w", err)
	}
	return nil
}

func runManagedDoltAttempt(options managedDoltStartOptions, previous managedDoltStartReport, attempt, currentPort int) (managedDoltAttemptResult, error) {
	report := previous
	report.Attempts = attempt
	report.AddressInUse = false
	process, err := launchManagedDoltProcess(options, currentPort)
	if err != nil {
		return managedDoltAttemptResult{report: report}, err
	}
	report.PID = process.cmd.Process.Pid
	report.Port = currentPort
	readyReport, readyErr := waitForManagedDoltReady(options.cityPath, options.host, strconv.Itoa(currentPort), options.user, report.PID, options.timeout, false)
	if readyErr == nil && readyReport.Ready {
		return finishManagedDoltReady(options, report)
	}
	if readyReport.PIDAlive {
		return failManagedDoltReadiness(options, report, currentPort)
	}
	return finishManagedDoltFailure(options, report, currentPort, process.logOffset, readyErr)
}

func finishManagedDoltReady(options managedDoltStartOptions, report managedDoltStartReport) (managedDoltAttemptResult, error) {
	report.Ready = true
	if options.publish {
		if err := publishManagedDoltRuntimeStateIfOwned(options.cityPath); err != nil {
			return managedDoltAttemptResult{report: report}, fmt.Errorf("publish managed dolt runtime state: %w", err)
		}
	}
	return managedDoltAttemptResult{report: report}, nil
}

func failManagedDoltReadiness(options managedDoltStartOptions, report managedDoltStartReport, currentPort int) (managedDoltAttemptResult, error) {
	cleanupManagedDoltAttempt(options.layout, report.PID, currentPort)
	return managedDoltAttemptResult{report: report}, fmt.Errorf("dolt server started (pid %d) but did not become query-ready within %s (check %s)", report.PID, options.timeout, options.layout.LogFile)
}

func finishManagedDoltFailure(options managedDoltStartOptions, report managedDoltStartReport, currentPort int, logOffset int64, readyErr error) (managedDoltAttemptResult, error) {
	cleanupManagedDoltAttempt(options.layout, 0, currentPort)
	startupOutput, readErr := managedDoltLogSuffix(options.layout.LogFile, logOffset)
	if readErr == nil && strings.Contains(strings.ToLower(startupOutput), "address already in use") {
		report.AddressInUse = true
		nextPort := nextAvailableManagedDoltPort(currentPort + 1)
		report.Port = nextPort
		return managedDoltAttemptResult{report: report, nextPort: nextPort, retry: true}, nil
	}
	if readyErr != nil {
		return managedDoltAttemptResult{report: report}, fmt.Errorf("dolt server exited during startup: %w", readyErr)
	}
	return managedDoltAttemptResult{report: report}, fmt.Errorf("dolt server exited during startup (check %s)", options.layout.LogFile)
}

func cleanupManagedDoltAttempt(layout managedDoltRuntimeLayout, pid, port int) {
	if pid > 0 {
		_ = terminateManagedDoltPID(pid)
	}
	_ = os.Remove(layout.PIDFile)
	_ = writeDoltRuntimeStateFile(layout.StateFile, doltRuntimeState{
		Running:   false,
		PID:       0,
		Port:      port,
		DataDir:   layout.DataDir,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	})
}

func managedDoltStartFields(report managedDoltStartReport) []string {
	return []string{
		"ready\t" + strconv.FormatBool(report.Ready),
		"pid\t" + strconv.Itoa(report.PID),
		"port\t" + strconv.Itoa(report.Port),
		"address_in_use\t" + strconv.FormatBool(report.AddressInUse),
		"attempts\t" + strconv.Itoa(report.Attempts),
	}
}

func managedDoltLogSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	return info.Size(), nil
}

func managedDoltLogSuffix(path string, offset int64) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	if offset >= int64(len(data)) {
		return "", nil
	}
	if offset < 0 {
		offset = 0
	}
	return string(data[offset:]), nil
}

func terminateManagedDoltPID(pid int) error {
	if pid <= 0 {
		return nil
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	_ = process.Signal(syscall.SIGTERM)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAlive(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = process.Signal(syscall.SIGKILL)
	time.Sleep(250 * time.Millisecond)
	return nil
}

// doltServerEnv augments the parent environment with overrides we need
// applied to every managed dolt sql-server we launch. Currently it
// disables Dolt's load-average auto-GC scheduler, which on multi-core
// hosts (>~16 CPUs) silently prevents auto-GC from ever running. See
// https://github.com/dolthub/dolt/issues/10944. Users who explicitly
// set DOLT_GC_SCHEDULER are respected.
func doltServerEnv(parent []string) []string {
	const key = "DOLT_GC_SCHEDULER"
	prefix := key + "="
	for _, kv := range parent {
		if strings.HasPrefix(kv, prefix) {
			return parent
		}
	}
	return append(append([]string(nil), parent...), prefix+"NONE")
}
