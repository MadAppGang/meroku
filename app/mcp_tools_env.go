package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"madappgang.com/meroku/yamledit"
)

// The tools that look at environments: env_list and env_status.

// mcpAWSTimeout is how long a tool that only looks waits for AWS.
const mcpAWSTimeout = 20 * time.Second

func envTools() ([]mcpTool, error) {
	return []mcpTool{
		{
			Name:  "env_list",
			Title: "List environments",
			Description: "Lists the environments of the project: name, AWS profile, region, whether it is production, and the schema version of its YAML file. " +
				"problem says why a file cannot be used. Reads local files only.",
			Annotations: mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
			Run:         envList,
		},
		{
			Name:  "env_status",
			Title: "Environment status",
			Description: "Shows one environment: whether its settings are valid and what is worth fixing in them, what is deployed, who has its Terraform state locked, " +
				"and its running and last plan or deploy. Reads the Terraform state from AWS with the environment's own profile and changes nothing. " +
				"When AWS cannot be read, deployed.state is unknown and deployed.reason says what to do.",
			Input:       schemaFields{envArgument()},
			Required:    []string{"env"},
			Annotations: mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(true)},
			Run:         envStatus,
		},
	}, nil
}

func envArgument() schemaField {
	return schemaField{Name: "env", Schema: &schemaNode{Type: "string", Description: "Name of the environment, as env_list shows it, such as dev."}}
}

type mcpEnv struct {
	Name             string  `json:"name"`
	Project          string  `json:"project"`
	IsProd           bool    `json:"is_prod"`
	Region           string  `json:"region"`
	AWSProfile       string  `json:"aws_profile"`
	File             string  `json:"file"` // relative to the project
	SchemaVersion    int     `json:"schema_version"`
	MigrationPending bool    `json:"migration_pending"`
	Problem          *string `json:"problem"`

	usable bool
}

type envListResult struct {
	ProjectDir   string   `json:"project_dir"`
	Environments []mcpEnv `json:"environments"`
}

func envList(_ context.Context, c *mcpCall) (interface{}, error) {
	envs, err := listMCPEnvs(c.root)
	if err != nil {
		return nil, err
	}
	return envListResult{ProjectDir: c.root, Environments: envs}, nil
}

// envYAMLPlaces are where an environment's YAML can be, relative to the
// project, in the order they are used. meroku does not read .yml.
var envYAMLPlaces = []struct{ dir, ext string }{{"", ".yaml"}, {"project", ".yaml"}, {"", ".yml"}, {"project", ".yml"}}

// listMCPEnvs lists every file of the project that is meant as an environment,
// sorted by name. A name that is used twice is listed once.
func listMCPEnvs(root string) ([]mcpEnv, error) {
	files := map[string][]string{}
	for _, place := range envYAMLPlaces {
		entries, err := os.ReadDir(filepath.Join(root, place.dir))
		if err != nil {
			if place.dir != "" {
				continue // there need not be a project/
			}
			return nil, err
		}
		for _, e := range entries {
			name, isYAML := strings.CutSuffix(e.Name(), place.ext)
			if isYAML && !e.IsDir() && name != "" && name != "dns" && !strings.HasPrefix(name, ".") {
				files[name] = append(files[name], path.Join(place.dir, e.Name()))
			}
		}
	}

	envs := []mcpEnv{}
	for name, found := range files {
		if e, ok := readMCPEnv(root, name, found); ok {
			envs = append(envs, e)
		}
	}
	slices.SortFunc(envs, func(a, b mcpEnv) int { return strings.Compare(a.Name, b.Name) })
	return envs, nil
}

// reEnvKeys finds the two keys every environment has in a file that cannot be
// decoded.
var reEnvKeys = []*regexp.Regexp{regexp.MustCompile(`(?m)^project\s*:`), regexp.MustCompile(`(?m)^env\s*:`)}

