package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// Secret scope for child processes.
//
// The Neon token and the Postgres credentials meroku computes reach terraform
// processes and nothing else. newTerraformCmd is the constructor for a
// terraform process; childEnv is the environment every other child gets.

const (
	neonAPIKeyEnvName        = "NEON_API_KEY"
	neonPGCredentialsEnvName = "TF_VAR_neon_pg_credentials"
)

// tfPurpose says whether a terraform command evaluates configuration.
type tfPurpose int

const (
	// tfState commands touch no provider configuration: init, state
	// list/rm/show, output, show of a plan file, force-unlock, version. They
	// never get Neon secrets.
	tfState tfPurpose = iota
	// tfConfig commands configure providers: plan, apply, destroy, import.
	tfConfig
)

var (
	errNeonSessionRequired = errors.New("neon: this command needs a Neon login; run it from deploy or destroy")
	errNeonUpgradeRefused  = errors.New("init -upgrade refused: it could move a Neon provider off its pinned release; see NEON.md")
	errNeonTokenShort      = errors.New("neon: the Neon token has less than 5 minutes left")
)

// neonMinTerraformLife is the token life one terraform process needs.
const neonMinTerraformLife = 5 * time.Minute

// neonUserKey is NEON_API_KEY as meroku found it at startup.
var neonUserKey string

// captureNeonEnv moves NEON_API_KEY from meroku's environment into memory and
// removes it and TF_VAR_neon_pg_credentials from the environment, so no child
// process inherits either. A user-set TF_VAR_neon_pg_credentials is
// discarded: meroku computes that value itself.
func captureNeonEnv(getenv func(string) string, unsetenv func(string) error) {
	neonUserKey = getenv(neonAPIKeyEnvName)
	registerSecret(neonUserKey)
	if getenv(neonPGCredentialsEnvName) != "" {
		fmt.Fprintf(os.Stderr, "ℹ️  Ignoring %s from the environment: meroku computes it.\n", neonPGCredentialsEnvName)
	}
	_ = unsetenv(neonAPIKeyEnvName)
	_ = unsetenv(neonPGCredentialsEnvName)
}

