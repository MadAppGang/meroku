package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// Apply-specific types
type applyState struct {
	// Progress tracking
	startTime      time.Time
	totalResources int
	completed      []completedResource
	pending        []pendingResource
	currentOps     map[string]*currentOperation // resource address -> operation (track multiple concurrent ops)
	logs           []logEntry

	// Terraform process
	cmd *exec.Cmd
	mu  sync.Mutex
	// stderr collects what terraform writes outside its -json stream: crashes,
	// plugin and backend failures. It used to go nowhere.
	stderr *tailBuffer

	// Why the apply ended in error, kept for the Claude Code handoff:
	// failureCause is the error applyErrorMsg carried (exit status, pipe or
	// start failure), stderrOutput is terraform's stderr at that moment.
	failureCause string
	stderrOutput string

	// State
	isApplying    bool
	applyComplete bool
	// certWatchStarted is set once the ACM watch runs for this apply.
	certWatchStarted bool
	hasErrors        bool
	errorCount       int
	warningCount     int

	// Diagnostic tracking (for associating with errors)
	diagnostics map[string]*DiagnosticInfo // resource address -> diagnostic

	// Status log tracking (for updating status lines in place)
	statusLogIndex map[string]int // resource address -> log entry index

	// View state
	showFullLogs     bool
	showDetails      bool
	showErrorDetails bool
	selectedSection  int // 0=completed, 1=pending, 2=logs
	selectedError    int // Index of selected error in completed list
	animationFrame   int // For progress bar animation
	prevOpsCount     int // Track previous operation count to detect changes

	// Layout heights (calculated once, fixed during apply)
	headerHeight       int
	progressHeight     int
	currentOpHeight    int
	errorSummaryHeight int
	columnsHeight      int
	logsHeight         int
	footerHeight       int
}

type completedResource struct {
	Address      string
	Action       string
	Duration     time.Duration
	Timestamp    time.Time
	Success      bool
	Error        string // Short error message
	ErrorSummary string // Diagnostic summary (if available)
	ErrorDetail  string // Full diagnostic detail (if available)
}

type pendingResource struct {
	Address string
	Action  string
	Type    string
}

type currentOperation struct {
	Address     string
	Action      string
	Progress    float64
	Status      string
	StartTime   time.Time
	ElapsedTime string // Elapsed time from Terraform messages like "10s"
	// Note is extra state meroku reads itself, such as ACM's view of a
	// certificate validation. It stays on the status line across progress hooks.
	Note string
}

type logEntry struct {
	Timestamp    time.Time
	Level        string // info, warning, error
	Message      string
	Resource     string // optional resource address
	IsDiagnostic bool   // true if this is a diagnostic error/warning (should be highlighted)
	IsStatus     bool   // true if this is a status line that can be updated (Starting/Completed/Failed)
}

// Messages for apply state updates
type applyStartMsg struct{}
type applyCompleteMsg struct{ success bool }
type applyErrorMsg struct {
	err    error
	stderr string // terraform's stderr, when the process got far enough to write any
}

