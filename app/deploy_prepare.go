package main

// deploy_prepare.go is a deploy or a destroy in three parts. prepareEnv makes
// the local files ready, nextStage finds what has to be deployed next, and
// applyStage does it. Only applyStage changes AWS, Neon or Terraform state, and
// only what the stage it is given names. None of them asks a question or starts
// a login: what a person has to do is an error that says so.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	"gopkg.in/yaml.v2"

	"madappgang.com/meroku/yamledit"
)

// Codes of the errors a preparation or a stage ends with.
const (
	codeAWSAccountMismatch      = "aws_account_mismatch"
	codeAWSError                = "aws_error"
	codeAWSIdentityMissing      = "aws_identity_missing"
	codeAWSLoginRequired        = "aws_login_required"
	codeCommentsWouldBeLost     = "comments_would_be_lost"
	codeConfigChangeNeeded      = "config_change_needed"
	codeDNSDelegationRequired   = "dns_delegation_required"
	codeInfrastructureMissing   = "infrastructure_missing"
	codeInfrastructureOutdated  = "infrastructure_outdated"
	codeNeedsPerson             = "needs_person"
	codeNotDeployed             = "not_deployed"
	codePlanStale               = "plan_stale"
	codeStateLocked             = "state_locked"
	codeTerraformFailed         = "terraform_failed"
	codeWorkspaceNotSupported   = "workspace_not_supported"
	codeYAMLUnsupported         = "yaml_unsupported"
	updateInfrastructureCommand = "meroku update"
)

// deployPolicy says what a preparation is for and what it may do.
type deployPolicy struct {
	Destroy bool
	// AllowCommentLoss lets a schema migration drop comments of the YAML.
	AllowCommentLoss bool
	// Child is how the Terraform children that can run for long are started.
	Child tfChildOptions
	// Say prints what such a child wrote, once it has ended. Nil prints each
	// line as it comes.
	Say func(lines []string)
}

// preparedEnv is an environment whose local files are ready for a stage.
type preparedEnv struct {
	Root string // project root, the working directory
	Name string
	Dir  string // env/<env>, absolute
	Env  Env
	// YAML is the environment's file as it was right before prepareEnv loaded
	// Env from it.
	YAML envFile
	// Migrated: the YAML was brought to the current schema, with MigrationNotes.
	Migrated       bool
	MigrationNotes []migrationNote
	// BackendMissing are the parts of the state backend that do not exist yet.
	// With any, nothing was generated and Terraform was not initialised.
	BackendMissing []stageItem
	// Warnings are checks that could not be made.
	Warnings []string
	// NeonConnections are the connections whose credentials the plan of the
	// main or destroy stage needs, and its apply again. nextStage sets it.
	NeonConnections []NeonConnectionState

	policy  deployPolicy
	out     io.Writer
	neon    *neonRun // nil without Neon
	cleanup []func()
}

// Close deletes the files that exist only while a stage is planned and ends the
// Neon session.
func (p *preparedEnv) Close() {
	for i := len(p.cleanup) - 1; i >= 0; i-- {
		p.cleanup[i]()
	}
	p.cleanup = nil
}

func (p *preparedEnv) onClose(fn func()) { p.cleanup = append(p.cleanup, fn) }

// Kinds of a stageItem.
const (
	itemS3Bucket      = "s3_bucket"
	itemDynamoDBTable = "dynamodb_table"
	itemNeonObject    = "neon_object"
	itemStateAddress  = "state_address"
)

// stageItem is one thing that a stage without a Terraform plan creates, or
// releases from state.
type stageItem struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	ID     string `json:"id,omitempty"`
	Region string `json:"region,omitempty"`
}

// stage is one step of a deploy or a destroy.
type stage struct {
	Name planStage
	// Targets limit the Terraform plan of the stage. Empty is everything.
	Targets []string
	// Items are what a stage without a Terraform plan does.
	Items []stageItem
	// Confirm: a person has to agree, whatever the Terraform plan says.
	Confirm bool
	// More: another stage follows.
	More bool
	// NeonPhase is which release a neon_release stage makes.
	NeonPhase string

	// release is the release behind Items when this process computed it.
	release *neonReleaseJob
	// replacesZone is the zone that leaves state before another is imported.
	replacesZone string
}

// planOptions are the options of the stage's Terraform plan.
func (s stage) planOptions(dir string) planOptions {
	destroy := s.Name == stageDestroy
	// A destroy does not refresh: reading an object that is already gone
	// would stop it.
	return planOptions{Dir: dir, Targets: s.Targets, Destroy: destroy, NoRefresh: destroy}
}

// stageRunner is how the caller of applyStage does its part.
type stageRunner struct {
	// Terraform applies the stage's Terraform plan.
	Terraform func(ctx context.Context, o planOptions) error
	// Claim is called once in a stage without a Terraform plan, after every
	// check of applyStage. It makes the first change itself, by calling change,
	// so nothing comes between the claim and the change. Its error stops the
	// stage. Nil is no claim. In the other stages the first change is the start
	// of Terraform, which is the part of the function above.
	Claim func(change func() error) error
}

// loadEnvOfRoot loads environment name of the project at root, migrated in
// memory only, with the identity of this session. Only a YAML inside root is
// read.
func loadEnvOfRoot(root, name string) (Env, error) {
	f, err := readProjectEnvFile(root, name)
	if err != nil {
		return Env{}, err
	}
	m, err := loadEnvMapFromBytes(f.Data, f.Path)
	if err != nil {
		return Env{}, err
	}
	data, err := yaml.Marshal(m)
	if err != nil {
		return Env{}, fmt.Errorf("error marshaling %s: %w", f.Path, err)
	}
	var e Env
	if err := yaml.Unmarshal(data, &e); err != nil {
		return Env{}, fmt.Errorf("error reading %s: %w", f.Path, err)
	}
	applySessionIdentity(name, &e)
	return e, nil
}

