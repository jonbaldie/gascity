package main

import (
	"strconv"
	"strings"

	"github.com/spf13/pflag"
)

// Persistent CLI flag values live in pointer holders that are never
// reassigned. Cobra writes through pflag.Value methods, so the package
// variables stay immutable bindings.

type cliStringValue struct {
	s string
}

func (v *cliStringValue) String() string { return v.s }

func (v *cliStringValue) Set(s string) error {
	v.s = s
	return nil
}

func (v *cliStringValue) Type() string { return "string" }

type cliBoolValue struct {
	b bool
}

func (v *cliBoolValue) String() string { return strconv.FormatBool(v.b) }

func (v *cliBoolValue) Set(s string) error {
	parsed, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	v.b = parsed
	return nil
}

func (v *cliBoolValue) Type() string { return "bool" }

func (v *cliBoolValue) Get() bool { return v.b }

func (v *cliBoolValue) SetBool(b bool) { v.b = b }

type cliStringArrayValue struct {
	values []string
}

func (v *cliStringArrayValue) String() string { return strings.Join(v.values, ",") }

func (v *cliStringArrayValue) Set(s string) error {
	v.values = append(v.values, s)
	return nil
}

func (v *cliStringArrayValue) Type() string { return "stringArray" }

func (v *cliStringArrayValue) Append(s string) error { return v.Set(s) }

func (v *cliStringArrayValue) Replace(vals []string) error {
	v.values = append([]string(nil), vals...)
	return nil
}

func (v *cliStringArrayValue) GetSlice() []string { return v.values }

func (v *cliStringArrayValue) Slice() []string { return v.values }

func bindBoolFlag(fs *pflag.FlagSet, value *cliBoolValue, name, shorthand, usage string) {
	flag := fs.VarPF(value, name, shorthand, usage)
	flag.NoOptDefVal = "true"
	flag.DefValue = "false"
}

var (
	cityFlag         = &cliStringValue{}
	rigFlag          = &cliStringValue{}
	extraConfigFiles = &cliStringArrayValue{}
	strictMode       = &cliBoolValue{}
	noStrictMode     = &cliBoolValue{}
	dryRunMode       = &cliBoolValue{}
)
