package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type managedDoltRecoverReport struct {
	DiagnosedReadOnly bool
	HadPID            bool
	Forced            bool
	Ready             bool
	PID               int
	Port              int
	Healthy           bool
}

func recoverManagedDoltProcess(cityPath, host, port, user, logLevel string, timeout time.Duration) (managedDoltRecoverReport, error) {
	var err error
	cityPath, host, port, user, logLevel, timeout, err = normalizeManagedDoltRecoveryInputs(cityPath, host, port, user, logLevel, timeout)
	if err != nil {
		return managedDoltRecoverReport{}, err
	}

	report := managedDoltRecoverReport{}
	lockFile, layout, err := openManagedDoltLifecycleLock(cityPath)
	if err != nil {
		return report, err
	}
	defer func() {
		if lockFile != nil {
			_ = lockFile.Close()
		}
	}()
	locked, observed, err := acquireManagedDoltRecoveryLock(cityPath, host, port, user, timeout, lockFile, layout, &report)
	if err != nil {
		return report, err
	}
	if observed {
		if err := publishManagedDoltRuntimeStateIfOwned(cityPath); err != nil {
			return report, fmt.Errorf("publish managed dolt runtime state: %w", err)
		}
		lockFile = nil
		return report, nil
	}
	if !locked {
		return report, fmt.Errorf("managed dolt lifecycle lock not acquired")
	}
	defer releaseManagedDoltLifecycleLock(lockFile)
	lockFile = nil
	return recoverManagedDoltProcessLocked(cityPath, host, port, user, logLevel, timeout, &report)
}

func normalizeManagedDoltRecoveryInputs(cityPath, host, port, user, logLevel string, timeout time.Duration) (string, string, string, string, string, time.Duration, error) {
	if strings.TrimSpace(cityPath) == "" {
		return "", "", "", "", "", 0, fmt.Errorf("missing city path")
	}
	if strings.TrimSpace(port) == "" {
		return "", "", "", "", "", 0, fmt.Errorf("missing port")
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
	return cityPath, host, port, user, logLevel, timeout, nil
}

func acquireManagedDoltRecoveryLock(cityPath, host, port, user string, timeout time.Duration, lockFile *os.File, layout managedDoltRuntimeLayout, report *managedDoltRecoverReport) (bool, bool, error) {
	locked, err := tryManagedDoltLifecycleLock(lockFile)
	if err != nil || locked {
		return locked, false, err
	}
	observed, acquired, err := waitForManagedDoltLifecycleOrReady(cityPath, host, port, user, timeout, lockFile, layout, report)
	if err != nil {
		return false, false, err
	}
	return acquired, observed, nil
}

func recoverManagedDoltProcessLocked(cityPath, host, port, user, logLevel string, timeout time.Duration, report *managedDoltRecoverReport) (managedDoltRecoverReport, error) {
	if parsedPort, parseErr := strconv.Atoi(strings.TrimSpace(port)); parseErr == nil {
		report.Port = parsedPort
	}

	reused, err := reuseExistingManagedDoltIfReady(cityPath, host, port, user, timeout, report)
	if err != nil {
		return *report, err
	}
	if reused {
		return *report, nil
	}

	diagnoseManagedDoltReadOnly(host, port, user, report)
	if err := restartManagedDoltForRecovery(cityPath, host, port, user, logLevel, timeout, report); err != nil {
		return *report, err
	}
	return finishManagedDoltRecovery(cityPath, host, user, report)
}

func reuseExistingManagedDoltIfReady(cityPath, host, port, user string, timeout time.Duration, report *managedDoltRecoverReport) (bool, error) {
	if !recoverManagedDoltObservedRebindPossible(cityPath, port) {
		return false, nil
	}
	ready := observeExistingManagedDoltForRecovery(cityPath, host, port, user, recoverManagedDoltExistingObserveTimeout(timeout), report)
	if !ready || !recoverManagedDoltShouldReuseExisting(report.Port, port) {
		return false, nil
	}
	report.Ready = true
	report.Healthy = true
	if err := publishManagedDoltRuntimeStateIfOwned(cityPath); err != nil {
		return true, fmt.Errorf("publish managed dolt runtime state: %w", err)
	}
	return true, nil
}

func diagnoseManagedDoltReadOnly(host, port, user string, report *managedDoltRecoverReport) {
	if err := managedDoltQueryProbe(host, port, user); err != nil {
		return
	}
	health, err := managedDoltHealthCheck(host, port, user, true)
	if err == nil && health.ReadOnly == "true" {
		report.DiagnosedReadOnly = true
	}
}

func restartManagedDoltForRecovery(cityPath, host, port, user, logLevel string, timeout time.Duration, report *managedDoltRecoverReport) error {
	stopReport, stopErr := stopManagedDoltProcessWithOptions(cityPath, port, false)
	report.HadPID = stopReport.HadPID
	report.Forced = stopReport.Forced
	if stopReport.PID > 0 {
		report.PID = stopReport.PID
	}
	// Match shell recover semantics: stop is best-effort before restart.
	_ = stopErr

	if err := managedDoltPreflightCleanupFn.v(cityPath); err != nil {
		return cleanupFailedManagedDoltRecovery(cityPath, report.PID, report.Port, err)
	}
	time.Sleep(time.Second)

	startReport, err := startManagedDoltProcessWithOptions(cityPath, host, port, user, logLevel, timeout, false)
	applyManagedDoltStartReport(report, startReport, port)
	if err != nil {
		return err
	}
	return nil
}

func applyManagedDoltStartReport(report *managedDoltRecoverReport, startReport managedDoltStartReport, requestedPort string) {
	report.Ready = startReport.Ready
	if startReport.PID > 0 {
		report.PID = startReport.PID
	}
	if startReport.Port > 0 {
		report.Port = startReport.Port
		return
	}
	if port, err := strconv.Atoi(strings.TrimSpace(requestedPort)); err == nil {
		report.Port = port
	}
}

func finishManagedDoltRecovery(cityPath, host, user string, report *managedDoltRecoverReport) (managedDoltRecoverReport, error) {
	health, err := managedDoltHealthCheck(host, strconv.Itoa(report.Port), user, true)
	if err != nil {
		return *report, cleanupFailedManagedDoltRecovery(cityPath, report.PID, report.Port, err)
	}
	if health.ReadOnly == "true" {
		report.Healthy = false
		return *report, cleanupFailedManagedDoltRecovery(cityPath, report.PID, report.Port, fmt.Errorf("dolt server on %s:%d is still read-only after recovery", managedDoltConnectHost(host), report.Port))
	}
	report.Healthy = health.QueryReady
	if !report.Healthy {
		return *report, cleanupFailedManagedDoltRecovery(cityPath, report.PID, report.Port, fmt.Errorf("dolt server on %s:%d is not query-ready after recovery", managedDoltConnectHost(host), report.Port))
	}
	if err := publishManagedDoltRuntimeStateIfOwned(cityPath); err != nil {
		return *report, cleanupFailedManagedDoltRecovery(cityPath, report.PID, report.Port, fmt.Errorf("publish managed dolt runtime state: %w", err))
	}
	return *report, nil
}

func cleanupFailedManagedDoltRecovery(cityPath string, pid, port int, cause error) error {
	if cause == nil {
		return nil
	}
	cleanupErrs := make([]error, 0, 3)
	if pid > 0 {
		if err := terminateManagedDoltPID(pid); err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("cleanup failed: %w", err))
		}
	}
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		cleanupErrs = append(cleanupErrs, err)
	} else {
		portText := ""
		if port > 0 {
			portText = strconv.Itoa(port)
		}
		if err := clearManagedDoltRuntime(layout, portText); err != nil {
			cleanupErrs = append(cleanupErrs, err)
		}
	}
	if err := clearManagedDoltRuntimeStateIfOwned(cityPath); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	if len(cleanupErrs) == 0 {
		return cause
	}
	joined := append([]error{cause}, cleanupErrs...)
	return errors.Join(joined...)
}

