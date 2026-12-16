package main

// terraform_version.go holds the rules that decide which Terraform version an
// environment needs. Pure functions: no I/O apart from terraformFloorFor's
// read of one lock file.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/blang/semver/v4"
)

// pinnedTerraformVersion is the Terraform an environment with no state yet is
// created with, and the default target of the explicit upgrade.
const pinnedTerraformVersion = "1.17.3"

const (
	// terraformFloor is the required_version env/main.hbs renders for every
	// environment.
	terraformFloor = "1.10.0"
	// terraformFloorNeon is the required_version of an environment with Neon:
	// the Postgres credentials reach the providers through an ephemeral
	// variable.
	terraformFloorNeon = "1.14.0"
)

// terraformNeedReason says where the needed version came from.
type terraformNeedReason string

const (
	terraformNeedState      terraformNeedReason = "state"
	terraformNeedNoState    terraformNeedReason = "no-state"
	terraformNeedEmptyState terraformNeedReason = "empty-state"
)

// terraformNeed is the exact version an environment's Terraform must be.
type terraformNeed struct {
	Version string
	Reason  terraformNeedReason
}

var (
	errTerraformUpgradeTargetNotStable = errors.New("an upgrade target must be a stable Terraform release, with no pre-release part and no build metadata")
	errTerraformAlreadyAtVersion       = errors.New("the state is already at that Terraform version")
)

// terraformBelowFloorError is a version lower than what the environment's
// generated configuration requires.
type terraformBelowFloorError struct {
	EnvName string
	Version string
	Floor   string
}

func (e *terraformBelowFloorError) Error() string {
	return fmt.Sprintf("Terraform %s is below %s, the version %s's configuration needs. "+
		"meroku does not raise a state's Terraform version by itself; to raise it, run: meroku terraform upgrade %s",
		e.Version, e.Floor, e.EnvName, e.EnvName)
}

// terraformDowngradeError is an upgrade target lower than the state's version.
type terraformDowngradeError struct {
	EnvName      string
	StateVersion string
	Target       string
}

func (e *terraformDowngradeError) Error() string {
	return fmt.Sprintf("%s's state is at Terraform %s. meroku does not lower a state's version (%s is lower).",
		e.EnvName, e.StateVersion, e.Target)
}

// parseTerraformSemver parses a version after removing one leading "v".
func parseTerraformSemver(v string) (semver.Version, error) {
	return semver.Parse(strings.TrimPrefix(v, "v"))
}

// terraformVersionNeeded is the state's version when a state with content
// exists, else the pinned version.
func terraformVersionNeeded(read stateVersionRead, pinned string) (terraformNeed, error) {
	switch {
	case !read.Exists:
		return terraformNeed{Version: pinned, Reason: terraformNeedNoState}, nil
	case read.Empty:
		return terraformNeed{Version: pinned, Reason: terraformNeedEmptyState}, nil
	}
	if _, err := parseTerraformSemver(read.Version); err != nil {
		return terraformNeed{}, &terraformStateUnreadableError{
			Kind: stateUnreadableInvalid,
			URL:  read.URL,
			Err:  fmt.Errorf("terraform_version %q is not a version: %w", read.Version, err),
		}
	}
	return terraformNeed{Version: read.Version, Reason: terraformNeedState}, nil
}

// terraformVersionsEqual is version identity: major, minor, patch, pre-release
// and build metadata all equal. Input that does not parse equals nothing.
func terraformVersionsEqual(a, b string) bool {
	if _, err := parseTerraformSemver(a); err != nil {
		return false
	}
	if _, err := parseTerraformSemver(b); err != nil {
		return false
	}
	return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v")
}

// terraformVersionIsPlainRelease reports a version with neither a pre-release
// part nor build metadata.
func terraformVersionIsPlainRelease(v string) bool {
	sv, err := parseTerraformSemver(v)
	return err == nil && len(sv.Pre) == 0 && len(sv.Build) == 0
}