// tailBuffer is an io.Writer that keeps the last max bytes written to it. It
// is written by the exec goroutine and read after Wait, so it locks.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newTailBuffer(max int) *tailBuffer { return &tailBuffer{max: max} }

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.max; over > 0 {
		b.buf = append([]byte(nil), b.buf[over:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

type applyTickMsg struct{} // For animating progress bars

type resourceStartMsg struct {
	Address string
	Action  string
}

type resourceProgressMsg struct {
	Address  string
	Progress float64
	Status   string
}

type resourceCompleteMsg struct {
	Address      string
	Action       string // The action that completed (create, update, delete)
	Success      bool
	Error        string // Short error message
	ErrorSummary string // Diagnostic summary
	ErrorDetail  string // Full diagnostic detail
	Duration     time.Duration
}

type logMsg struct {
	Level        string
	Message      string
	Resource     string
	IsDiagnostic bool
	IsStatus     bool // true if this is a status line (Starting/Completed/Failed)
	IsUpdate     bool // true if this should update an existing status line instead of adding new
}

// TerraformJSONMessage represents the JSON output from terraform apply -json
type TerraformJSONMessage struct {
	Type       string          `json:"type"` // Changed from @type
	Level      string          `json:"@level"`
	Message    string          `json:"@message"`
	Module     string          `json:"@module"`
	Timestamp  string          `json:"@timestamp"`
	Diagnostic *DiagnosticInfo `json:"diagnostic,omitempty"`
	Hook       *HookInfo       `json:"hook,omitempty"`
	Change     *ChangeInfo     `json:"change,omitempty"`
}

type DiagnosticRange struct {
	Filename string `json:"filename"`
	Start    struct {
		Line   int `json:"line"`
		Column int `json:"column"`
		Byte   int `json:"byte"`
	} `json:"start"`
	End struct {
		Line   int `json:"line"`
		Column int `json:"column"`
		Byte   int `json:"byte"`
	} `json:"end"`
}

type DiagnosticSnippet struct {
	Context              string        `json:"context"`
	Code                 string        `json:"code"`
	StartLine            int           `json:"start_line"`
	HighlightStartOffset int           `json:"highlight_start_offset"`
	HighlightEndOffset   int           `json:"highlight_end_offset"`
	Values               []interface{} `json:"values"`
}

type DiagnosticInfo struct {
	Severity string             `json:"severity"`
	Summary  string             `json:"summary"`
	Detail   string             `json:"detail"`
	Address  string             `json:"address,omitempty"`
	Range    *DiagnosticRange   `json:"range,omitempty"`
	Snippet  *DiagnosticSnippet `json:"snippet,omitempty"`
}

type HookInfo struct {
	Resource       *ResourceInfo `json:"resource,omitempty"`
	Action         string        `json:"action,omitempty"`
	IDKey          string        `json:"id_key,omitempty"`
	IDValue        string        `json:"id_value,omitempty"`
	ElapsedSeconds float64       `json:"elapsed_seconds,omitempty"`
}

type ResourceInfo struct {
	Addr            string      `json:"addr"`
	Module          string      `json:"module"`
	Resource        string      `json:"resource"`
	ResourceType    string      `json:"resource_type"`
	ResourceName    string      `json:"resource_name"`
	ResourceKey     interface{} `json:"resource_key,omitempty"`
	ImpliedProvider string      `json:"implied_provider,omitempty"`
}

type ChangeInfo struct {
	Resource *ResourceInfo `json:"resource"`
	Action   string        `json:"action"`
}

// Calculate fixed layout heights for apply view
// NOTE: Heights stored here are CONTENT heights (what goes inside boxes).
// Boxes with borders will render as contentHeight + 2 lines on screen.
func (m *modernPlanModel) calculateApplyLayout(terminalHeight int) {
	if m.applyState == nil {
		return
	}

	// Fixed overhead
	headerHeight := 1
	footerHeight := 1

	// Calculate available height for all boxes
	// No safety margin - lipgloss JoinVertical handles spacing correctly
	availableHeight := terminalHeight - headerHeight - footerHeight
	if availableHeight < 10 {
		availableHeight = 10 // absolute minimum
	}

	// Assign fixed values
	m.applyState.headerHeight = headerHeight
	m.applyState.footerHeight = footerHeight

	// Define size tiers - heights here are SCREEN heights (including borders)
	// Each box with a border takes contentHeight + 2 on screen
	// Thresholds are more conservative to ensure fit on real screens
	if availableHeight < 18 {
		// Tiny screen (< 21 total lines) - ultra-compact mode
		// Show only 1 operation on tiny screens
		m.applyState.progressHeight = 0     // Hidden
		m.applyState.currentOpHeight = 5    // 5 lines total -> content 3 (1 title + 1 op = 3 lines)
		m.applyState.errorSummaryHeight = 0 // Hidden
		m.applyState.columnsHeight = 5      // 5 lines total on screen -> content height 3
		// Logs get the rest: availableHeight - (5 + 5) = availableHeight - 10
		logsScreenHeight := availableHeight - 10
		if logsScreenHeight < 4 {
			logsScreenHeight = 4
		}
		m.applyState.logsHeight = logsScreenHeight
	} else if availableHeight < 30 {
		// Small screen (21-32 total lines) - compact mode
		// Target layout: currentOp(8), columns(7), logs(rest)
		m.applyState.progressHeight = 0     // Hidden to save space
		m.applyState.currentOpHeight = 8    // 8 lines total -> content 6 (enough for 2 ops + title)
		m.applyState.errorSummaryHeight = 0 // Hidden to save space
		m.applyState.columnsHeight = 7      // 7 lines total -> content 5
		// Logs: availableHeight - (8 + 7) = availableHeight - 15
		logsScreenHeight := availableHeight - 15
		if logsScreenHeight < 5 {
			logsScreenHeight = 5
		}
		m.applyState.logsHeight = logsScreenHeight
	} else if availableHeight < 45 {
		// Medium screen (32-47 total lines) - balanced mode
		// This covers the 42-row terminal case
		m.applyState.progressHeight = 3     // Show progress bar (important feedback!)
		m.applyState.currentOpHeight = 10   // 10 lines total -> content 8 (enough for 3 ops + title)
		m.applyState.errorSummaryHeight = 0 // Hidden to save space
		m.applyState.columnsHeight = 8      // 8 lines total -> content 6 (reduced from 10)
		// Logs: availableHeight - (3 + 10 + 8) = availableHeight - 21
		logsScreenHeight := availableHeight - 21
		if logsScreenHeight < 8 {
			logsScreenHeight = 8
		}
		m.applyState.logsHeight = logsScreenHeight
	} else {
		// Large screen (47+ total lines) - ideal mode
		m.applyState.progressHeight = 3     // 3 lines total -> content 1
		m.applyState.currentOpHeight = 10   // 10 lines total -> content 8 (enough for 3 ops + title)
		m.applyState.errorSummaryHeight = 4 // 4 lines total -> content 2
		m.applyState.columnsHeight = 12     // 12 lines total -> content 10
		// Logs: availableHeight - (3 + 10 + 4 + 12) = availableHeight - 29
		logsScreenHeight := availableHeight - 29
		if logsScreenHeight < 10 {
			logsScreenHeight = 10
		}
		m.applyState.logsHeight = logsScreenHeight
	}
}

// Initialize apply state from the plan
func (m *modernPlanModel) initApplyState() {
	m.applyState = &applyState{
		startTime:      time.Now(),
		logs:           []logEntry{},
		pending:        []pendingResource{},
		completed:      []completedResource{},
		currentOps:     make(map[string]*currentOperation),
		diagnostics:    make(map[string]*DiagnosticInfo),
		statusLogIndex: make(map[string]int),
		totalResources: m.stats.totalChanges,
		prevOpsCount:   0, // Start with 0, will trigger clear on first operation
	}

	// Calculate initial layout
	m.calculateApplyLayout(m.height)

	// Convert planned resources to pending
	for _, provider := range m.providers {
		for _, service := range provider.services {
			for _, resource := range service.resources {
				// Skip read operations - they don't generate apply events
				if len(resource.Change.Actions) == 1 && resource.Change.Actions[0] == "read" {
					continue
				}
				// A replacement is two apply operations, so it needs two pending
				// entries -- terraform reports a completion hook for each half.
				if isReplaceActions(resource.Change.Actions) {
					deleteOp := pendingResource{
						Address: resource.Address,
						Action:  "delete",
						Type:    resource.Type,
					}
					createOp := pendingResource{
						Address: resource.Address,
						Action:  "create",
						Type:    resource.Type,
					}
					// create_before_destroy runs the create first
					if resource.Change.Actions[0] == "create" {
						m.applyState.pending = append(m.applyState.pending, createOp, deleteOp)
					} else {
						m.applyState.pending = append(m.applyState.pending, deleteOp, createOp)
					}
				} else {
					// Single action (create, update, delete, etc.)
					m.applyState.pending = append(m.applyState.pending, pendingResource{
						Address: resource.Address,
						Action:  resource.Change.Actions[0],
						Type:    resource.Type,
					})
				}
			}
		}
	}

	// Add initial log
	m.applyState.logs = append(m.applyState.logs, logEntry{
		Timestamp: time.Now(),
		Level:     "info",
		Message:   fmt.Sprintf("Starting terraform apply with %d resources", m.applyState.totalResources),
	})
}

// errApplyNotStarted is an apply the user left the screen before it started.
var errApplyNotStarted = errors.New("the plan screen was closed before the apply started; nothing was applied")

// applyRunGate orders the start of the apply process against leaving the
// plan screen. ctx is cancelled when the screen closes before the apply has
// started; once started, the process is left to finish (an apply killed
// halfway leaves its lock and a partial state), and only [s] stops it.
//
// One apply at a time: from begin until its worker ends without starting a
// process, or until the started process has been reaped, the gate is busy
// and a second begin is refused.
type applyRunGate struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	closed  bool
	busy    bool
	cmd     *exec.Cmd
	started bool
	done    chan struct{}
}

// inFlight reports an apply that is preparing or whose process has not been
// reaped yet.
func (g *applyRunGate) inFlight() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.busy
}

// begin claims the gate for one apply. It returns the context the worker
// prepares under and a function the worker calls when it ends; ok is false,
// and nothing is claimed, while another apply is in flight.
func (g *applyRunGate) begin() (ctx context.Context, workerDone func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy {
		return nil, nil, false
	}
	if g.ctx == nil {
		g.ctx, g.cancel = context.WithCancel(context.Background())
	}
	g.busy = true
	g.started = false
	g.cmd = nil
	done := make(chan struct{})
	g.done = done
	var once sync.Once
	return g.ctx, func() {
		once.Do(func() {
			g.mu.Lock()
			if !g.started {
				g.busy = false
			}
			g.mu.Unlock()
			close(done)
		})
	}, true
}

// reaped records that cmd, started through this gate, has been waited for.
func (g *applyRunGate) reaped(cmd *exec.Cmd) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cmd == cmd {
		g.busy = false
		g.started = false
	}
}