// prepareEnv brings env's YAML to the current schema, checks that this machine
// works on the right account and state, generates env/<env>/ and initialises
// Terraform there. It writes local files only. root must be the working
// directory. Close the result, also after an error.
func prepareEnv(ctx context.Context, root, env string, policy deployPolicy, out io.Writer) (*preparedEnv, error) {
	p, err := newPreparedEnv(root, env, policy, out)
	if err != nil {
		return p, err
	}
	if err := p.migrate(); err != nil {
		return p, err
	}
	if err := p.checkTarget(ctx); err != nil {
		return p, err
	}
	if p.BackendMissing, err = missingStateBackend(ctx, p.Env); err != nil {
		return p, awsToolError(p.Env, err)
	}
	if len(p.BackendMissing) > 0 {
		if policy.Destroy {
			return p, notDeployedError(p.Name)
		}
		return p, nil
	}
	if err := p.generate(ctx); err != nil {
		return p, err
	}
	if err := removeStageFiles(p.Dir); err != nil {
		return p, err
	}
	if _, err := ensureTerraformForEnv(ctx, terraformRefForEnv(p.Env), out); err != nil {
		return p, p.toolError(&terraformStepError{Err: err})
	}
	if err := p.checkStateLock(ctx); err != nil {
		return p, err
	}
	if policy.Destroy {
		state, err := readTerraformStateVersion(ctx, p.Env)
		if err != nil {
			return p, p.toolError(err)
		}
		if !state.Exists {
			return p, notDeployedError(p.Name)
		}
	}
	// Terraform init in a directory with the Neon provider needs no login, but
	// a missing one is known now, before the slow part.
	if isNeonRun(p.Env, p.Dir) {
		if err := p.beginNeon(ctx); err != nil {
			return p, err
		}
	}
	if err := p.init(ctx); err != nil {
		return p, err
	}
	if p.neon == nil && neonStateMayExist(p.Dir) {
		if err := checkNeonTerraform(ctx, p.Env, out); err != nil {
			return p, p.toolError(err)
		}
		if err := p.beginNeon(ctx); err != nil {
			return p, err
		}
	}
	return p, nil
}

// loadPreparedEnv is env as an earlier prepareEnv left it, for applying a stage
// that was planned then. It migrates, generates and initialises nothing.
// connections are the ones recorded with the plan. Close the result, also after
// an error.
func loadPreparedEnv(ctx context.Context, root, env string, connections []NeonConnectionState, policy deployPolicy, out io.Writer) (*preparedEnv, error) {
	p, err := newPreparedEnv(root, env, policy, out)
	if err != nil {
		return p, err
	}
	if p.Env, err = loadEnvOfRoot(root, env); err != nil {
		return p, &toolError{Code: codeValidationFailed, Message: err.Error()}
	}
	if err := p.checkTarget(ctx); err != nil {
		return p, err
	}
	if p.BackendMissing, err = missingStateBackend(ctx, p.Env); err != nil {
		return p, awsToolError(p.Env, err)
	}
	if len(p.BackendMissing) > 0 {
		return p, nil
	}
	if _, err := ensureTerraformForEnv(ctx, terraformRefForEnv(p.Env), out); err != nil {
		return p, p.toolError(&terraformStepError{Err: err})
	}
	if err := p.checkStateLock(ctx); err != nil {
		return p, err
	}
	p.NeonConnections = connections
	if len(connections) == 0 && !isNeonRun(p.Env, p.Dir) && !neonStateMayExist(p.Dir) {
		return p, nil
	}
	if err := p.beginNeon(ctx); err != nil {
		return p, err
	}
	if len(connections) > 0 {
		if err := p.neon.useConnections(ctx, connections); err != nil {
			return p, p.toolError(err)
		}
	}
	return p, nil
}

func newPreparedEnv(root, env string, policy deployPolicy, out io.Writer) (*preparedEnv, error) {
	p := &preparedEnv{Root: root, Name: env, policy: policy, out: out}
	if err := validEnvName(env); err != nil {
		return p, &toolError{Code: codeEnvNotFound, Message: err.Error(), NextStep: "Call env_list."}
	}
	if err := requireWorkingDirectory(root); err != nil {
		return p, err
	}
	dir, err := filepath.Abs(filepath.Join(root, "env", env))
	if err != nil {
		return p, err
	}
	p.Dir = dir
	resetNeonStateCache()
	beginTerraformOperation()
	return p, nil
}

// migrate writes the YAML at the current schema version, if it is older, and
// loads it. A file that somebody changes in the meantime is read and checked
// again, once.
func (p *preparedEnv) migrate() error {
	err := p.writeMigration()
	var changed *yamledit.ChangedError
	if errors.As(err, &changed) {
		err = p.writeMigration()
	}
	if err != nil {
		return err
	}
	if p.YAML, err = readProjectEnvFile(p.Root, p.Name); err != nil {
		return err
	}
	if p.Env, err = loadEnvOfRoot(p.Root, p.Name); err != nil {
		return &toolError{Code: codeValidationFailed, Message: err.Error()}
	}
	return nil
}

