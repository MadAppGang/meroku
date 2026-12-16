package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/huh/spinner"
)

// returns env to edit
func mainMenu() string {
	// No menu action inherits a Terraform resolution from the one before it.
	beginTerraformOperation()
	// check if project is init
	initProjectIfNeeded()

	// Show current environment and profile in the menu
	menuTitle := "Select an action"
	if selectedEnvironment != "" && selectedAWSProfile != "" {
		menuTitle = fmt.Sprintf("Select an action (Environment: %s | AWS Profile: %s)", selectedEnvironment, selectedAWSProfile)
	} else if selectedEnvironment != "" {
		menuTitle = fmt.Sprintf("Select an action (Environment: %s)", selectedEnvironment)
	}

	options := []huh.Option[string]{
		huh.NewOption("🌐 Edit environment with web UI", "api"),
		huh.NewOption("📊 Monitor Dashboard", "monitor"),
		huh.NewOption("🚀 Deploy environment", "deploy"),
		huh.NewOption("✨ Create new environment", "create"),
		huh.NewOption("🔄 Change Environment", "change-env"),
		huh.NewOption("💥 Nuke/Destroy Environment", "nuke"),
		huh.NewOption("🤖 Fix with AI (Claude Code)", "claude"),
		huh.NewOption("🔐 AWS SSO Tools", "sso-menu"),
		huh.NewOption("🔍 Check for updates", "update"),
		huh.NewOption("👋 Exit", "exit"),
	}

	action := ""

	err := huh.NewSelect[string]().
		Title(menuTitle).
		Options(
			options...,
		).
		Value(&action).
		Run()

	// Handle Ctrl+C or other interrupts
	if err != nil {
		fmt.Println("\nExiting...")
		os.Exit(0)
	}

	switch {
	case strings.HasPrefix(action, "env:"):
		return strings.TrimPrefix(action, "env:")
	case action == "create":
		return createEnvMenu()
	case action == "deploy":
		deployMenu()
		return mainMenu()
	case action == "nuke":
		nukeMenu()
		return mainMenu()
	case action == "update":
		err := updateInfrastructure()
		if err != nil {
			fmt.Println("Error updating infrastructure:", err)
			os.Exit(1)
		}
		return mainMenu()
	case action == "api":
		startSPAServer("8080")
		return mainMenu()
	case action == "monitor":
		if err := runMonitorDashboard(selectedEnvironment); err != nil {
			fmt.Printf("Error running monitor dashboard: %v\n", err)
		}
		return mainMenu()
	case action == "change-env":
		// Change environment
		err := selectEnvironment()
		if err != nil {
			fmt.Printf("Error selecting environment: %v\n", err)
		}
		return mainMenu()
	case action == "claude":
		// Start Claude Code beside meroku with a briefing about this project
		// and environment; it asks the user what is wrong.
		offerMenuHandoff()
		return mainMenu()
	case action == "sso-menu":
		// Open SSO tools submenu
		ssoToolsMenu()
		return mainMenu()
	case action == "exit":
		os.Exit(0)
	}
	return ""
}

// ssoToolsMenu shows the AWS SSO tools submenu
func ssoToolsMenu() {
	options := []huh.Option[string]{
		huh.NewOption("🔐 SSO Setup Wizard", "wizard"),
		huh.NewOption("🤖 Fix with AI (Claude Code)", "claude"),
		huh.NewOption("✓ Validate Configuration", "validate"),
		huh.NewOption("← Back to Main Menu", "back"),
	}

	var action string
	err := huh.NewSelect[string]().
		Title("AWS SSO Tools").
		Options(options...).
		Value(&action).
		Run()

	if err != nil {
		return
	}

	switch action {
	case "wizard":
		runSSOWizardFromMenu()
		ssoToolsMenu() // Return to SSO menu
	case "claude":
		runSSOHandoffFromMenu()
		ssoToolsMenu() // Return to SSO menu
	case "validate":
		validateAWSFromMenu()
		ssoToolsMenu() // Return to SSO menu
	case "back":
		return
	}
}

func createEnvMenu() string {
	projectName := getProjectName()

	var name string
	err := huh.NewInput().
		Title("What is the name of the environment?").
		Value(&name).
		Run()

	// Handle Ctrl+C or other interrupts
	if err != nil {
		fmt.Println("\nCancelled")
		return ""
	}

	r := regexp.MustCompile(`^[a-z]{2,}$`)
	if !r.MatchString(name) {
		fmt.Println("Invalid environment name")
		fmt.Println("minimum 2 characters, all lowercases, only letters from a-z")
		return createEnvMenu()
	}

	envs, _ := findFilesWithExts([]string{".yaml", ".yml"})
	if slices.Contains(envs, name+".yaml") || slices.Contains(envs, name+".yml") {
		fmt.Println("Environment already exists, try another name")
		return createEnvMenu()
	}

	vpcCIDR, err := newEnvVPCCIDR(name)
	if err != nil {
		fmt.Println("Error picking a network range for the environment:", err)
		return ""
	}
	e := createEnv(projectName, name, vpcCIDR)

	// Save to current directory
	err = saveEnvToFile(e, name+".yaml")
	if err != nil {
		fmt.Println("Error saving environment:", err)
		os.Exit(1)
	}

	fmt.Printf("Environment '%s' created successfully.\n", name)
	fmt.Printf("Network range (vpc_cidr): %s — picked at random, avoiding your other environments.\n", vpcCIDR)
	return name
}

