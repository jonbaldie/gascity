package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/pidutil"
)

type managedDoltStopReport struct {
	HadPID bool
	PID    int
	Forced bool
}

func stopManagedDoltProcess(cityPath, port string) (managedDoltStopReport, error) {
	return stopManagedDoltProcessWithOptions(cityPath, port, true)
}

func stopManagedDoltProcessWithOptions(cityPath, port string, clearPublishedState bool) (managedDoltStopReport, error) {
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		return managedDoltStopReport{}, err
	}
	info, err := inspectManagedDoltProcess(cityPath, port)
	if err != nil {
		return managedDoltStopReport{}, err
	}
	report := managedDoltStopReport{}
	targetPID := managedDoltStopTarget(info, layout)
	if targetPID <= 0 {
		if err := clearManagedDoltAfterStop(cityPath, layout, port, clearPublishedState); err != nil {
			return report, err
		}
		return report, nil
	}
	report.HadPID = true
	report.PID = targetPID
	if err := stopManagedDoltPIDWithEscalation(targetPID, &report); err != nil {
		return report, err
	}
	if err := clearManagedDoltAfterStop(cityPath, layout, port, clearPublishedState); err != nil {
		return report, err
	}
	return report, nil
}

func managedDoltStopTarget(info managedDoltProcessInspection, layout managedDoltRuntimeLayout) int {
	if info.ManagedPID > 0 && info.ManagedOwned && managedDoltProcessControllable(info.ManagedPID, layout) {
		return info.ManagedPID
	}
	if info.PortHolderPID > 0 && info.PortHolderOwned && managedDoltProcessControllable(info.PortHolderPID, layout) {
		return info.PortHolderPID
	}
	return 0
}

func clearManagedDoltAfterStop(cityPath string, layout managedDoltRuntimeLayout, port string, clearPublishedState bool) error {
	if err := clearManagedDoltRuntime(layout, port); err != nil {
		return err
	}
	if clearPublishedState {
		return clearManagedDoltRuntimeStateIfOwned(cityPath)
	}
	return nil
}

func stopManagedDoltPIDWithEscalation(pid int, report *managedDoltStopReport) error {
	if managedStopPIDAlive(pid) {
		if err := signalManagedDoltPID(pid, syscall.SIGTERM, "SIGTERM"); err != nil {
			return err
		}
	}
	if !waitForManagedDoltPIDExit(pid, 5*time.Second) {
		report.Forced = true
		if err := signalManagedDoltPID(pid, syscall.SIGKILL, "SIGKILL"); err != nil {
			return err
		}
		time.Sleep(time.Second)
	}
	if managedStopPIDAlive(pid) {
		return fmt.Errorf("pid %d still alive after forced stop", pid)
	}
	return nil
}

func signalManagedDoltPID(pid int, signal syscall.Signal, name string) error {
	if err := syscall.Kill(pid, signal); err != nil && err != syscall.ESRCH {
		return fmt.Errorf("signal %d with %s: %w", pid, name, err)
	}
	return nil
}

func waitForManagedDoltPIDExit(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for managedStopPIDAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
	}
	return !managedStopPIDAlive(pid)
}

func clearManagedDoltRuntime(layout managedDoltRuntimeLayout, portText string) error {
	port := 0
	if state, err := readDoltRuntimeStateFile(layout.StateFile); err == nil {
		port = state.Port
	}
	if port == 0 {
		parsed, err := strconv.Atoi(strings.TrimSpace(portText))
		if err == nil {
			port = parsed
		}
	}
	if err := writeDoltRuntimeStateFile(layout.StateFile, doltRuntimeState{
		Running:   false,
		PID:       0,
		Port:      port,
		DataDir:   layout.DataDir,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}
	if err := os.Remove(layout.PIDFile); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func managedDoltStopFields(report managedDoltStopReport) []string {
	return []string{
		"had_pid\t" + strconv.FormatBool(report.HadPID),
		"pid\t" + strconv.Itoa(report.PID),
		"forced\t" + strconv.FormatBool(report.Forced),
	}
}

func managedDoltProcessControllable(pid int, layout managedDoltRuntimeLayout) bool {
	if pid <= 0 || !managedStopPIDAlive(pid) {
		return false
	}
	owned, _ := inspectManagedDoltOwnership(pid, layout)
	return owned
}

func managedStopPIDAlive(pid int) bool {
	return pidutil.Alive(pid)
}
