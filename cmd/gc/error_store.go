package main

import "github.com/gastownhall/gascity/internal/beads"

type unavailableStore struct {
	unavailableStoreCore
	unavailableStoreQueries
	unavailableStoreMetadata
	unavailableStoreDependencies
}

type unavailableStoreCore struct {
	err error
}

func (s unavailableStoreCore) Create(beads.Bead) (beads.Bead, error)             { return beads.Bead{}, s.err }
func (s unavailableStoreCore) Get(string) (beads.Bead, error)                    { return beads.Bead{}, s.err }
func (s unavailableStoreCore) Update(string, beads.UpdateOpts) error             { return s.err }
func (s unavailableStoreCore) Close(string) error                                { return s.err }
func (s unavailableStoreCore) CloseAll([]string, map[string]string) (int, error) { return 0, s.err }

type unavailableStoreQueries struct {
	err error
}

func (s unavailableStoreQueries) List(beads.ListQuery) ([]beads.Bead, error) {
	return nil, s.err
}

func (s unavailableStoreQueries) ListOpen(...string) ([]beads.Bead, error) {
	return nil, s.err
}

func (s unavailableStoreQueries) Ready() ([]beads.Bead, error) {
	return nil, s.err
}

func (s unavailableStoreQueries) Children(string, ...beads.QueryOpt) ([]beads.Bead, error) {
	return nil, s.err
}

func (s unavailableStoreQueries) ListByLabel(string, int, ...beads.QueryOpt) ([]beads.Bead, error) {
	return nil, s.err
}

func (s unavailableStoreQueries) ListByAssignee(string, string, int) ([]beads.Bead, error) {
	return nil, s.err
}

func (s unavailableStoreQueries) ListByMetadata(map[string]string, int, ...beads.QueryOpt) ([]beads.Bead, error) {
	return nil, s.err
}

func (s unavailableStoreQueries) Ping() error {
	return s.err
}

type unavailableStoreMetadata struct {
	err error
}

func (s unavailableStoreMetadata) SetMetadata(string, string, string) error {
	return s.err
}

func (s unavailableStoreMetadata) SetMetadataBatch(string, map[string]string) error {
	return s.err
}

func (s unavailableStoreMetadata) Delete(string) error {
	return s.err
}

type unavailableStoreDependencies struct {
	err error
}

func (s unavailableStoreDependencies) DepAdd(string, string, string) error {
	return s.err
}

func (s unavailableStoreDependencies) DepRemove(string, string) error {
	return s.err
}

func (s unavailableStoreDependencies) DepList(string, string) ([]beads.Dep, error) {
	return nil, s.err
}

func newUnavailableStore(err error) unavailableStore {
	return unavailableStore{
		unavailableStoreCore:         unavailableStoreCore{err: err},
		unavailableStoreQueries:      unavailableStoreQueries{err: err},
		unavailableStoreMetadata:     unavailableStoreMetadata{err: err},
		unavailableStoreDependencies: unavailableStoreDependencies{err: err},
	}
}

var _ beads.Store = unavailableStore{}