// readMCPEnv describes environment name from the first of its files. ok is
// false for a YAML file that is something else.
func readMCPEnv(root, name string, files []string) (e mcpEnv, ok bool) {
	e = mcpEnv{Name: name, File: files[0]}
	text, err := os.ReadFile(filepath.Join(root, files[0]))
	if err != nil {
		return e, false
	}
	data, err := yamledit.Decode(text)
	switch {
	case err == nil && !looksLikeEnvironmentData(text),
		err != nil && slices.ContainsFunc(reEnvKeys, func(re *regexp.Regexp) bool { return !re.Match(text) }):
		return e, false
	}

	var problems []string
	if err == nil {
		e.Project, e.Region, e.AWSProfile = scalarText(data["project"]), scalarText(data["region"]), scalarText(data["aws_profile"])
		e.IsProd, _ = data["is_prod"].(bool)
		e.SchemaVersion = detectSchemaVersion(data)
		e.MigrationPending = e.SchemaVersion < CurrentSchemaVersion
		_, err = loadEnvMapFromBytes(text, name)
	}
	if err != nil {
		problems = append(problems, envFileError(name, text).Error()+".")
	}
	if !validMCPEnvName(name) {
		problems = append(problems, "The name cannot be used here: a name starts with a letter or a digit, and has at most 64 letters, digits, dots, hyphens and underscores.")
	}
	if strings.HasSuffix(e.File, ".yml") {
		problems = append(problems, fmt.Sprintf("meroku does not read .yml files. Rename it to %s.", strings.TrimSuffix(e.File, "yml")+"yaml"))
	}
	e.usable = len(problems) == 0
	if len(files) > 1 {
		problems = append(problems, fmt.Sprintf("%s has the same name and is not used.", strings.Join(files[1:], " and ")))
	}
	if len(problems) > 0 {
		text := strings.Join(problems, " ")
		e.Problem = &text
	}
	return e, true
}

var reMCPEnvName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// validMCPEnvName is stricter than validEnvName: the name becomes part of run
// ids and of paths, and it comes from an agent.
func validMCPEnvName(name string) bool {
	return reMCPEnvName.MatchString(name) && !strings.Contains(name, "..") && name != "dns"
}

// findEnv reads the YAML of environment name.
func (s *mcpServer) findEnv(name string) (envFile, error) {
	if validMCPEnvName(name) {
		f, err := readProjectEnvFile(s.root, name)
		if err == nil && s.isEnvPath(f.Path) {
			return f, nil
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return envFile{}, err
		}
	}
	envs, err := listMCPEnvs(s.root)
	if err != nil {
		return envFile{}, err
	}
	names := []string{}
	for _, e := range envs {
		if e.usable {
			names = append(names, e.Name)
		}
	}
	return envFile{}, &toolError{Code: codeEnvNotFound, Message: fmt.Sprintf("there is no environment %q in this project", name),
		Details: map[string]interface{}{"environments": names}, NextStep: "Use one of the names in environments."}
}

// isEnvPath refuses a symlink that leads out of the project, and a name in
// another case, which some file systems open too: locks and runs go by name.
func (s *mcpServer) isEnvPath(file string) bool {
	entries, err := os.ReadDir(filepath.Dir(file))
	if err != nil || !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == filepath.Base(file) }) {
		return false
	}
	real, err := filepath.EvalSymlinks(file)
	return err == nil && slices.Contains([]string{s.root, filepath.Join(s.root, "project")}, filepath.Dir(real))
}

// loadEnv reads the YAML of environment name and its settings in the current
// schema, and makes the call mask its secrets. The file is returned also when
// its settings cannot be read.
func (c *mcpCall) loadEnv(name string) (envFile, map[string]interface{}, error) {
	f, err := c.findEnv(name)
	if err != nil {
		return envFile{}, nil, err
	}
	secrets, keep, err := envFileSecrets(f.Data, name)
	if err != nil {
		return f, nil, envFileError(name, f.Data)
	}
	c.mask.add(secrets, keep...)
	data, err := loadEnvMapFromBytes(f.Data, name)
	if err != nil {
		return f, nil, envFileError(name, f.Data)
	}
	return f, data, nil
}

type envStatusResult struct {
	Config     envConfigStatus `json:"config"`
	Deployed   envDeployed     `json:"deployed"`
	StateLock  *envStateLock   `json:"state_lock"`
	CurrentRun *runSummaryView `json:"current_run"`
	LastRun    *runSummaryView `json:"last_run"`
	Busy       *envBusy        `json:"busy"`
}

type envConfigStatus struct {
	Digest string `json:"digest"`
	// Error is why meroku would refuse to generate.
	Error    *string         `json:"error"`
	Warnings []ConfigWarning `json:"warnings"`
}

type envDeployed struct {
	State            string  `json:"state"` // deployed, not_deployed or unknown
	Resources        *int    `json:"resources"`
	TerraformVersion *string `json:"terraform_version"`
	Serial           *int64  `json:"serial"`
	Reason           *string `json:"reason"`
}

type envStateLock struct {
	ID          string `json:"id"`
	Who         string `json:"who"`
	Created     string `json:"created"`
	HolderAlive string `json:"holder_alive"` // yes, no or unknown
}

type envBusy struct {
	Surface   string  `json:"surface"`
	RunID     *string `json:"run_id"`
	PID       *int    `json:"pid"`
	StartedAt *string `json:"started_at"`
}

