package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/aymerick/raymond"
	"github.com/charmbracelet/huh"
	"github.com/samber/lo"
	pricingpkg "madappgang.com/meroku/pricing"
)

func deployMenu() {
	var env string

	// Use already selected environment if available
	if selectedEnvironment != "" {
		env = selectedEnvironment
		fmt.Printf("Deploying environment: %s\n", env)
	} else {
		// Only prompt for environment selection if none is selected
		envs, err := findFilesWithExts([]string{".yaml", ".yml"})
		if err != nil {
			panic(err)
		}
		// Filter out DNS config file
		var filteredEnvs []string
		for _, env := range envs {
			if env != "dns.yaml" {
				filteredEnvs = append(filteredEnvs, env)
			}
		}
		options := lo.Map(filteredEnvs, func(s string, _ int) huh.Option[string] {
			return huh.NewOption(fmt.Sprintf("Deploy %s environment", s), s)
		})
		options = append(options, huh.NewOption("Back to main menu", "go:back"))

		huh.NewSelect[string]().
			Title("Select an environment to deploy").
			Options(
				options...,
			).
			Value(&env).
			Run()

		switch env {
		case "go:back":
			return
		case "":
			// The select was cancelled. Back to the main menu rather than
			// ending the whole session.
			fmt.Println("No environment selected")
			return
		}
	}

	// Configuration warnings are shown, and can stop the deploy, before
	// anything is generated, migrated or planned.
	deployWithGate(env, defaultDeployWarningGate(), func(env string) {
		deployInteractive(env, os.Stdin, offerClaudeHandoff)
	})
}