// childEnv is meroku's environment without the Neon secret variables.
func childEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == neonAPIKeyEnvName || name == neonPGCredentialsEnvName {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// newTerraformCmd builds a terraform command that runs in dir. It is the only
// constructor production code calls for terraform processes, and the only
// place Neon secrets enter a child environment. In order:
//
//  1. The backend document of dir is checked against the YAML before
//     anything is resolved: with the operation's resolution for dir when it
//     holds one, otherwise inside terraformResolver.
//  2. The operation of ctx (or the foreground one) resolves dir once; the
//     same binary runs every later command of that operation.
//  3. An init on a directory initialised for another backend than main.tf
//     names gets -reconfigure (terraformInitArgs).
//  4. A command that can write the state passes the version guard.
//  5. newTerraformCmdWithBinary applies the environment and Neon rules.
func newTerraformCmd(ctx context.Context, purpose tfPurpose, dir string, args ...string) (*exec.Cmd, error) {
	if dir == "" {
		return nil, errors.New("terraform: no working directory given")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	verb := terraformVerbOf(args)
	op := terraformOperationFor(ctx)
	key := terraformKeyFor(terraformDirKey(dir))

	res, held := op.held(key)
	if held {
		if err := terraformBackendAgreement(dir, verb, res.Env); err != nil {
			return nil, err
		}
	} else {
		var fresh bool
		var err error
		res, fresh, err = op.resolve(ctx, key, func() (terraformResolution, error) {
			return terraformResolver(ctx, dir, verb)
		})
		if err != nil {
			return nil, err
		}
		// Another caller of this operation resolved dir while this one
		// waited; the backend document of this command's verb is still
		// checked.
		if !fresh {
			if err := terraformBackendAgreement(dir, verb, res.Env); err != nil {
				return nil, err
			}
		}
	}

	if verb == "init" {
		args = terraformInitArgs(dir, res.Env, args)
	}
	if err := guardTerraformWrite(ctx, res, args); err != nil {
		return nil, err
	}
	return newTerraformChild(ctx, purpose, dir, res.Install.Binary.Path, res.Env, res.Backend.Workspace, args...)
}

// newTerraformCmdWithBinary builds a terraform command with a binary the
// caller already resolved, for the workspace TF_WORKSPACE selects. Only
// newTerraformCmd's own path and the state upgrade, which runs its target
// version by design, start Terraform this way. Rules, in order:
//
//  1. init -upgrade in a Neon dir is refused while a Neon provider in its
//     lock is not pinned to its exact release (neonUnpinnedProviders).
//  2. tfState commands, and tfConfig commands outside a Neon dir, get
//     terraformChildEnvironment(childEnv()).
//  3. tfConfig in a Neon dir needs a session: none is errNeonSessionRequired;
//     a degraded session adds nothing.
//  4. A token with a known expiry and less than neonMinTerraformLife left is
//     errNeonTokenShort, unless the user accepted a short token that has not
//     yet expired. Waiting is the caller's job (EnsureFresh); this never
//     blocks.
//  5. Otherwise NEON_API_KEY and, once set, TF_VAR_neon_pg_credentials are
//     added.
//  6. tfConfig commands, and those that write the state, are refused when
//     Terraform would work in another account or, for an agent, as somebody
//     else than the profile (checkTerraformAccount).
//
// Every child also holds the environment lock this process holds
// (holdEnvLock), so the environment stays busy until the last one has ended.
func newTerraformCmdWithBinary(ctx context.Context, purpose tfPurpose, dir, bin string, e Env, args ...string) (*exec.Cmd, error) {
	return newTerraformChild(ctx, purpose, dir, bin, e, terraformSelectedWorkspace(), args...)
}

func newTerraformChild(ctx context.Context, purpose tfPurpose, dir, bin string, e Env, workspace string, args ...string) (*exec.Cmd, error) {
	if dir == "" {
		return nil, errors.New("terraform: no working directory given")
	}
	if bin == "" {
		return nil, errors.New("terraform: no binary given")
	}
	neonDir := isNeonDir(dir)
	if neonDir && isInitUpgrade(args) {
		if unpinned := neonUnpinnedProviders(dir); len(unpinned) > 0 {
			return nil, fmt.Errorf("%w (%s not pinned in main.tf)", errNeonUpgradeRefused, strings.Join(unpinned, ", "))
		}
	}

	settings := terraformChildSettingsOf(ctx)
	needsNeon := neonDir
	if settings.neon != nil {
		needsNeon = *settings.neon
	}
	env := terraformChildEnvironment(childEnv(), e, workspace)
	if settings.dataDir != "" {
		env = append(env, "TF_DATA_DIR="+settings.dataDir)
	}
	if purpose == tfConfig && needsNeon {
		s := currentNeonSession()
		if s == nil {
			return nil, errNeonSessionRequired
		}
		extra, err := s.terraformEnv(time.Now())
		if err != nil {
			return nil, err
		}
		env = append(env, extra...)
	}
	if purpose == tfConfig || terraformVerbWritesState(args) {
		if err := checkTerraformAccount(ctx, e, env); err != nil {
			return nil, err
		}
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	currentEnvLock().attach(cmd)
	return cmd, nil
}

// terraformChildSettings are a caller's answers for its Terraform children that
// the files in their directory cannot give.
type terraformChildSettings struct {
	dataDir string
	neon    *bool
}

type terraformChildSettingsKey struct{}

func terraformChildSettingsOf(ctx context.Context) terraformChildSettings {
	if ctx == nil {
		return terraformChildSettings{}
	}
	s, _ := ctx.Value(terraformChildSettingsKey{}).(terraformChildSettings)
	return s
}

// withTerraformDataDir makes the Terraform children of ctx use dir in place of
// .terraform.
func withTerraformDataDir(ctx context.Context, dir string) context.Context {
	s := terraformChildSettingsOf(ctx)
	s.dataDir = dir
	return context.WithValue(ctx, terraformChildSettingsKey{}, s)
}

// withNeonCredentials says whether the Terraform children of ctx need the Neon
// session's credentials, in place of the answer of isNeonDir. The apply of a
// saved plan needs it: the plan can use Neon providers that no file declares
// any more.
func withNeonCredentials(ctx context.Context, needed bool) context.Context {
	s := terraformChildSettingsOf(ctx)
	s.neon = &needed
	return context.WithValue(ctx, terraformChildSettingsKey{}, s)
}

// terraformIgnoredEnv are variables that could move a Terraform child to
// another backend, data directory or set of flags than the one meroku
// checked, and that the AWS SDK read does not honour. TF_CLI_ARGS_<name> is
// matched by prefix.
var terraformIgnoredEnv = []string{
	"TF_DATA_DIR", "TF_CLI_ARGS",
	"AWS_S3_ENDPOINT", "AWS_DYNAMODB_ENDPOINT", "AWS_IAM_ENDPOINT", "AWS_STS_ENDPOINT",
}

// terraformEnvIgnored matches name against terraformIgnoredEnv. Windows looks
// environment variables up without regard to case, so there "tf_data_dir"
// is TF_DATA_DIR and is removed too.
func terraformEnvIgnored(name string) bool {
	return terraformEnvIgnoredOn(runtime.GOOS, name)
}

func terraformEnvIgnoredOn(goos, name string) bool {
	if goos == "windows" {
		name = strings.ToUpper(name)
	}
	if strings.HasPrefix(name, "TF_CLI_ARGS_") {
		return true
	}
	for _, n := range terraformIgnoredEnv {
		if name == n {
			return true
		}
	}
	return false
}

// terraformIgnoredEnvNoticed records that the line about ignored variables
// was printed in this process.
var terraformIgnoredEnvNoticed sync.Once

// awsEnvYieldingToProfile are the variables that give the AWS SDK an
// identity of their own ahead of a profile named only by AWS_PROFILE: static
// keys and a web-identity role. A profile selected in code (as meroku's own
// S3 calls do) wins over them; one named in a child's environment does not.
var awsEnvYieldingToProfile = []string{
	"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY",
	"AWS_SESSION_TOKEN", "AWS_SECURITY_TOKEN", "AWS_CREDENTIAL_EXPIRATION",
	"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_ROLE_SESSION_NAME",
	"AWS_DEFAULT_PROFILE",
}

// awsEnvStaticKeys are the shell's static keys: the source credentials of a
// profile with credential_source = Environment.
var awsEnvStaticKeys = []string{
	"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY",
	"AWS_SESSION_TOKEN", "AWS_SECURITY_TOKEN", "AWS_CREDENTIAL_EXPIRATION",
}

// terraformAWSIdentity is the one rule for the AWS identity of an
// environment's state: meroku's own S3 calls (state read, lock read, create
// and delete) and every Terraform child take it from here. The YAML's
// aws_profile and region win. With a profile, the SDK calls select it in code
// and a child gets AWS_PROFILE without the variables that would outrank it,
// so both resolve the same profile. Without one, both use the default chain,
// environment credentials included, as a profile-less CI run expects.
//
// A profile whose credentials come from the environment
// (credential_source = Environment, directly or at the end of its
// source_profile chain) needs the shell's static keys: the SDK uses them as
// the source of the role it assumes, so the child keeps them too. In the child
// they win over the profile, which checkTerraformAccount is for.
type terraformAWSIdentity struct {
	Profile string
	Region  string
	// ProfileUsesEnvironment: the profile takes its source credentials from
	// the shell's static keys.
	ProfileUsesEnvironment bool
}

func terraformAWSIdentityFor(e Env) terraformAWSIdentity {
	id := terraformAWSIdentity{Profile: e.AWSProfile, Region: e.Region}
	if id.Profile != "" {
		id.ProfileUsesEnvironment = awsProfileSourcedFromEnvironment(id.Profile)
	}
	return id
}

// awsProfileSourcedFromEnvironment reports whether the SDK, given profile in
// code, would take its source credentials from the environment's static
// keys: it follows source_profile to the profile that provides the
// credentials, as the SDK does, and looks for credential_source =
// Environment there. It reads the same files the SDK reads (AWS_CONFIG_FILE
// and AWS_SHARED_CREDENTIALS_FILE when set). A profile that cannot be read
// gives false; the SDK call then reports the problem.
func awsProfileSourcedFromEnvironment(profile string) bool {
	envCfg, err := config.NewEnvConfig()
	if err != nil {
		return false
	}
	shared, err := config.LoadSharedConfigProfile(context.Background(), profile, func(o *config.LoadSharedConfigOptions) {
		if envCfg.SharedConfigFile != "" {
			o.ConfigFiles = []string{envCfg.SharedConfigFile}
		}
		if envCfg.SharedCredentialsFile != "" {
			o.CredentialsFiles = []string{envCfg.SharedCredentialsFile}
		}
	})
	if err != nil {
		return false
	}
	root := &shared
	for root.Source != nil {
		root = root.Source
	}
	return !root.Credentials.HasKeys() && root.CredentialSource == "Environment"
}

// yieldsToProfile reports a variable a child must not inherit when the
// identity names a profile.
func (id terraformAWSIdentity) yieldsToProfile(name string) bool {
	if id.Profile == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		name = strings.ToUpper(name)
	}
	if id.ProfileUsesEnvironment {
		for _, n := range awsEnvStaticKeys {
			if name == n {
				return false
			}
		}
	}
	for _, n := range awsEnvYieldingToProfile {
		if name == n {
			return true
		}
	}
	return false
}

// childEnv is what a Terraform child's environment gets appended, last, so
// it wins over the shell.
func (id terraformAWSIdentity) childEnv() []string {
	var env []string
	if id.Profile != "" {
		env = append(env, "AWS_PROFILE="+id.Profile)
	}
	if id.Region != "" {
		env = append(env, "AWS_REGION="+id.Region, "AWS_DEFAULT_REGION="+id.Region)
	}
	return env
}

// loadConfig is the SDK configuration of meroku's own calls for the same
// identity.
func (id terraformAWSIdentity) loadConfig(ctx context.Context) (aws.Config, error) {
	opts := []func(*config.LoadOptions) error{}
	if id.Region != "" {
		opts = append(opts, config.WithRegion(id.Region))
	}
	if id.Profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(id.Profile))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		profile := id.Profile
		if profile == "" {
			profile = "default"
		}
		return aws.Config{}, fmt.Errorf("loading the AWS configuration for profile %q: %w", profile, err)
	}
	return cfg, nil
}