func envStatus(ctx context.Context, c *mcpCall) (interface{}, error) {
	var in struct {
		Env string `json:"env"`
	}
	if err := c.decode(&in); err != nil {
		return nil, err
	}
	f, data, err := c.loadEnv(in.Env)
	out := envStatusResult{Config: envConfigStatus{Warnings: []ConfigWarning{}}}
	var refused *toolError
	switch {
	case errors.As(err, &refused) && refused.Code == codeValidationFailed:
		// The rest of the status does not depend on the settings.
		out.Config.Digest, out.Config.Error = f.Digest.String(), &refused.Message
		out.Deployed = unknownDeployment("The settings cannot be read, so the place of the state is not known.")
	case err != nil:
		return nil, err
	default:
		out.Config = c.configStatus(in.Env, f, data)
		out.Deployed, out.StateLock = c.deployed(ctx, in.Env)
	}

	runs, err := c.runs.runs(in.Env)
	if err != nil {
		return nil, err
	}
	for _, st := range runs {
		into := &out.LastRun
		if !st.Status.ended() || st.TerraformRunning {
			into = &out.CurrentRun
		}
		if *into == nil {
			view, _, err := c.runSummary(st)
			if err != nil {
				return nil, err
			}
			*into = &view
		}
	}

	owner, busy, err := envLockHolder(c.root, in.Env)
	if err != nil {
		return nil, err
	}
	if busy {
		out.Busy = busyView(owner)
	}
	return out, nil
}

func busyView(owner envLockOwner) *envBusy {
	if owner.PID == 0 {
		return &envBusy{Surface: "unknown"}
	}
	started := owner.StartedAt.UTC().Format(time.RFC3339)
	busy := &envBusy{Surface: owner.Surface, PID: &owner.PID, StartedAt: &started}
	if owner.RunID != "" {
		busy.RunID = &owner.RunID
	}
	return busy
}

// configStatus validates the settings as generate does, and writes nothing. It
// uses data up.
func (c *mcpCall) configStatus(env string, f envFile, data map[string]interface{}) envConfigStatus {
	in := webWarningInputs(env)
	in.EnvFile = f.Path
	warnings, refusal := checkEnvMap(data, in)
	out := envConfigStatus{Digest: f.Digest.String(), Warnings: c.maskWarnings(warnings)}
	if refusal != nil {
		text := c.mask.text(refusal.Error())
		out.Error = &text
	}
	return out
}

func (c *mcpCall) maskWarnings(warnings []ConfigWarning) []ConfigWarning {
	out := make([]ConfigWarning, len(warnings))
	for i, w := range warnings {
		w.Title, w.Detail = c.mask.text(w.Title), c.mask.text(w.Detail)
		out[i] = w
	}
	return out
}

func unknownDeployment(reason string) envDeployed {
	return envDeployed{State: "unknown", Reason: &reason}
}

// deployed reads the Terraform state of an environment and its lock.
func (c *mcpCall) deployed(ctx context.Context, env string) (envDeployed, *envStateLock) {
	e, err := loadEnvOfRoot(c.root, env)
	if err != nil {
		return unknownDeployment(c.mask.text(err.Error())), nil
	}
	// Without a profile the AWS SDK would take the credentials of the shell.
	if e.AWSProfile == "" {
		return unknownDeployment("aws_profile is not set. Set it with config_set_environment."), nil
	}
	if e.StateBucket == "" || e.StateFile == "" {
		return unknownDeployment("state_bucket or state_file is not set."), nil
	}
	ctx, stop := context.WithTimeout(ctx, mcpAWSTimeout)
	defer stop()

	var out envDeployed
	state, err := defaultRemoteStateLookup(ctx, e)
	switch {
	case errors.Is(err, errRemoteStateAbsent):
		out.State = "not_deployed"
	case err != nil:
		return unknownDeployment(c.awsReason("The Terraform state could not be read", e, err)), nil
	default:
		out = envDeployed{State: "deployed", Resources: &state.ManagedCount, TerraformVersion: &state.TerraformVersion, Serial: &state.Serial}
		if state.ManagedCount == 0 {
			out.State = "not_deployed"
		}
	}

	report, err := inspectStateLock(ctx, e)
	if err != nil {
		reason := c.awsReason("The lock of the Terraform state could not be read", e, err)
		out.Reason = &reason
		return out, nil
	}
	if report == nil {
		return out, nil
	}
	alive := map[lockLiveness]string{lockAlive: "yes", lockDead: "no"}[report.Holder.Liveness]
	if alive == "" {
		alive = "unknown"
	}
	return out, &envStateLock{ID: report.Lock.ID, Who: report.Lock.Who, Created: report.Lock.Created, HolderAlive: alive}
}

// awsReason is one text of a failed AWS call and what to do about it.
func (c *mcpCall) awsReason(what string, e Env, err error) string {
	failure := asConfigToolError(awsToolError(e, err))
	text := what + ": " + strings.TrimSuffix(c.mask.text(failure.Message), ".") + "."
	if failure.NextStep != "" {
		text += " " + failure.NextStep
	}
	return text
}
