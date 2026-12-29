package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/processcreds"
)

// sessionIdentity is the AWS profile and region that meroku uses for one
// environment while it runs, in place of what the environment's YAML says. An
// empty field replaces nothing.
//
// It exists because a profile is a name on one machine: a colleague's YAML can
// name a profile that is called something else here. The deploy reads the YAML
// many times, so exporting AWS_PROFILE alone would not reach the Terraform
// child.
type sessionIdentity struct {
	EnvName string
	Profile string
	Region  string

	// Replaces holds the YAML values the identity was chosen for. The identity
	// stops applying to a field whose YAML value has changed since, so an edit
	// of the file during the session wins. nil applies whatever the YAML says.
	Replaces *yamlIdentity
}

// yamlIdentity is the profile and region an environment's YAML holds.
type yamlIdentity struct {
	Profile string
	Region  string
}

var activeSessionIdentity struct {
	mu sync.RWMutex
	id sessionIdentity
}

// setSessionIdentity makes s the identity of this run and forgets the one
// before it. The zero value sets none. Only the interactive start-up sets it.
func setSessionIdentity(s sessionIdentity) {
	activeSessionIdentity.mu.Lock()
	defer activeSessionIdentity.mu.Unlock()
	activeSessionIdentity.id = s
}

func currentSessionIdentity() sessionIdentity {
	activeSessionIdentity.mu.RLock()
	defer activeSessionIdentity.mu.RUnlock()
	return activeSessionIdentity.id
}

// resolve returns the profile and region to use for envName, given the ones
// its YAML holds.
func (s sessionIdentity) resolve(envName, profile, region string) (string, string) {
	if s.EnvName == "" || s.EnvName != envName {
		return profile, region
	}
	if s.Profile != "" && (s.Replaces == nil || s.Replaces.Profile == profile) {
		profile = s.Profile
	}
	if s.Region != "" && (s.Replaces == nil || s.Replaces.Region == region) {
		region = s.Region
	}
	return profile, region
}

// applySessionIdentity puts the session's profile and region into an Env read
// from envName's YAML. The result is for use in memory: writers of the YAML
// start from the bytes of the file, never from an Env.
func applySessionIdentity(envName string, e *Env) {
	e.AWSProfile, e.Region = currentSessionIdentity().resolve(envName, e.AWSProfile, e.Region)
}

// applySessionIdentityMap is applySessionIdentity for the map the template
// renders from.
func applySessionIdentityMap(envName string, m map[string]interface{}) {
	s := currentSessionIdentity()
	if s.EnvName == "" || s.EnvName != envName {
		return
	}
	oldProfile, _ := m["aws_profile"].(string)
	oldRegion, _ := m["region"].(string)
	profile, region := s.resolve(envName, oldProfile, oldRegion)
	if profile != oldProfile {
		m["aws_profile"] = profile
	}
	if region != oldRegion {
		m["region"] = region
	}
}

// useIdentityForSession makes profile and region the ones used for envName,
// whose YAML holds configured. Values equal to the YAML's need no replacement.
func useIdentityForSession(envName string, configured yamlIdentity, profile, region string) {
	s := sessionIdentity{EnvName: envName, Replaces: &configured}
	if profile != configured.Profile {
		s.Profile = profile
	}
	if region != configured.Region {
		s.Region = region
	}
	setSessionIdentity(s)
}

// regionForSession returns the environment's region, or the profile's when the
// YAML names none.
func regionForSession(e Env) string {
	if e.Region != "" || e.AWSProfile == "" {
		return e.Region
	}
	region, err := getAWSRegion(e.AWSProfile)
	if err != nil {
		return ""
	}
	return region
}

// printSessionIdentity says what the session uses in place of the YAML's
// values, and that the YAML keeps them.
func printSessionIdentity(envName string, configured yamlIdentity, e Env) {
	if e.AWSProfile != configured.Profile {
		was := "sets no aws_profile"
		if configured.Profile != "" {
			was = fmt.Sprintf("says aws_profile: %s, which does not reach account %s here", configured.Profile, e.AccountID)
		}
		fmt.Printf("ℹ️  Using AWS profile '%s' for this session: %s.yaml %s. The file is not changed.\n", e.AWSProfile, envName, was)
	}
	if e.Region != configured.Region {
		fmt.Printf("ℹ️  Using region '%s' of the AWS profile for this session: %s.yaml sets none. The file is not changed.\n", e.Region, envName)
	}
}