// start starts cmd unless the screen has closed. The check and the start
// hold mu, which close also takes.
func (g *applyRunGate) start(cmd *exec.Cmd) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return errApplyNotStarted
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	g.cmd = cmd
	g.started = true
	return nil
}

// close marks the screen as left. Preparation not yet at its start is
// cancelled; a started apply is not touched. After close returns, no apply
// process can start.
func (g *applyRunGate) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	if g.cancel != nil && !g.started {
		g.cancel()
	}
}

// kill stops a started apply ([s]).
func (g *applyRunGate) kill() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cmd != nil && g.cmd.Process != nil {
		_ = g.cmd.Process.Kill()
	}
}

// wait waits, at most timeout, for the current worker to end.
func (g *applyRunGate) wait(timeout time.Duration) {
	g.mu.Lock()
	done := g.done
	g.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// Start terraform apply process
func (m *modernPlanModel) startTerraformApply() tea.Cmd {
	runCtx, workerDone, ok := m.applyRun.begin()
	if !ok {
		return nil
	}
	return func() tea.Msg {
		defer workerDone()
		if runCtx.Err() != nil {
			return applyErrorMsg{err: errApplyNotStarted}
		}
		// Initialize apply state if needed
		if m.applyState == nil {
			m.initApplyState()
		}

		// Build command arguments
		args := []string{"apply", "-json", "-auto-approve"}

		// Where [r] is hidden nothing can be marked; a stray mark must not
		// turn the reviewed plan into an unreviewed apply.
		if m.noReplace {
			m.markedForReplace = map[string]bool{}
		}

		// Add replace flags for marked resources
		for resource := range m.markedForReplace {
			args = append(args, fmt.Sprintf("-replace=%s", resource))
		}

		// Only use plan file if no replacements are marked
		// When using -replace, we need to let terraform create a new plan
		if len(m.markedForReplace) == 0 {
			planFile := m.planFile
			if planFile == "" {
				planFile = "tfplan"
			}
			args = append(args, planFile)
		}

		// A Neon token must outlive the apply.
		if err := ensureActiveNeonSessionFresh(runCtx, io.Discard); err != nil {
			return applyErrorMsg{err: err}
		}

		// Log the command being executed if there are replacements
		if len(m.markedForReplace) > 0 {
			m.sendLogMessage("info", fmt.Sprintf("Running terraform apply with %d resource replacements", len(m.markedForReplace)), "")
			for resource := range m.markedForReplace {
				m.sendLogMessage("info", fmt.Sprintf("  • Replacing: %s", resource), "")
			}
		}

		// Start terraform apply with JSON output
		cmd, err := newTerraformCmd(runCtx, tfConfig, workingDir(), args...)
		if err != nil {
			return applyErrorMsg{err: err}
		}
		// runCtx is cancelled only before the start; should it end later,
		// Terraform gets an interrupt (a clean cancel), never a kill.
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return applyErrorMsg{err: err}
		}
		stderr := newTailBuffer(maxBriefingErrorOutput)
		m.applyState.stderr = stderr
		cmd.Stderr = stderr

		m.applyState.cmd = cmd

		if err := m.applyRun.start(cmd); err != nil {
			return applyErrorMsg{err: err, stderr: stderr.String()}
		}

		// Start parsing JSON output in goroutine; it waits for this worker's
		// own process.
		go m.parseTerraformOutput(stdout, cmd, stderr)

		return applyStartMsg{}
	}
}

