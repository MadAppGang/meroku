package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/atotto/clipboard"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type destroyPhase int

const (
	destroyInitializing destroyPhase = iota
	destroyPlanning
	destroyDestroying
	destroyComplete
	destroyError
)

type destroyProgressModel struct {
	phase           destroyPhase
	currentResource string
	destroyedItems  map[string]bool // Use map to track unique destroyed resources
	destroyedCount  int             // Actual count of destroyed resources
	outputLines     []string
	outputMutex     sync.Mutex
	errorDetails    string
	errorOutput     []string
	// target is the environment being destroyed, captured at the project
	// root. launchClaude is set by [a] on the error screen.
	target       handoffTarget
	launchClaude bool
	width        int
	height       int
	startTime    time.Time
	env          string
	spinnerFrame int
	terraformCmd *exec.Cmd // Store command reference for cleanup
	interrupted  bool      // Track if user interrupted

	// runCtx is cancelled when the user quits; every Terraform child of the
	// screen runs under it. runMu orders that cancel against the start of
	// the destroy process, so no destroy starts after the screen reported
	// the interruption. workerDone is closed when the current worker ends.
	runCtx             context.Context
	cancelRun          context.CancelFunc
	runMu              sync.Mutex
	workerDone         chan struct{}
	errorViewport      viewport.Model
	showFullError      bool // Track if showing full error view
	copiedToClip       bool // Track if error was copied
	lastProcessedLines int  // Track how many lines we've processed

	// lock is set when the destroy failed because another run holds the state
	// lock; holder is what meroku found about that run, lockNote the outcome of
	// stopping it or releasing the lock.
	lock     *stateLock
	holder   lockHolder
	envDir   string
	lockNote string
}

// destroyLockActionMsg reports stopping the lock holder or releasing the lock.
type destroyLockActionMsg struct{ err error }

// canStopLockHolder: a terraform holder that runs on this machine can be
// interrupted. A meroku upgrade is never offered: an interrupt could land in
// the middle of its state push.
func (m *destroyProgressModel) canStopLockHolder() bool {
	return m.lock != nil && !m.holder.Meroku && m.holder.Liveness == lockAlive && m.holder.PID != 0
}

// canReleaseLock: only a lock whose holder is confirmed gone may be released.
func (m *destroyProgressModel) canReleaseLock() bool {
	return m.lock != nil && m.holder.Liveness == lockDead
}

// wrapText wraps a long text string to fit within maxWidth
// Returns a slice of wrapped lines
func wrapText(text string, maxWidth int) []string {
	if len(text) <= maxWidth {
		return []string{text}
	}

	var lines []string
	for len(text) > maxWidth {
		// Find last space before maxWidth
		breakPoint := maxWidth
		for i := maxWidth - 1; i >= 0; i-- {
			if text[i] == ' ' {
				breakPoint = i
				break
			}
		}

		// If no space found, force break at maxWidth
		if breakPoint == maxWidth {
			for i := maxWidth - 1; i >= 0; i-- {
				if i < len(text) {
					breakPoint = i
					break
				}
			}
		}

		lines = append(lines, text[:breakPoint])
		text = strings.TrimSpace(text[breakPoint:])
	}

	// Add remaining text
	if len(text) > 0 {
		lines = append(lines, text)
	}

	return lines
}

// Simple emoji for destruction - no complex animation
func getDestructionEmoji(phase destroyPhase) string {
	switch phase {
	case destroyInitializing:
		return "🔧"
	case destroyPlanning:
		return "📋"
	case destroyDestroying:
		return "💥"
	case destroyComplete:
		return "✅"
	case destroyError:
		return "❌"
	default:
		return "💥"
	}
}

type destroyTickMsg time.Time
type destroyCompleteMsg struct{}
type destroyErrorMsg struct {
	err    error
	output []string
}