// writeMigration writes the migration that is due. What is written is what was
// checked: a file with other content than the one read here is a
// *yamledit.ChangedError.
func (p *preparedEnv) writeMigration() error {
	f, err := readProjectEnvFile(p.Root, p.Name)
	if errors.Is(err, os.ErrNotExist) {
		return &toolError{Code: codeEnvNotFound, Message: fmt.Sprintf("there is no environment %q in this project", p.Name), NextStep: "Call env_list."}
	}
	if err != nil {
		return err
	}
	m, err := f.migrate(io.Discard)
	var ambiguous *yamledit.AmbiguousError
	var unsupported *yamledit.UnsupportedError
	switch {
	case errors.As(err, &ambiguous):
		return &toolError{Code: codeYAMLAmbiguous, Message: fmt.Sprintf("%s: %v", f.Path, err),
			Details: map[string]interface{}{"line": ambiguous.Line}, NextStep: "A person has to correct the file."}
	case errors.As(err, &unsupported):
		return &toolError{Code: codeYAMLUnsupported, Message: fmt.Sprintf("%s needs a migration that cannot keep its formatting: %v. Nothing was written.", f.Path, err),
			Details:  map[string]interface{}{"reason": unsupported.Reason, "line": unsupported.Line},
			NextStep: fmt.Sprintf("A person can migrate the file, without its comments, with: meroku generate %s", p.Name)}
	case err != nil:
		return &toolError{Code: codeValidationFailed, Message: err.Error()}
	}
	if !m.Change.changed() {
		return nil
	}
	masked, err := maskedComments(f, p.Name, m.Change.Lost)
	if err != nil {
		return err
	}
	if len(m.Change.Lost) > 0 && !p.policy.AllowCommentLoss {
		lost := make([]map[string]interface{}, 0, len(m.Change.Lost))
		for i, c := range m.Change.Lost {
			lost = append(lost, map[string]interface{}{"line": c.Line, "text": masked[i]})
		}
		return &toolError{Code: codeCommentsWouldBeLost,
			Message:  fmt.Sprintf("the migration of %s to the current schema would drop %d comment(s). Nothing was written.", f.Path, len(lost)),
			Details:  map[string]interface{}{"comments": lost},
			NextStep: "Send the call again with allow_comment_loss: true. The backup keeps the comments."}
	}
	backup, err := m.Change.write(envWriteOptions{Backup: true})
	if err != nil {
		return err
	}
	fmt.Fprintf(p.out, "Migrated %s to schema v%d. Backup: %s\n", f.Path, CurrentSchemaVersion, backup)
	for i, c := range m.Change.Lost {
		fmt.Fprintf(p.out, "  dropped with its setting, line %d: %s\n", c.Line, masked[i])
	}
	p.Migrated, p.MigrationNotes = true, m.Notes
	return nil
}

// maskedComments are the texts of comments of f. A comment can hold a setting
// that was switched off, and its value.
func maskedComments(f envFile, env string, comments []yamledit.LostComment) ([]string, error) {
	if len(comments) == 0 {
		return nil, nil
	}
	secrets, keep, err := envFileSecrets(f.Data, env)
	if err != nil {
		return nil, envFileError(env, f.Data)
	}
	masked, err := maskEnvText(f.Data, newTextMask(secrets, keep...))
	if err != nil {
		return nil, envFileError(env, f.Data)
	}
	out := make([]string, 0, len(comments))
	for _, c := range comments {
		out = append(out, masked.comment(c.Line, c.Text))
	}
	return out, nil
}

// checkTarget refuses an environment whose account, region or workspace is not
// the one this machine would work on, or whose last apply could not save its
// state.
func (p *preparedEnv) checkTarget(ctx context.Context) error {
	var missing []string
	for _, field := range []struct{ name, value string }{
		{"aws_profile", p.Env.AWSProfile}, {"account_id", p.Env.AccountID}, {"region", p.Env.Region},
	} {
		if field.value == "" {
			missing = append(missing, field.name)
		}
	}
	if len(missing) > 0 {
		return &toolError{Code: codeAWSIdentityMissing,
			Message:  fmt.Sprintf("%s.yaml does not set %s", p.Name, strings.Join(missing, ", ")),
			Details:  map[string]interface{}{"fields": missing},
			NextStep: "config_set_environment sets aws_profile. A person sets account_id and region in the YAML."}
	}
	if ws := terraformSelectedWorkspace(); ws != "default" {
		return workspaceError(fmt.Sprintf("TF_WORKSPACE selects the Terraform workspace %q", ws))
	}
	if err := checkTerraformWorkspace(p.Dir); err != nil {
		return workspaceError(err.Error())
	}

	cfg, err := terraformAWSIdentityFor(p.Env).loadConfig(ctx)
	if err != nil {
		return awsToolError(p.Env, err)
	}
	account, err := awsAccountOf(ctx, cfg)
	if err != nil {
		return awsToolError(p.Env, fmt.Errorf("asking AWS for the account of profile %s: %w", p.Env.AWSProfile, err))
	}
	if account != p.Env.AccountID {
		return &toolError{Code: codeAWSAccountMismatch,
			Message:  fmt.Sprintf("profile %s belongs to account %s, and %s.yaml says %s", p.Env.AWSProfile, account, p.Name, p.Env.AccountID),
			Details:  map[string]interface{}{"expected": p.Env.AccountID, "actual": account},
			NextStep: "Set the right aws_profile with config_set_environment, or have a person correct account_id."}
	}
	// Asked again for every Terraform child, and here before anything is done.
	if err := checkTerraformAccount(ctx, p.Env, terraformChildEnvironment(childEnv(), p.Env, "")); err != nil {
		return err
	}
	return p.checkStateSaved(ctx)
}

func workspaceError(message string) error {
	return &toolError{Code: codeWorkspaceNotSupported, Message: message,
		NextStep: "Unset TF_WORKSPACE and select the default workspace. Other workspaces work only in the meroku terminal UI."}
}