func managedDoltRecoverFields(report managedDoltRecoverReport) []string {
	return []string{
		"diagnosed_read_only\t" + strconv.FormatBool(report.DiagnosedReadOnly),
		"had_pid\t" + strconv.FormatBool(report.HadPID),
		"forced\t" + strconv.FormatBool(report.Forced),
		"ready\t" + strconv.FormatBool(report.Ready),
		"pid\t" + strconv.Itoa(report.PID),
		"port\t" + strconv.Itoa(report.Port),
		"healthy\t" + strconv.FormatBool(report.Healthy),
	}
}

func recoverManagedDoltExistingObserveTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 5 * time.Second
	}
	if timeout < 5*time.Second {
		return timeout
	}
	return 5 * time.Second
}

func recoverManagedDoltShouldReuseExisting(existingPort int, requestedPort string) bool {
	if existingPort <= 0 {
		return false
	}
	requestedPort = strings.TrimSpace(requestedPort)
	if requestedPort == "" {
		return true
	}
	return strconv.Itoa(existingPort) != requestedPort
}

func recoverManagedDoltObservedRebindPossible(cityPath, requestedPort string) bool {
	requestedPort = strings.TrimSpace(requestedPort)
	if requestedPort == "" {
		return true
	}
	for _, path := range []string{providerManagedDoltStatePath(cityPath), managedDoltStatePath(cityPath)} {
		state, err := readDoltRuntimeStateFile(path)
		if err != nil || !state.Running || state.PID <= 0 || state.Port <= 0 {
			continue
		}
		if strconv.Itoa(state.Port) != requestedPort {
			return true
		}
	}
	return false
}

func waitForManagedDoltLifecycleOrReady(cityPath, host, port, user string, timeout time.Duration, lockFile *os.File, _ managedDoltRuntimeLayout, report *managedDoltRecoverReport) (bool, bool, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		if report != nil {
			if ready := observeExistingManagedDoltForRecovery(cityPath, host, port, user, time.Second, report); ready {
				return true, false, nil
			}
		}
		locked, err := tryManagedDoltLifecycleLock(lockFile)
		if err != nil {
			return false, false, err
		}
		if locked {
			return false, true, nil
		}
		if time.Now().After(deadline) {
			return false, false, fmt.Errorf("timed out waiting for concurrent managed dolt lifecycle to finish")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func observeExistingManagedDoltForRecovery(cityPath, host, port, user string, timeout time.Duration, report *managedDoltRecoverReport) bool {
	existing, err := assessExistingManagedDolt(cityPath, host, port, user, timeout)
	if err != nil {
		return false
	}
	if report != nil {
		if existing.ManagedPID > 0 {
			report.HadPID = true
			report.PID = existing.ManagedPID
		}
		if existing.StatePort > 0 {
			report.Port = existing.StatePort
		}
	}
	if !existing.Reusable || existing.StatePort <= 0 {
		return false
	}
	if report != nil {
		report.Ready = true
		report.Healthy = true
	}
	return true
}
