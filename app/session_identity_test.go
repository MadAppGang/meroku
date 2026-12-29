package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sts"
)

func TestIsAWSLoginExpired(t *testing.T) {
	for text, want := range map[string]bool{
		"operation error STS: GetCallerIdentity, api error ExpiredToken: The security token included in the request is expired":                      true,
		"api error ExpiredTokenException: The security token included in the request is expired":                                                     true,
		"api error RequestExpired: Request has expired.":                                                                                             true,
		"get credentials: failed to refresh cached credentials, refresh cached SSO token failed, unable to refresh SSO token, InvalidGrantException": true,
		"cached SSO token is expired, or not present, and cannot be refreshed":                                                                       true,
		"failed to refresh cached credentials, failed to read cached SSO token file, open /home/example/.aws/sso/cache/x.json: no such file":         true,
		"operation error SSO: GetRoleCredentials, api error UnauthorizedException: Session token not found or invalid":                               true,
		"Error when retrieving token from sso: Token has expired and refresh failed":                                                                 true,
		"The SSO session associated with this profile has expired or is otherwise invalid. To refresh this SSO session run aws sso login":            true,
		"your login session has expired, please reauthenticate":                                                                                      true,

		"tls: failed to verify certificate: x509: certificate has expired or is not yet valid": false,
		"GitHub: 401 token expired":                     false,
		"Neon: the API key has expired":                 false,
		"the ACM certificate of example.com is expired": false,
		"AccessDenied on s3:GetObject. Check the profile (for SSO: aws sso login --profile example-dev)": false,
		"operation error SSO Admin: ListInstances, api error AccessDeniedException: not authorized":      false,
		"failed to refresh cached credentials, no EC2 IMDS role found":                                   false,
	} {
		if got := isAWSLoginExpired(errors.New(text)); got != want {
			t.Errorf("isAWSLoginExpired(%q) = %t", text, got)
		}
	}
	if isAWSLoginExpired(nil) {
		t.Error("no error is an expired login")
	}
}

// brokenCredentialProcess is an AWS config whose credential_process prints text.
func brokenCredentialProcess(t *testing.T, text string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "credentials.sh")
	if err := os.WriteFile(script, []byte("cat <<'END'\n"+text+"\nEND\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("[profile example-dev]\nregion = eu-central-1\ncredential_process = /bin/sh %q\n", script)
}

func TestErrorOfACredentialProcess(t *testing.T) {
	if !applySurvivesWorker {
		t.Skip("the credential_process is a shell script")
	}
	const secret = "planted-secret-key"
	e := Env{AWSProfile: "example-dev"}
	for name, output := range map[string]string{
		"not JSON":               "SecretAccessKey: " + secret,
		"with a sign of a login": "ExpiredToken, error: x " + secret,
		"with no access key":     `{"Version": 1, "SecretAccessKey": "` + secret + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			newFakeAWS(t).useAWSConfig(t, brokenCredentialProcess(t, output))
			cfg, err := terraformAWSIdentityFor(e).loadConfig(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			_, err = sts.NewFromConfig(cfg).GetCallerIdentity(context.Background(), &sts.GetCallerIdentityInput{})
			if err == nil {
				t.Fatal("the profile gave credentials")
			}
			// Terraform has the same SDK, and only its text arrives here.
			for _, err := range []error{err, fmt.Errorf("asking AWS: %w", err), errors.New(err.Error())} {
				if isAWSLoginExpired(err) {
					t.Errorf("taken for an expired login: %v", err)
				}
				failure := wantToolError(t, awsToolError(e, err), codeAWSError)
				if strings.Contains(failure.Message+failure.NextStep, secret) || !strings.Contains(failure.Message, "credential_process of profile example-dev") || failure.NextStep == "" {
					t.Errorf("answer: %+v", failure)
				}
				wantToolError(t, (&preparedEnv{Name: "dev", Env: e}).toolError(err), codeAWSError)
			}
		})
	}
}

func TestErrorsWithoutTheCredentialsTheyQuote(t *testing.T) {
	const secret = "planted-session-token"
	refused := "api error SignatureDoesNotMatch: The request signature we calculated does not match. The Canonical String for this request should have been\n'POST\n/\n\nx-amz-security-token:" + secret + "'"
	failure := wantToolError(t, awsToolError(Env{AWSProfile: "example-dev"}, errors.New(refused)), codeAWSError)
	if strings.Contains(failure.Message, secret) || !strings.Contains(failure.Message, "SignatureDoesNotMatch") {
		t.Errorf("message: %s", failure.Message)
	}

	run := &terraformRunError{Command: "plan", Err: errors.New("exit status 1"), Run: tfRun{Errors: []DiagnosticInfo{
		{Summary: "No valid credential sources found", Detail: "parse failed of process output: " + secret + ", error: invalid character"}}}}
	if text := run.Error() + fmt.Sprint(run.diagnostics()) + failureText(run.Run); strings.Contains(text, secret) || !strings.Contains(text, "No valid credential sources found") {
		t.Errorf("the failure of Terraform: %s", text)
	}
}
