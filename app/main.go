package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"

	pricingpkg "madappgang.com/meroku/pricing"
)

// version will be set at compile time using ldflags
var version = "dev"

// cachedVersion stores the computed version to avoid re-reading files
var cachedVersion string

// globalPricingService is the centralized pricing service instance
// Initialized once at startup and used by all API endpoints
var globalPricingService *pricingpkg.Service

var (
	profileFlag    = flag.String("profile", "", "AWS profile to use (skips profile selection)")
	webFlag        = flag.Bool("web", false, "Open web app immediately")
	envFlag        = flag.String("env", "", "Environment to use (e.g., dev, prod)")
	versionFlag    = flag.Bool("version", false, "Show version information")
	renderDiffFlag = flag.String("renderdiff", "", "Render terraform plan diff view from JSON file (for testing)")
	debugFlag      = flag.String("debug", "", "Debug mode to test screens (e.g., terraform_plan)")
	awsConfigFlag  = flag.String("aws-config", "", "Custom AWS config file path (for testing different scenarios)")
	monitorFlag    = flag.Bool("monitor", false, "Open infrastructure monitor dashboard")
	themeFlag      = flag.String("theme", "auto", "Color theme: auto | light | dark (auto reads the terminal background)")
	webPortFlag    = flag.String("web-port", "", "With --web: serve on the --listen address at exactly this port, open no browser and skip the update prompt (fails if the port is taken)")
	listenFlag     = flag.String("listen", webDefaultListen, "Interface for the web server. Any non-loopback address, e.g. 0.0.0.0, makes every request need the printed per-run token")
)

// GetVersion returns the actual version, reading from infrastructure/version.txt
func GetVersion() string {
	// Return cached version if already computed
	if cachedVersion != "" {
		return cachedVersion
	}

	// If version was set at compile time (ldflags), use it
	if version != "dev" {
		cachedVersion = version
		return cachedVersion
	}

	// Read from infrastructure/version.txt (standard project structure)
	if data, err := os.ReadFile("infrastructure/version.txt"); err == nil {
		cachedVersion = strings.TrimSpace(string(data))
		return cachedVersion
	}

	// No version file found, use global default
	cachedVersion = version
	return cachedVersion
}

// printMerokuUsage lists the subcommands alongside the flags. The flag package
// only knows about flags, so without this a subcommand is discoverable only by
// reading the source.
func printMerokuUsage() {
	fmt.Println("meroku — infrastructure management for AWS ECS projects")
	fmt.Println("")
	fmt.Println("Usage:")
	fmt.Println("  meroku                       Interactive mode")
	fmt.Println("  meroku <command> [args]")
	fmt.Println("")
	fmt.Println("Commands:")
	fmt.Println("  generate <env>   Generate Terraform configuration from <env>.yaml")
	fmt.Println("  sync [env]       Check an environment against the Terraform state in its")
	fmt.Println("                   S3 backend and reconnect it if it is disconnected")
	fmt.Println("                   (read-only: never applies, destroys or migrates state)")
	fmt.Println("  migrate <file>   Migrate YAML configuration to the current schema")
	fmt.Println("  update [ref]     Update infrastructure/ (meroku's modules) to match this")
	fmt.Println("                   meroku, or to a tag/branch. Run after `brew upgrade meroku`")
	fmt.Println("  dns <subcommand> Manage DNS zones and cross-account delegation")
	fmt.Println("  vpc-cidr <check|suggest|assign> <env> [--aws] [--force]")
	fmt.Println("                   Validate an environment's VPC range, suggest a free one,")
	fmt.Println("                   or write one (only for environments not yet deployed)")
	fmt.Println("  neon kept <env> [--forget]")
	fmt.Println("                   List the Neon objects meroku released and kept, with the")
	fmt.Println("                   commands to delete them; --forget clears the list")
	fmt.Println("  terraform <version|install|upgrade> <env>")
	fmt.Println("                   Show, install or raise the Terraform version an")
	fmt.Println("                   environment's state needs (meroku terraform help)")
	fmt.Println("  monitor [env]    Open the infrastructure monitor dashboard")
	fmt.Println("  mcp [--project-dir <path>]")
	fmt.Println("                   Serve this project to AI agents over MCP (stdin and stdout)")
	fmt.Println("  help             Show this message")
	fmt.Println("")
	fmt.Println("Flags:")
	flag.PrintDefaults()
}

