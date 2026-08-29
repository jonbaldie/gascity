package main

import (
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func chooseManagedDoltPort(cityPath, stateFile string) (string, error) {
	cityPath = normalizePathForCompare(cityPath)
	if port := strings.TrimSpace(os.Getenv("GC_DOLT_PORT")); port != "" {
		return port, nil
	}

	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		return "", err
	}
	canonicalStateFile := layout.StateFile
	stateFile, layout = managedDoltStateFileForChoice(stateFile, layout)
	if port, found, err := chooseManagedDoltPortFromState(cityPath, stateFile, canonicalStateFile, layout); found || err != nil {
		return port, err
	}
	seed := deterministicManagedDoltPortSeed(cityPath)
	return strconv.Itoa(nextAvailableManagedDoltPort(seed)), nil
}

func managedDoltStateFileForChoice(stateFile string, layout managedDoltRuntimeLayout) (string, managedDoltRuntimeLayout) {
	if strings.TrimSpace(stateFile) == "" {
		return layout.StateFile, layout
	}
	layout.StateFile = stateFile
	return stateFile, layout
}

func chooseManagedDoltPortFromState(cityPath, stateFile, canonicalStateFile string, layout managedDoltRuntimeLayout) (string, bool, error) {
	state, err := readDoltRuntimeStateFile(stateFile)
	if err == nil {
		if validDoltRuntimeState(state, cityPath) {
			return strconv.Itoa(state.Port), true, nil
		}
		if port, found, repairErr := repairExistingManagedDoltPort(cityPath, stateFile, canonicalStateFile, layout, state); found || repairErr != nil {
			return port, true, repairErr
		}
		return repairManagedDoltPortFromHint(cityPath, stateFile, canonicalStateFile, layout, "repair provider runtime state from published hint")
	}
	if !os.IsNotExist(err) {
		return "", true, fmt.Errorf("read provider runtime state: %w", err)
	}
	return repairManagedDoltPortFromHint(cityPath, stateFile, canonicalStateFile, layout, "repair missing provider runtime state")
}

func repairExistingManagedDoltPort(cityPath, stateFile, canonicalStateFile string, layout managedDoltRuntimeLayout, state doltRuntimeState) (string, bool, error) {
	repaired, ok := repairedManagedDoltRuntimeState(cityPath, layout, state)
	if !ok {
		return "", false, nil
	}
	if repaired == state {
		return strconv.Itoa(repaired.Port), true, nil
	}
	if err := writeDoltRuntimeStateFile(stateFile, repaired); err != nil {
		return "", true, fmt.Errorf("repair provider runtime state: %w", err)
	}
	if samePath(stateFile, canonicalStateFile) {
		if err := publishManagedDoltRuntimeStateIfOwned(cityPath); err != nil {
			return "", true, fmt.Errorf("publish repaired managed dolt runtime state: %w", err)
		}
	}
	return strconv.Itoa(repaired.Port), true, nil
}

func repairManagedDoltPortFromHint(cityPath, stateFile, canonicalStateFile string, layout managedDoltRuntimeLayout, writeContext string) (string, bool, error) {
	hint, found, hintErr := readPublishedDoltRuntimeStateHint(cityPath)
	if hintErr != nil || !found {
		return "", false, nil
	}
	repaired, ok := repairedManagedDoltRuntimeState(cityPath, layout, hint)
	if !ok {
		return "", false, nil
	}
	if err := writeDoltRuntimeStateFile(stateFile, repaired); err != nil {
		return "", true, fmt.Errorf("%s: %w", writeContext, err)
	}
	if samePath(stateFile, canonicalStateFile) {
		if err := publishManagedDoltRuntimeStateIfOwned(cityPath); err != nil {
			return "", true, fmt.Errorf("publish repaired managed dolt runtime state: %w", err)
		}
	}
	return strconv.Itoa(repaired.Port), true, nil
}

func repairedManagedDoltRuntimeState(_ string, layout managedDoltRuntimeLayout, state doltRuntimeState) (doltRuntimeState, bool) {
	if !managedDoltRuntimeStateRepairable(layout, state) {
		return doltRuntimeState{}, false
	}
	port := strconv.Itoa(state.Port)
	holderPID, ok := managedDoltRepairHolderPID(layout, state, port)
	if !ok {
		return doltRuntimeState{}, false
	}
	return completeManagedDoltRuntimeRepair(layout, state, holderPID)
}

func managedDoltRuntimeStateRepairable(layout managedDoltRuntimeLayout, state doltRuntimeState) bool {
	return state.Port > 0 && (state.DataDir == "" || samePath(state.DataDir, layout.DataDir))
}

func managedDoltRepairHolderPID(layout managedDoltRuntimeLayout, state doltRuntimeState, port string) (int, bool) {
	holderPID := findPortHolderPID(port)
	if holderPID <= 0 {
		return 0, false
	}
	stateDir := strings.TrimSpace(state.DataDir)
	if stateDir == "" {
		stateDir = layout.DataDir
	}
	if !managedDoltProcessOwnedWithStateDir(holderPID, layout, stateDir) {
		return 0, false
	}
	if processHasDeletedDataInodes(holderPID, layout.DataDir) {
		return 0, false
	}
	managedPID, _ := findManagedDoltPID(layout, port)
	if managedPID <= 0 || managedPID != holderPID {
		return 0, false
	}
	if !managedDoltTCPReachable("127.0.0.1", port) {
		return 0, false
	}
	return holderPID, true
}

func completeManagedDoltRuntimeRepair(layout managedDoltRuntimeLayout, state doltRuntimeState, holderPID int) (doltRuntimeState, bool) {
	repaired := state
	repaired.Running = true
	repaired.PID = holderPID
	repaired.DataDir = layout.DataDir
	if strings.TrimSpace(repaired.StartedAt) == "" {
		repaired.StartedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return repaired, true
}

func deterministicManagedDoltPortSeed(cityPath string) int {
	cityPath = normalizePathForCompare(cityPath)
	if seed, err := cksumManagedDoltPortSeed(cityPath); err == nil {
		return seed
	}
	hasher := fnv.New32a()
	_, _ = hasher.Write([]byte(cityPath))
	return int(hasher.Sum32()%50000) + 10000
}

func cksumManagedDoltPortSeed(cityPath string) (int, error) {
	cmd := exec.Command("cksum")
	cmd.Stdin = strings.NewReader(cityPath)
	out, err := cmd.Output()
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0, fmt.Errorf("empty cksum output")
	}
	value, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, fmt.Errorf("parse cksum output %q: %w", fields[0], err)
	}
	return value%50000 + 10000, nil
}

func nextAvailableManagedDoltPort(seed int) int {
	port := seed
	for attempts := 0; attempts < 100; attempts++ {
		if port > 60000 {
			port = 10000
		}
		if managedDoltPortAvailable(port) {
			return port
		}
		port++
	}
	return seed
}

func managedDoltPortAvailable(port int) bool {
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	defer listener.Close() //nolint:errcheck // best-effort cleanup
	return true
}
