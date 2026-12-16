package main

// terraform_cli.go is the meroku terraform subcommand: version, install and
// upgrade. There is no command that runs an arbitrary Terraform command.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"madappgang.com/meroku/tfinstall"
)

// printTerraformUsage lists the meroku terraform subcommands.
func printTerraformUsage(out io.Writer) {
	fmt.Fprintln(out, "Usage:")
	fmt.Fprintln(out, "  meroku terraform version <env> [--json]")
	fmt.Fprintln(out, "                   The Terraform version <env> needs, why, and whether it is installed")
	fmt.Fprintln(out, "  meroku terraform install <env>")
	fmt.Fprintln(out, "                   Get that version now (download, verify, cache) if it is not there")
	fmt.Fprintln(out, "  meroku terraform upgrade <env> [version] [--yes]")
	fmt.Fprintln(out, "                   Raise <env>'s state to a newer Terraform (default: "+pinnedTerraformVersion+")")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Run from the project root. The YAML is <env>.yaml or project/<env>.yaml.")
}

// terraformCLIArgs is a parsed meroku terraform command line.
type terraformCLIArgs struct {
	Sub        string
	Positional []string
	JSON       bool
	Yes        bool
	Help       bool
	Unknown    []string
}

func parseTerraformCLIArgs(args []string) terraformCLIArgs {
	var a terraformCLIArgs
	for _, arg := range args {
		switch arg {
		case "--json", "-json":
			a.JSON = true
		case "--yes", "-yes", "-y":
			a.Yes = true
		case "-h", "--help", "-help":
			a.Help = true
		default:
			if strings.HasPrefix(arg, "-") {
				a.Unknown = append(a.Unknown, arg)
				continue
			}
			if a.Sub == "" {
				a.Sub = arg
				continue
			}
			a.Positional = append(a.Positional, arg)
		}
	}
	return a
}

// terraformCLIProjectRoot is the working directory, or the project root when
// the working directory is env/<env>.
func terraformCLIProjectRoot() string {
	return debugLogProjectRoot()
}

// handleTerraformCommand runs meroku terraform and returns the exit code.
func handleTerraformCommand(args []string) int {
	a := parseTerraformCLIArgs(args)
	if a.Sub == "" || a.Sub == "help" {
		if len(a.Unknown) > 0 {
			printTerraformUsage(os.Stdout)
			return 1
		}
		printTerraformUsage(os.Stdout)
		return 0
	}
	if a.Help {
		printTerraformUsage(os.Stdout)
		return 0
	}
	maxPositional := map[string]int{"version": 1, "install": 1, "upgrade": 2}
	limit, known := maxPositional[a.Sub]
	if !known || len(a.Positional) == 0 || len(a.Positional) > limit || len(a.Unknown) > 0 ||
		(a.JSON && a.Sub != "version") || (a.Yes && a.Sub != "upgrade") {
		printTerraformUsage(os.Stdout)
		return 1
	}

	beginTerraformOperation()
	ctx := context.Background()
	root := terraformCLIProjectRoot()
	name := a.Positional[0]

	switch a.Sub {
	case "version":
		var errOut io.Writer = os.Stdout
		if a.JSON {
			errOut = os.Stderr
		}
		if err := runTerraformVersion(ctx, root, name, a.JSON, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(errOut, "Error: %s\n", terraformCLIErrorText(err, name, ""))
			return 1
		}
		return 0
	case "install":
		if err := runTerraformInstall(ctx, root, name, os.Stdout); err != nil {
			fmt.Printf("Error: %s\n", terraformCLIErrorText(err, name, ""))
			return 1
		}
		return 0
	}

	target := ""
	if len(a.Positional) > 1 {
		target = a.Positional[1]
	}
	err := runTerraformUpgrade(ctx, terraformUpgradeOptions{Root: root, EnvName: name, Target: target, Yes: a.Yes, Out: os.Stdout})
	if err == nil {
		return 0
	}
	fmt.Printf("Error: %s\n", terraformCLIErrorText(err, name, target))
	var unconfirmed *terraformUpgradeUnconfirmedError
	if errors.As(err, &unconfirmed) {
		return terraformUpgradeExitUnconfirmed
	}
	return 1
}

// terraformCLIErrorText is the text after "Error: " for a meroku terraform
// failure.
func terraformCLIErrorText(err error, name, target string) string {
	switch {
	case errors.Is(err, errTerraformUpgradeNotConfirmed):
		return fmt.Sprintf("meroku terraform upgrade changes %s's state and was not confirmed. Without a terminal, pass --yes.", name)
	case errors.Is(err, errTerraformUpgradeTargetNotStable):
		if target == "" {
			target = strings.TrimSpace(strings.TrimPrefix(err.Error(), errTerraformUpgradeTargetNotStable.Error()+":"))
		}
		return fmt.Sprintf("meroku terraform upgrade takes a stable Terraform release, for example %s. %s has a pre-release or build part.", pinnedTerraformVersion, target)
	}
	return describeTerraformError(err)
}

// runTerraformInstall resolves name as every Terraform path does, floor
// included, and makes sure its binary is there.
func runTerraformInstall(ctx context.Context, root, name string, out io.Writer) error {
	e, err := terraformLoadEnvForCLI(root, name)
	if err != nil {
		return err
	}
	_, err = ensureTerraformForEnv(ctx, terraformEnvRef{ProjectRoot: root, EnvName: name, Env: e}, out)
	return err
}