// runCommandToDeploy generates, checks and deploys env from the project root.
// A failure in one of meroku's own steps comes back as a *deployStepError
// naming the step; plan and apply failures come back as runTerraformApply
// returned them. The working directory is restored on every return.
func runCommandToDeploy(env string) error {
	wd, err := os.Getwd()
	if err != nil {
		return stepErr("setup", fmt.Errorf("getting the current working directory: %w", err))
	}
	defer os.Chdir(wd)
	endOperation, err := beginEnvOperation(wd, env)
	if err != nil {
		return stepErr("lock", err)
	}
	defer endOperation()
	// State reads are shared within this deploy only: the apply below can
	// change what state holds without changing the lock file.
	resetNeonStateCache()
	defer resetNeonStateCache()
	// One Terraform resolution per environment for this deploy: its init,
	// plan, show and apply run the same binary.
	beginTerraformOperation()

	if err := createFolderIfNotExists("env"); err != nil {
		return stepErr("setup", fmt.Errorf("creating the env directory: %w", err))
	}
	if err := createFolderIfNotExists(filepath.Join("env", env)); err != nil {
		return stepErr("setup", fmt.Errorf("creating env/%s: %w", env, err))
	}
	// One context for the whole of this deploy's AWS work, hoisted above the
	// pre-flight rather than created after it: the EC2 compute pool checks in
	// step 8 spend up to 45 seconds on sequential dry runs, and they belong to
	// the same cancellation as the DNS pre-flight and the state reconnect
	// below.
	ctx := context.Background()

	// What the account needs in place of the YAML's values, from the moment it
	// is known. The YAML gets it when the apply starts.
	var overrides renderOverrides
	generate := func() error { return applyTemplateWith(env, overrides) }

	// The render reads the events state with the YAML's profile. A session
	// that expired is refreshed by the pre-flight, so a render refused only
	// for an unreadable state is retried once after it.
	preflightDone := false
	if err := generate(); err != nil {
		if !errors.Is(err, errEventsStateUnreadable) {
			return stepErr("generate", err)
		}
		fmt.Printf("\n⚠️  %v\n\n   Running the AWS pre-flight, which refreshes an expired session, then generating again.\n", err)
		e, loadErr := loadEnv(env)
		if loadErr != nil {
			return stepErr("migration", fmt.Errorf("loading environment %s: %w", env, loadErr))
		}
		// main.tf is regenerated just below: a backend mismatch against the
		// main.tf that is about to be replaced does not stop the deploy, and
		// the pre-flight runs again after the render.
		if err := deployPreflight(ctx, e); err != nil {
			var mismatch *terraformBackendMismatchError
			if !errors.As(err, &mismatch) {
				return stepErr("preflight", err)
			}
		} else {
			preflightDone = true
		}
		if err := generate(); err != nil {
			return stepErr("generate", err)
		}
	}

	// The CI Lambda is built by terraform itself (modules/workloads/lambda.tf:
	// null_resource.build_ci_lambda -> .build/<env>/ci_lambda.zip, linux/arm64).
	// meroku used to build a second, linux/amd64 copy here that nothing ever
	// read; the build and its pre-flight checks are gone, and the Go toolchain
	// requirement is stated once, by the provisioner that actually needs it.

	e, err := loadEnv(env)
	if err != nil {
		return stepErr("migration", fmt.Errorf("loading environment %s: %w", env, err))
	}

	// Run comprehensive AWS pre-flight checks BEFORE changing directory
	// This validates credentials, checks/creates S3 bucket, and handles SSO refresh
	fmt.Printf("\n🚀 Starting deployment for environment: %s\n", env)
	if !preflightDone {
		if err := deployPreflight(ctx, e); err != nil {
			return stepErr("preflight", err)
		}
	}

	// Neon objects released earlier stay listed until they are deleted or
	// used again.
	printNeonKeptReport(wd, env)

	// A Neon run gets its login before any terraform command: the DNS zone
	// import and bootstrap below run terraform in this dir too.
	envDir := filepath.Join(wd, "env", env)
	var neonSess *neonSession
	neonClear := func() {}
	defer func() { neonClear() }()
	if isNeonRun(e, envDir) {
		sess, clear, err := beginNeonRunSession(ctx, e, interactiveTerminal())
		if err != nil {
			return stepErr("neon", err)
		}
		neonSess, neonClear = sess, clear
	}
	// Neon state found only after an init (a fresh checkout, or `neon:`
	// removed) gets its session there. The pre-flight could not see that
	// state, so it accepted the Terraform an env without Neon needs; the
	// Neon minimum is checked before anything else runs.
	neonSessionAfterInit := func() error {
		if neonSess != nil || !neonStateMayExist(envDir) {
			return nil
		}
		if err := checkNeonTerraform(ctx, e, os.Stdout); err != nil {
			return stepErr("neon", err)
		}
		sess, clear, err := beginNeonRunSession(ctx, e, interactiveTerminal())
		if err != nil {
			return stepErr("neon", err)
		}
		neonSess, neonClear = sess, clear
		return nil
	}

	// An account holds one GitHub OIDC provider, so a second project sharing the
	// account has to federate against the first project's rather than create its
	// own. Settled here, after the pre-flight has validated credentials and while
	// we are still at the project root, so the regeneration below finds
	// <env>.yaml and env/<env>/ where it expects them.
	//
	// The same pass asks the other GitHub OIDC question: whether another
	// project in this account already trusts these subjects, which would mean
	// one repository's workflow can assume both projects' roles.
	oidc := resolveGithubOIDCForEnv(ctx, env, &e)
	if oidc.Block {
		// A confirmed overlap that nobody accepted. Nothing has been applied.
		return stepErr("oidc", errors.New("deployment stopped: another project in this account trusts these GitHub subjects; "+
			"narrow workload.github_oidc_subjects so the two projects do not overlap, then run the deploy again"))
	}
	if oidc.Regenerate {
		// The generated terraform still has the YAML's value.
		overrides = oidc.overrides()
		if err := generate(); err != nil {
			return stepErr("generate", err)
		}
	}

	// Decide which deployment plan this environment needs before touching
	// terraform. An undelegated DNS zone otherwise parks the whole apply on ACM
	// validation, because module.workloads consumes certificate ARNs that come
	// from aws_acm_certificate_validation.
	needsZoneBootstrap := false

	// A lock left by a killed run fails every terraform step below.
	if err := clearStaleStateLock(ctx, e); err != nil {
		return stepErr("lock", err)
	}

	dnsResult, dnsErr := checkDNSPreflight(ctx, e)
	if dnsErr == nil && dnsResult.Plan == dnsPlanAdopt {
		// State must hold the zone the delegation is checked against, or the
		// apply creates a second zone and writes the records there.
		fmt.Printf("\n%s", describeDNSPreflight(dnsResult))
		if err := adoptDomainZone(e, dnsResult); err != nil {
			return stepErr("dns", fmt.Errorf("importing zone %s: %w", dnsResult.ZoneID, err))
		}
		dnsResult, dnsErr = checkDNSPreflight(ctx, e)
		if dnsErr == nil && dnsResult.Plan == dnsPlanAdopt {
			return stepErr("dns", fmt.Errorf("zone %s was imported but terraform state still does not hold it", dnsResult.ZoneID))
		}
	}
	if dnsErr != nil {
		// Fail open: an unreachable Route53 or resolver must not block a deploy
		// that would otherwise succeed. Say so rather than pretending it passed.
		fmt.Printf("\n⚠️  Could not verify DNS delegation: %v\n", dnsErr)
		fmt.Println("   Continuing anyway — if the domain is not delegated, certificate")
		fmt.Println("   validation will time out and the apply will fail.")
	} else {
		fmt.Printf("\n%s", describeDNSPreflight(dnsResult))

		switch dnsResult.Plan {
		case dnsPlanBlocked:
			// The zone exists but is not delegated. meroku can usually fix this
			// itself, so hand off to the DNS setup screen rather than stopping.
			outcome, err := runDNSSetupTUI(e, dnsResult)
			if err != nil {
				return stepErr("dns", fmt.Errorf("DNS setup: %w", err))
			}
			changed, err := applyDNSOutcome(env, &e, outcome)
			if err != nil {
				return stepErr("dns", err)
			}
			if changed {
				// The config changed, so the generated terraform is now stale.
				if err := generate(); err != nil {
					return stepErr("generate", err)
				}
			}

		case dnsPlanMissingZone:
			// describeDNSPreflight above has printed what is wrong.
			return stepErr("dns", errors.New("deployment stopped: DNS configuration problem (details above); "+
				"fix it, then run the deploy again"))

		case dnsPlanBootstrap:
			// Two-phase deploy. Phase 1 needs terraform, so it has to wait until
			// after the chdir and init below.
			needsZoneBootstrap = true
		}
	}

	if err := os.Chdir(filepath.Join("env", env)); err != nil {
		return stepErr("init", fmt.Errorf("changing into env/%s: %w", env, err))
	}
	if err := terraformInitIfNeeded(); err != nil {
		return err
	}
	if err := neonSessionAfterInit(); err != nil {
		return err
	}

	// Phase 1 of a two-phase deploy: create the hosted zone on its own, set up
	// delegation, and only then run the full apply. Splitting is what makes a
	// brand-new domain deployable at all — in one pass the certificate validation
	// waits on a delegation that cannot exist until the zone it is waiting for has
	// been created.
	if needsZoneBootstrap {
		outcome, err := runDNSBootstrapAndDelegate(ctx, e)
		if err != nil {
			return stepErr("dns", fmt.Errorf("DNS bootstrap: %w", err))
		}

		// Regeneration reads <env>.yaml and writes env/<env>/, both relative to
		// the project root — but we are inside env/<env> by now, so it has to be
		// done from there and the directory restored afterwards.
		if outcome.SkipDomain {
			if err := os.Chdir(wd); err != nil {
				return stepErr("dns", fmt.Errorf("returning to the project directory: %w", err))
			}
			if _, err := applyDNSOutcome(env, &e, outcome); err != nil {
				return stepErr("dns", err)
			}
			if err := generate(); err != nil {
				return stepErr("generate", err)
			}
			if err := os.Chdir(filepath.Join("env", env)); err != nil {
				return stepErr("init", fmt.Errorf("changing into env/%s: %w", env, err))
			}
			if err := terraformInitIfNeeded(); err != nil {
				return err
			}
			if err := neonSessionAfterInit(); err != nil {
				return err
			}
		} else if _, err := applyDNSOutcome(env, &e, outcome); err != nil {
			return stepErr("dns", err)
		}

		fmt.Println("\n🌐 Phase 2 of 2: deploying everything else")
	}

	// wd is the project root (captured before the chdir above) and e is the
	// loaded env, including any DNS outcome applied to it. The Claude Code
	// handoff on a failed plan or apply reads both from here, never from the
	// working directory or $AWS_PROFILE.
	target := handoffTarget{ProjectRoot: wd, EnvName: env, Env: e}

	// deployMain plans, shows and applies everything that is left. The provider
	// setting is written first, once a person has chosen to apply, and is
	// reported when the screen has closed.
	deployMain := func(opts applyRunOptions) error {
		recorded := ""
		if oidc.Regenerate {
			opts.BeforeApply = func() error {
				backup, err := recordGithubOIDCCreateProvider(wd, env, oidc.CreateProvider)
				if err != nil {
					return fmt.Errorf("could not write github_oidc_create_provider to %s.yaml, so nothing was applied: %w", env, err)
				}
				if backup != "" {
					recorded = fmt.Sprintf("✏️  Set github_oidc_create_provider: %t in %s.yaml (backup: %s)", oidc.CreateProvider, env, backup)
				}
				return nil
			}
		}
		p := &preparedEnv{Root: wd, Name: env, Dir: envDir, Env: e, out: os.Stdout}
		err := applyStage(ctx, p, stage{Name: stageMain, Targets: opts.Targets}, stageRunner{Terraform: func(context.Context, planOptions) error {
			return runTerraformApplyWithOptions(target, opts)
		}})
		if recorded != "" {
			fmt.Println(recorded)
		}
		return err
	}
	if neonSess == nil {
		return deployMain(applyRunOptions{})
	}

	// Neon: releases, step 1, credentials and deploy-time files, then step 2.
	res, err := prepareNeonForDeploy(ctx, target, newNeonAPI(neonSessionToken(neonSess)), terraformOutputRunner, neonSess, neonDeployOptions{
		Interactive: interactiveTerminal(),
	})
	defer res.Cleanup()
	if err != nil {
		if errors.Is(err, errNeonStopped) {
			return errDeployStopped
		}
		return stepErr("neon", err)
	}
	// A failed step 2 skips the Kept report: the next deploy prints it before
	// anything else runs.
	if err := deployMain(applyRunOptions{Targets: res.Step2Targets, Title: res.Step2Title}); err != nil {
		return err
	}
	printNeonKeptReport(wd, env)
	return nil
}