func main() {
	// Before anything can start a child process: move NEON_API_KEY into
	// memory and drop both Neon secret variables from meroku's environment.
	captureNeonEnv(os.Getenv, os.Unsetenv)

	// Parse command line flags
	flag.Usage = printMerokuUsage
	flag.Parse()

	// Every web server start path (--web, --web-port, the main menu) listens
	// on this address and applies its access rules.
	if err := validateListenHost(*listenFlag); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	configureWebAccess(*listenFlag)

	// Handle version flag (early, before any initialization). It prints plain
	// text, so it needs no theme and must not query the terminal.
	if *versionFlag {
		fmt.Printf("meroku version %s\n", strings.TrimSpace(GetVersion()))
		os.Exit(0)
	}

	// The worker process of a run. It has no terminal, so nothing that draws,
	// asks or opens a window may come before it.
	if flag.Arg(0) == runCommand {
		os.Exit(handleRunCommand(flag.Args()[1:]))
	}

	// The MCP server owns stdin and stdout, so it comes before anything that
	// could read or write them.
	if flag.Arg(0) == mcpCommand {
		os.Exit(handleMCPCommand(flag.Args()[1:]))
	}

	// Resolve light/dark theme before anything renders and before any Bubble
	// Tea program owns stdin — the probe does a raw-mode read on stdin.
	applyTheme()

	// Handle debug flag for testing screens (early, before any initialization)
	if *debugFlag != "" {
		handleDebugScreen(*debugFlag)
		// handleDebugScreen will exit, so this line is never reached
	}

	// Set custom AWS config path if provided (for testing)
	if *awsConfigFlag != "" {
		// Validate that the custom config file exists
		if _, err := os.Stat(*awsConfigFlag); os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "❌ Error: Custom AWS config file does not exist: %s\n", *awsConfigFlag)
			fmt.Fprintf(os.Stderr, "\nPlease check the path and try again.\n")
			fmt.Fprintf(os.Stderr, "\nAvailable test configs:\n")
			fmt.Fprintf(os.Stderr, "  - test-configs/aws-config-empty\n")
			fmt.Fprintf(os.Stderr, "  - test-configs/aws-config-modern-sso\n")
			fmt.Fprintf(os.Stderr, "  - test-configs/aws-config-legacy-sso\n")
			fmt.Fprintf(os.Stderr, "  - test-configs/aws-config-incomplete\n")
			os.Exit(1)
		}
		SetCustomAWSConfigPath(*awsConfigFlag)
	}

	// Initialize pricing service early (needed for web API)
	// This runs in background and caches pricing data
	ctx := context.Background()
	regions := []string{"us-east-1", "us-west-2", "eu-west-1"}

	var err error
	globalPricingService, err = pricingpkg.NewService(ctx, regions)
	if err != nil {
		log.Printf("[Pricing] Warning: Failed to initialize pricing service: %v", err)
		log.Printf("[Pricing] Continuing with fallback prices only")
	}

	// Handle renderdiff flag for testing terraform plan diff view
	if *renderDiffFlag != "" {
		if err := runRenderDiff(*renderDiffFlag); err != nil {
			fmt.Printf("Error rendering diff: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	// Handle DNS commands (before environment selection)
	args := flag.Args()
	if len(args) > 0 && args[0] == "dns" {
		// DNS commands don't need environment selection
		os.Exit(cliExitCode(handleDNSCommand(args[1:])))
	}

	// Handle migrate commands (before environment selection)
	if len(args) > 0 && args[0] == "migrate" {
		os.Exit(cliExitCode(handleMigrateCommand(args[1:])))
	}

	// Certificate validation status (before environment selection).
	if len(args) > 0 && args[0] == "cert" {
		os.Exit(cliExitCode(handleCertCommand(args[1:])))
	}

	// VPC range checks and assignment (before environment selection).
	if len(args) > 0 && args[0] == "vpc-cidr" {
		os.Exit(cliExitCode(handleVPCCIDRCommand(args[1:])))
	}

	// Neon objects meroku released and kept (before environment selection).
	if len(args) > 0 && args[0] == "neon" {
		os.Exit(cliExitCode(handleNeonCommand(args[1:])))
	}

	// The Terraform version an environment needs: show, install, upgrade
	// (before environment selection).
	if len(args) > 0 && args[0] == "terraform" {
		os.Exit(handleTerraformCommand(args[1:]))
	}

	// Handle generate commands (before environment selection). Non-interactive:
	// a failure prints and exits 1, it never offers the Claude Code handoff.
	if len(args) > 0 && args[0] == "generate" {
		os.Exit(cliExitCode(handleGenerateCommand(args[1:])))
	}

	// Non-interactive infrastructure/ update, for scripts, CI and agents.
	// "update-infra" is the name v4.10.2 shipped; kept as an unlisted alias.
	if len(args) > 0 && (args[0] == "update" || args[0] == "update-infra") {
		os.Exit(cliExitCode(handleUpdateCommand(args[1:])))
	}

	// Handle monitor subcommand (before environment selection prompts)
	if len(args) > 0 && args[0] == "monitor" {
		handleMonitorCommand(args[1:])
		os.Exit(0)
	}

	// Handle sync subcommand (before environment selection): it resolves and
	// loads the environment itself, and must not be preceded by a menu.
	if len(args) > 0 && args[0] == "sync" {
		handleSyncCommand(args[1:])
		os.Exit(0)
	}

	// `meroku help` prints the same summary as -h.
	if len(args) > 0 && (args[0] == "help" || args[0] == "commands") {
		printMerokuUsage()
		os.Exit(0)
	}

	registerCustomHelpers()

	// Handle environment and profile selection
	if *envFlag != "" {
		// Use the provided environment directly
		selectedEnvironment = *envFlag
		fmt.Printf("Using environment: %s\n", selectedEnvironment)

		// Load the environment to check for account_id
		env, err := loadEnv(selectedEnvironment)
		if err != nil {
			fmt.Printf("Failed to load environment %s: %v\n", selectedEnvironment, err)
			os.Exit(1)
		}

		if env.AccountID == "" {
			// Need to select AWS profile for this environment
			err = selectAWSProfileForEnv(selectedEnvironment)
			if err != nil {
				fmt.Printf("Failed to configure AWS profile: %v\n", err)
				os.Exit(1)
			}
		} else {
			// Environment has account_id, find matching profile
			configured := yamlIdentity{Profile: env.AWSProfile, Region: env.Region}
			profile, err := profileForAccount(env.AWSProfile, env.AccountID)
			if err != nil {
				fmt.Printf("Error: No AWS profile found for account ID: %s\n", env.AccountID)
				fmt.Println("Please configure AWS access for this account or select a different environment.")
				os.Exit(1)
			}
			env.AWSProfile = profile
			env.Region = regionForSession(env)
			useIdentityForSession(selectedEnvironment, configured, env.AWSProfile, env.Region)
			printSessionIdentity(selectedEnvironment, configured, env)

			// Set the AWS profile and region
			os.Setenv("AWS_PROFILE", env.AWSProfile)
			selectedAWSProfile = env.AWSProfile
			if env.Region != "" {
				selectedAWSRegion = env.Region
				os.Setenv("AWS_REGION", env.Region)
				os.Setenv("AWS_DEFAULT_REGION", env.Region)
			}
			fmt.Printf("Using AWS Profile: %s (Account: %s, Region: %s)\n", env.AWSProfile, env.AccountID, env.Region)
		}
	} else if *profileFlag != "" {
		// Use the provided profile directly (backward compatibility)
		selectedAWSProfile = *profileFlag
		fmt.Printf("Using AWS profile: %s\n", selectedAWSProfile)
		os.Setenv("AWS_PROFILE", selectedAWSProfile)
	} else {
		// Interactive environment selection
		if err := selectEnvironment(); err != nil {
			fmt.Println("Error selecting environment:", err)
			os.Exit(1)
		}
	}

	// A headless web server on a fixed port has nobody to answer the update
	// prompt, so it serves straight away.
	if *webFlag && *webPortFlag != "" {
		if err := serveWebOnPort(*webPortFlag); err != nil {
			fmt.Fprintf(os.Stderr, "Web server failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	// Check for updates at startup (only in interactive mode)
	versionCheckResult := checkVersionAtStartup()
	if versionCheckResult.Error == nil && versionCheckResult.UpdateAvailable {
		// Silently prompt for update if available
		if err := promptForUpdate(versionCheckResult); err != nil {
			// Don't exit on error, just log and continue
			fmt.Printf("Note: Update check encountered an issue: %v\n", err)
		}
	}
	// Silently ignore errors from version check to not disrupt startup

	// If --monitor flag is set, open monitor dashboard directly
	if *monitorFlag {
		if err := runMonitorDashboard(selectedEnvironment); err != nil {
			fmt.Printf("Error running monitor: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	// If --web flag is set, open web app directly
	if *webFlag {
		startSPAServerWithAutoOpen("8080", true, false)
		// Keep the program running
		fmt.Println("\nWeb server is running. Press Ctrl+C to stop.")
		select {}
	} else {
		// Run normal interactive menu
		mainMenu()
	}

	os.Exit(0)
}

// handleDNSCommand handles DNS subcommands. Non-interactive: a failure is
// returned for main to print and exit 1 on.
func handleDNSCommand(args []string) error {
	if len(args) == 0 {
		fmt.Println("DNS management commands:")
		fmt.Println("  dns setup    - Run DNS setup wizard")
		fmt.Println("  dns status   - Show DNS configuration status")
		fmt.Println("  dns validate - Validate DNS configuration")
		fmt.Println("  dns delegate - Delegate an environment's zone from its parent")
		fmt.Println("  dns remove   - Remove subdomain delegation")
		return nil
	}

	switch args[0] {
	case "setup":
		runDNSSetupWizard()
		return nil
	case "delegate":
		return runDNSDelegateCommand(args[1:])
	case "status":
		return runDNSStatus(nil, args[1:])
	case "validate":
		return runDNSValidate(nil, args[1:])
	case "remove":
		if len(args) < 2 {
			// Bad CLI usage: process-level, nothing for a handoff to fix.
			fmt.Println("Usage: dns remove [subdomain]")
			os.Exit(1)
		}
		return runDNSRemove(nil, args[1:])
	default:
		// Bad CLI usage: process-level, nothing for a handoff to fix.
		fmt.Printf("Unknown DNS command: %s\n", args[0])
		fmt.Println("Available commands: setup, status, validate, delegate, remove")
		os.Exit(1)
	}
	return nil
}

// handleMigrateCommand handles migration subcommands. Non-interactive: a
// failure is returned for main to print and exit 1 on.
func handleMigrateCommand(args []string) error {
	if len(args) == 0 {
		fmt.Println("YAML Schema Migration Commands:")
		fmt.Println("  migrate all      - Migrate all YAML files in project directory")
		fmt.Println("  migrate <file>   - Migrate a specific YAML file")
		fmt.Println()
		fmt.Printf("Current schema version: v%d\n", CurrentSchemaVersion)
		return nil
	}

	switch args[0] {
	case "all":
		if err := MigrateAllYAMLFiles(); err != nil {
			return err
		}
		fmt.Println("\nAll migrations completed successfully!")
	default:
		// Treat as filename
		filename := args[0]
		if err := MigrateYAMLFile(filename); err != nil {
			return err
		}
		fmt.Println("Migration completed successfully!")
	}
	return nil
}

// handleDebugScreen handles debug mode for testing screens
func handleDebugScreen(screenName string) {
	switch screenName {
	case "terraform_plan", "plan":
		fmt.Println("Debug Mode: Displaying Terraform Plan TUI with sample data")
		fmt.Println("Sample plan includes:")
		fmt.Println("  - VPC and networking resources (create)")
		fmt.Println("  - ECS cluster and services (create/update)")
		fmt.Println("  - RDS database (create)")
		fmt.Println("  - Task definitions (replace)")
		fmt.Println("  - Security groups (delete)")
		fmt.Println("  - Route53 records (update)")
		fmt.Println("\nStarting TUI...")
		time.Sleep(1 * time.Second)

		// Create and run the terraform plan TUI with sample data
		model, err := initModernTerraformPlanTUI(getSampleTerraformPlan())
		if err != nil {
			fmt.Printf("Error initializing TUI: %v\n", err)
			os.Exit(1)
		}

		p := tea.NewProgram(model, tea.WithAltScreen())
		if _, err := p.Run(); err != nil {
			fmt.Printf("Error running TUI: %v\n", err)
			os.Exit(1)
		}

	case "list", "help", "":
		fmt.Println("Debug Mode - Available Screens:")
		fmt.Println()
		fmt.Println("  terraform_plan, plan    - Terraform plan viewer TUI")
		fmt.Println("                             Interactive plan review with sample data")
		fmt.Println("                             Navigate with arrows; 'a' applies (after a failed")
		fmt.Println("                             apply, 'a' hands the failure to Claude Code)")
		fmt.Println()
		fmt.Println("Usage:")
		fmt.Println("  ./meroku --debug <screen_name>")
		fmt.Println()
		fmt.Println("Examples:")
		fmt.Println("  ./meroku --debug terraform_plan")
		fmt.Println("  ./meroku --debug list")
		os.Exit(0)

	default:
		fmt.Printf("Unknown debug screen: %s\n", screenName)
		fmt.Println("\nRun './meroku --debug list' to see available screens")
		os.Exit(1)
	}
	os.Exit(0)
}

// runRenderDiff renders the terraform plan diff view from a JSON file
func runRenderDiff(planFile string) error {
	// Always run the interactive TUI when --renderdiff is used
	// The user explicitly wants to test the TUI view
	return runTerraformPlanTUI(planFile)
}

// runTerraformPlanTUI runs the interactive TUI for a terraform plan file
func runTerraformPlanTUI(planFile string) error {
	// Read the plan file
	planData, err := os.ReadFile(planFile)
	if err != nil {
		return fmt.Errorf("failed to read plan file: %w", err)
	}

	// Initialize the TUI model
	model, err := initModernTerraformPlanTUI(string(planData))
	if err != nil {
		return fmt.Errorf("failed to initialize TUI: %w", err)
	}

	// Create and run the tea program
	p := tea.NewProgram(model, tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		return fmt.Errorf("error running TUI: %w", err)
	}

	return nil
}

// handleMonitorCommand handles the `monitor` subcommand.
// An optional positional argument overrides the selected environment.
func handleMonitorCommand(args []string) {
	envName := selectedEnvironment
	if len(args) > 0 {
		envName = args[0]
	}
	if err := runMonitorDashboard(envName); err != nil {
		fmt.Printf("Error running monitor dashboard: %v\n", err)
		os.Exit(1)
	}
}

// performAutoSSOValidation validates AWS SSO configuration at startup
// If validation fails, offers to fix via the wizard or a Claude Code handoff
func performAutoSSOValidation() error {
	// Load the current environment YAML
	yamlEnv, err := loadEnv(selectedEnvironment)
	if err != nil {
		return fmt.Errorf("failed to load environment: %w", err)
	}

	// Use the profile from YAML or fallback to environment name
	profileName := yamlEnv.AWSProfile
	if profileName == "" {
		profileName = selectedEnvironment
	}

	// Create profile inspector
	inspector, err := NewProfileInspector()
	if err != nil {
		return fmt.Errorf("failed to create profile inspector: %w", err)
	}

	// Check if AWS CLI is installed
	if err := inspector.CheckAWSCLI(); err != nil {
		fmt.Printf("\n⚠️  AWS CLI not installed or not v2+\n")
		fmt.Printf("AWS SSO requires AWS CLI v2.0 or later.\n")
		fmt.Printf("Install from: https://aws.amazon.com/cli/\n\n")
		return nil // Don't block startup for missing CLI
	}

	// Inspect the profile
	profileInfo, err := inspector.InspectProfile(profileName)
	if err != nil {
		return fmt.Errorf("failed to inspect profile: %w", err)
	}

	// If profile is complete and valid, nothing to do (silent success)
	if profileInfo.Complete {
		return nil
	}

	// Profile is incomplete - offer to fix
	fmt.Printf("\n⚠️  AWS SSO Configuration Issue Detected\n\n")

	if !profileInfo.Exists {
		fmt.Printf("Profile '%s' does not exist in AWS config\n", profileName)
	} else {
		fmt.Printf("Profile '%s' is missing required fields:\n", profileName)
		for _, field := range profileInfo.MissingFields {
			fmt.Printf("  - %s\n", field)
		}
	}

	fmt.Printf("\nWould you like to fix this now?\n\n")

	options := []huh.Option[string]{
		huh.NewOption("🔐 Run Interactive Setup Wizard", "wizard"),
		huh.NewOption("🤖 Fix with AI (Claude Code)", "claude"),
		huh.NewOption("⏭  Skip for now (continue to main menu)", "skip"),
	}

	// Offer fix options
	var choice string
	err = huh.NewSelect[string]().
		Title("Fix AWS SSO Configuration").
		Options(options...).
		Value(&choice).
		Run()

	if err != nil {
		return fmt.Errorf("failed to get user choice: %w", err)
	}

	switch choice {
	case "wizard":
		fmt.Println("\n🔐 Starting AWS SSO Setup Wizard...")
		if err := RunSSOWizard(profileName, &yamlEnv); err != nil {
			return fmt.Errorf("wizard failed: %w", err)
		}
	case "claude":
		offerSSOHandoff(selectedEnvironment, yamlEnv, profileName, nil)
	case "skip":
		fmt.Println("\n⏭  Skipping AWS SSO configuration check")
		fmt.Println("Note: You can configure AWS SSO later from the main menu:")
		fmt.Println("  - 🔐 AWS SSO Setup Wizard")
		fmt.Println("  - 🤖 Fix with AI (Claude Code)")
		fmt.Println("  - ✓ Validate AWS Configuration")
	}

	return nil
}