type profileIdentityKey struct{}

// withProfileIdentity makes checkTerraformAccount refuse a Terraform child that
// would work as another role or user than the environment's profile. Without a
// person at the terminal nobody sees who asks AWS.
func withProfileIdentity(ctx context.Context) context.Context {
	return context.WithValue(ctx, profileIdentityKey{}, true)
}

// terraformUsesShellKeys is printed once: meroku and Terraform work as two
// identities.
var terraformUsesShellKeys sync.Once

// checkTerraformAccount refuses a Terraform child that would work in another
// account than e's, and with withProfileIdentity one that would work as somebody
// else than the profile. env is the child's environment.
//
// The child of a profile with credential_source = Environment has the shell's
// static keys and AWS_PROFILE, and the AWS SDK takes keys from the environment
// before it looks at a profile that is only named there. So Terraform works as
// the owner of the keys, while meroku, which selects the profile in code, works
// as the role.
func checkTerraformAccount(ctx context.Context, e Env, env []string) error {
	id := terraformAWSIdentityFor(e)
	keys := awsKeysOf(env)
	if !id.ProfileUsesEnvironment || !keys.HasKeys() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, terraformStateReadTimeout)
	defer cancel()
	cfg, err := id.loadConfig(ctx)
	if err != nil {
		return awsToolError(e, err)
	}
	want := e.AccountID
	if want == "" {
		if want, err = awsAccountOf(ctx, cfg); err != nil {
			return awsToolError(e, fmt.Errorf("asking AWS for the account of profile %s: %w", id.Profile, err))
		}
	}
	cfg.Credentials = credentials.StaticCredentialsProvider{Value: keys}
	account, err := awsAccountOf(ctx, cfg)
	if err != nil {
		return awsToolError(e, fmt.Errorf("asking AWS for the account of the keys in the environment, which Terraform would use: %w", err))
	}
	if account == want {
		if ctx.Value(profileIdentityKey{}) == nil {
			terraformUsesShellKeys.Do(func() {
				fmt.Fprintf(terraformLazyOutput, "ℹ️  Terraform uses the AWS keys of the shell, not the role of profile %s.\n", id.Profile)
			})
			return nil
		}
		return checkTerraformCaller(ctx, e, id, cfg)
	}
	return &toolError{Code: codeAWSAccountMismatch,
		Message: fmt.Sprintf("Terraform would work in account %s, and this environment belongs to account %s. "+
			"Profile %s takes its credentials from the environment (credential_source = Environment), and Terraform uses the AWS keys of the shell as they are, without the role of the profile. "+
			"Terraform was not started. Export the credentials of the role itself, or use a profile with source_profile or SSO.", account, want, id.Profile),
		Details:  map[string]interface{}{"expected": want, "actual": account},
		NextStep: "A person has to export the credentials of the role itself and restart the MCP server, or set up a profile with source_profile or SSO. config_set_environment sets aws_profile."}
}