// checkStateSaved refuses an environment with a state file that an apply could
// not store: a plan would propose what that apply has created already. It is
// also the check to make after an apply.
func (p *preparedEnv) checkStateSaved(ctx context.Context) error {
	const name = "errored.tfstate"
	if _, err := os.Lstat(filepath.Join(p.Dir, name)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	// The command names the binary this environment needs. Without one it says
	// "terraform", so the reason it could not be found does not matter here.
	command := terraformShellCommand(p.Dir, []string{"AWS_PROFILE=" + p.Env.AWSProfile, "AWS_REGION=" + p.Env.Region}, "terraform", "state", "push", name)
	if res, err := ensureTerraformForEnv(ctx, terraformRefForEnv(p.Env), io.Discard); err == nil {
		command = terraformHintCommand(res, "state", "push", name)
	}
	return &toolError{Code: codeStateNotSaved,
		Message:  fmt.Sprintf("Terraform could not store the state of %s after an apply and left it in env/%s/%s", p.Name, p.Name, name),
		Details:  map[string]interface{}{"command": command},
		NextStep: fmt.Sprintf("A person has to store it with: %s — and then delete the file.", command)}
}

func (p *preparedEnv) checkStateLock(ctx context.Context) error {
	report, err := inspectStateLock(ctx, p.Env)
	if err != nil {
		return awsToolError(p.Env, err)
	}
	if report == nil {
		return nil
	}
	alive := map[lockLiveness]interface{}{lockAlive: true, lockDead: false}[report.Holder.Liveness]
	return stateLockedToolError(p.Name, report.Lock, report.UnlockCommand, alive)
}

// stateLockedToolError is a state somebody else has locked. alive is true, false or
// nil when it is not known.
func stateLockedToolError(env string, lock stateLock, unlock string, alive interface{}) *toolError {
	return &toolError{Code: codeStateLocked,
		Message: fmt.Sprintf("the Terraform state of %s is locked by %s since %s (%s)", env, lock.Who, lock.Created, lock.Operation),
		Details: map[string]interface{}{"id": lock.ID, "who": lock.Who, "created": lock.Created, "operation": lock.Operation,
			"holder_alive": alive, "unlock_command": unlock},
		NextStep: fmt.Sprintf("Wait until that run has ended. If it is gone, a person can remove the lock with: %s", unlock)}
}

func notDeployedError(env string) *toolError {
	return &toolError{Code: codeNotDeployed, Message: fmt.Sprintf("%s has no Terraform state, so there is nothing to destroy", env)}
}

// generate renders env/<env>/. A destroy works from the main.tf that is there.
func (p *preparedEnv) generate(ctx context.Context) error {
	if p.policy.Destroy {
		if mainTFExists(p.Dir) {
			return nil
		}
	} else if err := p.checkGithubOIDC(ctx); err != nil {
		return err
	}
	if _, err := os.Stat(envTemplateFile(p.Root)); errors.Is(err, os.ErrNotExist) {
		return &toolError{Code: codeInfrastructureMissing, Message: "this project has no infrastructure/ directory",
			NextStep: "A person has to run: " + updateInfrastructureCommand}
	}
	if err := os.MkdirAll(p.Dir, 0o755); err != nil {
		return err
	}
	// The file that everything before this was checked with.
	err := applyTemplateFrom(p.Name, renderOverrides{}, func() (string, map[string]interface{}, error) {
		envMap, err := p.YAML.loadEnvMap()
		return projectPath(p.Root, p.YAML.Path), envMap, err
	})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errInfraOutdated):
		return &toolError{Code: codeInfrastructureOutdated, Message: err.Error(), NextStep: "A person has to run: " + updateInfrastructureCommand}
	case errors.Is(err, errEventsStateUnreadable):
		return awsToolError(p.Env, err)
	}
	return &toolError{Code: codeValidationFailed, Message: err.Error()}
}

// checkGithubOIDC stops when the account's GitHub OIDC provider needs another
// setting than the YAML has, or when another project trusts the same subjects.
func (p *preparedEnv) checkGithubOIDC(ctx context.Context) error {
	if !p.Env.Workload.EnableGithubOIDC {
		return nil
	}
	oidc, err := decideGithubOIDCProvider(ctx, p.Env)
	switch {
	case err != nil && needsAWSLogin(err):
		return awsToolError(p.Env, err)
	case err != nil:
		p.Warnings = append(p.Warnings, fmt.Sprintf("the account's GitHub OIDC provider could not be checked: %v", err))
	case oidc.Regenerate:
		return &toolError{Code: codeConfigChangeNeeded,
			Message: fmt.Sprintf("%s, so workload.github_oidc_create_provider must be %t", oidc.Summary, oidc.CreateProvider),
			Details: map[string]interface{}{"tool": "config_set_backend", "input": map[string]interface{}{
				"env": p.Name,
				"set": map[string]interface{}{"workload": map[string]interface{}{"github_oidc_create_provider": oidc.CreateProvider}},
			}},
			NextStep: "Call config_set_backend with the input in details, then plan again."}
	}
	if runGithubOIDCConflictCheck(ctx, p.Env) {
		return &toolError{Code: codeNeedsPerson,
			Message:  "another IAM role trusts the same GitHub subjects, or this environment's role trusts too many. The log of the run names them.",
			NextStep: "Narrow workload.github_oidc_subjects, or have a person deploy this environment with meroku and answer its question."}
	}
	return nil
}

