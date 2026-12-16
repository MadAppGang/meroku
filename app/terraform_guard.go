package main

// terraform_guard.go is the version guard: directly before a Terraform child
// that can write the state is built, the state's version is read again, so a
// version raised elsewhere since this operation resolved is never stamped
// back.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"madappgang.com/meroku/tfinstall"
)

// terraformVersionChangedError is a state whose Terraform version is no
// longer the one this operation resolved, or a PATH binary that no longer
// reports it.
type terraformVersionChangedError struct {
	EnvName string
	Verb    string
	Before  string
	Now     string // "" when the state object is now absent or empty
	// PathBinary is the PATH terraform whose answer changed; "" when the
	// state changed.
	PathBinary string
	// Cause is why the PATH binary could not be asked again; nil when it
	// answered.
	Cause error
}

func (e *terraformVersionChangedError) Error() string {
	if e.PathBinary != "" {
		if e.Cause != nil {
			return fmt.Sprintf("%s reported Terraform %s when this run started and could not be asked again (%v). terraform %s was not started. Run the command again.",
				e.PathBinary, e.Before, e.Cause, e.Verb)
		}
		return fmt.Sprintf("%s reported Terraform %s when this run started and reports %s now. terraform %s was not started. Run the command again.",
			e.PathBinary, e.Before, e.Now, e.Verb)
	}
	if e.Now == "" {
		return fmt.Sprintf("%s's state object is now absent or empty; this run started with Terraform %s and a state at that version. It was changed from another machine.\n"+
			"terraform %s was not started and nothing was written. Run the command again.",
			e.EnvName, e.Before, e.Verb)
	}
	return fmt.Sprintf("%s's state is now at Terraform %s; this run started with %s. It was changed from another machine or by an upgrade.\n"+
		"terraform %s was not started and nothing was written. Run the command again; meroku will use Terraform %s.",
		e.EnvName, e.Now, e.Before, e.Verb, e.Now)
}

// terraformStateVersionNotPlainError is a state-writing command refused
// because the state's stored version has a pre-release part or build
// metadata: Terraform would stamp the plain version and change it unasked.
type terraformStateVersionNotPlainError struct {
	EnvName string
	Verb    string
	Version string
}

func (e *terraformStateVersionNotPlainError) Error() string {
	return fmt.Sprintf("%s's state is stamped Terraform %s, which is not a plain release. Terraform stamps a state with the plain version, so terraform %s would change the stored version without being asked. It was not started and nothing was written.\n"+
		"To move %s to a release, run: meroku terraform upgrade %s",
		e.EnvName, e.Version, e.Verb, e.EnvName, e.EnvName)
}

// terraformVerbName is the command as the texts name it: the verb, and for
// state and workspace its subcommand.
func terraformVerbName(args []string) string {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		i++
	}
	if i == len(args) {
		return "(no command)"
	}
	verb := args[i]
	if verb == "state" || verb == "workspace" {
		if sub := terraformSubcommand(args[i+1:]); sub != "" {
			return verb + " " + sub
		}
	}
	return verb
}

// terraformVerbOf is the first argument that is not a flag.
func terraformVerbOf(args []string) string {
	return terraformSubcommand(args)
}

// guardTerraformWrite checks a command against res before it is built. A
// command that cannot write the state passes with no read. A writing command
// passes only when the state still has the version res resolved (or still
// has no content, when res resolved none) and a PATH binary still reports
// it.
func guardTerraformWrite(ctx context.Context, res terraformResolution, args []string) error {
	if !terraformVerbWritesState(args) {
		return nil
	}
	verb := terraformVerbName(args)
	if res.Need.Reason == terraformNeedState && !terraformVersionIsPlainRelease(res.Need.Version) {
		return &terraformStateVersionNotPlainError{EnvName: res.EnvName, Verb: verb, Version: res.Need.Version}
	}
	if ws := terraformSelectedWorkspace(); res.Backend.Workspace != "" && ws != res.Backend.Workspace {
		return &terraformStateUnreadableError{
			Kind:         stateUnreadableWorkspace,
			EnvName:      res.EnvName,
			DirWorkspace: res.Backend.Workspace,
			Workspace:    ws,
		}
	}

	readCtx, cancel := context.WithTimeout(ctx, terraformStateReadTimeout)
	read, err := readTerraformStateVersion(readCtx, res.Env)
	cancel()
	if err != nil {
		var unreadable *terraformStateUnreadableError
		if !errors.As(err, &unreadable) {
			err = &terraformStateUnreadableError{
				Kind: stateUnreadableAccess, EnvName: res.EnvName, URL: res.Backend.URL(),
				Profile: res.Env.AWSProfile, Region: res.Env.Region, Err: err,
			}
		}
		return withTerraformEnvName(err, res.EnvName)
	}
	hasContent := read.Exists && !read.Empty
	switch {
	case hasContent && terraformVersionsEqual(read.Version, res.Need.Version):
	case !hasContent && res.Need.Reason != terraformNeedState:
	default:
		now := ""
		if hasContent {
			now = read.Version
		}
		return &terraformVersionChangedError{EnvName: res.EnvName, Verb: verb, Before: res.Need.Version, Now: now}
	}

	if res.Install.Binary.Source == tfinstall.SourcePath {
		inst, err := terraformInstaller()
		if err != nil {
			return &terraformVersionChangedError{EnvName: res.EnvName, Verb: verb, Before: res.Install.Binary.Version,
				PathBinary: res.Install.Binary.Path, Cause: err}
		}
		if err := inst.Reprobe(ctx, res.Install.Binary, res.probe); err != nil {
			changed := &terraformVersionChangedError{EnvName: res.EnvName, Verb: verb, Before: res.Install.Binary.Version,
				PathBinary: res.Install.Binary.Path}
			var verr *tfinstall.VerifyError
			if errors.As(err, &verr) && verr.Err == nil && verr.Detail != "" {
				changed.Now = verr.Detail
			} else {
				changed.Cause = err
				if errors.As(err, &verr) && verr.Err != nil {
					changed.Cause = verr.Err
				}
			}
			return changed
		}
	}
	return nil
}