// checkTerraformCaller compares who the keys of the environment belong to with
// the identity of the profile. keys is the configuration with these keys.
func checkTerraformCaller(ctx context.Context, e Env, id terraformAWSIdentity, keys aws.Config) error {
	profile, err := id.loadConfig(ctx)
	if err != nil {
		return awsToolError(e, err)
	}
	want, err := awsCallerOf(ctx, profile)
	if err != nil {
		return awsToolError(e, fmt.Errorf("asking AWS who profile %s is: %w", id.Profile, err))
	}
	caller, err := awsCallerOf(ctx, keys)
	if err != nil {
		return awsToolError(e, fmt.Errorf("asking AWS who the keys in the environment belong to, which Terraform would use: %w", err))
	}
	want, caller = withoutSessionName(want), withoutSessionName(caller)
	if want != "" && want == caller {
		return nil
	}
	return &toolError{Code: codeAWSAccountMismatch,
		Message: fmt.Sprintf("Terraform would work as %s, and profile %s is %s. "+
			"The profile takes its credentials from the environment (credential_source = Environment), and Terraform uses the AWS keys of the shell as they are, without the role of the profile. "+
			"Terraform was not started. Use a profile with SSO, or with a source_profile that has keys of its own: with these Terraform has the role too.", caller, id.Profile, want),
		Details:  map[string]interface{}{"expected": want, "actual": caller},
		NextStep: "A person has to set up a profile with SSO, or with a source_profile that has keys of its own. config_set_environment sets aws_profile."}
}

