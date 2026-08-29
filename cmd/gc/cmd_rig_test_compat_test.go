package main

import (
	"github.com/gastownhall/gascity/internal/fsys"
)

func doRigAdd(fs fsys.FS, req rigAddRequest) int {
	return runRigAdd(fs, req)
}