func newDestroyProgressModel(target handoffTarget) *destroyProgressModel {
	env := target.EnvName
	if env == "" {
		env = target.Env.Env
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	return &destroyProgressModel{
		runCtx:             runCtx,
		cancelRun:          cancelRun,
		target:             target,
		phase:              destroyInitializing,
		destroyedItems:     make(map[string]bool),
		destroyedCount:     0,
		outputLines:        []string{},
		startTime:          time.Now(),
		env:                env,
		lastProcessedLines: 0,
	}
}

func (m *destroyProgressModel) Init() tea.Cmd {
	return tea.Batch(
		m.runTerraformDestroy(),
		m.tickCmd(),
	)
}

func (m *destroyProgressModel) tickCmd() tea.Cmd {
	return tea.Tick(time.Millisecond*100, func(t time.Time) tea.Msg {
		return destroyTickMsg(t)
	})
}

// errDestroyInterrupted is a destroy the user stopped before it started.
var errDestroyInterrupted = errors.New("operation interrupted by user")

// destroyContext is the screen's run context; a model built without the
// constructor runs under one that is never cancelled.
func (m *destroyProgressModel) destroyContext() context.Context {
	if m.runCtx == nil {
		m.runCtx, m.cancelRun = context.WithCancel(context.Background())
	}
	return m.runCtx
}

// interrupt cancels the run and kills a started destroy. After it returns,
// no destroy process can start.
func (m *destroyProgressModel) interrupt() {
	m.runMu.Lock()
	defer m.runMu.Unlock()
	if m.cancelRun != nil {
		m.cancelRun()
	}
	if m.terraformCmd != nil && m.terraformCmd.Process != nil {
		_ = m.terraformCmd.Process.Kill()
	}
}

// waitWorker waits, at most timeout, for the current worker to end, so the
// caller does not report or clean up while it still runs.
func (m *destroyProgressModel) waitWorker(timeout time.Duration) {
	done := m.workerDone
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (m *destroyProgressModel) runTerraformDestroy() tea.Cmd {
	runCtx := m.destroyContext()
	done := make(chan struct{})
	m.workerDone = done
	return func() tea.Msg {
		defer close(done)
		if runCtx.Err() != nil {
			return destroyErrorMsg{err: errDestroyInterrupted, output: []string{errDestroyInterrupted.Error()}}
		}
		// Change to environment directory
		wd, err := os.Getwd()
		if err != nil {
			return destroyErrorMsg{err: err, output: []string{err.Error()}}
		}
		defer os.Chdir(wd)

		// No build artifact is needed to plan or run a destroy: lambda.tf has no
		// data.archive_file, and the zip is reached only through
		// aws_lambda_function.filename, which the provider reads on Create/Update.

		envPath := filepath.Join("env", m.env)
		if err := os.Chdir(envPath); err != nil {
			return destroyErrorMsg{err: err, output: []string{err.Error()}}
		}

		envDir := filepath.Join(wd, envPath)

		// Initialize terraform first
		initCmd, err := newTerraformCmd(runCtx, tfState, envDir, "init", "-reconfigure")
		if err != nil {
			return destroyErrorMsg{err: err, output: []string{err.Error()}}
		}
		initOut, _ := initCmd.CombinedOutput()
		m.outputMutex.Lock()
		m.outputLines = append(m.outputLines, strings.Split(string(initOut), "\n")...)
		m.outputMutex.Unlock()

		if runCtx.Err() != nil {
			return destroyErrorMsg{err: errDestroyInterrupted, output: []string{errDestroyInterrupted.Error()}}
		}

		// Neon: state found only now (a fresh checkout) cannot be logged in
		// to from inside this screen; otherwise release what must survive
		// the destroy and hand the credentials to terraform.
		ctx := runCtx
		sess := currentNeonSession()
		if sess == nil && neonStateMayExist(envDir) {
			msg := "this env has Neon state in its backend. Run destroy again; meroku will ask you to log in to Neon first."
			return destroyErrorMsg{err: errors.New(msg), output: []string{msg}}
		}
		if sess != nil {
			out := destroyOutputWriter{m}
			var api neonAPI
			if tok := neonSessionToken(sess); tok != "" {
				api = newNeonAPI(tok)
			}
			kept, cleanup, err := neonDestroyPrep(ctx, out, m.target, terraformOutputRunner, api, sess)
			defer cleanup()
			if err != nil {
				return destroyErrorMsg{err: err, output: strings.Split(err.Error(), "\n")}
			}
			for _, l := range kept {
				fmt.Fprintln(out, l)
			}
			if err := sess.EnsureFresh(ctx, out); err != nil {
				return destroyErrorMsg{err: err, output: []string{err.Error()}}
			}
		}

		// Run terraform destroy with no color output for easier parsing
		// Use -refresh=false to skip data source reads and prevent errors from already-deleted resources
		cmd, err := newTerraformCmd(runCtx, tfConfig, envDir, "destroy", "-auto-approve", "-no-color", "-refresh=false")
		if err != nil {
			return destroyErrorMsg{err: err, output: []string{err.Error()}}
		}

		// Create pipes for stdout and stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return destroyErrorMsg{err: err, output: []string{err.Error()}}
		}

		stderr, err := cmd.StderrPipe()
		if err != nil {
			return destroyErrorMsg{err: err, output: []string{err.Error()}}
		}

		// Start the command, unless the user has quit in the meantime. The
		// check and the start hold runMu, which interrupt also takes.
		m.runMu.Lock()
		if runCtx.Err() != nil {
			m.runMu.Unlock()
			return destroyErrorMsg{err: errDestroyInterrupted, output: []string{errDestroyInterrupted.Error()}}
		}
		m.terraformCmd = cmd
		startErr := cmd.Start()
		m.runMu.Unlock()
		if startErr != nil {
			return destroyErrorMsg{err: startErr, output: []string{startErr.Error()}}
		}

		// Process stdout in a goroutine
		go func() {
			scanner := bufio.NewScanner(stdout)
			// Increase buffer size to handle long output lines (default is 64KB)
			buf := make([]byte, 0, 64*1024)
			scanner.Buffer(buf, 1024*1024) // Allow up to 1MB per line

			for scanner.Scan() {
				line := scanner.Text()
				m.outputMutex.Lock()
				m.outputLines = append(m.outputLines, line)
				// Keep only last 100 lines
				if len(m.outputLines) > 100 {
					m.outputLines = m.outputLines[len(m.outputLines)-100:]
				}
				m.outputMutex.Unlock()
			}

			// Check if scanner had an error (like buffer overflow)
			if err := scanner.Err(); err != nil {
				m.outputMutex.Lock()
				m.outputLines = append(m.outputLines, fmt.Sprintf("Scanner error: %v", err))
				m.outputMutex.Unlock()
			}
		}()

		// Process stderr in a goroutine
		go func() {
			scanner := bufio.NewScanner(stderr)
			// Increase buffer size to handle long error lines (default is 64KB)
			buf := make([]byte, 0, 64*1024)
			scanner.Buffer(buf, 1024*1024) // Allow up to 1MB per line

			for scanner.Scan() {
				line := scanner.Text()
				m.outputMutex.Lock()
				m.errorOutput = append(m.errorOutput, line)
				m.outputLines = append(m.outputLines, "ERROR: "+line)
				if len(m.outputLines) > 100 {
					m.outputLines = m.outputLines[len(m.outputLines)-100:]
				}
				m.outputMutex.Unlock()
			}

			// Check if scanner had an error (like buffer overflow)
			if err := scanner.Err(); err != nil {
				m.outputMutex.Lock()
				m.errorOutput = append(m.errorOutput, fmt.Sprintf("Scanner error: %v", err))
				m.outputMutex.Unlock()
			}
		}()

		// Wait for command to complete
		err = cmd.Wait()

		if err != nil {
			m.outputMutex.Lock()
			errorLines := make([]string, len(m.errorOutput))
			copy(errorLines, m.errorOutput)
			m.outputMutex.Unlock()

			// Check if it's actually successful (no resources to destroy)
			if len(errorLines) == 0 || strings.Contains(strings.Join(errorLines, " "), "No changes") {
				return destroyCompleteMsg{}
			}

			if len(errorLines) == 0 {
				m.outputMutex.Lock()
				errorLines = make([]string, len(m.outputLines))
				copy(errorLines, m.outputLines)
				m.outputMutex.Unlock()
			}
			return destroyErrorMsg{err: err, output: errorLines}
		}

		return destroyCompleteMsg{}
	}
}

func (m *destroyProgressModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case destroyTickMsg:
		m.spinnerFrame++

		// Process only NEW output lines to determine phase and current resource
		m.outputMutex.Lock()
		allLines := m.outputLines
		totalLines := len(allLines)

		// Get only the new lines since last tick
		var newLines []string
		if totalLines > m.lastProcessedLines {
			newLines = allLines[m.lastProcessedLines:]
			m.lastProcessedLines = totalLines
		}
		m.outputMutex.Unlock()

		// If we have output and still initializing, move to planning
		if totalLines > 0 && m.phase == destroyInitializing {
			m.phase = destroyPlanning
		}

		// Process only new lines
		for _, line := range newLines {
			if strings.Contains(line, "Initializing") {
				if m.phase != destroyPlanning && m.phase != destroyDestroying {
					m.phase = destroyInitializing
					m.currentResource = "Initializing Terraform..."
				}
			} else if strings.Contains(line, "Destroy complete!") {
				m.phase = destroyComplete
			} else if strings.Contains(line, "Destroying...") {
				m.phase = destroyDestroying
				// Extract resource name from "Destroying... [resource_name]"
				parts := strings.Fields(line)
				if len(parts) >= 2 {
					resourceName := parts[1]
					m.currentResource = resourceName
					// Track as in-progress (not yet destroyed)
				}
			} else if strings.Contains(line, "Destruction complete after") || strings.Contains(line, "Destroyed:") {
				// This is the actual completion message - count it
				parts := strings.Fields(line)
				if len(parts) > 0 {
					// Extract resource name (usually second field)
					var resourceName string
					if strings.Contains(line, "Destruction complete") {
						// Format: "resource_type.resource_name: Destruction complete after 1s"
						resourceName = strings.Split(parts[0], ":")[0]
					} else if strings.Contains(line, "Destroyed:") {
						// Format: "Destroyed: resource_type.resource_name"
						if len(parts) >= 2 {
							resourceName = parts[1]
						}
					}

					// Add to destroyed items map (automatically deduplicates)
					if resourceName != "" && !m.destroyedItems[resourceName] {
						m.destroyedItems[resourceName] = true
						m.destroyedCount++
					}
				}
			} else if strings.Contains(line, "Refreshing state") || strings.Contains(line, "Reading...") {
				m.phase = destroyPlanning
				m.currentResource = "Planning destruction..."
			} else if strings.Contains(line, "No changes") || strings.Contains(line, "0 destroyed") {
				m.phase = destroyComplete
				m.currentResource = "No resources to destroy"
			} else if strings.Contains(line, "Terraform will perform") || strings.Contains(line, "Plan:") {
				// Detected plan output - about to start destroying
				m.phase = destroyDestroying
			}
		}

		// Continue ticking if not complete
		if m.phase != destroyComplete && m.phase != destroyError {
			return m, m.tickCmd()
		}
		return m, nil

	case destroyCompleteMsg:
		m.phase = destroyComplete
		return m, nil

	case destroyErrorMsg:
		m.phase = destroyError
		m.errorDetails = msg.err.Error()
		if len(msg.output) > 0 {
			m.errorOutput = msg.output
		}
		if lock, ok := parseStateLock(strings.Join(m.errorOutput, "\n")); ok {
			m.lock = &lock
			m.envDir, _ = filepath.Abs(filepath.Join("env", m.env))
			m.holder = findLockHolder(lock, m.envDir)
		}
		return m, nil

	case destroyLockActionMsg:
		var changed *terraformLockChangedError
		if errors.As(msg.err, &changed) {
			// Another lock is there now: describe it and offer only what its
			// holder allows. No destroy is started.
			lock := changed.Lock
			m.lock = &lock
			m.holder = findLockHolder(lock, m.envDir)
			m.lockNote = changed.Error()
			return m, nil
		}
		if msg.err != nil {
			m.lockNote = "✗ " + msg.err.Error()
			return m, nil
		}
		return m, m.restartDestroy()

	case tea.KeyMsg:
		// Handle Ctrl+C during ANY phase
		if msg.String() == "ctrl+c" || msg.String() == "q" {
			// Cancel the run and kill terraform if it is running; no destroy
			// starts after this.
			m.interrupt()
			m.interrupted = true
			m.phase = destroyError
			m.errorDetails = "Operation interrupted by user"
			return m, tea.Quit
		}

		// Special handling when in error or complete state
		if m.phase == destroyComplete || m.phase == destroyError {
			// Toggle full error view with 'e' or 'f' key (only in error state)
			if m.phase == destroyError && (msg.String() == "e" || msg.String() == "f") {
				m.showFullError = !m.showFullError
				if m.showFullError {
					// Initialize viewport with full error content
					m.errorViewport = viewport.New(m.width-8, m.height-10)
					fullError := strings.Join(m.errorOutput, "\n")
					if fullError == "" {
						fullError = m.errorDetails
					}
					m.errorViewport.SetContent(fullError)
				}
				return m, nil
			}

			// Copy error to clipboard with 'c' key (only in error state)
			if m.phase == destroyError && msg.String() == "c" {
				fullError := strings.Join(m.errorOutput, "\n")
				if fullError == "" {
					fullError = m.errorDetails
				}
				err := clipboard.WriteAll(fullError)
				if err == nil {
					m.copiedToClip = true
					// Reset the copied flag after 2 seconds
					return m, tea.Tick(time.Second*2, func(t time.Time) tea.Msg {
						m.copiedToClip = false
						return nil
					})
				}
				return m, nil
			}

			// A held state lock: stop the run holding it, or release a lock
			// whose run is gone, then destroy again.
			if m.phase == destroyError && m.lock != nil && !m.showFullError && m.lockNote != "working" {
				switch {
				case msg.String() == "s" && m.canStopLockHolder():
					pid := m.holder.PID
					m.lockNote = "working"
					return m, func() tea.Msg {
						return destroyLockActionMsg{err: stopLockHolder(pid, 5*time.Minute)}
					}
				case msg.String() == "u" && m.canReleaseLock():
					e, dir, id := m.target.Env, m.envDir, m.lock.ID
					if e.Env == "" {
						e.Env = m.env
					}
					m.lockNote = "working"
					return m, func() tea.Msg {
						return destroyLockActionMsg{err: releaseStaleLock(context.Background(), e, dir, id)}
					}
				}
			}

			// Fix with AI: leave the TUI and let the caller hand off to
			// Claude Code.
			if m.phase == destroyError && msg.String() == "a" {
				m.launchClaude = true
				return m, tea.Quit
			}

			// Handle viewport scrolling when showing full error
			if m.showFullError {
				switch msg.String() {
				case "up", "k":
					m.errorViewport.LineUp(1)
					return m, nil
				case "down", "j":
					m.errorViewport.LineDown(1)
					return m, nil
				case "pgup", "b":
					m.errorViewport.ViewUp()
					return m, nil
				case "pgdown", "f":
					m.errorViewport.ViewDown()
					return m, nil
				case "home", "g":
					m.errorViewport.GotoTop()
					return m, nil
				case "end", "G":
					m.errorViewport.GotoBottom()
					return m, nil
				case "esc":
					// Exit full error view
					m.showFullError = false
					return m, nil
				}
			}

			// Allow quitting with any key when not in special modes
			if !m.showFullError {
				return m, tea.Quit
			}
		}
	}

	return m, nil
}