// init runs terraform init where Terraform would otherwise refuse to plan: no
// .terraform, another backend, or a lock file that main.tf has outgrown.
func (p *preparedEnv) init(ctx context.Context) error {
	flags := []string{"-input=false", "-no-color"}
	behind, _, _ := lockedProviderMajorBehind(filepath.Join(p.Dir, ".terraform.lock.hcl"), filepath.Join(p.Dir, "main.tf"))
	_, err := os.Stat(filepath.Join(p.Dir, ".terraform"))
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	case behind:
		flags = append(flags, "-upgrade")
	case err != nil, staleInitialisedBackend(p.Dir, p.Env), !lockSelectsAWS(filepath.Join(p.Dir, ".terraform.lock.hcl")),
		len(lockMissingProviders(p.Dir)) > 0, modulesMissing(p.Dir):
	default:
		return nil
	}
	var said []string
	run, err := runInitProcess(ctx, p.Dir, initOptions{Flags: flags, tfChildOptions: p.policy.Child}, func(l tfLine) {
		if p.policy.Say == nil {
			fmt.Fprintln(p.out, l.Text)
		} else {
			said = append(said, l.Text)
		}
	})
	if len(said) > 0 {
		p.policy.Say(said)
	}
	if err != nil {
		return p.toolError(newTerraformRunError("init", run, err))
	}
	return nil
}

// checkNeonTerraform checks that the resolved Terraform can run the Neon
// modules, for an environment that turned out to have Neon objects in state.
func checkNeonTerraform(ctx context.Context, e Env, out io.Writer) error {
	res, err := ensureTerraformForEnv(ctx, terraformRefForEnv(e), out)
	if err != nil {
		return &terraformStepError{Err: err}
	}
	if err := checkTerraformFloor(res.Need.Version, terraformFloorNeon, res.EnvName); err != nil {
		return fmt.Errorf("this env has Neon resources in its Terraform state: %w", &terraformStepError{Err: err})
	}
	return nil
}

func (p *preparedEnv) beginNeon(ctx context.Context) error {
	sess, clear, err := beginNeonRunSession(ctx, p.Env, false)
	if err != nil {
		return p.toolError(err)
	}
	p.onClose(clear)
	p.neon = &neonRun{Root: p.Root, EnvName: p.Name, Dir: p.Dir, Env: p.Env, StateEnv: p.Env, Sess: sess,
		API: newNeonAPI(neonSessionToken(sess)), TF: terraformOutputRunner, ListSSM: newNeonSSMLister(p.Env)}
	return nil
}

// removeStageFiles deletes the files that exist only while a stage is planned.
func removeStageFiles(dir string) error {
	err := removeNeonDeployFiles(dir)
	if e := os.Remove(filepath.Join(dir, zoneImportFile)); e != nil && !errors.Is(e, os.ErrNotExist) {
		err = errors.Join(err, e)
	}
	if err != nil {
		return fmt.Errorf("removing files of an earlier run: %w", err)
	}
	return nil
}

// missingStateBackend returns the parts of e's state backend that do not exist.
func missingStateBackend(ctx context.Context, e Env) ([]stageItem, error) {
	if e.StateBucket == "" || e.StateFile == "" {
		return nil, &toolError{Code: codeValidationFailed, Message: fmt.Sprintf("%s.yaml does not set state_bucket and state_file", e.Env)}
	}
	cfg, err := terraformAWSIdentityFor(e).loadConfig(ctx)
	if err != nil {
		return nil, err
	}
	var missing []stageItem
	exists, err := stateBucketExists(ctx, cfg, e.StateBucket)
	if err != nil {
		return nil, fmt.Errorf("looking for the state bucket %s: %w", e.StateBucket, err)
	}
	if !exists {
		missing = append(missing, stageItem{Kind: itemS3Bucket, Name: e.StateBucket, Region: e.Region})
	}
	if e.StateLockTable == "" {
		return missing, nil
	}
	if exists, err = lockTableExists(ctx, cfg, e.StateLockTable); err != nil {
		return nil, fmt.Errorf("looking for the lock table %s: %w", e.StateLockTable, err)
	}
	if !exists {
		missing = append(missing, stageItem{Kind: itemDynamoDBTable, Name: e.StateLockTable, Region: e.Region})
	}
	return missing, nil
}

// nextStage finds the first stage that is due. It reads AWS, Neon and state and
// changes none of them. The files that Terraform needs to plan the stage are in
// env/<env>/ until p is closed.
func nextStage(ctx context.Context, p *preparedEnv, destroy bool) (stage, error) {
	if len(p.BackendMissing) > 0 {
		return stage{Name: stageStateBackend, Items: p.BackendMissing, More: true}, nil
	}
	if destroy {
		return p.nextDestroyStage(ctx)
	}
	if s, due, err := p.dnsStage(ctx); err != nil || due {
		return s, err
	}
	if s, due, err := p.neonStage(ctx); err != nil || due {
		return s, err
	}
	return stage{Name: stageMain}, nil
}

// zoneStage is the stage that a DNS check asks for, if it is one meroku can
// make by itself.
func zoneStage(res dnsPreflightResult) (stage, bool) {
	switch res.Plan {
	case dnsPlanAdopt:
		return stage{Name: stageDNSZoneImport, Targets: []string{zoneTargetAddress}, More: true, replacesZone: res.AdoptReplaces}, true
	case dnsPlanBootstrap:
		return stage{Name: stageDNSZone, Targets: []string{zoneTargetAddress, apexNSTargetAddress}, More: true}, true
	}
	return stage{}, false
}

