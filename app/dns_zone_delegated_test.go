package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v2"
)

func stateWithDelegatedZone(id string) string {
	return fmt.Sprintf(`{"version":4,"resources":[
		{"module":"module.dns_delegation","mode":"managed","type":"aws_route53_zone","name":"subdomain","instances":[{"attributes":{"zone_id":%q}}]}]}`, id)
}

func domainOf(t *testing.T, text string) Domain {
	t.Helper()
	var e struct {
		Domain Domain `yaml:"domain"`
	}
	if err := yaml.Unmarshal([]byte("domain: {enabled: true, domain_name: example.com"+text+"}"), &e); err != nil {
		t.Fatal(err)
	}
	return e.Domain
}

func TestZoneOwnerIsTheChoiceOfTheTemplate(t *testing.T) {
	sectionsProject(t)
	for text, want := range map[string]struct {
		owner   zoneOwner
		address string
	}{
		"":                            {zoneOfDomain, zoneTargetAddress},
		", create_domain_zone: null":  {zoneOfDomain, zoneTargetAddress},
		", create_domain_zone: true":  {zoneOfDomain, zoneTargetAddress},
		", create_domain_zone: false": {zoneLookedUp, zoneTargetAddress},
		", root_zone_id: \"\"":        {zoneOfDomain, zoneTargetAddress},
		", root_zone_id: ZROOT, root_account_id: \"000000000000\"":                            {zoneOfDelegation, delegatedZoneAddress},
		", root_zone_id: ZROOT, root_account_id: \"000000000000\", create_domain_zone: true":  {zoneOfDelegation, delegatedZoneAddress},
		", root_zone_id: ZROOT, root_account_id: \"000000000000\", create_domain_zone: false": {zoneOfDelegation, delegatedZoneAddress},
	} {
		d := domainOf(t, text)
		if d.zoneOwner() != want.owner || d.zoneAddress() != want.address {
			t.Errorf("%q: owner %d at %s, want %d at %s", text, d.zoneOwner(), d.zoneAddress(), want.owner, want.address)
		}
		writeDevYAML(t, fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)+"domain: {enabled: true, domain_name: example.com"+text+"}\n")
		mainTF, err := generateDev(t)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		if got := strings.Contains(mainTF, `module "dns_delegation"`); got != (want.owner == zoneOfDelegation) {
			t.Errorf("%q: the template renders module.dns_delegation: %v", text, got)
		}
		if got := moduleArgument(mainTF, "domain", "create_domain_zone") == "true"; got != (want.owner == zoneOfDomain) {
			t.Errorf("%q: the template lets module.domain create the zone: %v", text, got)
		}
	}
}

// With domain.root_zone_id the main stage owns the zone: nothing is created
// before it, nothing is imported, and create_domain_zone changes nothing.
func TestPreflightOfADelegatedSubdomain(t *testing.T) {
	existingZone(t)
	public := publicNSLookup
	t.Cleanup(func() { publicNSLookup = public })
	publicNSLookup = func(string) ([]string, error) { return zoneA.Nameservers, nil }

	const delegated = ", root_zone_id: ZROOT, root_account_id: \"000000000000\""
	for _, create := range []string{"", ", create_domain_zone: true", ", create_domain_zone: false"} {
		e := Env{Env: "dev", AWSProfile: "example-dev", Domain: domainOf(t, delegated+create)}
		for _, test := range []struct {
			name   string
			zones  []hostedZone
			state  string
			err    error
			plan   dnsPlan
			zone   string
			strays []string
		}{
			{name: "in the state", zones: []hostedZone{zoneA}, state: stateWithDelegatedZone(zoneA.ID), plan: dnsPlanNormal, zone: zoneA.ID},
			{name: "in the state beside another", zones: []hostedZone{zoneB, zoneA}, state: stateWithDelegatedZone(zoneA.ID),
				plan: dnsPlanNormal, zone: zoneA.ID, strays: []string{zoneB.ID}},
			{name: "not in the state", zones: []hostedZone{zoneA}, state: `{"version":4,"resources":[]}`, plan: dnsPlanApplyCreates, strays: []string{zoneA.ID}},
			{name: "the state cannot be read", zones: []hostedZone{zoneB, zoneA}, err: errors.New("api error AccessDenied"),
				plan: dnsPlanNormal, zone: zoneA.ID, strays: []string{zoneB.ID}},
			{name: "not there yet", err: errRemoteStateAbsent, plan: dnsPlanApplyCreates},
		} {
			t.Run(test.name+create, func(t *testing.T) {
				t.Chdir(t.TempDir())
				hostedZonesLookup = func(context.Context, string, string) ([]hostedZone, error) { return test.zones, nil }
				readsState(t, test.state, test.err)
				res, err := checkDNSPreflight(t.Context(), e)
				if err != nil || res.Plan != test.plan || res.ZoneID != test.zone || !slices.Equal(res.StrayZones, test.strays) {
					t.Errorf("%+v, %v", res, err)
				}
				if s, due, err := (&preparedEnv{Name: "dev", Env: e}).dnsStage(t.Context()); err != nil || due {
					t.Errorf("a stage before the main one: %+v, %v", s, err)
				}
			})
		}
	}
}

