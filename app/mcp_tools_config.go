package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v2"

	"madappgang.com/meroku/yamledit"
)

// The tools for settings: config_get, env_create and one config_set_* for each
// group of settings.

const (
	// configLargestChars is the size of the longest answer of config_get.
	configLargestChars = 100_000

	codeEnvExists      = "env_exists"
	codeResultTooLarge = "result_too_large"
)

func configTools() ([]mcpTool, error) {
	tools := []mcpTool{
		{
			Name:  "config_get",
			Title: "Read settings",
			Description: "Shows the settings of one environment as its YAML file has them: all of them, or only some sections. " +
				"A setting that is not in the answer is not set. [REDACTED] is a secret or an environment variable that is set but not shown. " +
				"unknown_keys have no effect. Reads the local file; what is deployed is in env_status.\n" +
				"The config_set_ tools change settings, each its own part. In set, send settings in the shape of this answer; what is not sent stays. " +
				"In unset and rename, a path names a list entry in brackets: services[api].memory. rename runs first and leaves references as they are. " +
				"Every change is validated, and written as a whole or not at all. The answer has the changes, warnings, " +
				"and what the next deploy replaces or deletes: tell the user about that.",
			Input: schemaFields{
				envArgument(),
				{Name: "sections", Schema: &schemaNode{Type: "array", Items: &schemaNode{Type: "string"},
					Description: "Top-level keys of the YAML to show, such as services. Default all."}},
			},
			Required:       []string{"env"},
			Annotations:    mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
			MaxResultChars: configLargestChars,
			Run:            configGet,
		},
		{
			Name:  "env_create",
			Title: "Create environment",
			Description: "Creates the YAML file of a new environment: a backend on Fargate in its own VPC, no database. " +
				"Never overwrites a file; AWS changes with plan and deploy. The names prod and production make a production environment. " +
				"Name, project, region and account cannot be changed later by a tool: ask the user when they are not clear. " +
				"The config_set_ tools change an existing environment.",
			Input: schemaFields{
				{Name: "name", Schema: &schemaNode{Type: "string", Pattern: newEnvNamePattern.String(),
					Description: "Lower-case letters only, such as dev, staging or prod."}},
				{Name: "aws_profile", Schema: &schemaNode{Type: "string",
					Description: "Profile in this machine's AWS configuration, of the environment's account."}},
				{Name: "region", Schema: &schemaNode{Type: "string", Pattern: `^[a-z]{2}(-[a-z]+)+-[0-9]+$`,
					Description: "AWS region, such as eu-central-1. Default is the profile's region."}},
				{Name: "account_id", Schema: &schemaNode{Type: "string", Pattern: "^[0-9]{12}$",
					Description: "AWS account. Needed only when the AWS configuration does not name the profile's."}},
				{Name: "project", Schema: &schemaNode{Type: "string",
					Description: "Project name, part of AWS resource names. Needed for the first environment; later ones take the same."}},
				{Name: "vpc_cidr", Schema: &schemaNode{Type: "string",
					Description: "Range of the VPC, such as 10.42.0.0/16. Default is a random one that no other environment uses."}},
			},
			Required:    []string{"name", "aws_profile"},
			Annotations: mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
			Run:         envCreate,
		},
	}
	for _, g := range configGroups {
		t, err := configSetTool(g.Name)
		if err != nil {
			return nil, err
		}
		tools = append(tools, t)
	}
	return tools, nil
}

// configSections are the top-level keys of an env YAML.
func configSections() []string {
	var keys []string
	env := reflect.TypeOf(Env{})
	for i := range env.NumField() {
		if name := yamlFieldName(env.Field(i)); name != "" {
			keys = append(keys, name)
		}
	}
	return keys
}

type configGetResult struct {
	Config           map[string]interface{} `json:"config"`
	Digest           string                 `json:"digest"`
	SchemaVersion    int                    `json:"schema_version"` // of the file
	MigrationPending bool                   `json:"migration_pending"`
	UnknownKeys      []unknownKey           `json:"unknown_keys"`
}