func (p *preparedEnv) dnsStage(ctx context.Context) (stage, bool, error) {
	res, err := checkDNSPreflight(ctx, p.Env)
	if err != nil {
		if needsAWSLogin(err) {
			return stage{}, false, awsToolError(p.Env, err)
		}
		p.Warnings = append(p.Warnings, fmt.Sprintf("the DNS delegation could not be checked: %v. If the domain is not delegated, the certificate cannot be issued and the apply fails.", err))
		return stage{}, false, nil
	}
	for _, zone := range res.StrayZones {
		p.Warnings = append(p.Warnings, fmt.Sprintf("the hosted zone %s has the name %s too, and the apply does not use it", zone, res.ZoneName))
	}
	switch {
	case res.Plan == dnsPlanBlocked:
		return stage{}, false, &toolError{Code: codeDNSDelegationRequired, Message: res.Reason,
			Details: map[string]interface{}{"zone": res.ZoneName, "zone_id": res.ZoneID, "parent_domain": res.ParentDomain,
				"record_type": "NS", "name_servers": res.ZoneNameservers},
			NextStep: fmt.Sprintf("A person has to add these NS records for %s in the zone %s, or run: meroku dns delegate %s", res.ZoneName, res.ParentDomain, p.Name)}
	case res.Plan == dnsPlanMissingZone:
		return stage{}, false, &toolError{Code: codeNeedsPerson, Message: res.Reason,
			NextStep: "A person has to correct what the message names: the domain settings, the hosted zone, or the access to the state."}
	case res.Plan == dnsPlanAdopt && res.AdoptReplaces != "":
		return stage{}, false, &toolError{Code: codeNeedsPerson, Message: res.Reason,
			Details:  map[string]interface{}{"zone_in_state": res.AdoptReplaces, "delegated_zone": res.ZoneID},
			NextStep: fmt.Sprintf("Replacing the zone in state is for a person: deploy %s with meroku once.", p.Name)}
	}
	s, due := zoneStage(res)
	if s.Name == stageDNSZoneImport {
		remove, err := writeZoneImportFile(p.Dir, res.ZoneID)
		p.onClose(remove)
		if err != nil {
			return stage{}, false, err
		}
	}
	return s, due, nil
}

func (p *preparedEnv) neonStage(ctx context.Context) (stage, bool, error) {
	if p.neon == nil {
		return stage{}, false, nil
	}
	none := func(err error) (stage, bool, error) { return stage{}, false, p.toolError(err) }
	before, err := p.neon.due(ctx, neonReleaseBeforeProjects)
	if err != nil {
		return none(err)
	}
	p.neon.pruneKept(ctx, before.State, p.neon.API)
	if len(before.Pre.OutOfBand) > 0 {
		return none(&neonDeletedOutsideError{Objects: before.Pre.OutOfBand, EnvName: p.Name})
	}
	if before.Release.due() {
		return neonReleaseStage(neonReleaseBeforeProjects, before.Release), true, nil
	}
	remove, err := p.neon.keepLeavingConnections(ctx, before.State, p.out)
	p.onClose(remove)
	if err != nil {
		return none(err)
	}
	if targets := expectedNeonAddresses(p.Env.Neon); len(targets) > 0 {
		s := stage{Name: stageNeonProjects, Targets: targets, More: true}
		changes, err := p.planHasChanges(ctx, s)
		if err != nil {
			return none(err)
		}
		if changes {
			return s, true, nil
		}
	}
	after, err := p.neon.due(ctx, neonReleaseAfterProjects)
	if err != nil {
		return none(err)
	}
	if after.Release.due() {
		return neonReleaseStage(neonReleaseAfterProjects, after.Release), true, nil
	}
	remove, err = p.neon.provideForDeploy(ctx, after.Post, p.out)
	p.onClose(remove)
	if err != nil {
		return none(err)
	}
	if p.NeonConnections, err = p.neon.connections(after.Post); err != nil {
		return none(err)
	}
	return stage{}, false, nil
}

func (p *preparedEnv) nextDestroyStage(ctx context.Context) (stage, error) {
	s := stage{Name: stageDestroy, Confirm: true}
	if p.neon == nil {
		return s, nil
	}
	due, err := p.neon.due(ctx, neonReleaseForDestroy)
	if err != nil {
		return stage{}, p.toolError(err)
	}
	p.neon.pruneKept(ctx, due.State, nil)
	if due.Release.due() {
		return neonReleaseStage(neonReleaseForDestroy, due.Release), nil
	}
	remove, err := p.neon.provideForDestroy(ctx, due.Post, p.out)
	p.onClose(remove)
	if err != nil {
		return stage{}, p.toolError(err)
	}
	p.NeonConnections = due.Post.Retired
	return s, nil
}