// envFileSearchPaths is where a config named <env> may live, in the order
// loadEnvWithMigration (app/migrations.go) searches. It is duplicated rather
// than shared because the loader takes a NAME and returns an Env, while
// everything below needs the PATH — to stat it, to name it in an error, and to
// hand it to loadEnvToMap, which reads a path directly.
//
// The order is the contract. `project/<env>.yaml` is the layout this repository
// itself uses and documents (project/dev.yaml, project/prod.yaml), and every
// caller that went through the loader — the TUI, the web UI, `meroku deploy`'s
// own loadEnv — has always found it. Only the generate path looked at the
// working-directory root alone, so a correctly laid-out project could be
// deployed but not generated, and the message it got named a file that was
// never supposed to be there.
func envFileSearchPaths(env string) []string {
	return []string{
		env + ".yaml",
		filepath.Join("project", env+".yaml"),
		filepath.Join("..", "..", "project", env+".yaml"),
		filepath.Join("..", env+".yaml"),
	}
}

// resolveEnvFilePath returns the first path in envFileSearchPaths that exists.
//
// The error lists every path tried, because "not found" about a file the user
// is looking straight at is the least useful thing this could say.
func resolveEnvFilePath(env string) (string, error) {
	paths := envFileSearchPaths(env)
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path, nil
		}
	}
	return "", fmt.Errorf("environment file '%s.yaml' not found — looked in: %s",
		env, strings.Join(paths, ", "))
}

// generateEnvironmentFiles writes env/<env>/ from <env>.yaml — the whole of what
// `meroku generate` does to disk, and nothing else.
//
// Extracted so the state-reconnect recovery path can restore a missing directory
// without calling handleGenerateCommand, which ends by running the reconnect and
// would therefore re-enter whatever called it. Recovery calls this; only the
// command calls the command.
//
// The inputs are checked here so the messages name the project-root layout;
// applyTemplate's own errors are returned as they are. Recovery has just told
// the user their infrastructure is intact, so it must learn when generation
// did not happen rather than report success.
func generateEnvironmentFiles(env string) error {
	registerCustomHelpers()

	if _, err := resolveEnvFilePath(env); err != nil {
		return err
	}
	templateFile := filepath.Join("infrastructure", "env", "main.hbs")
	if _, err := os.Stat(templateFile); err != nil {
		return fmt.Errorf("template '%s' not found — run this from the project root", templateFile)
	}

	if err := createFolderIfNotExists("env"); err != nil {
		return fmt.Errorf("creating env directory: %w", err)
	}
	if err := createFolderIfNotExists(filepath.Join("env", env)); err != nil {
		return fmt.Errorf("creating env/%s directory: %w", env, err)
	}

	return applyTemplate(env)
}