// withoutSessionName is the ARN of a caller without the session name of an
// assumed role, which is another one at every login.
func withoutSessionName(arn string) string {
	if strings.Contains(arn, ":assumed-role/") {
		return arn[:strings.LastIndexByte(arn, '/')]
	}
	return arn
}

// awsKeysOf are the static keys that the AWS SDK takes from the environment env.
func awsKeysOf(env []string) aws.Credentials {
	first := func(names ...string) string {
		for _, name := range names {
			for i := len(env) - 1; i >= 0; i-- {
				key, value, _ := strings.Cut(env[i], "=")
				if key == name || runtime.GOOS == "windows" && strings.EqualFold(key, name) {
					if value != "" {
						return value
					}
					break
				}
			}
		}
		return ""
	}
	return aws.Credentials{
		AccessKeyID:     first("AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY"),
		SecretAccessKey: first("AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY"),
		SessionToken:    first("AWS_SESSION_TOKEN"),
	}
}

// awsAccountOf asks AWS which account the credentials of cfg belong to.
var awsAccountOf = func(ctx context.Context, cfg aws.Config) (string, error) {
	who, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", err
	}
	return aws.ToString(who.Account), nil
}

// awsCallerOf asks AWS for the ARN of the user or role behind the credentials of
// cfg.
var awsCallerOf = func(ctx context.Context, cfg aws.Config) (string, error) {
	who, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", err
	}
	return aws.ToString(who.Arn), nil
}

