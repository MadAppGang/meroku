package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const zoneEnvYAML = jobsYAML + `domain:
  enabled: true
  create_domain_zone: true
  domain_name: example.com
`

// existingZone puts one delegated hosted zone in the account.
func existingZone(t *testing.T) {
	t.Helper()
	zones, delegation := hostedZonesLookup, delegationLookup
	t.Cleanup(func() { hostedZonesLookup, delegationLookup = zones, delegation })
	hostedZonesLookup = func(context.Context, string, string) ([]hostedZone, error) { return []hostedZone{zoneA}, nil }
	delegationLookup = func(string) ([]string, error) { return zoneA.Nameservers, nil }
}

func readsState(t *testing.T, data string, err error) {
	t.Helper()
	read := eventsRemoteStateReader
	t.Cleanup(func() { eventsRemoteStateReader = read })
	eventsRemoteStateReader = func(context.Context, Env) ([]byte, error) { return []byte(data), err }
}

func stateWithZone(id string) string {
	return fmt.Sprintf(`{"version":4,"resources":[
		{"module":"module.domain","mode":"data","type":"aws_route53_zone","name":"domain","instances":[{"index_key":0,"attributes":{"zone_id":"ZDATA"}}]},
		{"module":"module.domain","mode":"managed","type":"aws_route53_zone","name":"domain","instances":[{"index_key":0,"attributes":{"zone_id":%q}}]}]}`, id)
}

func TestStateZoneBeforeTerraformIsInitialised(t *testing.T) {
	t.Chdir(t.TempDir())
	for name, test := range map[string]struct {
		data string
		err  error
		want stateZone
		bad  bool
	}{
		"no state":                {err: errRemoteStateAbsent, want: stateZone{Known: true}},
		"an empty object":         {want: stateZone{Known: true}},
		"a state without a zone":  {data: `{"version":4,"resources":[]}`, want: stateZone{Known: true}},
		"a state with the zone":   {data: stateWithZone("ZAAAA"), want: stateZone{Known: true, ZoneID: "ZAAAA"}},
		"a zone without an ID":    {data: stateWithZone(""), bad: true},
		"a state that is no JSON": {data: "{", bad: true},
		"a refused read":          {err: errors.New("api error AccessDenied"), bad: true},
	} {
		readsState(t, test.data, test.err)
		got := stateZoneLookup(Env{Env: "dev"})
		if (got.Err != nil) != test.bad || got.Known != test.want.Known || got.ZoneID != test.want.ZoneID {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// The terminal UI checks the zone before it initialises Terraform.
func TestPreflightWithAZoneAndNoReadableAnswerFromTerraform(t *testing.T) {
	t.Chdir(t.TempDir())
	existingZone(t)
	e := Env{Env: "dev", AWSProfile: "example-dev", Domain: Domain{Enabled: true, CreateDomainZone: true, DomainName: "example.com"}}

	readsState(t, "", errRemoteStateAbsent)
	res, err := checkDNSPreflight(t.Context(), e)
	if err != nil || res.Plan != dnsPlanAdopt || res.ZoneID != zoneA.ID {
		t.Errorf("before the first deploy: %+v, %v, want the import of %s", res, err, zoneA.ID)
	}

	readsState(t, "", errors.New("api error AccessDenied: not allowed"))
	res, err = checkDNSPreflight(t.Context(), e)
	if err != nil || res.Plan != dnsPlanMissingZone || !strings.Contains(describeDNSPreflight(res), "AccessDenied") {
		t.Errorf("a state that cannot be read: %+v, %v", res, err)
	}
	_, _, err = (&preparedEnv{Name: "dev", Env: e}).dnsStage(t.Context())
	if refused := wantToolError(t, err, codeNeedsPerson); !strings.Contains(refused.Message, "AccessDenied") || !strings.Contains(refused.Message, zoneA.ID) {
		t.Errorf("the refusal does not say why: %s", refused.Message)
	}

	// Without such a zone the state decides nothing.
	hostedZonesLookup = func(context.Context, string, string) ([]hostedZone, error) { return nil, nil }
	if res, err = checkDNSPreflight(t.Context(), e); err != nil || res.Plan != dnsPlanBootstrap {
		t.Errorf("no zone in the account: %+v, %v", res, err)
	}
}

func TestFirstPlanImportsAnExistingZone(t *testing.T) {
	p := newJobsProject(t, map[string]any{"resources": []map[string]any{
		{"address": zoneTargetAddress, "values": map[string]any{"name": "dev.example.com"}, "import_id": zoneA.ID},
		{"address": "aws_s3_bucket.data", "values": map[string]any{"bucket": "shop-data-dev"}},
	}})
	existingZone(t)
	p.write("dev.yaml", zoneEnvYAML)

	_, summary := p.plan(stageDNSZoneImport)
	if !summary.MoreStages || !slices.Equal(summary.Changes.Import, []string{zoneTargetAddress}) || summary.Counts.Create != 0 {
		data, _ := json.Marshal(summary)
		t.Errorf("the first plan does not import the zone alone: %s", data)
	}
	if _, err := os.Stat(filepath.Join(p.root, "env", "dev", ".terraform")); err != nil {
		t.Errorf("Terraform was not asked: %v", err)
	}
}