// profileForAccount returns the AWS profile to use for accountID: the
// configured one, or a profile of this machine that belongs to the account when
// the configured one is empty, missing here, or of another account.
//
// A login that has expired says nothing about the account, so it keeps the
// configured profile.
func profileForAccount(configured, accountID string) (string, error) {
	if configured == "" {
		return findAWSProfileByAccountID(accountID)
	}
	actual, err := getAWSAccountID(configured)
	if err == nil && actual == accountID {
		return configured, nil
	}
	if err != nil && keepsProfileAfterFailedLookup(configured, accountID, err) {
		fmt.Printf("⚠️  Could not confirm the account of AWS profile '%s': %v\n", configured, err)
		fmt.Printf("   Using it as configured. To log in again: aws sso login --profile %s\n", configured)
		return configured, nil
	}
	return findAWSProfileByAccountID(accountID)
}

// keepsProfileAfterFailedLookup decides what a failed account lookup means. A
// profile that this machine's AWS configuration ties to accountID stays. One
// that is tied to another account or does not exist is replaced. For a profile
// that names no account the error decides.
func keepsProfileAfterFailedLookup(profile, accountID string, lookupErr error) bool {
	known, exists := accountInAWSConfig(profile)
	if !exists {
		return false
	}
	if known != "" {
		return known == accountID
	}
	return isAWSLoginExpired(lookupErr)
}

// accountInAWSConfig returns the sso_account_id of a profile, without a network
// call, and whether the profile exists.
func accountInAWSConfig(profile string) (accountID string, exists bool) {
	envCfg, err := config.NewEnvConfig()
	if err != nil {
		return "", true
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
		var missing config.SharedConfigProfileNotExistError
		return "", !errors.As(err, &missing)
	}
	return shared.SSOAccountID, true
}

// credentialProcessFailed reports that the credential_process of a profile gave
// no valid credentials. The error can be one of an SDK or a text that Terraform
// printed.
func credentialProcessFailed(err error) bool {
	if err == nil {
		return false
	}
	var process *processcreds.ProviderError
	if errors.As(err, &process) {
		return true
	}
	text := err.Error()
	return slices.ContainsFunc([]string{"process output", "credential_process", "credential process"},
		func(sign string) bool { return strings.Contains(text, sign) })
}

// needsAWSLogin reports an error that no other call can get past, because the
// profile gives no credentials.
func needsAWSLogin(err error) bool { return isAWSLoginExpired(err) || credentialProcessFailed(err) }

// quotedCredentials starts the part of an AWS error that repeats credentials.
// The SDK quotes all that a credential_process printed when it cannot parse it.
// A service that refuses a signature can quote the request it expected, and the
// session token is one of its headers. Terraform wraps long lines, and can put
// a frame before each.
var quotedCredentials = regexp.MustCompile(`(?s)(parse[\s│]+failed[\s│]+of[\s│]+process[\s│]+output:|The[\s│]+Canonical[\s│]+String[\s│]+for[\s│]+this[\s│]+request).*`)

// withoutCredentials is the text of an AWS error with no credentials in it.
// Where the quoted part ends is not known, so the rest of the text goes too.
func withoutCredentials(text string) string {
	return quotedCredentials.ReplaceAllString(text, "$1 [REDACTED]")
}

// awsLoginSigns are what AWS and its SDKs say, in lower case, when a login has
// expired or was never made. Certificates and the tokens of other services
// expire too, so the word alone is no sign.
var awsLoginSigns = []string{
	"expiredtoken", // ExpiredToken and ExpiredTokenException
	"requestexpired",
	"cached sso token",
	"refresh sso token",
	"loading sso token",
	"token from sso",
	"sso session has expired",
	"sso session associated with this profile has expired",
	"login session has expired, please reauthenticate",
}

// isAWSLoginExpired reports an error that a new AWS login would clear. The
// error can be one of an SDK or a text that Terraform printed.
func isAWSLoginExpired(err error) bool {
	if err == nil || credentialProcessFailed(err) {
		return false
	}
	text := strings.ToLower(err.Error())
	has := func(sign string) bool { return strings.Contains(text, sign) }
	if slices.ContainsFunc(awsLoginSigns, has) {
		return true
	}
	// The SSO service refuses a token that it does not know any more.
	return has("operation error sso") && (has("unauthorizedexception") || has("invalidgrantexception"))
}