func (m *destroyProgressModel) View() string {
	if m.width == 0 {
		return "Initializing..."
	}

	// Show full error view if enabled
	if m.showFullError {
		return m.renderFullErrorView()
	}

	// Spinner frames
	spinnerFrames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	spinner := spinnerFrames[m.spinnerFrame%len(spinnerFrames)]

	// Get output copy
	m.outputMutex.Lock()
	outputCopy := make([]string, len(m.outputLines))
	copy(outputCopy, m.outputLines)
	m.outputMutex.Unlock()

	// A held lock is explained in place of Terraform's raw lock dump, which
	// stays one key away under [E].
	if m.phase == destroyError && m.lock != nil {
		outputCopy = describeStateLock(m.env, *m.lock, m.holder)
		switch m.lockNote {
		case "":
		case "working":
			outputCopy = append(outputCopy, "", "… waiting for the lock to be released")
		default:
			outputCopy = append(outputCopy, "", m.lockNote)
		}
	}

	// Calculate content width - leave margins on sides
	contentWidth := min(m.width-8, 120)

	var content strings.Builder

	// ═══════════════════════════════════════
	// TITLE & ICON SECTION
	// ═══════════════════════════════════════
	titleStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(theme.Error).
		Align(lipgloss.Center).
		Width(contentWidth)

	titleText := "INFRASTRUCTURE DESTRUCTION IN PROGRESS"

	content.WriteString(titleStyle.Render(titleText))
	content.WriteString("\n\n")

	// Simple emoji icon (no complex animation)
	emoji := getDestructionEmoji(m.phase)
	emojiStyle := lipgloss.NewStyle().
		Align(lipgloss.Center).
		Width(contentWidth)

	content.WriteString(emojiStyle.Render(emoji))
	content.WriteString("\n\n")

	// ═══════════════════════════════════════
	// STATUS SECTION (Fixed-Height Container)
	// ═══════════════════════════════════════
	statusHeight := 3 // Reserve fixed space for status to prevent layout shifts

	var statusText string
	var statusColor lipgloss.TerminalColor

	switch m.phase {
	case destroyInitializing:
		statusText = fmt.Sprintf("%s Initializing Terraform", spinner)
		statusColor = theme.Gold
	case destroyPlanning:
		statusText = fmt.Sprintf("%s Planning destruction", spinner)
		statusColor = theme.Warning
	case destroyDestroying:
		resourceName := m.currentResource
		if resourceName == "" {
			resourceName = m.env
		}
		// Truncate long resource names to prevent layout shifts
		maxResourceNameLen := contentWidth - 15 // Reserve space for spinner and "Destroying: "
		if len(resourceName) > maxResourceNameLen {
			resourceName = resourceName[:maxResourceNameLen-3] + "..."
		}
		statusText = fmt.Sprintf("%s Destroying: %s", spinner, resourceName)
		statusColor = theme.Error
	case destroyComplete:
		statusText = "✅ Destruction complete!"
		statusColor = theme.Success
	case destroyError:
		if m.interrupted {
			statusText = "⚠️  Operation cancelled by user"
			statusColor = theme.Warning
		} else {
			statusText = "❌ Destruction failed!"
			statusColor = theme.Error
			if m.lock != nil {
				statusText = "🔒 Another run holds the state lock"
				statusColor = theme.Warning
			}
		}
	}

	// Use fixed-height container for status with centered text
	statusContainer := lipgloss.NewStyle().
		Height(statusHeight).
		Width(contentWidth).
		Align(lipgloss.Center, lipgloss.Top).
		Bold(true).
		Foreground(statusColor)

	content.WriteString(statusContainer.Render(statusText))
	content.WriteString("\n")

	// ═══════════════════════════════════════
	// OUTPUT BOX (ALWAYS SHOWN)
	// ═══════════════════════════════════════
	labelStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(theme.Teal).
		Width(contentWidth)

	content.WriteString(labelStyle.Render("Terraform Output:"))
	content.WriteString("\n")

	// Calculate dynamic height for output box based on available space
	// Account for all fixed-height elements:
	// - Title section: 1 line + 2 newlines = 3 lines
	// - Emoji: 1 line + 2 newlines = 3 lines
	// - Status: 3 lines + 1 newline = 4 lines
	// - Output label: 1 line + 1 newline = 2 lines
	// - Output box newline: 1 line
	// - Footer: 1 line
	// Total fixed: 14 lines
	fixedContentHeight := 14
	outputHeight := max(10, m.height-fixedContentHeight-4) // Minimum 10 lines for output, -4 for padding/borders

	// Create bordered output box
	outputBoxStyle := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(theme.Border).
		Padding(1, 2).
		Width(contentWidth).
		Height(outputHeight)

	var outputContent strings.Builder

	if len(outputCopy) == 0 {
		// Show waiting message when no output yet
		waitingStyle := lipgloss.NewStyle().
			Foreground(theme.Faint).
			Italic(true).
			Align(lipgloss.Center).
			Width(contentWidth - 6)

		outputContent.WriteString(waitingStyle.Render("Waiting for Terraform output..."))
	} else {
		// Show actual output
		// Note: outputHeight is the CONTENT height in lipgloss (padding/borders are added on top)
		// But we need to account for the internal padding space
		linesToShow := outputHeight - 2  // Account for top/bottom padding only
		maxLineWidth := contentWidth - 6 // Account for left/right padding

		// First pass: calculate actual line count needed (accounting for wrapping)
		actualLineCounts := make([]int, len(outputCopy))
		for i, line := range outputCopy {
			isError := strings.Contains(line, "ERROR") || strings.Contains(line, "Error")
			if len(line) > maxLineWidth && isError {
				// Error will be wrapped
				wrapped := wrapText(line, maxLineWidth)
				actualLineCounts[i] = len(wrapped)
			} else {
				actualLineCounts[i] = 1
			}
		}

		// Calculate start position to fit the last N lines (including wrapped errors)
		start := 0
		totalLines := 0
		for i := len(outputCopy) - 1; i >= 0; i-- {
			totalLines += actualLineCounts[i]
			if totalLines > linesToShow {
				start = i + 1 // Start from next line
				break
			}
		}

		// Render lines
		linesRendered := 0
		for i := start; i < len(outputCopy); i++ {
			line := outputCopy[i]

			// Check if this is an error line before truncating
			isError := strings.Contains(line, "ERROR") || strings.Contains(line, "Error")

			// Word-wrap long lines instead of truncating (especially errors)
			if len(line) > maxLineWidth {
				if isError {
					// For errors, wrap to multiple lines to show full message
					wrapped := wrapText(line, maxLineWidth)
					// Show ALL wrapped lines for errors (we pre-calculated space)
					for _, wrappedLine := range wrapped {
						styledLine := lipgloss.NewStyle().Foreground(theme.Error).Render(wrappedLine)
						outputContent.WriteString(styledLine + "\n")
						linesRendered++
					}
					continue
				} else {
					// For non-errors, truncate as before
					line = line[:maxLineWidth-3] + "..."
				}
			}

			// Color-code important lines
			if strings.Contains(line, "Destroying...") || strings.Contains(line, "Destruction complete") {
				line = lipgloss.NewStyle().Foreground(theme.Warning).Render(line)
			} else if isError {
				line = lipgloss.NewStyle().Foreground(theme.Error).Render(line)
			} else if strings.Contains(line, "Success") || strings.Contains(line, "complete!") {
				line = lipgloss.NewStyle().Foreground(theme.Success).Render(line)
			}

			outputContent.WriteString(line + "\n")
			linesRendered++
		}
	}

	content.WriteString(outputBoxStyle.Render(outputContent.String()))
	content.WriteString("\n")

	// ═══════════════════════════════════════
	// FOOTER SECTION (Stats & Instructions)
	// ═══════════════════════════════════════
	var footerParts []string

	// Progress stats
	if m.destroyedCount > 0 {
		footerParts = append(footerParts,
			fmt.Sprintf("Destroyed: %d resources", m.destroyedCount))
	}

	// Elapsed time
	elapsed := time.Since(m.startTime).Seconds()
	footerParts = append(footerParts, fmt.Sprintf("Elapsed: %.1fs", elapsed))

	// Instructions
	if m.phase == destroyComplete {
		footerParts = append(footerParts, "Press any key to continue")
	} else if m.phase == destroyError {
		// Show error-specific options
		if m.copiedToClip {
			footerParts = append(footerParts, "✓ Copied!")
		} else {
			footerOptions := "[a] Fix with AI (Claude Code) • [E] Full Error • [C] Copy • Q - exit"
			switch {
			case m.canStopLockHolder():
				footerOptions = "[s] Stop the running " + strings.TrimPrefix(strings.ToLower(m.lock.Operation), "operationtype") + " • " + footerOptions
			case m.canReleaseLock():
				footerOptions = "[u] Release the lock • " + footerOptions
			}
			footerParts = append(footerParts, footerOptions)
		}
	} else {
		// Show cancel instruction during active phases
		footerParts = append(footerParts, "Press Ctrl+C or Q to cancel")
	}

	footerStyle := lipgloss.NewStyle().
		Foreground(theme.Faint).
		Align(lipgloss.Center).
		Width(contentWidth)

	content.WriteString(footerStyle.Render(strings.Join(footerParts, " • ")))

	// ═══════════════════════════════════════
	// CENTER EVERYTHING HORIZONTALLY
	// ═══════════════════════════════════════
	return lipgloss.Place(
		m.width,
		m.height,
		lipgloss.Center,
		lipgloss.Top,
		content.String(),
		lipgloss.WithWhitespaceChars(" "),
	)
}