// Parse terraform JSON output
func (m *modernPlanModel) parseTerraformOutput(stdout interface{}, cmd *exec.Cmd, stderr *tailBuffer) {
	scanner := bufio.NewScanner(stdout.(interface{ Read([]byte) (int, error) }))

	// Open the debug log. Raw apply -json lines can carry provider values, so
	// it is written only with MEROKU_TUI_DEBUG=1, and redacted.
	debugFile, err := tuiDebugLog("terraform_debug.log")
	if err == nil {
		defer debugFile.Close()
		// Log initial state
		timestamp := time.Now().Format("2006-01-02 15:04:05.000")
		fmt.Fprintf(debugFile, "[%s] [INIT] parseTerraformOutput started, applyState=%v\n", timestamp, m.applyState != nil)
	}

	for scanner.Scan() {
		line := scanner.Text()

		// Write to debug file with timestamp
		if debugFile != nil {
			timestamp := time.Now().Format("2006-01-02 15:04:05.000")
			fmt.Fprintf(debugFile, "[%s] %s\n", timestamp, line)
		}

		var msg TerraformJSONMessage

		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			// Not JSON, treat as plain log
			m.sendLogMessage("info", line, "")
			continue
		}

		// Debug: Log message type
		if debugFile != nil && msg.Type != "" {
			fmt.Fprintf(debugFile, "[%s] [MSG TYPE] %s\n", time.Now().Format("2006-01-02 15:04:05.000"), msg.Type)
		}

		// Process based on message type
		switch msg.Type {
		case "apply_start":
			if debugFile != nil {
				fmt.Fprintf(debugFile, "[%s] [HANDLER] Calling handleApplyStart for %s\n", time.Now().Format("2006-01-02 15:04:05.000"), msg.Hook.Resource.Addr)
			}
			m.handleApplyStart(&msg)
		case "apply_progress":
			m.handleApplyProgress(&msg)
		case "apply_complete":
			m.handleApplyComplete(&msg)
		case "apply_errored":
			m.handleApplyError(&msg)
		case "resource_drift":
			// Handle resource drift messages
			if msg.Hook != nil && msg.Hook.Resource != nil {
				m.sendLogMessage("warning", fmt.Sprintf("Resource drift detected: %s", msg.Hook.Resource.Addr), msg.Hook.Resource.Addr)
			}
		case "diagnostic":
			m.handleDiagnostic(&msg)
		case "provision_start", "provision_progress", "provision_complete", "provision_errored":
			m.handleProvisionMessage(&msg)
		case "refresh_start":
			m.sendLogMessage("info", "Starting refresh...", "")
		case "refresh_complete":
			m.sendLogMessage("info", "Refresh completed", "")
		default:

			// Check if this is an error message by content
			if msg.Message != "" {
				// Use the level from the message
				logLevel := "info"
				if msg.Level != "" {
					logLevel = msg.Level
				}

				// Check for completion patterns in the message
				// NOTE: Completion signals are handled by apply_complete/apply_errored hooks.
				// Text messages are only used for logging, not for progress tracking.
				// Sending resourceCompleteMsg here would cause double-counting.
				if strings.Contains(msg.Message, ": Creation complete after") ||
					strings.Contains(msg.Message, ": Modifications complete after") ||
					strings.Contains(msg.Message, ": Destroy complete after") ||
					strings.Contains(msg.Message, ": Destruction complete after") {
					// Handled by apply_complete hook - just log the message
				} else if msg.Level == "error" ||
					(msg.Message != "" && (strings.Contains(msg.Message, ": Creation errored after") ||
						strings.Contains(msg.Message, ": Modification errored after") ||
						strings.Contains(msg.Message, ": Destruction errored after"))) {
					// Parse the resource address from error message
					if strings.Contains(msg.Message, "errored after") {
						// Override log level to error for these messages
						logLevel = "error"
						// Error completion is handled by apply_errored hook.
						// Only override log level here, don't send duplicate resourceCompleteMsg.
					}
				} else if strings.Contains(msg.Message, ": Still destroying...") ||
					strings.Contains(msg.Message, ": Destroying...") ||
					strings.Contains(msg.Message, ": Still creating...") ||
					strings.Contains(msg.Message, ": Creating...") ||
					strings.Contains(msg.Message, ": Still modifying...") ||
					strings.Contains(msg.Message, ": Modifying...") {
					// Parse in-progress operations (actual apply phase, not planning)
					parts := strings.SplitN(msg.Message, ":", 2)
					if len(parts) >= 1 {
						addr := strings.TrimSpace(parts[0])
						// Remove any remote-exec or other provisioner suffixes
						if strings.Contains(addr, " (") {
							addr = strings.Split(addr, " (")[0]
						}

						// Determine action from message
						action := "update"
						if strings.Contains(msg.Message, "destroy") || strings.Contains(msg.Message, "Destroy") {
							action = "delete"
						} else if strings.Contains(msg.Message, "creat") || strings.Contains(msg.Message, "Creat") {
							action = "create"
						} else if strings.Contains(msg.Message, "modify") || strings.Contains(msg.Message, "Modify") {
							action = "update"
						}

						// Extract elapsed time if present (e.g., "[10s elapsed]")
						elapsedTime := ""
						if strings.Contains(msg.Message, "elapsed]") {
							// Find the pattern [XXs elapsed]
							startIdx := strings.LastIndex(msg.Message, "[")
							endIdx := strings.LastIndex(msg.Message, " elapsed]")
							if startIdx != -1 && endIdx != -1 && startIdx < endIdx {
								elapsedTime = msg.Message[startIdx+1 : endIdx]
							}
						}

						// Always send start message for "Creating/Destroying/Modifying" (without "Still")
						// These indicate a new operation is starting
						if m.applyState != nil {
							isStartMessage := strings.Contains(msg.Message, ": Creating...") ||
								strings.Contains(msg.Message, ": Destroying...") ||
								strings.Contains(msg.Message, ": Modifying...")

							if isStartMessage {
								// New operation starting - add to currentOps map
								m.sendMsg(resourceStartMsg{
									Address: addr,
									Action:  action,
								})
							} else {
								// Update elapsed time for ongoing operation if it exists in map
								m.applyState.mu.Lock()
								if op, exists := m.applyState.currentOps[addr]; exists {
									if elapsedTime != "" {
										op.ElapsedTime = elapsedTime
									}
								} else {
									// No current operation but we have a "Still X" message - start tracking
									m.applyState.mu.Unlock()
									m.sendMsg(resourceStartMsg{
										Address: addr,
										Action:  action,
									})
									// Re-acquire lock for consistent unlock below
									m.applyState.mu.Lock()
								}
								m.applyState.mu.Unlock()
							}
						}
					}
				}

				m.sendLogMessage(logLevel, msg.Message, "")
			}
		}
	}

	// Check if process completed
	err = cmd.Wait()
	m.applyRun.reaped(cmd)
	if err != nil {
		m.sendMsg(applyErrorMsg{err: err, stderr: stderr.String()})
	} else {
		m.sendMsg(applyCompleteMsg{success: true})
	}
}

