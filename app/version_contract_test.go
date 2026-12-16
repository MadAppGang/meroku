package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTFVersionVersionRules(t *testing.T) {
	if pinnedTerraformVersion != "1.17.3" {
		t.Errorf("pin = %s", pinnedTerraformVersion)
	}
	for _, c := range []struct {
		read    stateVersionRead
		version string
		reason  terraformNeedReason
	}{
		{stateVersionRead{}, "1.16.2", "no-state"},
		{stateVersionRead{Exists: true, Empty: true}, "1.16.2", "empty-state"},
		{stateVersionRead{Exists: true, Version: "1.10.5"}, "1.10.5", "state"},
		{stateVersionRead{Exists: true, Version: "1.20.1+ent"}, "1.20.1+ent", "state"},
	} {
		n, err := terraformVersionNeeded(c.read, "1.16.2")
		if err != nil || n.Version != c.version || n.Reason != c.reason {
			t.Errorf("%+v => %+v, %v", c, n, err)
		}
	}
	if _, err := terraformVersionNeeded(stateVersionRead{Exists: true, Version: "invalid"}, "1.17.3"); err == nil {
		t.Error("invalid state accepted")
	}
	for _, c := range []struct {
		a, b  string
		equal bool
	}{
		{"v1.17.3", "1.17.3", true}, {"bad", "bad", false}, {"1.14.0", "1.14.0-rc1", false}, {"1.14.0-rc2", "1.14.0-rc1", false}, {"1.14.0+ent", "1.14.0", false}, {"1.14.0+ent", "1.14.0+ent", true}, {"1.14.1", "1.14.0", false},
	} {
		if terraformVersionsEqual(c.a, c.b) != c.equal {
			t.Errorf("identity: %+v", c)
		}
	}
}

func tfvWrite(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestTFVersionFloors(t *testing.T) {
	for _, provider := range []string{"hashicorp/aws", "kislerdm/neon", "cyrilgdn/postgresql"} {
		dir := t.TempDir()
		tfvWrite(t, filepath.Join(dir, ".terraform.lock.hcl"), `provider "registry.terraform.io/`+provider+`" {}`)
		want := "1.14.0"
		lower := "1.13.9"
		if provider == "hashicorp/aws" {
			want = "1.10.0"
			lower = "1.9.9"
		}
		if got := terraformFloorFor(Env{}, dir); got != want {
			t.Errorf("%s floor %s", provider, got)
		}
		for _, v := range []string{want, want + "-rc1", want + "+ent", "2.0.0"} {
			if err := checkTerraformFloor(v, want, "dev"); err != nil {
				t.Error(err)
			}
		}
		var low *terraformBelowFloorError
		if err := checkTerraformFloor(lower, want, "dev"); !errors.As(err, &low) || !strings.Contains(describeTerraformError(err), "meroku terraform upgrade dev") {
			t.Errorf("floor refusal: %v", err)
		}
	}
}

func TestTFVersionTargets(t *testing.T) {
	for _, c := range []struct{ state, target, want string }{
		{"1.17.3", "1.9.0-rc1", "unstable"}, {"", "1.18.0+ent", "unstable"}, {"1.9.0", "1.9.0", "floor"}, {"1.17.3", "1.17.3", "same"}, {"1.17.3", "1.17.2", "down"}, {"1.17.3+ent", "1.17.3", "ok"}, {"1.17.0-rc1", "1.17.0", "ok"}, {"", "1.10.0", "ok"}, {"1.10.0", "1.17.3", "ok"},
	} {
		err := checkTerraformUpgradeTarget(c.state, c.target, "1.10.0", "dev")
		var low *terraformBelowFloorError
		var down *terraformDowngradeError
		got := "unknown"
		switch {
		case err == nil:
			got = "ok"
		case errors.Is(err, errTerraformUpgradeTargetNotStable):
			got = "unstable"
		case errors.Is(err, errTerraformAlreadyAtVersion):
			got = "same"
		case errors.As(err, &low):
			got = "floor"
		case errors.As(err, &down):
			got = "down"
		}
		if got != c.want {
			t.Errorf("%+v: %s (%v)", c, got, err)
		}
	}
}

func TestTFVersionVerbs(t *testing.T) {
	for write, verbs := range map[bool]string{
		false: "init -upgrade|plan|show|output|validate|version|providers|fmt|get|graph|force-unlock|state list|state show|state pull|workspace list|workspace show|workspace select dev|-no-color plan",
		true:  "|unknown|apply|destroy|import|refresh|taint|untaint|state rm|state mv|state push|state replace-provider|workspace new|workspace delete|workspace select -or-create dev|init -migrate-state|init -force-copy|-no-color apply",
	} {
		for _, v := range strings.Split(verbs, "|") {
			if terraformVerbWritesState(strings.Fields(v)) != write {
				t.Errorf("%q writes should be %v", v, write)
			}
		}
	}
}
