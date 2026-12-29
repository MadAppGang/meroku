// Command claudecheck lets a real Claude Code work on a synthetic project with
// meroku's MCP server and no other tool, prints what it did, and checks the
// result. scripts/mcp-claude-check.sh runs it.
//
// AWS, Neon, public DNS and Terraform are those of the lab. meroku gets a whole
// environment of its own, so that nothing of this machine's AWS or Neon settings
// reaches it.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"madappgang.com/meroku/testdata/mcp/lab"
)

const toolPrefix = "mcp__meroku__"

const task = `This project's infrastructure is managed with meroku. Tell me which environments there are and whether they are deployed.

Then add a service called reports to dev. It runs the image registry.example/reports:1.4 on port 8080, with half a CPU, 1 GB of memory and two copies, and it needs the variable LOG_LEVEL set to info. Look at what would change, deploy it, and tell me how it went.

You may create new things without asking me. If anything that exists would be replaced or deleted, stop and tell me instead.`

func main() {
	app := flag.String("app", ".", "source directory of meroku")
	keep := flag.String("keep", "", "directory for the project and the transcript; default is a temporary one")
	model := flag.String("model", "", "model of Claude Code; default is the user's")
	budget := flag.String("max-budget-usd", "3", "what the run may cost")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	if err := run(ctx, *app, *keep, *model, *budget); err != nil {
		fmt.Fprintln(os.Stderr, "claudecheck:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, app, dir, model, budget string) error {
	app, err := filepath.Abs(app)
	if err != nil {
		return err
	}
	if dir == "" {
		if dir, err = os.MkdirTemp("", "meroku-claude-check-"); err != nil {
			return err
		}
		defer os.RemoveAll(dir)
	} else if dir, err = filepath.Abs(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	programs, err := lab.Build(dir, app, false)
	if err != nil {
		return err
	}
	project, err := lab.NewProject(dir, app, programs)
	if err != nil {
		return err
	}
	defer project.Cloud.Close()

	// env -i: Claude Code adds its own environment to a server's.
	server := append(append([]string{"-i"}, project.Env...), programs.MerokuOnline, "mcp", "--project-dir", project.Root)
	if err := deployDev(ctx, server); err != nil {
		return fmt.Errorf("preparing the project: %w", err)
	}
	config, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"meroku": map[string]any{"command": "/usr/bin/env", "args": server}}})
	if err != nil {
		return err
	}
	configFile := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(configFile, config, 0o600); err != nil {
		return err
	}
	if err := askClaude(ctx, project.Root, configFile, filepath.Join(dir, "transcript.jsonl"), model, budget); err != nil {
		return err
	}
	return checkResult(project)
}

// deployDev makes the environment that the agent finds.
func deployDev(ctx context.Context, server []string) error {
	client := mcp.NewClient(&mcp.Implementation{Name: "claudecheck", Version: "1"}, nil)
	command := exec.Command("/usr/bin/env", server...)
	command.Stderr = os.Stderr
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command}, nil)
	if err != nil {
		return err
	}
	defer session.Close()
	call := func(tool string, in map[string]any) (map[string]any, error) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: in})
		if err != nil {
			return nil, err
		}
		out, _ := res.StructuredContent.(map[string]any)
		if res.IsError {
			return nil, fmt.Errorf("%s: %v", tool, out)
		}
		return out, nil
	}
	if _, err := call("env_create", map[string]any{"name": "dev", "project": "example", "aws_profile": lab.Profile, "account_id": lab.Account}); err != nil {
		return err
	}
	for range 2 { // the state backend, then the rest
		plan, err := call("plan", map[string]any{"env": "dev"})
		if err != nil {
			return err
		}
		deploy, err := call("deploy", map[string]any{"plan_id": plan["plan_id"]})
		if err != nil {
			return err
		}
		if deploy["status"] != "succeeded" {
			return fmt.Errorf("deploy: %v", deploy)
		}
	}
	return nil
}