func (m *modernPlanModel) handleApplyStart(msg *TerraformJSONMessage) {
	// Debug to dedicated file
	if f, err := tuiDebugLog("handleApplyStart.log"); err == nil {
		timestamp := time.Now().Format("2006-01-02 15:04:05.000")
		fmt.Fprintf(f, "[%s] CALLED, msg=%v, hook=%v\n", timestamp, msg != nil, msg != nil && msg.Hook != nil)
		f.Close()
	}

	if msg.Hook == nil || msg.Hook.Resource == nil {
		if f, err := tuiDebugLog("handleApplyStart.log"); err == nil {
			timestamp := time.Now().Format("2006-01-02 15:04:05.000")
			fmt.Fprintf(f, "[%s] Early return: hook=%v, resource=%v\n", timestamp, msg.Hook != nil, msg != nil && msg.Hook != nil && msg.Hook.Resource != nil)
			f.Close()
		}
		return
	}

	addr := msg.Hook.Resource.Addr
	action := msg.Hook.Action
	if action == "" {
		action = m.getResourceAction(addr)
	}
	// Normalize action name (Terraform uses "destroy" in hooks, "delete" in plan)
	action = normalizeAction(action)

	if f, err := tuiDebugLog("handleApplyStart.log"); err == nil {
		timestamp := time.Now().Format("2006-01-02 15:04:05.000")
		fmt.Fprintf(f, "[%s] addr=%s, action=%s, applyState=%v\n", timestamp, addr, action, m.applyState != nil)
		f.Close()
	}

	// Add operation to currentOps map with thread safety
	if m.applyState != nil {
		m.applyState.mu.Lock()
		m.applyState.currentOps[addr] = &currentOperation{
			Address:   addr,
			Action:    action,
			StartTime: time.Now(),
			Status:    "Starting...",
		}
		opsCount := len(m.applyState.currentOps)
		m.applyState.mu.Unlock()

		// Debug: Log that we added currentOp
		if f, err := tuiDebugLog("handleApplyStart.log"); err == nil {
			timestamp := time.Now().Format("2006-01-02 15:04:05.000")
			fmt.Fprintf(f, "[%s] CURRENTOP ADDED: %s (%s), total ops: %d\n", timestamp, addr, action, opsCount)
			f.Close()
		}
	} else {
		// Debug: Log that applyState is nil
		if f, err := tuiDebugLog("handleApplyStart.log"); err == nil {
			timestamp := time.Now().Format("2006-01-02 15:04:05.000")
			fmt.Fprintf(f, "[%s] CANNOT ADD CURRENTOP: applyState is nil!\n", timestamp)
			f.Close()
		}
	}

	if isCertValidationAddress(addr) {
		m.startCertWatch()
	}

	// Also send message for UI update
	m.sendMsg(resourceStartMsg{
		Address: addr,
		Action:  action,
	})
	// Send status log that can be updated when operation completes
	m.sendLogMessageWithFlags("info", fmt.Sprintf("Starting %s on %s...", action, addr), addr, false, true, false)
}