// we are getting the project name from the first yaml file in the current directory
// if there is no yaml file, we are asking user to input the project name
func getProjectName() string {
	envs, _ := findFilesWithExts([]string{".yaml", ".yml"})
	if len(envs) > 0 {
		e, err := loadEnv(envs[0])
		if err == nil {
			return e.Project
		}
	}

	var name string
	err := huh.NewInput().
		Title("What is the project name?").
		Value(&name).
		Run()

	// Handle Ctrl+C or other interrupts
	if err != nil {
		fmt.Println("\nCancelled")
		os.Exit(0)
	}

	return name
}

// infrastructureCloneURL is the repository a new project's infrastructure/
// directory is cloned from.
var infrastructureCloneURL = "https://github.com/MadAppGang/meroku.git"

// initProject installs meroku's main branch as infrastructure/, for a new
// project and for the TUI's "Check for updates". replaceInfrastructure keeps
// the old copy until the new one is complete.
func initProject() {
	if err := replaceInfrastructure("main"); err != nil {
		fmt.Println("Error cloning infrastructure:", err)
		os.Exit(1)
	}
}

func initProjectIfNeeded() {
	// Use Lstat to check if anything exists at "infrastructure" path (including symlinks)
	info, err := os.Lstat("infrastructure")
	if err == nil {
		// Something exists at the path
		if info.Mode()&os.ModeSymlink != 0 {
			// It's a symlink - check if target exists
			target, linkErr := os.Readlink("infrastructure")
			if linkErr == nil {
				if _, statErr := os.Stat("infrastructure"); os.IsNotExist(statErr) {
					fmt.Printf("⚠️  'infrastructure' is a symlink pointing to '%s' which does not exist.\n", target)
					fmt.Println("Please fix the symlink target or remove it to initialize a new project.")
					os.Exit(1)
				}
			}
			// Symlink exists and target exists, we're good
			return
		}
		// It's a regular file or directory, we're good
		return
	}

	// Nothing exists at "infrastructure" path
	if !os.IsNotExist(err) {
		// Some other error (permissions, etc.)
		fmt.Printf("Error checking infrastructure path: %v\n", err)
		os.Exit(1)
	}

	// Prompt to initialize
	answer := false
	huh.NewConfirm().
		Title("The project is not initialized, do you want to initialize it?").
		Affirmative("Yes 🚀").
		Negative("No 🤷‍♂️").
		Value(&answer).
		Run()
	if !answer {
		fmt.Println("Aborting, 👋!")
		os.Exit(1)
	}

	_ = spinner.New().Title("Initializing the project...").Action(initProject).Run()
}

// runSSOWizardFromMenu runs the AWS SSO Setup Wizard
func runSSOWizardFromMenu() {
	// Get environment selection
	envName, _, err := selectEnvironmentForSSO()
	if err != nil {
		fmt.Printf("Error selecting environment: %v\n", err)
		return
	}

	// Load YAML
	yamlEnv, err := loadEnv(envName)
	if err != nil {
		fmt.Printf("Error loading environment config: %v\n", err)
		return
	}

	// Determine profile name
	profileName := yamlEnv.AWSProfile
	if profileName == "" {
		profileName = envName
	}

	// Run wizard
	if err := RunSSOWizard(profileName, &yamlEnv); err != nil {
		fmt.Printf("Wizard error: %v\n", err)
	}
}

// runSSOHandoffFromMenu hands the selected environment's AWS profile to
// Claude Code with the SSO goal.
func runSSOHandoffFromMenu() {
	// Get environment selection
	envName, _, err := selectEnvironmentForSSO()
	if err != nil {
		fmt.Printf("Error selecting environment: %v\n", err)
		return
	}

	// Load YAML
	yamlEnv, err := loadEnv(envName)
	if err != nil {
		fmt.Printf("Error loading environment config: %v\n", err)
		return
	}

	// Determine profile name
	profileName := yamlEnv.AWSProfile
	if profileName == "" {
		profileName = envName
	}

	offerSSOHandoff(envName, yamlEnv, profileName, nil)
}

// validateAWSFromMenu validates AWS configuration
func validateAWSFromMenu() {
	validator, err := NewAWSProfileValidator()
	if err != nil {
		fmt.Printf("Error creating validator: %v\n", err)
		return
	}

	results, err := validator.ValidateAllProfiles()
	if err != nil {
		fmt.Printf("Validation error: %v\n", err)
		return
	}

	PrintValidationResults(results)

	// Check if any failed
	anyFailed := false
	for _, result := range results {
		if !result.Success {
			anyFailed = true
			break
		}
	}

	if anyFailed {
		fmt.Println()
		fmt.Println("Press Enter to continue...")
		fmt.Scanln()
	}
}

// selectEnvironmentForSSO helps user select environment for SSO setup
func selectEnvironmentForSSO() (string, string, error) {
	yamlFiles, err := findYAMLFiles("project")
	if err != nil {
		return "", "", fmt.Errorf("failed to find YAML files: %w", err)
	}

	if len(yamlFiles) == 0 {
		return "", "", fmt.Errorf("no environment YAML files found in project/ directory")
	}

	// If only one, use it
	if len(yamlFiles) == 1 {
		envName := strings.TrimSuffix(filepath.Base(yamlFiles[0]), ".yaml")
		return envName, yamlFiles[0], nil
	}

	// Multiple environments, ask user to select
	var options []huh.Option[string]
	for _, yamlPath := range yamlFiles {
		envName := strings.TrimSuffix(filepath.Base(yamlPath), ".yaml")
		options = append(options, huh.NewOption(envName, yamlPath))
	}

	var selectedPath string
	huh.NewSelect[string]().
		Title("Select environment to configure AWS SSO:").
		Options(options...).
		Value(&selectedPath).
		Run()

	envName := strings.TrimSuffix(filepath.Base(selectedPath), ".yaml")
	return envName, selectedPath, nil
}