// planHasChanges plans s into a file of its own, which can hold secrets and is
// deleted, and reports whether the plan does anything.
func (p *preparedEnv) planHasChanges(ctx context.Context, s stage) (bool, error) {
	tmp, err := os.MkdirTemp("", "meroku-plan-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmp)
	o := s.planOptions(p.Dir)
	o.PlanFile = filepath.Join(tmp, "plan")
	o.JSON = true
	o.tfChildOptions = p.policy.Child
	run, err := runPlanProcess(ctx, o, nil)
	if err != nil {
		return false, newTerraformRunError("plan", run, err)
	}
	plan, err := readPlan(ctx, p.Dir, o.PlanFile)
	if err != nil {
		return false, err
	}
	return planHasChanges(plan), nil
}

func neonReleaseStage(phase string, job neonReleaseJob) stage {
	return stage{Name: stageNeonRelease, Items: neonItems(job), Confirm: true, More: true, NeonPhase: phase, release: &job}
}

// neonItems lists what a release keeps in Neon and takes out of state, in an
// order that depends on nothing else.
func neonItems(job neonReleaseJob) []stageItem {
	var items []stageItem
	for _, k := range job.Kept {
		item := stageItem{Kind: itemNeonObject, ID: k.ProjectID}
		switch k.Kind {
		case neonKeptDatabase:
			item.Name = "database " + k.Database
		case neonKeptRole:
			item.Name = "role " + k.Role
			if k.Database != "" {
				item.Name += " of database " + k.Database
			}
		default:
			item.Name = k.Kind
		}
		items = append(items, item)
	}
	for _, a := range job.Addresses {
		items = append(items, stageItem{Kind: itemStateAddress, Name: a})
	}
	slices.SortFunc(items, func(a, b stageItem) int {
		return strings.Compare(a.Kind+"\x00"+a.ID+"\x00"+a.Name, b.Kind+"\x00"+b.ID+"\x00"+b.Name)
	})
	return slices.Compact(items)
}

// neonReleaseItems computes what the release of phase consists of now. It runs
// no Terraform plan.
func neonReleaseItems(ctx context.Context, p *preparedEnv, phase string) ([]stageItem, error) {
	job, err := p.neonRelease(ctx, phase)
	if err != nil {
		return nil, p.toolError(err)
	}
	return neonItems(job), nil
}

func (p *preparedEnv) neonRelease(ctx context.Context, phase string) (neonReleaseJob, error) {
	if p.neon == nil {
		return neonReleaseJob{}, errStageChanged
	}
	due, err := p.neon.due(ctx, phase)
	if err != nil {
		return neonReleaseJob{}, err
	}
	if phase == neonReleaseBeforeProjects && len(due.Pre.OutOfBand) > 0 {
		return neonReleaseJob{}, &neonDeletedOutsideError{Objects: due.Pre.OutOfBand, EnvName: p.Name}
	}
	return due.Release, nil
}

// errStageChanged is a stage whose items are not what would be done now.
var errStageChanged = errors.New("what this stage would do has changed since it was planned; plan again")

// applyStage does s, and nothing that s does not name. It is the only function
// here that changes AWS, Neon or Terraform state.
func applyStage(ctx context.Context, p *preparedEnv, s stage, run stageRunner) error {
	switch s.Name {
	case stageStateBackend:
		return createStateBackend(ctx, p, s, run.Claim)

	case stageNeonRelease:
		job := s.release
		if job == nil {
			now, err := p.neonRelease(ctx, s.NeonPhase)
			if err != nil {
				return err
			}
			if len(s.Items) == 0 || !slices.Equal(neonItems(now), s.Items) {
				return errStageChanged
			}
			job = &now
		}
		job.Claim = run.Claim
		return releaseNeonObjects(ctx, p.out, p.neon.TF, *job)

	case stageDNSZoneImport, stageDNSZone, stageNeonProjects, stageMain, stageDestroy:
		if run.Terraform == nil {
			return fmt.Errorf("the stage %s needs Terraform to run it", s.Name)
		}
		// The plan can use Neon providers that no file declares any more.
		if len(p.NeonConnections) > 0 {
			ctx = withNeonCredentials(ctx, true)
		}
		if s.replacesZone != "" {
			if out, err := terraformInEnv(tfState, p.Dir, p.Env.AWSProfile, "state", "rm", zoneTargetAddress); err != nil {
				return fmt.Errorf("terraform state rm %s: %w\n%s", zoneTargetAddress, err, lastLines(out, 12))
			}
		}
		return run.Terraform(ctx, s.planOptions(p.Dir))
	}
	return fmt.Errorf("there is no stage %q", s.Name)
}

// createStateBackend creates the missing parts of the state backend, if they
// are still the ones s names.
func createStateBackend(ctx context.Context, p *preparedEnv, s stage, claim func(change func() error) error) error {
	missing, err := missingStateBackend(ctx, p.Env)
	if err != nil {
		return err
	}
	if len(s.Items) == 0 || !slices.Equal(missing, s.Items) {
		return errStageChanged
	}
	cfg, err := terraformAWSIdentityFor(p.Env).loadConfig(ctx)
	if err != nil {
		return err
	}
	create := func(item stageItem) error {
		var err error
		switch item.Kind {
		case itemS3Bucket:
			err = createStateBucket(ctx, cfg, item.Name, item.Region)
		case itemDynamoDBTable:
			err = requestLockTable(ctx, cfg, p.Env, p.out)
		}
		if err != nil {
			return fmt.Errorf("creating %s: %w", item.Name, err)
		}
		return nil
	}
	for i, item := range missing {
		if i == 0 && claim != nil {
			err = claim(func() error { return create(item) })
		} else {
			err = create(item)
		}
		if err != nil {
			return err
		}
		// Not in the claim, which keeps every writer of a YAML waiting.
		if item.Kind == itemDynamoDBTable {
			if err := waitForLockTable(ctx, cfg, p.Env, p.out); err != nil {
				return fmt.Errorf("creating %s: %w", item.Name, err)
			}
		}
		fmt.Fprintf(p.out, "Created %s\n", item.Name)
	}
	return nil
}

// refusedByAWS reports an error in which AWS itself says that it did not do
// what it was asked. After any other error the request can have been done. So
// it can when the object exists or is being made: the SDK repeats a request
// whose answer was lost.
func refusedByAWS(err error) bool {
	var answer smithy.APIError
	var response *awshttp.ResponseError
	if !errors.As(err, &answer) || !errors.As(err, &response) {
		return false
	}
	switch answer.ErrorCode() {
	case "ResourceInUseException", "TableAlreadyExistsException", "BucketAlreadyOwnedByYou", "BucketAlreadyExists", "OperationAborted":
		return false
	}
	status := response.HTTPStatusCode()
	return status/100 == 4 && status != http.StatusConflict
}

// terraformRunError is a Terraform command that failed, with what it said.
type terraformRunError struct {
	Command string
	Run     tfRun
	Err     error
}

func newTerraformRunError(command string, run tfRun, err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		// It did not run, and err says why.
		return err
	}
	return &terraformRunError{Command: command, Run: run, Err: err}
}