// terraformChildEnvironment is base without the variables that could move a
// Terraform child to another backend or identity, plus the YAML's profile
// and region (terraformAWSIdentity) and the resolved workspace, appended last
// so they win over the shell.
func terraformChildEnvironment(base []string, e Env, workspace string) []string {
	id := terraformAWSIdentityFor(e)
	out := make([]string, 0, len(base)+4)
	var dropped []string
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if terraformEnvIgnored(name) {
			dropped = append(dropped, name)
			continue
		}
		if id.yieldsToProfile(name) {
			continue
		}
		out = append(out, kv)
	}
	if len(dropped) > 0 {
		terraformIgnoredEnvNoticed.Do(func() {
			name := e.Env
			if name == "" {
				name = "<env>"
			}
			fmt.Fprintf(terraformLazyOutput, "ℹ️  Ignoring %s from the environment: meroku runs Terraform in env/%s against the backend in %s.yaml.\n",
				strings.Join(dropped, ", "), name, name)
		})
	}
	out = append(out, id.childEnv()...)
	if workspace == "" {
		workspace = "default"
	}
	return append(out, "TF_WORKSPACE="+workspace)
}

// terraformInitArgs adds -reconfigure to an init whose .terraform was
// initialised for another backend than main.tf, which agrees with the YAML,
// names. -reconfigure moves no state. Arguments that already choose how the
// backend changes are left as they are.
func terraformInitArgs(dir string, e Env, args []string) []string {
	for _, a := range args {
		switch strings.TrimLeft(a, "-") {
		case "reconfigure", "migrate-state", "force-copy", "reconfigure=true", "migrate-state=true", "force-copy=true":
			return args
		}
	}
	if !mainTFExists(dir) || backendAgreementMainTF(dir, e) != nil {
		return args
	}
	var mismatch *terraformBackendMismatchError
	if !errors.As(backendAgreementSaved(dir, e), &mismatch) {
		return args
	}
	fmt.Fprintf(terraformLazyOutput, "🔄 env/%s/.terraform was initialised for another backend than %s names; running init with -reconfigure.\n",
		filepath.Base(dir), terraformYAMLDisplayPath(dir, e))
	out := make([]string, 0, len(args)+1)
	out = append(out, args...)
	return append(out, "-reconfigure")
}

// isNeonDir reports whether dir's main.tf or neon_retired.tf uses the Neon
// provider or the Postgres credentials variable.
func isNeonDir(dir string) bool {
	for _, name := range []string{"main.tf", "neon_retired.tf"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if bytes.Contains(data, []byte("kislerdm/neon")) || bytes.Contains(data, []byte("neon_pg_credentials")) {
			return true
		}
	}
	return false
}

// neonPinnedProviders are the Neon providers and the one release each may be
// at. The render, the modules and the retired override declare them with
// these exact versions, which leaves `init -upgrade` no other release to
// choose; it can still move other providers, such as hashicorp/aws.
var neonPinnedProviders = []struct{ source, version string }{
	{"kislerdm/neon", "0.18.0"},
	{neonPostgresSource, neonPostgresVersion},
}

