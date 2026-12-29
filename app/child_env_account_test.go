package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

const environmentProfileConfig = `[profile example-dev]
region = eu-central-1
role_arn = arn:aws:iam::000000000000:role/example
credential_source = Environment

[profile example-keys]
region = eu-central-1
aws_access_key_id = PROFILEKEY
aws_secret_access_key = example
`

// Terraform takes the keys of the shell as they are, where the SDK in this
// process assumes the role of the profile with them.
func TestTerraformInAnotherAccount(t *testing.T) {
	cloud := newFakeAWS(t)
	cloud.useAWSConfig(t, environmentProfileConfig)

	commands := []struct {
		purpose tfPurpose
		args    string
		checked bool
	}{
		{tfConfig, "plan", true},
		{tfConfig, "apply plan.tfplan", true},
		{tfConfig, "destroy", true},
		{tfConfig, "import aws_s3_bucket.data example", true},
		{tfState, "state rm aws_s3_bucket.data", true},
		{tfState, "state push -", true},
		{tfState, "state pull", false},
		{tfState, "show -json", false},
	}
	for _, test := range []struct {
		name            string
		profile         string
		idName, keyName string
		account         string // of the shell's keys
		refused         bool
	}{
		{"keys of another account", "example-dev", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "111111111111", true},
		{"keys under their other names", "example-dev", "AWS_ACCESS_KEY", "AWS_SECRET_KEY", "111111111111", true},
		{"keys of the same account", "example-dev", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "000000000000", false},
		{"a profile with keys of its own", "example-keys", "AWS_ACCESS_KEY", "AWS_SECRET_KEY", "111111111111", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(test.idName, "SHELLKEY")
			t.Setenv(test.keyName, "planted-shell-secret")
			cloud.accounts["SHELLKEY"] = test.account
			e := Env{Env: "dev", AWSProfile: test.profile, AccountID: "000000000000", Region: "eu-central-1"}
			for _, c := range commands {
				cloud.calls = nil
				cmd, err := newTerraformCmdWithBinary(t.Context(), c.purpose, t.TempDir(), "terraform", e, strings.Fields(c.args)...)
				if !test.refused || !c.checked {
					if err != nil {
						t.Errorf("%s: %v", c.args, err)
						continue
					}
					hasKey := slices.ContainsFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, test.keyName+"=") })
					if usesKeys := test.profile == "example-dev"; hasKey != usesKeys {
						t.Errorf("%s: the child has %s: %t, want %t", c.args, test.keyName, hasKey, usesKeys)
					}
					if (!c.checked || test.profile == "example-keys") && len(cloud.calls) > 0 {
						t.Errorf("%s asked AWS: %v", c.args, cloud.calls)
					}
					continue
				}
				var refused *toolError
				if !errors.As(err, &refused) || refused.Code != codeAWSAccountMismatch {
					t.Fatalf("%s: error %v, want %s", c.args, err, codeAWSAccountMismatch)
				}
				if refused.Details["expected"] != "000000000000" || refused.Details["actual"] != "111111111111" {
					t.Errorf("%s: details %v", c.args, refused.Details)
				}
				// The terminal UI prints it as the error of a Terraform step.
				text := (&terraformStepError{Err: err}).Error()
				for _, want := range []string{"keys of the shell", "Export the credentials of the role itself", "source_profile or SSO"} {
					if !strings.Contains(text, want) {
						t.Errorf("%s: %q does not say %q", c.args, text, want)
					}
				}
				if strings.Contains(text, "planted-shell-secret") || strings.Contains(text, "SHELLKEY") {
					t.Errorf("%s: the message has a key: %s", c.args, text)
				}
			}
		})
	}
}