// An apply that stopped between the zone and its record in the root zone can be
// repeated, because the next one writes the record.
func TestPreflightOfAZoneThatIsNotDelegatedYet(t *testing.T) {
	existingZone(t)
	public := publicNSLookup
	t.Cleanup(func() { publicNSLookup = public })
	none := func(string) ([]string, error) { return nil, nil }
	fails := func(string) ([]string, error) { return nil, errors.New("no answer") }
	another := func(string) ([]string, error) { return zoneB.Nameservers, nil }

	record := `{"module":"module.dns_delegation","mode":"managed","type":"aws_route53_record","name":"delegation_ns","instances":[{"attributes":{}}]}`
	withRecord := strings.Replace(stateWithDelegatedZone(zoneA.ID), `"resources":[`, `"resources":[`+record+",", 1)
	e := Env{Env: "dev", AWSProfile: "example-dev", Domain: domainOf(t, ", root_zone_id: ZROOT, root_account_id: \"000000000000\"")}
	own := Env{Env: "dev", AWSProfile: "example-dev", Domain: domainOf(t, "")}
	for _, test := range []struct {
		name             string
		env              Env
		state            string
		registry, public func(string) ([]string, error)
		plan             dnsPlan
	}{
		{"no delegation", e, stateWithDelegatedZone(zoneA.ID), none, fails, dnsPlanApplyCreates},
		{"the state has the record", e, withRecord, none, fails, dnsPlanBlocked},
		{"delegated to another zone", e, stateWithDelegatedZone(zoneA.ID), another, another, dnsPlanBlocked},
		{"resolvers know another zone", e, stateWithDelegatedZone(zoneA.ID), none, another, dnsPlanBlocked},
		{"nobody answers", e, stateWithDelegatedZone(zoneA.ID), fails, fails, dnsPlanBlocked},
		{"a zone of module.domain", own, stateWithZone(zoneA.ID), none, fails, dnsPlanBlocked},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			readsState(t, test.state, nil)
			delegationLookup, publicNSLookup = test.registry, test.public
			res, err := checkDNSPreflight(t.Context(), test.env)
			if err != nil || res.Plan != test.plan {
				t.Fatalf("%s: %+v, %v", res.Plan, res, err)
			}
			_, due, err := (&preparedEnv{Name: "dev", Env: test.env}).dnsStage(t.Context())
			if due || (err == nil) != (test.plan == dnsPlanApplyCreates) {
				t.Errorf("stage %t, %v", due, err)
			}
			if test.plan == dnsPlanApplyCreates && !strings.Contains(describeDNSPreflight(res), "adds the delegation to the root zone ZROOT") {
				t.Errorf("the reason does not say what happens: %s", describeDNSPreflight(res))
			}
		})
	}
}

