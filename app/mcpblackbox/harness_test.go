// Package mcpblackbox tests "meroku mcp" from the outside: the released
// program, the MCP protocol over stdio, and the files and requests it makes.
package mcpblackbox

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"madappgang.com/meroku/testdata/mcp/lab"
)

// deadline ends a call that does not return.
const deadline = 60 * time.Second

var (
	appDir   string
	programs lab.Programs
)

func TestMain(m *testing.M) { os.Exit(runTests(m)) }

func runTests(m *testing.M) int {
	flag.Parse()
	if !lab.Supported() || testing.Short() {
		fmt.Println("skipped: builds and runs meroku, on macOS and Linux only")
		return 0
	}
	dir, err := os.MkdirTemp("", "mcpblackbox")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	info, ok := debug.ReadBuildInfo()
	race := ok && slices.Contains(info.Settings, debug.BuildSetting{Key: "-race", Value: "true"})
	if appDir, err = filepath.Abs(".."); err == nil {
		programs, err = lab.Build(dir, appDir, race)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// Args are the arguments of a tool call.
type Args = map[string]any

// Refusal is the error object of a call that failed.
type Refusal struct {
	Code     string         `json:"code"`
	Message  string         `json:"message"`
	Details  map[string]any `json:"details"`
	NextStep string         `json:"next_step"`
}

// World is a synthetic project, the cloud it talks to, and an MCP client that is
// connected to "meroku mcp --project-dir <Root>". It starts without
// environments. The embedded lab.Project has Root, Cloud, SetTerraform and
// TerraformCalls.
type World struct {
	*lab.Project
	t       *testing.T
	session *mcp.ClientSession
	server  *exec.Cmd
	output  *safeBuffer
}

type safeBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}

// NewWorld creates a project and starts a server on it.
func NewWorld(t *testing.T) *World {
	t.Helper()
	project, err := lab.NewProject(t.TempDir(), appDir, programs)
	if err != nil {
		t.Fatal(err)
	}
	w := &World{Project: project, t: t, output: &safeBuffer{}}
	t.Cleanup(func() {
		w.StopServer()
		w.Cloud.Close()
		if t.Failed() {
			t.Logf("stderr of the server:\n%s", w.Stderr())
		}
	})
	w.StartServer()
	return w
}

// StartServer starts a server and connects to it. NewWorld has done it once.
func (w *World) StartServer() {
	w.t.Helper()
	w.server = exec.Command(programs.Meroku, "mcp", "--project-dir", w.Root)
	w.server.Env, w.server.Stderr = w.Env, w.output
	client := mcp.NewClient(&mcp.Implementation{Name: "blackbox", Version: "1"}, nil)
	session, err := client.Connect(w.t.Context(), &mcp.CommandTransport{Command: w.server}, nil)
	if err != nil {
		w.t.Fatalf("connecting: %v\n%s", err, w.Stderr())
	}
	w.session = session
}

// StopServer closes the connection and waits until the server has ended.
func (w *World) StopServer() {
	if w.session != nil {
		_ = w.session.Close()
		w.session = nil
	}
}

// Stderr is what the servers wrote to stderr so far.
func (w *World) Stderr() string { return w.output.String() }

// Tools are the tool definitions the server lists.
func (w *World) Tools() []*mcp.Tool {
	w.t.Helper()
	res, err := w.session.ListTools(w.t.Context(), nil)
	if err != nil {
		w.t.Fatal(err)
	}
	return res.Tools
}

// Call calls a tool. It returns the structured answer, and a Refusal when the
// call failed.
func (w *World) Call(tool string, args Args) (map[string]any, *Refusal) {
	w.t.Helper()
	out, refused, err := w.TryCall(tool, args)
	if err != nil {
		w.t.Fatalf("%s: %v", tool, err)
	}
	return out, refused
}

// TryCall is Call for use in other goroutines: it does not end the test.
func (w *World) TryCall(tool string, args Args) (map[string]any, *Refusal, error) {
	ctx, cancel := context.WithTimeout(w.t.Context(), deadline)
	defer cancel()
	res, err := w.session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return nil, nil, err
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return nil, nil, err
	}
	if res.IsError {
		var failed struct{ Error *Refusal }
		if err := json.Unmarshal(data, &failed); err != nil || failed.Error == nil {
			return nil, nil, errors.New("failed without an error object: " + string(data))
		}
		return nil, failed.Error, nil
	}
	out := map[string]any{}
	return out, nil, json.Unmarshal(data, &out)
}

// OK calls a tool that must succeed.
func (w *World) OK(tool string, args Args) map[string]any {
	w.t.Helper()
	out, refused := w.Call(tool, args)
	if refused != nil {
		w.t.Fatalf("%s %v was refused: %+v", tool, args, *refused)
	}
	return out
}

// Refused calls a tool that must fail with this error code.
func (w *World) Refused(code, tool string, args Args) *Refusal {
	w.t.Helper()
	out, refused := w.Call(tool, args)
	if refused == nil {
		w.t.Fatalf("%s %v succeeded, want %s: %v", tool, args, code, out)
	}
	if refused.Code != code {
		w.t.Fatalf("%s %v failed with %s, want %s: %+v", tool, args, refused.Code, code, *refused)
	}
	return refused
}

// Read returns a file of the project; Write replaces one.
func (w *World) Read(name string) string {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.Root, name))
	if err != nil {
		w.t.Fatal(err)
	}
	return string(data)
}

func (w *World) Write(name, text string) {
	w.t.Helper()
	path := filepath.Join(w.Root, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o600)); err != nil {
		w.t.Fatal(err)
	}
}