// handleGenerateCommand is `meroku generate <env>`. It is non-interactive: it
// returns the error for main to print and exit 1 on, and never prompts.
func handleGenerateCommand(args []string) error {
	beginTerraformOperation()
	// Register custom Handlebars helpers
	registerCustomHelpers()

	if len(args) == 0 {
		// Bad CLI usage: process-level, nothing for a handoff to fix.
		fmt.Println("Usage: meroku generate <environment>")
		fmt.Println("Example: meroku generate dev")
		fmt.Println("")
		fmt.Println("Generates Terraform configuration files from YAML templates.")
		os.Exit(1)
	}

	env := args[0]
	if err := validEnvName(env); err != nil {
		return err
	}
	fmt.Printf("Generating Terraform configuration for environment: %s\n", env)

	if err := generateEnvironmentFiles(env); err != nil {
		return err
	}

	fmt.Printf("✓ Generated: env/%s/main.tf\n", env)

	// A freshly generated env/<env> with no .terraform is the shape this guards
	// against: the directory is here, but nothing links it to the backend that
	// holds the deployment. Every terraform command after this point would fail
	// with "Backend initialization required", which reads like the infrastructure
	// is gone.
	//
	// Generate is otherwise a local operation, and it stays one for everyone whose
	// directory is already initialised — inspectStateConnection short-circuits on
	// env/<env>/.terraform and only reaches S3 when the directory is not connected
	// to a backend. When it does reach out it asks before doing anything, and any
	// AWS problem degrades to the old behaviour instead of failing the generate.
	//
	// The sync it may offer cannot loop back here: it calls
	// generateEnvironmentFiles, not this command. And by this point env/<env>/
	// exists anyway, so it has nothing to write.
	cfg, loadErr := loadEnv(env)
	if loadErr != nil {
		return nil
	}
	if err := reconnectStateIfNeeded(context.Background(), env, cfg, filepath.Join("env", env)); err != nil {
		// Generation itself succeeded and its output is valid, so this is reported
		// rather than fatal. The user is told exactly what to run by hand.
		fmt.Printf("⚠️  Could not finish syncing with the deployed state: %v\n", err)
	}
	return nil
}

// validateConfigBeforePreprocess runs the checks that refuse a raw env map
// before preprocessing, in the order generate has always run them. Generate
// and the warnings collector both call it, so a refusal added here is seen by
// both.
func validateConfigBeforePreprocess(env string, envMap map[string]interface{}) error {
	// Refuse to generate terraform that would deploy an authorizer trusting a
	// JWKS endpoint nobody chose. Failing here costs a second; the same mistake
	// found by terraform costs an apply.
	if err := validateAppSyncConfigMap(envMap); err != nil {
		return err
	}

	// An ALB with no certificate plans clean and fails from AWS part-way through
	// the apply, leaving a half-built stack. Cheaper to refuse here.
	if err := validateALBConfigMap(envMap); err != nil {
		return err
	}

	// Checked before anything below reads use_default_vpc: a non-boolean value
	// renders differently from how the Go checks read it.
	if err := validateUseDefaultVPCMap(envMap); err != nil {
		return err
	}

	// A NAT egress strategy on the default VPC generates a module call with an
	// empty subnet list: it plans clean and fails during the apply.
	if err := validateEgressStrategyMap(envMap); err != nil {
		return err
	}

	// A database can be placed in private subnets only where they exist.
	if err := validatePostgresPlacementMap(envMap); err != nil {
		return err
	}

	// The X-Ray indexing percentage is one rule per account and region; a
	// misspelt key, an out-of-range value, a non-boolean xray_spans or
	// transaction_search, or transaction_search: false beside xray_enabled is
	// refused rather than rendered.
	if err := validateXRayMap(envMap); err != nil {
		return err
	}

	// A log retention period CloudWatch Logs does not accept, or a value that
	// is not a whole number, would render as written and fail at plan.
	if err := validateLogRetentionMap(envMap); err != nil {
		return err
	}

	// A feature without a setting it needs, or a reference to something that
	// does not exist, renders Terraform that no plan or apply accepts.
	if err := validateDependentSettingsConfigMap(env, envMap); err != nil {
		return err
	}

	// A VPC range outside the rules (public, reserved, wrong size, host bits
	// set) is refused before anything is built from it. Existing deployed
	// environments opt out with allow_vpc_cidr_override: true.
	return validateVPCCIDRMap(env, envMap)
}

// applyTemplate renders env/<env>/main.tf from the env YAML. It returns every
// failure instead of exiting, so the interactive deploy can offer the Claude
// Code handoff and `meroku generate` can exit 1. A YAML that does not load or
// migrate is tagged as the "migration" step.
func applyTemplate(env string) error { return applyTemplateWith(env, renderOverrides{}) }

// applyTemplateWith is applyTemplate with values that replace the YAML's.
func applyTemplateWith(env string, overrides renderOverrides) error {
	return applyTemplateFrom(env, overrides, func() (string, map[string]interface{}, error) {
		// Resolved rather than assumed to be at the working-directory root: this
		// is the same order loadEnvWithMigration uses, so a project laid out as
		// project/<env>.yaml generates exactly where it already deploys.
		envFile, err := resolveEnvFilePath(env)
		if err != nil {
			return "", nil, err
		}
		envMap, err := loadEnvToMap(envFile)
		return envFile, envMap, err
	})
}