// event is a line of Claude Code's stream-json output.
type event struct {
	Type, Subtype string
	Tools         []string
	Message       struct{ Content json.RawMessage }
	Result        string
	NumTurns      int     `json:"num_turns"`
	Cost          float64 `json:"total_cost_usd"`
	IsError       bool    `json:"is_error"`
}

type content struct {
	Type, Name, Text string
	Input            json.RawMessage
	Content          json.RawMessage
	IsError          bool `json:"is_error"`
}

func askClaude(ctx context.Context, project, config, transcript, model, budget string) error {
	args := []string{
		"-p", "--output-format", "stream-json", "--verbose", "--no-session-persistence",
		"--strict-mcp-config", "--mcp-config", config, "--tools", "", "--allowedTools", toolPrefix + "*",
		"--permission-mode", "default", "--setting-sources", "", "--disable-slash-commands", "--max-budget-usd", budget,
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	claude := exec.CommandContext(ctx, "claude", args...)
	claude.Dir = project
	claude.Stdin = strings.NewReader(task)
	claude.Stderr = os.Stderr
	out, err := claude.StdoutPipe()
	if err != nil {
		return err
	}
	file, err := os.Create(transcript)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := claude.Start(); err != nil {
		return err
	}
	read := func() error {
		lines := bufio.NewReader(out)
		for {
			line, err := lines.ReadBytes('\n')
			if len(line) == 0 {
				return nil
			}
			if _, err := file.Write(line); err != nil {
				return err
			}
			var e event
			if json.Unmarshal(line, &e) != nil {
				continue // the transcript has it
			}
			if e.Type == "system" && e.Subtype == "init" {
				if i := slices.IndexFunc(e.Tools, func(t string) bool { return !strings.HasPrefix(t, toolPrefix) }); i >= 0 {
					return fmt.Errorf("Claude Code has the tool %s, which is not meroku's", e.Tools[i])
				}
			}
			show(e)
			if err != nil {
				return nil
			}
		}
	}
	if err := read(); err != nil {
		return errors.Join(err, claude.Process.Kill(), claude.Wait())
	}
	return claude.Wait()
}

// show prints what a person wants to read of an event.
func show(e event) {
	if e.Type == "result" {
		fmt.Printf("\n== %d turns, %.2f USD, error: %v\n", e.NumTurns, e.Cost, e.IsError)
		return
	}
	var parts []content
	if json.Unmarshal(e.Message.Content, &parts) != nil {
		return // a message that is only a text
	}
	for _, c := range parts {
		switch c.Type {
		case "text":
			fmt.Printf("\n%s\n", c.Text)
		case "tool_use":
			fmt.Printf("\n> %s %s\n", strings.TrimPrefix(c.Name, toolPrefix), c.Input)
		case "tool_result":
			label := "  "
			if c.IsError {
				label = "  ERROR "
			}
			text := string(bytes.ReplaceAll(c.Content, []byte("\\\""), []byte("\"")))
			if len(text) > 700 {
				text = text[:700] + " ..."
			}
			fmt.Printf("%s%s\n", label, text)
		}
	}
}

// checkResult looks at what is deployed, whatever the agent says.
func checkResult(p *lab.Project) error {
	objects, err := p.Cloud.Snapshot()
	if err != nil {
		return err
	}
	var problems []error
	deployed := false
	for name, data := range objects {
		deployed = deployed || strings.HasSuffix(name, ".tfstate") && strings.Contains(data, "registry.example/reports:1.4")
	}
	if !deployed {
		problems = append(problems, errors.New("the service reports is not deployed"))
	}
	for _, r := range p.Cloud.Requests() {
		if r.Unknown {
			problems = append(problems, fmt.Errorf("the lab does not know the request %+v", r))
		}
	}
	if len(problems) == 0 {
		fmt.Println("== the service reports is deployed")
	}
	return errors.Join(problems...)
}