// neonUnpinnedProviders lists the Neon providers dir's lock file holds that
// the root configuration (main.tf, neon_retired_override.tf) does not pin to
// their exact release. `init -upgrade` would be free to move those, so it is
// refused while the list is not empty. A provider absent from the lock has
// nothing to move.
func neonUnpinnedProviders(dir string) []string {
	lock, err := os.ReadFile(filepath.Join(dir, ".terraform.lock.hcl"))
	if err != nil {
		return nil
	}
	var config []byte
	for _, name := range []string{"main.tf", neonRetiredOverrideFile} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			config = append(config, data...)
			config = append(config, '\n')
		}
	}
	var unpinned []string
	for _, p := range neonPinnedProviders {
		if !bytes.Contains(lock, []byte(`"registry.terraform.io/`+p.source+`"`)) {
			continue
		}
		pin := regexp.MustCompile(`source\s*=\s*"` + regexp.QuoteMeta(p.source) + `"\s*\n\s*version\s*=\s*"=?\s*` + regexp.QuoteMeta(p.version) + `"`)
		if !pin.Match(config) {
			unpinned = append(unpinned, p.source)
		}
	}
	return unpinned
}

// isInitUpgrade reports whether args are `init` with -upgrade.
func isInitUpgrade(args []string) bool {
	if len(args) == 0 || args[0] != "init" {
		return false
	}
	for _, a := range args[1:] {
		switch a {
		case "-upgrade", "--upgrade", "-upgrade=true", "--upgrade=true":
			return true
		}
	}
	return false
}

// workingDir is the process working directory for call sites that run
// terraform where meroku currently is (env/<env> during a deploy). Captured
// explicitly so newTerraformCmd always gets a directory.
func workingDir() string {
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

type neonSessionMode int

const (
	sessionEmpty neonSessionMode = iota
	sessionToken
	sessionDegraded
)

// neonSession holds the Neon token and the Postgres credentials for the
// terraform processes of one Neon run.
type neonSession struct {
	mu   sync.Mutex
	mode neonSessionMode
	tok  NeonToken
	// refresh waits for an expiring token to expire, then refreshes it.
	refresh func(ctx context.Context, out io.Writer) (NeonToken, error)
	// credsJSON is the value of TF_VAR_neon_pg_credentials; "" until
	// SetCredentials.
	credsJSON string
	// AcceptShort records that the user chose to continue with a token that
	// has less than the minimum life left.
	AcceptShort bool
}

// activeNeonSession is the process-wide holder.
var activeNeonSession struct {
	mu sync.Mutex
	s  *neonSession
}

func currentNeonSession() *neonSession {
	activeNeonSession.mu.Lock()
	defer activeNeonSession.mu.Unlock()
	return activeNeonSession.s
}

func setActiveNeonSession(s *neonSession) {
	activeNeonSession.mu.Lock()
	defer activeNeonSession.mu.Unlock()
	activeNeonSession.s = s
}

// beginNeonSession makes a token session the active one. clear empties the
// holder. A token that already has less than neonMinTerraformLife left was
// accepted by the user (ensureNeonSession returns one only after "Continue
// anyway"), so the session starts with AcceptShort set.
func beginNeonSession(tok NeonToken, refresh func(context.Context, io.Writer) (NeonToken, error)) (*neonSession, func()) {
	registerSecret(tok.Value)
	s := &neonSession{mode: sessionToken, tok: tok, refresh: refresh}
	if !tok.ExpiresAt.IsZero() && time.Until(tok.ExpiresAt) < neonMinTerraformLife {
		s.AcceptShort = true
	}
	setActiveNeonSession(s)
	return s, func() { clearNeonSession(s) }
}

// beginDegradedNeonSession makes a session with no token and no credentials
// the active one.
func beginDegradedNeonSession() (*neonSession, func()) {
	s := &neonSession{mode: sessionDegraded}
	setActiveNeonSession(s)
	return s, func() { clearNeonSession(s) }
}

// clearNeonSession empties the holder if s is still the active session, and
// drops the secrets s held.
func clearNeonSession(s *neonSession) {
	activeNeonSession.mu.Lock()
	if activeNeonSession.s == s {
		activeNeonSession.s = nil
	}
	activeNeonSession.mu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.mode = sessionEmpty
	s.tok = NeonToken{}
	s.credsJSON = ""
}

// SetCredentials stores the Postgres credentials JSON for later terraform
// processes.
func (s *neonSession) SetCredentials(json string) {
	registerSecret(json)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.credsJSON = json
}

// terraformEnv is what a tfConfig command in a Neon dir adds to childEnv(),
// following newTerraformCmd's rules 3 to 5.
func (s *neonSession) terraformEnv(now time.Time) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.mode {
	case sessionDegraded:
		return nil, nil
	case sessionToken:
	default:
		return nil, errNeonSessionRequired
	}
	if !s.tok.ExpiresAt.IsZero() {
		left := s.tok.ExpiresAt.Sub(now)
		accepted := s.AcceptShort && left > 0
		if left < neonMinTerraformLife && !accepted {
			return nil, errNeonTokenShort
		}
	}
	env := []string{neonAPIKeyEnvName + "=" + s.tok.Value}
	if s.credsJSON != "" {
		env = append(env, neonPGCredentialsEnvName+"="+s.credsJSON)
	}
	return env, nil
}

