package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

func providerManagedDoltStatePath(cityPath string) string {
	return filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "dolt-provider-state.json")
}

func readDoltRuntimeStateFile(path string) (doltRuntimeState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return doltRuntimeState{}, err
	}
	var state doltRuntimeState
	if err := json.Unmarshal(data, &state); err != nil {
		return doltRuntimeState{}, err
	}
	return state, nil
}

func writeDoltRuntimeStateFile(path string, state doltRuntimeState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return fsys.WriteFileAtomic(fsys.OSFS{}, path, data, 0o644)
}

func removeDoltRuntimeStateFile(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func readPublishedDoltRuntimeStateHint(cityPath string) (doltRuntimeState, bool, error) {
	hint, err := readDoltRuntimeStateFile(managedDoltStatePath(cityPath))
	if err == nil {
		return hint, true, nil
	}
	if os.IsNotExist(err) {
		return doltRuntimeState{}, false, nil
	}
	return doltRuntimeState{}, false, fmt.Errorf("read published dolt runtime state hint: %w", err)
}

func managedDoltLifecycleOwned(cityPath string) (bool, error) {
	if cityUsesBdStoreContract(cityPath) {
		return managedDoltContractLifecycleOwned(cityPath)
	}

	return managedDoltConfiguredLifecycleOwned(cityPath)
}

func managedDoltContractLifecycleOwned(cityPath string) (bool, error) {
	_, _, ok, invalid := resolveConfiguredCityDoltTarget(cityPath)
	if invalid {
		return false, fmt.Errorf("invalid canonical city endpoint state")
	}
	return !ok, nil
}

func managedDoltConfiguredLifecycleOwned(cityPath string) (bool, error) {
	cfg, _, err := config.LoadWithIncludes(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("load city config for managed dolt ownership: %w", err)
	}
	if cfg == nil {
		return false, nil
	}
	resolveRigPaths(cityPath, cfg.Rigs)
	cityState, err := syncDesiredCityDoltConfigState(cityPath, cfg.Dolt, config.EffectiveHQPrefix(cfg))
	if err != nil {
		return false, err
	}
	if cityState.EndpointOrigin != contract.EndpointOriginManagedCity {
		return false, nil
	}
	return managedDoltConfiguredRigLifecycleOwned(cityPath, cfg, cityState)
}

func managedDoltConfiguredRigLifecycleOwned(cityPath string, cfg *config.City, cityState contract.ConfigState) (bool, error) {
	for _, rig := range cfg.Rigs {
		if !rigUsesManagedBdStoreContract(cityPath, rig) {
			continue
		}
		rigState, err := syncDesiredRigDoltConfigState(cityPath, rig, cityState)
		if err != nil {
			return false, err
		}
		if rigState.EndpointOrigin == contract.EndpointOriginInheritedCity {
			return true, nil
		}
	}
	return false, nil
}

func syncManagedDoltPortMirrors(cityPath string) error {
	cfg, prov, err := config.LoadWithIncludes(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		removeDoltPortFile(cityPath)
		return nil
	}
	emitLoadCityConfigWarnings(io.Discard, prov)
	return syncConfiguredDoltPortFiles(cityPath, cfg.Dolt, config.EffectiveHQPrefix(cfg), cfg.Rigs)
}

func publishManagedDoltRuntimeState(cityPath string) error {
	providerStatePath := providerManagedDoltStatePath(cityPath)
	state, err := loadOrRecoverManagedDoltRuntimeState(cityPath, providerStatePath)
	if err != nil {
		return err
	}

	if err := writeDoltRuntimeStateFile(managedDoltStatePath(cityPath), state); err != nil {
		return fmt.Errorf("write published dolt runtime state: %w", err)
	}
	if err := syncManagedDoltPortMirrors(cityPath); err != nil {
		return fmt.Errorf("sync managed dolt port mirrors: %w", err)
	}
	return nil
}

func loadOrRecoverManagedDoltRuntimeState(cityPath, providerStatePath string) (doltRuntimeState, error) {
	state, readErr := readDoltRuntimeStateFile(providerStatePath)
	if readErr != nil && !os.IsNotExist(readErr) {
		return doltRuntimeState{}, fmt.Errorf("read provider dolt runtime state: %w", readErr)
	}
	if readErr == nil && validDoltRuntimeState(state, cityPath) {
		return state, nil
	}
	return recoverManagedDoltRuntimeState(cityPath, providerStatePath, state, readErr)
}

func recoverManagedDoltRuntimeState(cityPath, providerStatePath string, state doltRuntimeState, readErr error) (doltRuntimeState, error) {
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		return doltRuntimeState{}, fmt.Errorf("resolve managed dolt runtime layout: %w", err)
	}
	repaired, ok := repairedManagedDoltRuntimeState(cityPath, layout, state)
	if ok {
		return persistRecoveredManagedDoltRuntimeState(providerStatePath, repaired)
	}
	return recoverManagedDoltRuntimeStateFromHint(cityPath, providerStatePath, layout, readErr)
}

func recoverManagedDoltRuntimeStateFromHint(cityPath, providerStatePath string, layout managedDoltRuntimeLayout, readErr error) (doltRuntimeState, error) {
	hint, found, err := readPublishedDoltRuntimeStateHint(cityPath)
	if err != nil {
		return doltRuntimeState{}, err
	}
	if !found {
		return doltRuntimeState{}, managedDoltRuntimeRecoveryFailure(readErr, hint, false)
	}
	repaired, ok := repairedManagedDoltRuntimeState(cityPath, layout, hint)
	if !ok {
		return doltRuntimeState{}, managedDoltRuntimeRecoveryFailure(readErr, hint, true)
	}
	return persistRecoveredManagedDoltRuntimeState(providerStatePath, repaired)
}

func managedDoltRuntimeRecoveryFailure(readErr error, hint doltRuntimeState, hintFound bool) error {
	if readErr == nil {
		return fmt.Errorf("invalid managed dolt runtime state")
	}
	if !hintFound {
		return fmt.Errorf("recover missing provider dolt runtime state: no published dolt runtime state hint")
	}
	return fmt.Errorf("recover missing provider dolt runtime state: no live managed dolt found for published port hint %d", hint.Port)
}

func persistRecoveredManagedDoltRuntimeState(providerStatePath string, state doltRuntimeState) (doltRuntimeState, error) {
	if err := writeDoltRuntimeStateFile(providerStatePath, state); err != nil {
		return doltRuntimeState{}, fmt.Errorf("repair provider dolt runtime state: %w", err)
	}
	return state, nil
}

func clearManagedDoltRuntimeState(cityPath string) error {
	if err := removeDoltRuntimeStateFile(managedDoltStatePath(cityPath)); err != nil {
		return fmt.Errorf("remove published dolt runtime state: %w", err)
	}
	if err := syncManagedDoltPortMirrors(cityPath); err != nil {
		return fmt.Errorf("sync managed dolt port mirrors: %w", err)
	}
	return nil
}

func publishManagedDoltRuntimeStateIfOwned(cityPath string) error {
	owned, err := managedDoltLifecycleOwned(cityPath)
	if err != nil {
		return err
	}
	if !owned {
		return nil
	}
	return publishManagedDoltRuntimeState(cityPath)
}

func clearManagedDoltRuntimeStateIfOwned(cityPath string) error {
	if cityUsesBdStoreContract(cityPath) {
		return clearManagedDoltRuntimeState(cityPath)
	}
	owned, err := managedDoltLifecycleOwned(cityPath)
	if err != nil {
		return err
	}
	if !owned {
		return nil
	}
	return clearManagedDoltRuntimeState(cityPath)
}