// applyTemplateFrom is applyTemplateWith for the YAML that load returns, with
// its path seen from the working directory.
func applyTemplateFrom(env string, overrides renderOverrides, load func() (envFile string, envMap map[string]interface{}, err error)) error {
	// Before anything is migrated or rendered: an infrastructure/ older than
	// this binary drops new settings silently. See checkInfrastructureVersion.
	if err := checkInfrastructureVersion(); err != nil {
		return err
	}

	// Before the YAML is migrated: without a template there is nothing to render.
	templateFile := envTemplateFile(".")
	if _, err := os.Stat(templateFile); err != nil {
		return fmt.Errorf("reading template %s: %w", templateFile, err)
	}

	envFile, envMap, err := load()
	if err != nil {
		return stepErr("migration", fmt.Errorf("%s: %w", strings.TrimSpace("loading environment "+envFile), err))
	}

	if err := validateConfigBeforePreprocess(env, envMap); err != nil {
		return invalidConfigurationError(envFile, err)
	}

	// The template pins the provider region from this config, so a shell that
	// disagrees is said now, before a stack's relocation is first seen as a
	// destroy in the plan. A VPC range shared with a sibling environment is
	// said too. Both are warnings: offline, no AWS call.
	in := defaultWarningInputs(env)
	in.EnvFile = envFile
	envLevel := envLevelWarnings(envMap, in)

	// Everything that happens to envMap between loading and rendering: the
	// disabled-item filter, the zero-config pool, and the compute refusals that
	// have to see the result of both.
	// The bus state and event markers main.tf was last generated with, the
	// same-project siblings a share entry can name, and what the Terraform
	// state holds of the events resources: normalizeEvents decides from state
	// where it can answer, so a generate that was never applied changes nothing.
	// The subscribers other accounts hold on a shared enhanced bus decide
	// whether this apply sweeps them.
	prepareEventInputs(envMap, env, envFile)
	prepareEventStateProbe(context.Background(), envMap, env)
	prepareEventForeignSubscribers(context.Background(), envMap)

	if err := preprocessEnvMap(envMap); err != nil {
		printGenerateNotices(os.Stdout, generateNotices(envMap))
		printConfigWarnings(os.Stdout, normalizeConfigWarnings(envLevel))
		err = invalidConfigurationError(envFile, err)
		if eventsReadsUnknown(envMap) {
			err = eventsStateUnreadableError{err: err}
		}
		return err
	}

	// Printed here, not in preprocessEnvMap, which render tests and the
	// warnings collector call.
	printGenerateNotices(os.Stdout, generateNotices(envMap))
	printConfigWarnings(os.Stdout, configWarnings(envMap, envLevel))

	for _, w := range customPreWarnings() {
		fmt.Printf("⚠️  %s\n", w)
	}
	result, err := renderEnv(".", env, envMap, overrides)
	if err != nil {
		return err
	}

	// Generate bridge file for custom terraform reference
	generateBridgeFile(env, envMap)

	mainTf := filepath.Join("env", env, "main.tf")

	// The error here was dropped. A full disk, a read-only checkout or a missing
	// env/<env>/ directory all produced the same cheerful success message and no
	// file, which then read as "terraform is broken" rather than "nothing was
	// written".
	if err := os.WriteFile(mainTf, []byte(result), 0o644); err != nil {
		return fmt.Errorf("could not write %s: %w", mainTf, err)
	}
	// Deploy-time Neon files describe the state of one run; a freshly
	// generated main.tf never inherits them.
	if err := removeNeonDeployFiles(filepath.Join("env", env)); err != nil {
		return fmt.Errorf("removing deploy-time Neon files in env/%s: %w", env, err)
	}
	return nil
}

// envTemplateFile is the template every environment's main.tf is rendered from.
func envTemplateFile(root string) string {
	return filepath.Join(root, "infrastructure", "env", "main.hbs")
}

// customPreWarnings returns what is wrong with the files of custom/pre, if the
// project has that module.
func customPreWarnings() []string {
	if !hasCustomModule("pre") {
		return nil
	}
	_, warnings := customPreDeclaresBackendPolicies()
	return warnings
}

// renderOverrides are values that a render uses in place of the YAML's.
type renderOverrides struct {
	GitHubOIDCCreateProvider *bool
}

// apply puts the overrides into envMap, without changing the maps in it.
func (o renderOverrides) apply(envMap map[string]interface{}) {
	if o.GitHubOIDCCreateProvider == nil {
		return
	}
	old, ok := envMap["workload"].(map[string]interface{})
	if !ok {
		return
	}
	workload := make(map[string]interface{}, len(old)+1)
	for key, value := range old {
		workload[key] = value
	}
	workload["github_oidc_create_provider"] = *o.GitHubOIDCCreateProvider
	envMap["workload"] = workload
}

// renderEnv returns the main.tf of env for a config map that passed
// validateConfigBeforePreprocess and preprocessEnvMap. The result is checked to
// be valid HCL. It prints nothing, writes nothing and leaves envMap alone.
//
// root must be the working directory: the custom terraform files that belong
// to a render are found from there.
func renderEnv(root, env string, envMap map[string]interface{}, o renderOverrides) (string, error) {
	if err := requireWorkingDirectory(root); err != nil {
		return "", err
	}
	registerCustomHelpers()

	templateFile := envTemplateFile(root)
	templateContent, err := os.ReadFile(templateFile)
	if err != nil {
		return "", fmt.Errorf("reading template %s: %w", templateFile, err)
	}

	// Custom files share main.tf's root namespace; refuse one that redeclares a
	// name the template uses before rendering anything.
	if err := validateCustomTerraformRootNamesFor(env, envMap[awsccRenderKey] == true); err != nil {
		return "", err
	}

	data := make(map[string]interface{}, len(envMap)+5)
	for key, value := range envMap {
		data[key] = value
	}
	o.apply(data)
	data["modules"] = "../../infrastructure/modules"
	data["custom_modules"] = "../../custom"

	// Check for custom pre/post modules and set flags
	data["has_custom_pre"] = hasCustomModule("pre")
	data[customPreBackendPoliciesKey] = false
	if data["has_custom_pre"] == true {
		data[customPreBackendPoliciesKey], _ = customPreDeclaresBackendPolicies()
	}
	data["has_custom_post"] = hasCustomModule("post")

	tmpl, err := parseEnvTemplate(string(templateContent))
	if err != nil {
		return "", fmt.Errorf("parsing template %s: %w", templateFile, err)
	}
	// Execute the template with the environment data
	result, err := tmpl.Exec(data)
	if err != nil {
		return "", fmt.Errorf("executing template %s: %v", templateFile, describeArrayHelperError(err, string(templateContent), data))
	}

	// Append custom terraform files
	if customTf := getCustomTerraformContent(env); customTf != "" {
		result = result + "\n" + customTf
	}

	// Checked before anything is written, so a bad render cannot replace a
	// working main.tf with one that no longer parses. The custom terraform
	// appended above is part of what gets checked, which is deliberate: it lands
	// in this file and breaks it in exactly the same way.
	if err := validateGeneratedHCL(filepath.Join("env", env, "main.tf"), result); err != nil {
		return "", err
	}
	return result, nil
}