func (m *destroyProgressModel) renderFullErrorView() string {
	var content strings.Builder

	// Title
	titleStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(theme.Error).
		Align(lipgloss.Center).
		Width(m.width)

	content.WriteString(titleStyle.Render("❌ FULL ERROR OUTPUT"))
	content.WriteString("\n\n")

	// Viewport with error content
	viewportStyle := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(theme.Border).
		Padding(1, 2).
		Width(m.width - 4).
		Height(m.height - 8)

	content.WriteString(viewportStyle.Render(m.errorViewport.View()))
	content.WriteString("\n")

	// Footer with instructions
	footerParts := []string{}

	// Show scroll position
	scrollInfo := fmt.Sprintf("%3.f%%", m.errorViewport.ScrollPercent()*100)
	footerParts = append(footerParts, scrollInfo)

	if m.copiedToClip {
		footerParts = append(footerParts, "✓ Copied to clipboard!")
	} else {
		footerParts = append(footerParts, "[↑↓] Scroll • [PgUp/PgDn] Page • [C] Copy • [ESC] Back")
	}

	footerStyle := lipgloss.NewStyle().
		Foreground(theme.Faint).
		Align(lipgloss.Center).
		Width(m.width)

	content.WriteString(footerStyle.Render(strings.Join(footerParts, " • ")))

	return content.String()
}