func (m *modernPlanModel) handleApplyProgress(msg *TerraformJSONMessage) {
	if msg.Hook == nil || msg.Hook.Resource == nil {
		return
	}

	addr := msg.Hook.Resource.Addr
	// Calculate progress based on elapsed time
	progress := 0.5
	if msg.Hook.ElapsedSeconds > 0 {
		// Assume most operations complete within 30 seconds
		progress = math.Min(msg.Hook.ElapsedSeconds/30.0, 0.9)
	}

	status := fmt.Sprintf("In progress (%.1fs)", msg.Hook.ElapsedSeconds)

	// Update the operation in the map
	if m.applyState != nil {
		m.applyState.mu.Lock()
		if op, exists := m.applyState.currentOps[addr]; exists {
			op.Progress = progress
			status = withNote(status, op.Note)
			op.Status = status
		}
		m.applyState.mu.Unlock()
	}

	m.sendMsg(resourceProgressMsg{
		Address:  addr,
		Progress: progress,
		Status:   status,
	})
}

func (m *modernPlanModel) handleApplyComplete(msg *TerraformJSONMessage) {
	if msg.Hook == nil || msg.Hook.Resource == nil {
		return
	}

	addr := msg.Hook.Resource.Addr
	action := msg.Hook.Action
	if action == "" {
		action = m.getResourceAction(addr)
	}
	// Normalize action name (Terraform uses "destroy" in hooks, "delete" in plan)
	action = normalizeAction(action)

	// Use elapsed seconds from the message
	duration := time.Duration(msg.Hook.ElapsedSeconds * float64(time.Second))

	// Clear the operation BEFORE deciding whether it counts toward progress.
	//
	// handleApplyStart adds every address it is given, data source reads
	// included, so every address must be removed here too. Returning early for
	// reads used to skip this delete, which left entries like
	// "Reading module.workloads.data.aws_vpc.selected [148s elapsed]" pinned in
	// the Currently Updating panel with a running timer for the rest of the
	// session — long after "Apply complete!" had been logged.
	if m.applyState != nil {
		m.applyState.mu.Lock()
		delete(m.applyState.currentOps, addr)
		m.applyState.mu.Unlock()
	}

	// Data source reads are genuinely not apply progress: they are not in the
	// planned resource count, so emitting resourceCompleteMsg for one would push
	// the counter past its total. Showing them while they run is still useful —
	// a slow data source is worth seeing — so they are displayed and cleared,
	// just not counted.
	if action == "read" {
		return
	}

	m.sendMsg(resourceCompleteMsg{
		Address:  addr,
		Action:   action,
		Success:  true,
		Duration: duration,
	})

	// Include ID in log if available
	idInfo := ""
	if msg.Hook.IDKey != "" && msg.Hook.IDValue != "" {
		idInfo = fmt.Sprintf(" [%s=%s]", msg.Hook.IDKey, msg.Hook.IDValue)
	}

	// Update the existing "Starting" log entry to show completion
	m.sendLogMessageWithFlags("info", fmt.Sprintf("Completed %s on %s (%v)%s", action, addr, duration, idInfo), addr, false, true, true)
}