// terraformVersionReport is the JSON object of meroku terraform version
// --json.
type terraformVersionReport struct {
	Env          string `json:"env"`
	Needed       string `json:"needed"`
	Reason       string `json:"reason"`
	StateVersion string `json:"state_version"`
	StateSerial  int64  `json:"state_serial"`
	StateURL     string `json:"state_url"`
	Pinned       string `json:"pinned"`
	Floor        string `json:"floor"`
	MeetsFloor   bool   `json:"meets_floor"`
	Installed    bool   `json:"installed"`
	Binary       string `json:"binary"`
	Source       string `json:"source"`
}

// terraformBinaryFinder is the part of the installer that looks in the cache
// and on PATH without downloading or creating anything.
type terraformBinaryFinder interface {
	Find(ctx context.Context, r tfinstall.Request) (tfinstall.Result, bool, error)
}

// runTerraformVersion reports the Terraform version name needs. It checks
// both backend documents and the workspace before it reads the state, never
// downloads, creates nothing (the cache directory included), and reports a
// state below the floor without refusing.
func runTerraformVersion(ctx context.Context, root, name string, asJSON bool, stdout, stderr io.Writer) error {
	info := stdout
	if asJSON {
		info = stderr
	}
	e, err := terraformLoadEnvForCLI(root, name)
	if err != nil {
		return err
	}
	backend, err := terraformBackendFor(e, os.Getenv("TF_WORKSPACE"))
	if err != nil {
		return withTerraformEnvName(err, name)
	}
	envDir := terraformEnvDirKey(root, name)
	if err := checkTerraformWorkspace(envDir); err != nil {
		return withTerraformEnvName(err, name)
	}
	if err := terraformAgreementBothDocuments(envDir, e, false); err != nil {
		return err
	}

	readCtx, cancel := context.WithTimeout(ctx, terraformStateReadTimeout)
	read, err := readTerraformStateVersion(readCtx, e)
	cancel()
	if err != nil {
		return withTerraformEnvName(err, name)
	}
	if read.URL == "" {
		read.URL = backend.URL()
	}
	need, err := terraformVersionNeeded(read, pinnedTerraformVersion)
	if err != nil {
		return withTerraformEnvName(err, name)
	}
	floor := terraformFloorFor(e, envDir)
	floorErr := checkTerraformFloor(need.Version, floor, name)

	report := terraformVersionReport{
		Env:          name,
		Needed:       need.Version,
		Reason:       string(need.Reason),
		StateVersion: read.Version,
		StateSerial:  read.Serial,
		StateURL:     read.URL,
		Pinned:       pinnedTerraformVersion,
		Floor:        floor,
		MeetsFloor:   floorErr == nil,
	}

	printTerraformKeyFileWarning(info)
	var found tfinstall.Result
	inst, err := terraformInstaller()
	if err != nil {
		return &terraformInstallError{EnvName: name, Need: need, StateURL: read.URL, Err: err}
	}
	if finder, ok := inst.(terraformBinaryFinder); ok {
		probeDir := root
		if fi, err := os.Stat(envDir); err == nil && fi.IsDir() {
			probeDir = envDir
		}
		res, hit, err := finder.Find(ctx, tfinstall.Request{
			Version:  need.Version,
			ProbeDir: probeDir,
			ProbeEnv: terraformChildEnvironment(childEnv(), e, backend.Workspace),
		})
		if err != nil {
			return &terraformInstallError{EnvName: name, Need: need, StateURL: read.URL, Err: err}
		}
		found = res
		if hit {
			report.Installed = true
			report.Binary = res.Binary.Path
			report.Source = string(res.Binary.Source)
		}
	}

	res := terraformResolution{EnvName: name, State: read, Need: need}
	fmt.Fprintln(info, terraformResolutionHeader(res))
	for _, rej := range found.Rejections {
		if line := terraformRejectionLine(name, need.Version, rej); line != "" {
			fmt.Fprintln(info, line)
		}
	}
	switch {
	case report.Installed && found.Binary.Source == tfinstall.SourceCache:
		fmt.Fprintf(info, "   using %s (meroku's cache)\n", found.Binary.Path)
		if rec := found.Record; rec != nil && rec.KeyFingerprint != "" && !terraformFingerprintEmbedded(rec.KeyFingerprint) {
			fmt.Fprintf(info, "⚠️  This Terraform was verified with the key %s from a key file, not with the built-in HashiCorp key.\n", rec.KeyFingerprint)
		}
	case report.Installed:
		fmt.Fprintf(info, "   using %s (found on PATH, same version)\n", found.Binary.Path)
	default:
		fmt.Fprintf(info, "   not installed yet; meroku downloads it on the next run, or now with: meroku terraform install %s\n", name)
	}
	if floorErr != nil {
		fmt.Fprintf(info, "⚠️  %s's configuration needs Terraform >= %s, so deploys, destroys, sync and install stop. To raise the state's version, run: meroku terraform upgrade %s\n", name, floor, name)
	}
	if need.Reason == terraformNeedState && !terraformVersionIsPlainRelease(need.Version) {
		fmt.Fprintf(info, "ℹ️  %s's state is stamped Terraform %s, which is not a plain release. meroku reads it with that version and will not write it. To move it to a release: meroku terraform upgrade %s\n",
			name, need.Version, name)
	}
	if !asJSON {
		fmt.Fprintf(info, "   pinned in this meroku: %s; floor for %s: %s\n", pinnedTerraformVersion, name, floor)
		return nil
	}
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(data))
	return err
}
