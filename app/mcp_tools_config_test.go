package main

import (
	"errors"
	"testing"
)

// A profile with a role uses its SSO login only to assume that role, so what it
// works on is the role's account.
func TestAccountOfANewEnvIsTheOneTheProfileWorksOn(t *testing.T) {
	writeAWSConfig(t, `[profile role]
region = eu-west-1
sso_account_id = 000000000001
role_arn = arn:aws:iam::000000000002:role/example
[profile login]
region = eu-west-1
sso_account_id = 000000000001
[profile unreadable]
region = eu-west-1
sso_account_id = 000000000001
role_arn = example
`)
	for _, tc := range []struct{ profile, asked, want string }{
		{"role", "", "000000000002"},
		{"role", "000000000002", "000000000002"},
		{"role", "000000000001", ""},
		{"login", "", "000000000001"},
		{"unreadable", "", ""},
	} {
		account, _, err := awsPlaceOfNewEnv(envCreateArguments{AWSProfile: tc.profile, AccountID: tc.asked})
		var refused *toolError
		if account != tc.want || (tc.want == "") != errors.As(err, &refused) {
			t.Errorf("profile %s with account %q: %q, %v; want %q", tc.profile, tc.asked, account, err, tc.want)
		}
	}
}