func (m *modernPlanModel) handleApplyError(msg *TerraformJSONMessage) {
	if msg.Hook == nil || msg.Hook.Resource == nil {
		return
	}

	addr := msg.Hook.Resource.Addr
	action := msg.Hook.Action
	if action == "" {
		action = m.getResourceAction(addr)
	}
	// Normalize action name (Terraform uses "destroy" in hooks, "delete" in plan)
	action = normalizeAction(action)

	// Use elapsed seconds from the message
	duration := time.Duration(msg.Hook.ElapsedSeconds * float64(time.Second))

	// Error message is typically in the main message field
	errorMsg := msg.Message
	if errorMsg == "" {
		errorMsg = "Operation failed"
	}

	// Check for diagnostic information (if available)
	m.applyState.mu.Lock()
	diagnostic := m.applyState.diagnostics[addr]
	errorSummary := ""
	errorDetail := ""
	if diagnostic != nil {
		errorSummary = diagnostic.Summary
		errorDetail = diagnostic.Detail
	}
	// Remove from currentOps map on error
	delete(m.applyState.currentOps, addr)
	m.applyState.mu.Unlock()

	m.sendMsg(resourceCompleteMsg{
		Address:      addr,
		Action:       action,
		Success:      false,
		Error:        errorMsg,
		ErrorSummary: errorSummary,
		ErrorDetail:  errorDetail,
		Duration:     duration,
	})

	// Update the existing "Starting" log entry to show failure
	m.sendLogMessageWithFlags("error", fmt.Sprintf("Failed %s on %s (%v)", action, addr, duration), addr, false, true, true)
	// Diagnostic handler will log additional error details
}