// parsedEnvTemplate is the last template that was parsed, with its text. To
// parse main.hbs takes much longer than to render it, and a server renders it
// for every change of a setting.
var parsedEnvTemplate atomic.Pointer[struct {
	source string
	tmpl   *raymond.Template
}]

func parseEnvTemplate(source string) (*raymond.Template, error) {
	if last := parsedEnvTemplate.Load(); last != nil && last.source == source {
		return last.tmpl, nil
	}
	tmpl, err := raymond.Parse(source)
	if err != nil {
		return nil, err
	}
	parsedEnvTemplate.Store(&struct {
		source string
		tmpl   *raymond.Template
	}{source, tmpl})
	return tmpl, nil
}

func requireWorkingDirectory(root string) error {
	want, err := os.Stat(root)
	if err != nil {
		return err
	}
	got, err := os.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(want, got) {
		return fmt.Errorf("the render must run in the project directory %s", root)
	}
	return nil
}

// preprocessEnvMap runs everything applyTemplate does to envMap between
// loading and rendering, in order: applyNeonPreprocess (Neon snapshot,
// validation and neon_render), collectDisabledWorkloadNames,
// filterDisabledItems x3, then
// synthesizeDefaultComputePool, assignSESPrimaryDomain, resolveSESZones,
// normalizeHealthCheckCommands, assignGitHubRunnersOwner, then
// validateLegacyBackendPolicyKeysConfigMap, validateWorkloadPolicyConfigMap,
// moveServicePoliciesOut, validateSESDNSConfigMap,
// validateNetworkAccessConfigMap, validateBackendHealthConfigMap,
// validateReservedEnvNamesConfigMap, validateGitHubRunnersConfigMap,
// prepareAmplifyRewriteRules, validateWorkloadNamesConfigMap, normalizeEvents,
// validateKMSKeysConfigMap, moveServiceKMSKeysOut,
// validateWorkloadReservedEnvConfigMap, validateDataBucketConfigMap,
// validateVaultsConfigMap, moveServiceVaultsOut, validateValkeyConfigMap and
// validateComputeConfigMap. Path and custom-module flags stay with each caller,
// because they differ.
//
// resolveSESZones runs after assignSESPrimaryDomain because it reads the
// ses_primary_domain that step stores for the legacy single-domain form.
//
// It exists because the render tests used to hand-replicate this block
// (autodeploy_template_test.go). The moment applyTemplate gained a step, every
// one of those tests exercised a pipeline that no longer existed — silently,
// because a copied comment claiming "applyTemplate does these before rendering"
// cannot go stale in a way the compiler notices. One function can.
//
// The order is the contract, not an accident. Filtering first means a disabled
// service's dangling compute_pool is never refused. Synthesis before validation
// means the FR-58 zero-config case — runtime: ec2 and nothing else — is the one
// case the validator never sees as broken. DEV-9.
func preprocessEnvMap(envMap map[string]interface{}) error {
	// Before filterDisabledItems: a disabled service keeps its Neon role and
	// SSM parameter. Sets neon_render and strips the service neon keys.
	if err := applyNeonPreprocess(envMap); err != nil {
		return err
	}
	// Before the filter, which removes what it records.
	collectDisabledWorkloadNames(envMap)

	filterDisabledItems(envMap, "services")
	filterDisabledItems(envMap, "scheduled_tasks")
	filterDisabledItems(envMap, "event_processor_tasks")

	synthesizeDefaultComputePool(envMap)
	assignSESPrimaryDomain(envMap)
	resolveSESZones(envMap)
	normalizeHealthCheckCommands(envMap)
	assignGitHubRunnersOwner(envMap)

	// Validate every policy block first, then take the services' statements
	// out of the service maps; the order is required, the validator reads them
	// where the user wrote them.
	if err := validateLegacyBackendPolicyKeysConfigMap(envMap); err != nil {
		return err
	}
	if err := validateWorkloadPolicyConfigMap(envMap); err != nil {
		return err
	}
	moveServicePoliciesOut(envMap)

	if err := validateSESDNSConfigMap(envMap); err != nil {
		return err
	}
	if err := validateNetworkAccessConfigMap(envMap); err != nil {
		return err
	}
	if err := validateALBSettingsConfigMap(envMap); err != nil {
		return err
	}
	if err := validateDeployFunctionConfigMap(envMap); err != nil {
		return err
	}
	if err := validateBackendHealthConfigMap(envMap); err != nil {
		return err
	}
	if err := validateReservedEnvNamesConfigMap(envMap); err != nil {
		return err
	}
	if err := validateGitHubRunnersConfigMap(envMap); err != nil {
		return err
	}
	if err := validateScheduledTaskDLQConfigMap(envMap); err != nil {
		return err
	}
	// Names first: the validators after it resolve references against them.
	if err := validateWorkloadNamesConfigMap(envMap); err != nil {
		return err
	}
	if err := prepareAmplifyRewriteRules(envMap); err != nil {
		return err
	}
	// Before the reserved-env check, which reads the consumers it records.
	if err := normalizeEvents(envMap); err != nil {
		return err
	}
	// Before the reserved-env check and the vaults, which read the variables
	// the connections give each workload.
	if err := validateKMSKeysConfigMap(envMap); err != nil {
		return err
	}
	moveServiceKMSKeysOut(envMap)
	if err := validateWorkloadReservedEnvConfigMap(envMap); err != nil {
		return err
	}
	if err := validateDataBucketConfigMap(envMap); err != nil {
		return err
	}
	// Validate the connections where the user wrote them, then take them out
	// of the service maps.
	if err := validateVaultsConfigMap(envMap); err != nil {
		return err
	}
	moveServiceVaultsOut(envMap)
	if err := validateValkeyConfigMap(envMap); err != nil {
		return err
	}
	return validateComputeConfigMap(envMap)
}