// EnsureFresh makes sure the token outlives the next terraform process. A
// token with less than neonMinTerraformLife left is refreshed with the
// session's refresh function, which waits for it to expire and writes its
// countdown to out. With AcceptShort, only a token that has actually expired
// is refreshed. A token of unknown expiry (NEON_API_KEY) is used as is.
// Callers run it inside their tea.Cmd or flow step, before newTerraformCmd.
func (s *neonSession) EnsureFresh(ctx context.Context, out io.Writer) error {
	s.mu.Lock()
	if s.mode != sessionToken || s.tok.ExpiresAt.IsZero() {
		s.mu.Unlock()
		return nil
	}
	left := time.Until(s.tok.ExpiresAt)
	if left >= neonMinTerraformLife || (s.AcceptShort && left > 0) {
		s.mu.Unlock()
		return nil
	}
	refresh := s.refresh
	s.mu.Unlock()

	if refresh == nil {
		kind := neonAuthShort
		if left <= 0 {
			kind = neonAuthExpired
		}
		return &NeonAuthError{Kind: kind, Remaining: left}
	}
	if out == nil {
		out = io.Discard
	}
	// The lock is not held while refresh waits, so newTerraformCmd never
	// blocks on it.
	tok, err := refresh(ctx, out)
	if err != nil {
		var authErr *NeonAuthError
		if errors.As(err, &authErr) {
			return err
		}
		return &NeonAuthError{Kind: neonAuthRefreshFailed, Remaining: left, Err: err}
	}
	registerSecret(tok.Value)
	if !tok.ExpiresAt.IsZero() {
		if newLeft := time.Until(tok.ExpiresAt); newLeft < neonMinTerraformLife {
			return &NeonAuthError{Kind: neonAuthShort, Remaining: newLeft}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode != sessionToken {
		// Cleared while refreshing: the run is over.
		return errNeonSessionRequired
	}
	s.tok = tok
	s.AcceptShort = false
	return nil
}

// ensureActiveNeonSessionFresh runs EnsureFresh on the active session, if
// there is one.
func ensureActiveNeonSessionFresh(ctx context.Context, out io.Writer) error {
	if s := currentNeonSession(); s != nil {
		return s.EnsureFresh(ctx, out)
	}
	return nil
}

// activeNeonTokenSource is the source of the active session's token, or ""
// when there is none.
func activeNeonTokenSource() NeonTokenSource {
	s := currentNeonSession()
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode != sessionToken {
		return ""
	}
	return s.tok.Source
}