func (m *modernPlanModel) handleDiagnostic(msg *TerraformJSONMessage) {
	if msg.Diagnostic == nil {
		return
	}

	// Debug logging
	if debugFile, err := tuiDebugLog("terraform_debug.log"); err == nil {
		fmt.Fprintf(debugFile, "[DIAGNOSTIC] Received diagnostic:\n")
		fmt.Fprintf(debugFile, "  Address: '%s'\n", msg.Diagnostic.Address)
		fmt.Fprintf(debugFile, "  Severity: %s\n", msg.Diagnostic.Severity)
		fmt.Fprintf(debugFile, "  Summary: %s\n", msg.Diagnostic.Summary)
		fmt.Fprintf(debugFile, "  Detail: %s\n", msg.Diagnostic.Detail)
		debugFile.Close()
	}

	level := "info"

	switch msg.Diagnostic.Severity {
	case "error":
		level = "error"
		// Store diagnostic for later association with failed resource
		if msg.Diagnostic.Address != "" {
			m.applyState.mu.Lock()

			// Debug: log the storage
			if debugFile, err := tuiDebugLog("terraform_debug.log"); err == nil {
				fmt.Fprintf(debugFile, "[DIAGNOSTIC] Storing diagnostic for address: %s\n", msg.Diagnostic.Address)
				debugFile.Close()
			}

			m.applyState.diagnostics[msg.Diagnostic.Address] = msg.Diagnostic

			// Update completed resource with diagnostic details if it already failed
			foundMatch := false
			for i := range m.applyState.completed {
				if m.applyState.completed[i].Address == msg.Diagnostic.Address && !m.applyState.completed[i].Success {
					m.applyState.completed[i].ErrorSummary = msg.Diagnostic.Summary
					m.applyState.completed[i].ErrorDetail = msg.Diagnostic.Detail
					foundMatch = true

					// Debug: log the backfill
					if debugFile, err := tuiDebugLog("terraform_debug.log"); err == nil {
						fmt.Fprintf(debugFile, "[DIAGNOSTIC] Backfilled completed resource at index %d\n", i)
						debugFile.Close()
					}
					break
				}
			}

			// Debug: log if no match found
			if !foundMatch {
				if debugFile, err := tuiDebugLog("terraform_debug.log"); err == nil {
					fmt.Fprintf(debugFile, "[DIAGNOSTIC] No matching completed resource found for: %s\n", msg.Diagnostic.Address)
					debugFile.Close()
				}
			}

			m.applyState.mu.Unlock()
		}
	case "warning":
		level = "warning"
	}

	// Log diagnostic summary with special formatting (red background for errors)
	if msg.Diagnostic.Summary != "" {
		summaryMsg := fmt.Sprintf("Error: %s", msg.Diagnostic.Summary)
		m.sendLogMessageWithFlags(level, summaryMsg, msg.Diagnostic.Address, true, false, false)
	}

	// Log the detail as a separate message if present
	if msg.Diagnostic.Detail != "" {
		m.sendLogMessageWithFlags(level, msg.Diagnostic.Detail, msg.Diagnostic.Address, true, false, false)
	}
}

func (m *modernPlanModel) handleProvisionMessage(msg *TerraformJSONMessage) {
	switch msg.Type {
	case "provision_start":
		m.sendLogMessage("info", "Starting provisioner...", "")
	case "provision_progress":
		// Provisioner output is typically in the message field
		if msg.Message != "" {
			m.sendLogMessage("info", fmt.Sprintf("  %s", msg.Message), "")
		}
	case "provision_complete":
		m.sendLogMessage("info", "Provisioner completed", "")
	case "provision_errored":
		m.sendLogMessage("error", "Provisioner failed", "")
	}
}

func (m *modernPlanModel) sendLogMessage(level, message, resource string) {
	m.sendLogMessageWithFlags(level, message, resource, false, false, false)
}

func (m *modernPlanModel) sendLogMessageWithFlags(level, message, resource string, isDiagnostic, isStatus, isUpdate bool) {
	m.sendMsg(logMsg{
		Level:        level,
		Message:      message,
		Resource:     resource,
		IsDiagnostic: isDiagnostic,
		IsStatus:     isStatus,
		IsUpdate:     isUpdate,
	})
}

func (m *modernPlanModel) getResourceAction(address string) string {
	for _, provider := range m.providers {
		for _, service := range provider.services {
			for _, resource := range service.resources {
				if resource.Address == address && len(resource.Change.Actions) > 0 {
					return resource.Change.Actions[0]
				}
			}
		}
	}
	return "update"
}

// normalizeAction converts Terraform apply hook action names to plan action names
// Terraform uses different names: plan uses "delete", apply hooks use "destroy"
func normalizeAction(action string) string {
	switch action {
	case "destroy":
		return "delete"
	default:
		return action
	}
}

// sendMsg sends a message through the program
func (m *modernPlanModel) sendMsg(msg tea.Msg) {
	if m.program != nil {
		m.program.Send(msg)
	}
}

// tuiDebugEnabled gates the verbose debug logs written by the apply TUI.
//
// These call sites sit in the render and parse hot paths: the apply view alone
// opens and appends to render_debug.log eight times per frame, and the JSON
// parser writes per-message traces. Useful when debugging the TUI, pure
// overhead otherwise. The logs go where openDebugLog puts them.
//
//	MEROKU_TUI_DEBUG=1 meroku ...
var tuiDebugEnabled = os.Getenv(merokuTUIDebugEnv) == "1"

var errTUIDebugDisabled = errors.New("tui debug logging disabled")