// checkTerraformFloor compares major, minor and patch only, as Terraform
// checks required_version against its core version.
func checkTerraformFloor(version, floor, envName string) error {
	v, err := parseTerraformSemver(version)
	if err != nil {
		return fmt.Errorf("%q is not a Terraform version: %w", version, err)
	}
	f, err := parseTerraformSemver(floor)
	if err != nil {
		return fmt.Errorf("%q is not a Terraform version: %w", floor, err)
	}
	core := func(s semver.Version) semver.Version {
		return semver.Version{Major: s.Major, Minor: s.Minor, Patch: s.Patch}
	}
	if core(v).LT(core(f)) {
		return &terraformBelowFloorError{EnvName: envName, Version: version, Floor: floor}
	}
	return nil
}

// checkTerraformUpgradeTarget decides whether state may be raised to target.
func checkTerraformUpgradeTarget(state, target, floor, envName string) error {
	t, err := parseTerraformSemver(target)
	if err != nil {
		return fmt.Errorf("%w: %q is not a version", errTerraformUpgradeTargetNotStable, target)
	}
	if len(t.Pre) > 0 || len(t.Build) > 0 {
		return fmt.Errorf("%w: %s", errTerraformUpgradeTargetNotStable, target)
	}
	if err := checkTerraformFloor(target, floor, envName); err != nil {
		return err
	}
	if state == "" {
		return nil
	}
	if strings.TrimPrefix(target, "v") == strings.TrimPrefix(state, "v") {
		return errTerraformAlreadyAtVersion
	}
	s, err := parseTerraformSemver(state)
	if err != nil {
		return fmt.Errorf("the state's terraform_version %q is not a version: %w", state, err)
	}
	// Compare is SemVer precedence: build metadata does not count.
	if t.Compare(s) < 0 {
		return &terraformDowngradeError{EnvName: envName, StateVersion: state, Target: target}
	}
	return nil
}

// terraformFloorFor is the floor of env: the Neon one when the YAML has
// neon: or the directory's lock file names a Neon or Postgres provider. It
// reads that one file and starts no process.
func terraformFloorFor(e Env, envDir string) string {
	if e.Neon != nil {
		return terraformFloorNeon
	}
	if envDir != "" {
		if data, err := os.ReadFile(filepath.Join(envDir, ".terraform.lock.hcl")); err == nil {
			lock := string(data)
			if strings.Contains(lock, "kislerdm/neon") || strings.Contains(lock, "cyrilgdn/postgresql") {
				return terraformFloorNeon
			}
		}
	}
	return terraformFloor
}

// terraformVerbWritesState reports whether a Terraform command can write the
// state. Anything not known to be read-only counts as a write.
func terraformVerbWritesState(args []string) bool {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		i++
	}
	if i == len(args) {
		return true
	}
	verb, rest := args[i], args[i+1:]
	switch verb {
	case "init":
		return terraformFlagSet(rest, "migrate-state") || terraformFlagSet(rest, "force-copy")
	case "plan", "show", "output", "validate", "version", "providers", "fmt", "get", "graph", "force-unlock":
		return false
	case "state":
		switch terraformSubcommand(rest) {
		case "list", "show", "pull":
			return false
		}
		return true
	case "workspace":
		switch terraformSubcommand(rest) {
		case "list", "show":
			return false
		case "select":
			return terraformFlagSet(rest, "or-create")
		}
		return true
	}
	return true
}

// terraformSubcommand is the first argument that is not a flag.
func terraformSubcommand(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// terraformFlagSet reports -name, --name or -name=<value other than false>.
func terraformFlagSet(args []string, name string) bool {
	for _, a := range args {
		flag := strings.TrimLeft(a, "-")
		if len(flag) == len(a) {
			continue
		}
		key, value, hasValue := strings.Cut(flag, "=")
		if key == name && (!hasValue || value != "false") {
			return true
		}
	}
	return false
}