func (e *terraformRunError) Error() string {
	var lines []string
	for _, d := range e.Run.Errors {
		lines = append(lines, strings.TrimSpace(d.Summary+". "+d.Detail))
	}
	if len(lines) == 0 {
		lines = append(lines, lastLines(withoutCredentials(strings.Join(e.Run.Output, "\n")), 12))
	}
	return fmt.Sprintf("terraform %s failed: %s", e.Command, redactSecrets(withoutCredentials(strings.Join(lines, "\n"))))
}

func (e *terraformRunError) Unwrap() error { return e.Err }

// diagnostics are the errors Terraform reported.
func (e *terraformRunError) diagnostics() []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(e.Run.Errors))
	for _, d := range e.Run.Errors {
		out = append(out, map[string]interface{}{"summary": redactSecrets(d.Summary), "detail": redactSecrets(withoutCredentials(d.Detail)), "address": d.Address})
	}
	return out
}

// awsToolError is a failed AWS call, an expired login, or a profile without
// credentials.
func awsToolError(e Env, err error) error {
	var known *toolError
	if errors.As(err, &known) {
		return known
	}
	if credentialProcessFailed(err) {
		return &toolError{Code: codeAWSError, Message: fmt.Sprintf("the credential_process of profile %s gave no valid credentials", e.AWSProfile),
			NextStep: fmt.Sprintf("A person has to run the credential_process command of profile %s in a terminal and correct it.", e.AWSProfile)}
	}
	text := withoutCredentials(err.Error())
	if isAWSLoginExpired(err) {
		return &toolError{Code: codeAWSLoginRequired, Message: fmt.Sprintf("the AWS login of profile %s has expired: %s", e.AWSProfile, text),
			NextStep: "A person has to run: aws sso login --profile " + e.AWSProfile}
	}
	return &toolError{Code: codeAWSError, Message: text}
}

// toolError turns an error of a preparation or a stage into one with a code. An
// error that has no code of its own is returned as it is.
func (p *preparedEnv) toolError(err error) error {
	var (
		known      *toolError
		refused    *stateLockRefusedError
		left       *stateLockLeftError
		neonAuth   *NeonAuthError
		neonRules  *neonProblemsFound
		outside    *neonDeletedOutsideError
		run        *terraformRunError
		unreadable *terraformStateUnreadableError
		step       *terraformStepError
		version    *terraformVersionChangedError
		notPlain   *terraformStateVersionNotPlainError
		changed    *yamledit.ChangedError
	)
	switch {
	case err == nil:
		return nil
	case errors.As(err, &known):
		return known
	case errors.As(err, &refused) && refused.Lock.ID != "":
		return stateLockedToolError(p.Name, refused.Lock, refused.UnlockCommand, nil)
	case errors.As(err, &refused):
		return awsToolError(p.Env, err)
	case errors.As(err, &left):
		return &toolError{Code: codeStateLocked, Message: err.Error(),
			Details:  map[string]interface{}{"id": left.Lock.ID, "unlock_command": left.UnlockCommand},
			NextStep: "A person has to remove the lock with: " + left.UnlockCommand}
	case errors.Is(err, errStateChanged):
		return &toolError{Code: codePlanStale, Message: err.Error(), Details: map[string]interface{}{"changed": []string{"state"}}, NextStep: "Call plan again."}
	case errors.Is(err, errStageChanged):
		return &toolError{Code: codePlanStale, Message: err.Error(), Details: map[string]interface{}{"changed": []string{"stage"}}, NextStep: "Call plan again."}
	case errors.As(err, &version):
		return &toolError{Code: codePlanStale, Message: err.Error(), Details: map[string]interface{}{"changed": []string{staleTerraformVersion}}, NextStep: "Call plan again."}
	case errors.As(err, &notPlain):
		return &toolError{Code: codeNeedsPerson, Message: err.Error(),
			NextStep: "A person has to move the state to a release with: meroku terraform upgrade " + p.Name}
	case errors.As(err, &changed):
		return &toolError{Code: codeFileChanged, Message: "Another program keeps changing the environment file. Nothing was written.", NextStep: "Repeat the call."}
	case errors.Is(err, errEnvYAMLBusy):
		return &toolError{Code: codeFileBusy, Message: err.Error(), NextStep: "Repeat the call."}
	case errors.As(err, &neonAuth):
		return &toolError{Code: codeNeedsPerson, Message: strings.TrimSpace(err.Error()),
			NextStep: fmt.Sprintf("A person has to run `%s login`, or set NEON_API_KEY for the MCP server.", neonCLI())}
	case errors.As(err, &outside):
		return &toolError{Code: codeNeedsPerson, Message: err.Error(), Details: map[string]interface{}{"objects": outside.Objects},
			NextStep: fmt.Sprintf("Remove the objects from %s.yaml, or have a person deploy with meroku and choose to create them again, empty.", p.Name)}
	case errors.As(err, &neonRules):
		return &toolError{Code: codeValidationFailed, Message: err.Error(), Details: map[string]interface{}{"problems": neonRules.Problems}}
	case errors.As(err, &run):
		return &toolError{Code: codeTerraformFailed, Message: err.Error(), Details: map[string]interface{}{"diagnostics": run.diagnostics()}}
	case errors.As(err, &step), errors.As(err, &unreadable):
		if needsAWSLogin(err) {
			return awsToolError(p.Env, err)
		}
		if errors.As(err, &unreadable) && unreadable.Kind == stateUnreadableAccess {
			return awsToolError(p.Env, err)
		}
		return &toolError{Code: codeTerraformFailed, Message: err.Error()}
	case needsAWSLogin(err):
		return awsToolError(p.Env, err)
	}
	return err
}