func configGet(_ context.Context, c *mcpCall) (interface{}, error) {
	var in struct {
		Env      string   `json:"env"`
		Sections []string `json:"sections"`
	}
	if err := c.decode(&in); err != nil {
		return nil, err
	}
	known := configSections()
	for i, section := range in.Sections {
		if !slices.Contains(known, section) {
			return nil, invalidArguments(fmt.Sprintf("sections[%d]", i), "There is no section %q. The sections are: %s.", section, strings.Join(known, ", "))
		}
	}
	f, data, err := c.loadEnv(in.Env)
	if err != nil {
		return nil, err
	}
	raw, err := yamledit.Decode(f.Data)
	if err != nil {
		return nil, err
	}
	version := detectSchemaVersion(raw)

	shown, unknown := configForDisplay(data)
	asked := func(section string) bool { return len(in.Sections) == 0 || slices.Contains(in.Sections, section) }
	for section := range shown {
		if !asked(section) {
			delete(shown, section)
		}
	}
	out := configGetResult{Config: shown, Digest: f.Digest.String(), SchemaVersion: version,
		MigrationPending: version < CurrentSchemaVersion, UnknownKeys: []unknownKey{}}
	for _, key := range unknown {
		steps, err := parseConfigPath(key.Path)
		if err != nil {
			return nil, err
		}
		if asked(steps[0].name) {
			out.UnknownKeys = append(out.UnknownKeys, key)
		}
	}
	return out, checkConfigSize(out)
}

// checkConfigSize refuses an answer that a client would cut.
func checkConfigSize(r configGetResult) error {
	whole, err := marshalSchema(r)
	if err != nil {
		return err
	}
	if len(whole) <= configLargestChars {
		return nil
	}
	sizes := map[string]int{}
	for section, value := range r.Config {
		text, err := marshalSchema(value)
		if err != nil {
			return err
		}
		sizes[section] = len(text)
	}
	next := "Call config_get with some of the sections."
	if len(sizes) <= 1 {
		next = "One section cannot be shown in parts. A person can read it in the YAML file."
	}
	return &toolError{Code: codeResultTooLarge,
		Message:  fmt.Sprintf("The settings have %d characters, and an answer can have %d.", len(whole), configLargestChars),
		Details:  map[string]interface{}{"sections": sizes},
		NextStep: next}
}

type envCreateArguments struct {
	Name       string `json:"name"`
	AWSProfile string `json:"aws_profile"`
	Region     string `json:"region"`
	AccountID  string `json:"account_id"`
	Project    string `json:"project"`
	VPCCIDR    string `json:"vpc_cidr"`
}

type envCreateResult struct {
	File     string                 `json:"file"` // relative to the project
	Config   map[string]interface{} `json:"config"`
	Warnings []ConfigWarning        `json:"warnings"`
}

func envCreate(_ context.Context, c *mcpCall) (interface{}, error) {
	var in envCreateArguments
	if err := c.decode(&in); err != nil {
		return nil, err
	}
	if err := validNewEnvName(in.Name); err != nil {
		return nil, invalidArguments("name", "%v.", err)
	}
	taken, exists, err := existingEnvFile(c.root, in.Name)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, c.envExists(in.Name, taken)
	}
	project, err := c.projectOfNewEnv(in.Project)
	if err != nil {
		return nil, err
	}
	account, region, err := awsPlaceOfNewEnv(in)
	if err != nil {
		return nil, err
	}
	vpcCIDR := in.VPCCIDR
	if vpcCIDR == "" {
		if vpcCIDR, err = c.freeVPCCIDR(in.Name); err != nil {
			return nil, &toolError{Code: codeValidationFailed, Message: err.Error(), NextStep: "Send vpc_cidr."}
		}
	}

	e := createEnv(project, in.Name, vpcCIDR)
	e.AWSProfile, e.AccountID, e.Region = in.AWSProfile, account, region
	if !reS3BucketName.MatchString(e.StateBucket) {
		return nil, invalidArguments("project", "The Terraform state bucket would be named %s, which S3 does not accept. "+
			"The names of the project and the environment may have lower-case letters, digits and hyphens, and %d characters together.",
			e.StateBucket, s3BucketNameLength-(len(e.StateBucket)-len(project)-len(in.Name)))
	}
	text, err := yaml.Marshal(e)
	if err != nil {
		return nil, err
	}
	data, err := yamledit.Decode(text)
	if err != nil {
		return nil, err
	}
	secrets, keep := configSecrets(data, configSecretRules)
	c.mask.add(secrets, keep...)
	check := &configEdit{root: c.root, change: configChange{Env: in.Name}, mask: c.mask,
		file: envFile{Path: filepath.Join(c.root, in.Name+".yaml")}}
	warnings, err := check.validate(text)
	if err != nil {
		return nil, err
	}

	file, err := createEnvironment(c.root, e)
	var raced *envExistsError
	if errors.As(err, &raced) {
		return nil, c.envExists(raced.Name, raced.Path)
	}
	if err != nil {
		return nil, err
	}
	shown, _ := configForDisplay(data)
	return envCreateResult{File: c.relative(file), Config: shown, Warnings: warnings}, nil
}

