package main

import (
	"context"
	"errors"
	"slices"
	"strings"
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
