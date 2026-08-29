package main

import (
	"io"

	"github.com/gastownhall/gascity/internal/fsys"
)

// doRigAdd keeps the existing test helper call shape while production code
// passes a typed request to runRigAdd.
func doRigAdd(fs fsys.FS, cityPath, rigPath string, includes []string, nameOverride, prefixOverride string, startSuspended, adopt bool, stdout, stderr io.Writer) int {
	return runRigAdd(fs, rigAddRequest{
		cityPath:       cityPath,
		rigPath:        rigPath,
		includes:       includes,
		nameOverride:   nameOverride,
		prefixOverride: prefixOverride,
		startSuspended: startSuspended,
		adopt:          adopt,
		stdout:         stdout,
		stderr:         stderr,
	})
}