// Without an account in the YAML, the one of the role is the right one. The SDK
// assumes a role at the public address of STS whatever the endpoint settings
// say, so nothing here may ask for the credentials of the profile.
func TestTerraformInAnotherAccountThanTheRole(t *testing.T) {
	newFakeAWS(t).useAWSConfig(t, environmentProfileConfig)
	t.Setenv("AWS_ACCESS_KEY_ID", "SHELLKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "example")
	ask := awsAccountOf
	defer func() { awsAccountOf = ask }()
	shell := "111111111111"
	awsAccountOf = func(_ context.Context, cfg aws.Config) (string, error) {
		if _, static := cfg.Credentials.(credentials.StaticCredentialsProvider); static {
			return shell, nil
		}
		return "000000000000", nil
	}
	plan := func() error {
		_, err := newTerraformCmdWithBinary(t.Context(), tfConfig, t.TempDir(), "terraform", Env{Env: "dev", AWSProfile: "example-dev", Region: "eu-central-1"}, "plan")
		return err
	}
	var refused *toolError
	if err := plan(); !errors.As(err, &refused) || refused.Code != codeAWSAccountMismatch || refused.Details["expected"] != "000000000000" {
		t.Errorf("error %v, want %s", err, codeAWSAccountMismatch)
	}
	shell = "000000000000"
	if err := plan(); err != nil {
		t.Errorf("keys of the same account: %v", err)
	}
}

func TestTerraformAccountThatAWSDoesNotTell(t *testing.T) {
	newFakeAWS(t).useAWSConfig(t, environmentProfileConfig)
	t.Setenv("AWS_ACCESS_KEY_ID", "UNKNOWNKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "example")
	e := Env{Env: "dev", AWSProfile: "example-dev", AccountID: "000000000000", Region: "eu-central-1"}
	_, err := newTerraformCmdWithBinary(t.Context(), tfConfig, t.TempDir(), "terraform", e, "plan")
	var refused *toolError
	if !errors.As(err, &refused) || refused.Code != codeAWSError {
		t.Fatalf("error %v, want %s", err, codeAWSError)
	}
}

// The keys of the shell can belong to another role or user of the same account.
func TestTerraformAsSomebodyElseInTheSameAccount(t *testing.T) {
	cloud := newFakeAWS(t)
	cloud.useAWSConfig(t, environmentProfileConfig)
	t.Setenv("AWS_ACCESS_KEY_ID", "SHELLKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "example")
	cloud.accounts["SHELLKEY"] = "000000000000"
	const role = "arn:aws:sts::000000000000:assumed-role/example/"
	shell := ""
	ask, printed := awsCallerOf, terraformLazyOutput
	defer func() { awsCallerOf, terraformLazyOutput = ask, printed }()
	awsCallerOf = func(_ context.Context, cfg aws.Config) (string, error) {
		if _, static := cfg.Credentials.(credentials.StaticCredentialsProvider); static {
			return shell, nil
		}
		return role + "1700000000", nil
	}
	plan := func(ctx context.Context) error {
		e := Env{Env: "dev", AWSProfile: "example-dev", AccountID: "000000000000", Region: "eu-central-1"}
		_, err := newTerraformCmdWithBinary(ctx, tfConfig, t.TempDir(), "terraform", e, "plan")
		return err
	}

	for _, shell = range []string{"arn:aws:iam::000000000000:user/example", "arn:aws:sts::000000000000:assumed-role/another/1700000000", ""} {
		err := plan(withProfileIdentity(t.Context()))
		var refused *toolError
		if !errors.As(err, &refused) || refused.Code != codeAWSAccountMismatch {
			t.Fatalf("keys of %q: error %v, want %s", shell, err, codeAWSAccountMismatch)
		}
		if !strings.Contains(refused.Message, "profile with SSO, or with a source_profile that has keys of its own") ||
			refused.Details["expected"] != "arn:aws:sts::000000000000:assumed-role/example" {
			t.Errorf("keys of %q: %s %v", shell, refused.Message, refused.Details)
		}
	}
	shell = role + "another-session"
	if err := plan(withProfileIdentity(t.Context())); err != nil {
		t.Errorf("another session of the same role: %v", err)
	}

	// A person at the terminal sees one line, and goes on.
	var out strings.Builder
	terraformLazyOutput, terraformUsesShellKeys = &out, sync.Once{}
	shell = "arn:aws:iam::000000000000:user/example"
	for range 2 {
		if err := plan(t.Context()); err != nil {
			t.Errorf("in the terminal UI: %v", err)
		}
	}
	if strings.Count(out.String(), "Terraform uses the AWS keys of the shell") != 1 || strings.Count(out.String(), "\n") != 1 {
		t.Errorf("printed: %q", out.String())
	}
}

// Both entrances of an agent ask for the identity of the profile.
func TestAgentsWorkAsTheProfile(t *testing.T) {
	strict := false
	see := func(ctx context.Context) error {
		strict = ctx.Value(profileIdentityKey{}) != nil
		return nil
	}
	tool := mcpTool{Name: "example", Run: func(ctx context.Context, _ *mcpCall) (interface{}, error) { return nil, see(ctx) }}
	if _, err := runMCPTool(t.Context(), tool, &mcpCall{}, nil); err != nil || !strict {
		t.Errorf("a tool: strict %t, %v", strict, err)
	}

	p := newJobsProject(t, bucketScenario())
	was := runJobs[runPlan]
	defer func() { runJobs[runPlan] = was }()
	runJobs[runPlan] = func(ctx context.Context, _ *runHandle) error { return see(ctx) }
	strict = false
	if st := p.run(runRequest{Kind: runPlan}); st.Status != runSucceeded || !strict {
		t.Errorf("a run: strict %t, %s %+v", strict, st.Status, st.Error)
	}
}