const s3BucketNameLength = 63

var reS3BucketName = regexp.MustCompile(fmt.Sprintf("^[a-z0-9][a-z0-9.-]{1,%d}[a-z0-9]$", s3BucketNameLength-2))

func (c *mcpCall) envExists(name, file string) error {
	file = c.relative(file)
	return &toolError{Code: codeEnvExists, Message: fmt.Sprintf("The environment %s exists already: %s. Nothing was written.", name, file),
		Details:  map[string]interface{}{"env": name, "file": file},
		NextStep: "Choose another name, or change the existing environment with the config_set_ tools."}
}

// relative is a path in the project as the tools show it.
func (c *mcpCall) relative(file string) string {
	if rel, err := filepath.Rel(c.root, file); err == nil {
		return filepath.ToSlash(rel)
	}
	return file
}

// projectOfNewEnv returns the project name for a new environment: the one the
// other environments have, or asked when there is none.
func (c *mcpCall) projectOfNewEnv(asked string) (string, error) {
	envs, err := listMCPEnvs(c.root)
	if err != nil {
		return "", err
	}
	var known []string
	for _, e := range envs {
		if e.Project != "" && !slices.Contains(known, e.Project) {
			known = append(known, e.Project)
		}
	}
	switch {
	case len(known) == 0 && asked == "":
		return "", invalidArguments("project", "project is required, because this is the first environment.")
	case len(known) == 0 || slices.Contains(known, asked):
		return asked, nil
	case asked != "":
		return "", invalidArguments("project", "project must be %s, as in the other environments.", orList(known))
	case len(known) > 1:
		return "", invalidArguments("project", "project is required, because the environments have different ones: %s.", strings.Join(known, ", "))
	}
	return known[0], nil
}

// awsPlaceOfNewEnv returns the account and the region of a new environment:
// what the arguments say, else what the AWS configuration of this machine says
// about the profile. It does not call AWS.
func awsPlaceOfNewEnv(in envCreateArguments) (account, region string, err error) {
	if strings.TrimSpace(in.AWSProfile) == "" {
		return "", "", invalidArguments("aws_profile", "aws_profile is empty.")
	}
	files, err := config.NewEnvConfig()
	if err != nil {
		return "", "", fmt.Errorf("reading the AWS settings of the environment: %w", err)
	}
	profile, err := config.LoadSharedConfigProfile(context.Background(), in.AWSProfile, func(o *config.LoadSharedConfigOptions) {
		if files.SharedConfigFile != "" {
			o.ConfigFiles = []string{files.SharedConfigFile}
		}
		if files.SharedCredentialsFile != "" {
			o.CredentialsFiles = []string{files.SharedCredentialsFile}
		}
	})
	var missing config.SharedConfigProfileNotExistError
	switch {
	case errors.As(err, &missing):
		e := invalidArguments("aws_profile", "The AWS configuration of this machine has no profile %q.", in.AWSProfile)
		if names := awsProfileNames(files.SharedConfigFile); len(names) > 0 {
			e.Details["profiles"] = names
		}
		e.NextStep = "Ask the user which profile belongs to the environment."
		return "", "", e
	case err != nil:
		return "", "", &toolError{Code: codeAWSError, Message: fmt.Sprintf("The profile %s cannot be read: %v", in.AWSProfile, err),
			NextStep: "A person has to correct the AWS configuration."}
	}

	known := profile.SSOAccountID
	if profile.RoleARN != "" {
		// The SSO login is only the way into the role.
		known = ""
		if role, err := arn.Parse(profile.RoleARN); err == nil {
			known = role.AccountID
		}
	}
	account, region = in.AccountID, in.Region
	switch {
	case account == "":
		account = known
	case known != "" && known != account:
		return "", "", invalidArguments("account_id", "The profile %s belongs to account %s, not to %s.", in.AWSProfile, known, account)
	}
	if region == "" {
		region = profile.Region
	}
	var fields []string
	next := ""
	if account == "" {
		fields = append(fields, "account_id")
		next = "Send account_id. This command prints it: aws sts get-caller-identity --query Account --output text --profile " + in.AWSProfile + ". "
	}
	if region == "" {
		fields = append(fields, "region")
		next += "Ask the user for the region and send it."
	}
	if len(fields) > 0 {
		return "", "", &toolError{Code: codeAWSIdentityMissing,
			Message:  fmt.Sprintf("The AWS configuration does not say the %s of the profile %s.", strings.Join(fields, " and "), in.AWSProfile),
			Details:  map[string]interface{}{"fields": fields},
			NextStep: strings.TrimSpace(next)}
	}
	return account, region, nil
}