// The root zone itself says that it has no delegation. Another zone of the same
// name in that account does not.
func TestPreflightReadsTheRootZoneOfTheApply(t *testing.T) {
	existingZone(t)
	public := publicNSLookup
	t.Cleanup(func() { publicNSLookup = public })
	for _, readable := range []bool{true, false} {
		t.Chdir(t.TempDir())
		localAWS(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "hostedzonesbyname"):
				fmt.Fprint(w, `<ListHostedZonesByNameResponse><HostedZones><HostedZone><Id>/hostedzone/ZOTHER</Id><Name>example.com.</Name></HostedZone></HostedZones></ListHostedZonesByNameResponse>`)
			case strings.Contains(r.URL.Path, "/ZROOT/") && !readable:
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `<ErrorResponse><Error><Code>AccessDenied</Code><Message>not allowed</Message></Error></ErrorResponse>`)
			case strings.HasSuffix(r.URL.Path, "/ZROOT"), strings.HasSuffix(r.URL.Path, "/ZOTHER"):
				fmt.Fprint(w, `<GetHostedZoneResponse><DelegationSet><NameServers><NameServer>ns-1.example.net</NameServer></NameServers></DelegationSet></GetHostedZoneResponse>`)
			default:
				fmt.Fprint(w, `<ListResourceRecordSetsResponse><ResourceRecordSets></ResourceRecordSets><IsTruncated>false</IsTruncated></ListResourceRecordSetsResponse>`)
			}
		})
		if err := saveDNSConfig(&DNSConfig{ParentZones: []ParentZoneRef{{Domain: "example.com", Profile: "example"}}}); err != nil {
			t.Fatal(err)
		}
		readsState(t, stateWithDelegatedZone(zoneA.ID), nil)
		fails := func(string) ([]string, error) { return nil, errors.New("no answer") }
		delegationLookup, publicNSLookup = fails, fails
		want := dnsPlanBlocked
		if readable {
			want = dnsPlanApplyCreates
		}
		e := Env{Env: "dev", AWSProfile: "example", Domain: domainOf(t, ", root_zone_id: ZROOT, root_account_id: \"000000000000\"")}
		if res, err := checkDNSPreflight(t.Context(), e); err != nil || res.Plan != want {
			t.Errorf("the root zone can be read: %t: %+v, %v", readable, res, err)
		}
	}
}

// An initialised environment is asked through Terraform.
func TestDelegatedZoneInTheStateOfTerraform(t *testing.T) {
	p := newJobsProject(t, map[string]any{"resources": []map[string]any{
		{"address": "aws_s3_bucket.data", "values": map[string]any{"bucket": "shop-data-dev"}},
	}, "rules": []map[string]any{
		{"command": "state list", "stdout": []string{delegatedZoneAddress}, "exit": 0},
		{"command": "state show", "stdout": []string{`resource "aws_route53_zone" "subdomain" {`, `    zone_id = "` + zoneB.ID + `"`, "}"}, "exit": 0},
	}})
	if err := os.MkdirAll(filepath.Join(p.root, "env", "dev", ".terraform"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(p.root)
	got := stateZoneLookup(Env{Env: "dev", Domain: Domain{Enabled: true, RootZoneID: "ZROOT"}})
	if !got.Known || got.ZoneID != zoneB.ID {
		t.Errorf("%+v", got)
	}
}

func TestDelegatedSubdomainHasNoZoneToLose(t *testing.T) {
	sectionsProject(t)
	for root, want := range map[string]bool{"": true, "ZROOT": false} {
		writeDevYAML(t, fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)+
			"domain: {enabled: true, domain_name: example.com, root_account_id: \"000000000000\", create_domain_zone: true, root_zone_id: \""+root+"\"}\n")
		result, err := applyConfigChange(t.Context(), ".", configChange{Env: "dev", Group: groupNetwork, DryRun: true,
			Set: map[string]interface{}{"domain": map[string]interface{}{"create_domain_zone": false}}})
		if err != nil {
			t.Fatal(err)
		}
		got := slices.ContainsFunc(result.Replacements, func(n replacementNote) bool { return n.Path == "domain.create_domain_zone" })
		if got != want {
			t.Errorf("root_zone_id %q: the loss of the zone is reported: %v", root, got)
		}
	}
}