// runTerraformDestroyWithProgress destroys the environment target names,
// from the project root. target also feeds the Claude Code handoff offered
// when the destroy fails.
func runTerraformDestroyWithProgress(target handoffTarget) error {
	envName := neonEnvName(target)
	// State reads are shared within this destroy only.
	resetNeonStateCache()
	defer resetNeonStateCache()
	beginTerraformOperation()
	printNeonKeptReport(target.ProjectRoot, envName)

	// The Terraform of this destroy is resolved, with the floor, before the
	// Neon session and the destroy screen, so a download prints as plain
	// lines.
	if _, err := ensureTerraformForEnv(context.Background(), terraformEnvRef{
		ProjectRoot: target.ProjectRoot, EnvName: envName, Env: target.Env,
	}, os.Stdout); err != nil {
		return &terraformStepError{Err: err}
	}

	// A Neon env gets its login (or the choice to destroy without one)
	// before the destroy screen, which cannot prompt.
	_, clear, err := beginNeonDestroySession(context.Background(), target)
	if err != nil {
		return fmt.Errorf("neon: %w", err)
	}
	defer clear()

	m := newDestroyProgressModel(target)
	p := tea.NewProgram(m, tea.WithAltScreen())

	_, runErr := p.Run()
	// The worker may still be ending (its children are being killed); it can
	// no longer start a destroy, and it is given a moment to restore the
	// working directory before anything is reported.
	m.interrupt()
	m.waitWorker(30 * time.Second)
	if runErr != nil {
		return fmt.Errorf("error running destroy progress TUI: %w", runErr)
	}
	result := destroyRunResult(m, offerClaudeHandoff)
	printNeonKeptReport(target.ProjectRoot, envName)
	if result != nil {
		ownerRole := ""
		if n := normalizeNeon(target.Env.Neon); n != nil {
			ownerRole = n.OwnerRole
		}
		if remedy := neonRoleInUseRemedy(strings.Join(m.errorOutput, "\n"), ownerRole); remedy != "" {
			fmt.Println()
			fmt.Print(remedy)
		}
	}
	return result
}