// awsProfileNames lists the profiles of an AWS configuration file, "" for the
// default one. It is a help in an error, so a file that cannot be read has none.
func awsProfileNames(file string) []string {
	if file == "" {
		file = config.DefaultSharedConfigFilename()
	}
	text, err := ReadAWSConfig(file)
	if err != nil {
		return nil
	}
	names, err := ParseAWSConfigProfiles(text)
	if err != nil {
		return nil
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// freeVPCCIDR picks a network range that no other environment of the project
// uses, wherever its YAML is.
func (c *mcpCall) freeVPCCIDR(name string) (string, error) {
	deps := defaultVPCCIDRDeps()
	inDir := deps.siblings
	deps.siblings = func(root, self string) ([]vpcCIDRUse, error) {
		used, err := inDir(root, self)
		if err != nil {
			return nil, err
		}
		// There need not be a project/.
		more, _ := inDir(filepath.Join(root, "project"), self)
		return append(used, more...), nil
	}
	return newEnvVPCCIDRWith(deps, c.root, name)
}

// configGroupText is what the tool of a group says about itself. All tools
// together have to stay small, because some clients load every one of them.
type configGroupText struct {
	title string
	// what the settings are, and which tool has those that could be looked for
	// here too.
	what string
	// unset is a path as an example.
	unset string
	// later is what the tool cannot check and a plan does.
	later string
}

const subscriptionNote = " To change detail_type of an events.subscribes entry without name, unset it and set the new entry in one call."

var configGroupTexts = map[configGroup]configGroupText{
	groupEnvironment: {
		title: "Change the environment",
		what: "Environment-wide settings: AWS profile, production mark, automatic deploys, where images live (ecr_*), log retention, " +
			"DNS record ownership, X-Ray. One workload's log retention and deploys are in its own tool, such as config_set_services.",
		unset: "ecr_trusted_accounts[000000000000/staging]",
		later: "the profile's login and account",
	},
	groupNetwork: {
		title: "Change the network",
		what: "The VPC, how tasks reach the internet (public addresses or NAT), the load balancer, the API's domain. " +
			"CloudFront and Amplify domains are in config_set_web, email domains in config_set_messaging.",
		unset: "domain.additional_domains[example.com]",
		later: "VPCs in AWS, certificates, DNS",
	},
	groupBackend: {
		title: "Change the backend",
		what: "The main backend service (workload): image, size, scaling, environment variables, health check, permissions, events, " +
			"file systems, vaults, GitHub deploy role, pgAdmin. Other services are in config_set_services." + subscriptionNote,
		unset: "workload.backend_env_variables.LOG_LEVEL",
		later: "that the image exists, events already deployed",
	},
	groupServices: {
		title: "Change services",
		what: "Services: containers that always run, besides the main backend (config_set_backend). " +
			"Containers started by a schedule are in config_set_scheduled_tasks, by an event in config_set_event_tasks." + subscriptionNote,
		unset: "services[api].memory or services[old]",
		later: "that the image exists, events already deployed",
	},
	groupScheduledTasks: {
		title: "Change scheduled tasks",
		what: "Scheduled tasks: containers that start at set times (cron or rate) and end. " +
			"Containers started by an event are in config_set_event_tasks, those that always run in config_set_services.",
		unset: "scheduled_tasks[cleanup]",
		later: "that the image exists",
	},
	groupEventTasks: {
		title: "Change event tasks",
		what: "Event tasks: containers that an EventBridge event starts and that end. " +
			"Events for a running service are in its events.subscribes (config_set_services, config_set_backend), the bus in config_set_messaging.",
		unset: "event_processor_tasks[on-upload].rules[created]",
		later: "that the image exists",
	},
	groupDatabase: {
		title: "Change databases",
		what: "PostgreSQL on RDS or Aurora (postgres), PostgreSQL at Neon (neon), Valkey cache (valkey). " +
			"A workload's access to Neon is in config_set_backend or config_set_services, pgAdmin in config_set_backend.",
		unset: "postgres.max_capacity",
		later: "a move to other subnets, the Neon login",
	},
	groupStorage: {
		title: "Change storage and keys",
		what: "S3 buckets, shared folders of the data bucket, EFS file systems, vaults of shared secrets (names only), KMS signing and HMAC keys. " +
			"What a workload uses of them is in its own tool, such as config_set_services.",
		unset: "buckets[uploads].cors_rules",
		later: "that bucket names are free",
	},
	groupMessaging: {
		title: "Change messaging",
		what: "The environment's queue (sqs), more SQS queues and SNS topics (extensions), sending email (ses), the event bus. " +
			"The events a workload sends or receives are in its own tool, such as config_set_services.",
		unset: "extensions.sqs_queues[jobs]",
		later: "DNS of email domains, sharing the bus",
	},
	groupWeb: {
		title: "Change web apps",
		what: "User sign-in (cognito), live updates over GraphQL (pubsub_appsync), web apps built from GitHub (amplify_apps), CDNs (cloudfront_distributions). " +
			"The API's domain and load balancer are in config_set_network.",
		unset: "amplify_apps[web].branches[develop]",
		later: "certificates, DNS, GitHub access",
	},
	groupCompute: {
		title: "Change EC2 and CI",
		what: "Pools of EC2 instances that containers can run on instead of Fargate (compute), CodeBuild runners for GitHub Actions (github_runners). " +
			"A workload's pool, CPU and memory are in its own tool, such as config_set_services.",
		unset: "compute.pools[batch].max_size",
		later: "instance types, quotas, the GitHub token",
	},
}

func configSetTool(group configGroup) (mcpTool, error) {
	text, ok := configGroupTexts[group]
	if !ok {
		return mcpTool{}, fmt.Errorf("the settings group %s has no description", group)
	}
	set, err := configGroupNode(group)
	if err != nil {
		return mcpTool{}, err
	}
	set.Description = "List entries with a required name are merged by it or added; other lists are replaced."
	return mcpTool{
		Name:        "config_set_" + string(group),
		Title:       text.title,
		Description: text.what + "\nWrites the YAML file only. Read config_get first. Not checked until a plan: " + text.later + ".",
		Input: schemaFields{
			{Name: "env", Schema: &schemaNode{Type: "string"}},
			{Name: "set", Schema: set},
			{Name: "unset", Schema: &schemaNode{Type: "array", Items: &schemaNode{Type: "string"},
				Description: "Paths, such as " + text.unset + "."}},
			{Name: "rename", Schema: &schemaNode{Type: "array",
				Items: &schemaNode{Type: "object", AdditionalProperties: false, Required: []string{"path", "to"}, Properties: schemaFields{
					{Name: "path", Schema: &schemaNode{Type: "string"}},
					{Name: "to", Schema: &schemaNode{Type: "string"}},
				}}}},
			{Name: "dry_run", Schema: &schemaNode{Type: "boolean", Description: "Write nothing."}},
			{Name: "allow_comment_loss", Schema: &schemaNode{Type: "boolean", Description: "Only after the error comments_would_be_lost."}},
		},
		Required:    []string{"env"},
		Unchecked:   []string{"set"}, // applyConfigChange checks it
		Annotations: mcp.ToolAnnotations{DestructiveHint: boolPtr(true), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
		Run:         func(ctx context.Context, c *mcpCall) (interface{}, error) { return configSet(ctx, c, group) },
	}, nil
}

func configSet(ctx context.Context, c *mcpCall, group configGroup) (interface{}, error) {
	var in struct {
		Env              string                 `json:"env"`
		Set              map[string]interface{} `json:"set"`
		Unset            []string               `json:"unset"`
		Rename           []renameEntry          `json:"rename"`
		DryRun           bool                   `json:"dry_run"`
		AllowCommentLoss bool                   `json:"allow_comment_loss"`
	}
	if err := c.decode(&in); err != nil {
		return nil, err
	}
	secrets, keep := configSecrets(in.Set, configSecretRules)
	c.mask.add(secrets, keep...)
	if _, err := c.findEnv(in.Env); err != nil {
		return nil, err
	}
	result, err := applyConfigChange(ctx, c.root, configChange{Env: in.Env, Group: group, Set: in.Set, Unset: in.Unset,
		Rename: in.Rename, DryRun: in.DryRun, AllowCommentLoss: in.AllowCommentLoss})
	var refused *toolError
	if errors.As(err, &refused) && refused.Code == codeUnknownPath && refused.NextStep == "" {
		keys, _ := configGroupKeys(group)
		refused.NextStep = "config_get shows the settings and entries there are. This tool changes: " + strings.Join(keys, ", ") + "."
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}