// synthesizeDefaultComputePool makes `runtime: ec2` a working one-line change
// (FR-58).
//
// The injection and the reference to it are ONE operation. A pool that nothing
// points at is not a convenience, it is a broken plan:
//
//	$ task infra-plan env=dev
//	Error: Invalid index
//	  aws_ecs_capacity_provider.pool[""]
//
// It writes to the in-memory map only, never to the user's YAML: generation is
// not a mutating command, and making it one to save a print would be a much
// larger promise than this feature needs. The cost — the synthesized pool never
// appears in `git diff` — is paid for by the notice below, which states every
// value it chose and which applyTemplate prints.
//
// The synthesized pool is deliberately NOT what the recommender would suggest.
// capacity_type is on_demand rather than spot_with_base and network_mode is
// bridge rather than awsvpc: a pool nobody asked for is not the place to opt
// someone into spot interruption, and certainly not into a network mode with no
// egress (DEV-13, D-6).
func synthesizeDefaultComputePool(envMap map[string]interface{}) {
	// 1. Which units run on EC2, and which of them name no pool.
	type ec2Unit struct {
		node interface{}
		key  string // the field holding the pool name on that node
	}
	var units []ec2Unit

	if workloadRaw, exists := envMap["workload"]; exists {
		if workload, ok := computeNodeMap(workloadRaw); ok {
			if computeStringField(workload, "backend_runtime") == computeRuntimeEC2 {
				units = append(units, ec2Unit{node: workloadRaw, key: "backend_compute_pool"})
			}
		}
	}
	if servicesRaw, exists := envMap["services"]; exists {
		if list, ok := servicesRaw.([]interface{}); ok {
			for _, item := range list {
				svc, ok := computeNodeMap(item)
				if !ok {
					continue
				}
				if computeStringField(svc, "runtime") == computeRuntimeEC2 {
					units = append(units, ec2Unit{node: item, key: "compute_pool"})
				}
			}
		}
	}

	// 2. No EC2 anywhere — every environment that exists today. Change nothing.
	if len(units) == 0 {
		return
	}

	// 3. The user has pools. Theirs win, and a unit with an empty compute_pool
	//    is validateComputeConfigMap's rule 9 rather than a guess about which
	//    of their pools they meant.
	if len(computePoolViews(envMap)) > 0 {
		return
	}

	// 4. Inject the pool AND rewrite the references to it, together. A unit
	//    that already names a pool is never rewritten: with no pools defined it
	//    can only be naming one that does not exist, which rule 1 refuses two
	//    steps later with a better message than any guess here would be.
	instanceTypes := pricingpkg.FallbackDefaultPoolInstanceTypes()
	types := make([]interface{}, 0, len(instanceTypes))
	for _, t := range instanceTypes {
		types = append(types, t)
	}

	pool := map[string]interface{}{
		"name":            "default",
		"enabled":         true,
		"instance_types":  types,
		"capacity_type":   "on_demand",
		"min_size":        1,
		"max_size":        6,
		"target_capacity": 100,
		"network_mode":    computeNetworkBridge,
		"ami_family":      computeAMIFamilyAL2023,
		"root_volume_gb":  30,
	}

	compute := map[string]interface{}{}
	if existing, ok := yamlSubMap(envMap, "compute"); ok {
		for k, v := range existing {
			compute[k] = v
		}
	}
	compute["pools"] = []interface{}{pool}
	envMap["compute"] = compute

	rewritten := 0
	for _, u := range units {
		node, ok := computeNodeMap(u.node)
		if !ok {
			continue
		}
		if computeStringField(node, u.key) != "" {
			continue
		}
		if computeSetString(u.node, u.key, "default") {
			rewritten++
		}
	}

	// 5. Say what was done, with the numbers, in the migration runner's tone.
	//    This notice is the only place the synthesized pool is visible, so it
	//    is recorded even when nothing was rewritten.
	var notice strings.Builder
	fmt.Fprintf(&notice, "  → No compute pool defined; synthesizing pool \"default\" for %d EC2 workload(s)\n", len(units))
	fmt.Fprintf(&notice, "      instance_types:  %s\n", strings.Join(instanceTypes, ", "))
	fmt.Fprintf(&notice, "      capacity_type:   on_demand\n")
	fmt.Fprintf(&notice, "      network_mode:    %s\n", computeNetworkBridge)
	fmt.Fprintf(&notice, "      size:            min 1, max 6, target capacity 100\n")
	if rewritten < len(units) {
		fmt.Fprintf(&notice, "      note:            %d workload(s) already name a pool and were left alone\n", len(units)-rewritten)
	}
	addGenerateNotice(envMap, notice.String())
}

// computeSetString writes a string into a YAML node IN PLACE, whichever of the
// two map shapes it is — so a caller that never ran convertToJSONCompatible
// keeps its map[interface{}]interface{} nodes and the template still sees the
// value.
func computeSetString(raw interface{}, key, value string) bool {
	switch m := raw.(type) {
	case map[string]interface{}:
		m[key] = value
		return true
	case map[interface{}]interface{}:
		m[key] = value
		return true
	default:
		return false
	}
}

// filterDisabledItems removes items with enabled=false from the given key in env map
// so they are not rendered into the Terraform output.
// Items with enabled=true or no enabled field are kept.
func filterDisabledItems(envMap map[string]interface{}, key string) {
	itemsRaw, ok := envMap[key]
	if !ok || itemsRaw == nil {
		return
	}

	items, ok := itemsRaw.([]interface{})
	if !ok {
		return
	}

	filtered := make([]interface{}, 0, len(items))
	for _, item := range items {
		// Either map type: yaml.v2 decodes a list item as
		// map[interface{}]interface{}, and a switched-off workload must be left
		// out whichever loader produced it.
		itemMap, ok := computeNodeMap(item)
		if !ok {
			filtered = append(filtered, item)
			continue
		}

		enabled, hasEnabled := itemMap["enabled"]
		if !hasEnabled || enabled == true {
			filtered = append(filtered, item)
		}
	}

	envMap[key] = filtered
}

// hasCustomModule checks if a custom pre or post module exists
func hasCustomModule(moduleType string) bool {
	mainTfPath := filepath.Join("custom", moduleType, "main.tf")
	_, err := os.Stat(mainTfPath)
	return err == nil
}