// destroyOutputWriter appends what is written to it to the destroy screen's
// output, line by line.
type destroyOutputWriter struct{ m *destroyProgressModel }

func (w destroyOutputWriter) Write(p []byte) (int, error) {
	w.m.outputMutex.Lock()
	defer w.m.outputMutex.Unlock()
	w.m.outputLines = append(w.m.outputLines, strings.Split(strings.TrimRight(string(p), "\n"), "\n")...)
	if len(w.m.outputLines) > 100 {
		w.m.outputLines = w.m.outputLines[len(w.m.outputLines)-100:]
	}
	return len(p), nil
}

// destroyRunResult is what a finished destroy TUI returns, after handing off
// to Claude Code if the user pressed [a] on the error screen.
func destroyRunResult(m *destroyProgressModel, offer func(HandoffContext)) error {
	if m.phase != destroyError {
		return nil
	}

	errorMsg := m.errorDetails
	if len(m.errorOutput) > 0 {
		errorMsg = strings.Join(m.errorOutput, "\n")
	}

	if m.launchClaude {
		offer(m.handoffContext())
		return fmt.Errorf("terraform destroy failed: %s: %w", errorMsg, errHandedOff)
	}
	return fmt.Errorf("terraform destroy failed: %s", errorMsg)
}

// restartDestroy runs the destroy again from the start, after the lock that
// stopped it has been released.
func (m *destroyProgressModel) restartDestroy() tea.Cmd {
	m.phase = destroyInitializing
	m.lock = nil
	m.lockNote = ""
	m.holder = lockHolder{}
	m.errorDetails = ""
	m.errorOutput = nil
	m.outputMutex.Lock()
	m.outputLines = nil
	m.lastProcessedLines = 0
	m.outputMutex.Unlock()
	m.startTime = time.Now()
	return tea.Batch(m.runTerraformDestroy(), m.tickCmd())
}