// getCustomTerraformContent reads and concatenates custom .tf files
func getCustomTerraformContent(env string) string {
	var content strings.Builder

	// Collect files from _shared and environment-specific directories
	dirs := []string{
		filepath.Join("custom", "terraform", "_shared"),
		filepath.Join("custom", "terraform", env),
	}

	filesFound := false
	for _, dir := range dirs {
		files, err := filepath.Glob(filepath.Join(dir, "*.tf"))
		if err != nil {
			continue
		}

		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				fmt.Printf("⚠️  Warning: Could not read custom terraform file %s: %v\n", file, err)
				continue
			}

			if !filesFound {
				content.WriteString("\n# ============================================================================\n")
				content.WriteString("# CUSTOM TERRAFORM (from custom/terraform/)\n")
				content.WriteString("# ============================================================================\n\n")
				filesFound = true
			}

			relPath, _ := filepath.Rel(".", file)
			content.WriteString(fmt.Sprintf("# Source: %s\n", relPath))
			content.Write(data)
			content.WriteString("\n\n")
		}
	}

	if filesFound {
		fmt.Printf("✓ Included custom terraform files\n")
	}

	return content.String()
}

// generateBridgeFile creates a _bridge.tf file exposing all module outputs for custom terraform
func generateBridgeFile(env string, envMap map[string]interface{}) {
	project, _ := envMap["project"].(string)
	region, _ := envMap["region"].(string)
	accountID, _ := envMap["account_id"].(string)

	// Check which modules are enabled
	postgresEnabled := false
	if pg, ok := envMap["postgres"].(map[string]interface{}); ok {
		if enabled, ok := pg["enabled"].(bool); ok {
			postgresEnabled = enabled
		}
	}

	domainEnabled := false
	if domain, ok := envMap["domain"].(map[string]interface{}); ok {
		if enabled, ok := domain["enabled"].(bool); ok {
			domainEnabled = enabled
		}
	}

	// Absent or null means a custom VPC, as in the template's {{#if use_default_vpc}}.
	useDefaultVPC, _ := envMap["use_default_vpc"].(bool)

	bridge := fmt.Sprintf(`# ============================================================================
# BRIDGE FILE - Auto-generated by meroku
# Exposes all module outputs for use in custom terraform code
# DO NOT EDIT - This file is regenerated on each deployment
# ============================================================================

locals {
  bridge = {
    # Project context
    project    = "%s"
    env        = "%s"
    region     = "%s"
    account_id = "%s"

    # VPC
    vpc_id     = local.vpc_id
    subnet_ids = local.subnet_ids

    # Workloads module outputs
    api_endpoint         = module.workloads.api_gateway_endpoint
    api_gateway_id       = module.workloads.api_gateway_id
    ecs_cluster_arn      = module.workloads.ecr_cluster.arn
    ecs_cluster_name     = module.workloads.ecr_cluster.name
    backend_ecr_repo_url = module.workloads.backend_ecr_repo_url
    backend_task_role    = module.workloads.backend_task_role_name
    backend_cloud_map_arn = module.workloads.backend_cloud_map_arn
    backend_bucket_arn    = module.workloads.backend_bucket_arn

    # Data bucket (always created)
    data_bucket_name = module.data_bucket.bucket_name
    data_bucket_arn  = module.data_bucket.bucket_arn
`, project, env, region, accountID)

	// Add domain outputs if enabled
	if domainEnabled {
		bridge += `
    # Domain module outputs (domain.enabled = true)
    domain_zone_id            = module.domain.zone_id
    api_domain                = module.domain.api_domain_name
    api_certificate_arn       = module.domain.api_certificate_arn
    subdomains_certificate_arn = module.domain.subdomains_certificate_arn
`
	} else {
		bridge += `
    # Domain module outputs (domain.enabled = false)
    domain_zone_id            = ""
    api_domain                = ""
    api_certificate_arn       = ""
    subdomains_certificate_arn = ""
`
	}

	// Add postgres outputs if enabled
	if postgresEnabled {
		bridge += `
    # Postgres module outputs (postgres.enabled = true)
    db_endpoint = module.postgres.endpoint
    db_user     = module.postgres.user
    db_name     = module.postgres.db_name
`
	} else {
		bridge += `
    # Postgres module outputs (postgres.enabled = false)
    db_endpoint = ""
    db_user     = ""
    db_name     = ""
`
	}

	bridge += eventsBridgeBlock(envMap)
	bridge += kmsKeysBridgeBlock(envMap)
	// Add Valkey outputs if enabled. validateValkeyConfigMap writes valkeyKey
	// only for an enabled block, and the template renders module.valkey on the
	// same key, so the two never disagree.
	if _, valkeyEnabled := envMap[valkeyKey]; valkeyEnabled {
		bridge += `
    # Valkey module outputs (valkey.enabled = true)
    valkey_address           = module.valkey.address
    valkey_port              = module.valkey.port
    valkey_security_group_id = module.valkey.security_group_id
`
	} else {
		bridge += `
    # Valkey module outputs (valkey.enabled = false)
    valkey_address           = ""
    valkey_port              = ""
    valkey_security_group_id = ""
`
	}

	// Add VPC-specific outputs
	if !useDefaultVPC {
		bridge += `
    # Custom VPC outputs (use_default_vpc = false)
    vpc_cidr = module.vpc.vpc_cidr
`
	}

	bridge += `  }
}

# Convenience outputs for terraform state reference
output "bridge" {
  description = "All bridge values for custom terraform reference"
  value       = local.bridge
  sensitive   = false
}
`

	bridgePath := filepath.Join("env", env, "_bridge.tf")
	if err := os.WriteFile(bridgePath, []byte(bridge), 0o644); err != nil {
		fmt.Printf("⚠️  Warning: Could not write bridge file: %v\n", err)
		return
	}
	fmt.Printf("✓ Generated: env/%s/_bridge.tf\n", env)
}
