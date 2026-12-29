package main

// dns_zone_ownership.go decides which hosted zone the DNS pre-flight checks.
//
// A zone created by meroku belongs to terraform state at Domain.zoneAddress,
// and every record the apply writes goes into that zone. Route53 lets several
// public zones share one name, so a lookup by name can return a zone the
// apply never writes to: one left behind when state was cleared, for example.
// The pre-flight then approves a delegation to that zone while terraform
// creates another and writes the certificate validation record into it.
//
// So the zone comes from state first. A same-name zone that state does not
// own is imported rather than duplicated, and when the registry or parent
// delegates to a zone other than the one in state, that zone is imported in
// place of it: the delegation is what is hard to move, the zone is not.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
)

// hostedZone is one public Route53 zone and its delegation set.
type hostedZone struct {
	ID          string
	Nameservers []string
}

// stateZone is what terraform state says about the domain zone.
// Known is false when state could not be read, and Err says why. A state that
// does not exist is known to hold no zone.
type stateZone struct {
	Known  bool
	ZoneID string
	// Delegates: the state has the record of module.dns_delegation in the root
	// zone.
	Delegates bool
	Err       error
}

// zoneChoice is the zone the pre-flight checks and what must happen to state
// before the apply writes to it.
type zoneChoice struct {
	Zone hostedZone

	// Adopt means Zone is not in state and must be imported first.
	Adopt bool
	// Replaces is the zone state holds now, dropped from state before the
	// import. It stays in AWS.
	Replaces string

	// Strays are the other public zones with the same name.
	Strays []string

	// Blocked explains why no zone can be chosen safely.
	Blocked string
}

// chooseZone decides which zone this environment uses.
//
// delegatedNS is the registry's or parent's delegation, read without a
// resolver cache, or nil when it could not be read.
func chooseZone(state stateZone, zones []hostedZone, delegatedNS []string) zoneChoice {
	if len(zones) == 0 {
		return zoneChoice{}
	}
	if state.Err != nil {
		// The apply creates a second zone if state does not hold this one.
		return zoneChoice{Blocked: fmt.Sprintf(
			"a public zone with this name exists (%s), and terraform state cannot be read, so it is not known whether the apply uses it: %s",
			zones[0].ID, withoutCredentials(state.Err.Error()))}
	}

	delegated := -1
	if len(delegatedNS) > 0 {
		for i, z := range zones {
			if nameserverSetsMatch(z.Nameservers, delegatedNS) {
				delegated = i
				break
			}
		}
	}
	owned := -1
	for i, z := range zones {
		if state.Known && state.ZoneID != "" && z.ID == state.ZoneID {
			owned = i
		}
	}

	pick := func(i int) zoneChoice {
		c := zoneChoice{Zone: zones[i]}
		for j, z := range zones {
			if j != i {
				c.Strays = append(c.Strays, z.ID)
			}
		}
		return c
	}

	switch {
	case !state.Known:
		// State unreadable: fall back to the zone the delegation points at, and
		// import nothing.
		if delegated >= 0 {
			return pick(delegated)
		}
		return pick(0)

	case owned >= 0 && (delegated < 0 || delegated == owned):
		return pick(owned)

	case delegated >= 0:
		// The delegation points at a zone state does not hold: import it, in
		// place of whatever state holds.
		c := pick(delegated)
		c.Adopt = true
		c.Replaces = state.ZoneID
		return c

	case len(zones) == 1:
		c := pick(0)
		c.Adopt = true
		c.Replaces = state.ZoneID
		return c
	}

	ids := make([]string, len(zones))
	for i, z := range zones {
		ids[i] = z.ID
	}
	return zoneChoice{Blocked: fmt.Sprintf(
		"%d public zones share this name (%s), terraform state holds none of them and the delegation points at none of them; delete the ones not in use",
		len(zones), strings.Join(ids, ", "))}
}

// chooseDelegatedZone decides which zone an environment with domain.root_zone_id
// uses. module.dns_delegation owns that zone and writes its delegation, so
// nothing is imported. No zone in the choice means that the apply creates one.
func chooseDelegatedZone(state stateZone, zones []hostedZone, delegatedNS []string) zoneChoice {
	if !state.Known {
		return chooseZone(stateZone{}, zones, delegatedNS)
	}
	var c zoneChoice
	for _, z := range zones {
		if z.ID == state.ZoneID {
			c.Zone = z
		} else {
			c.Strays = append(c.Strays, z.ID)
		}
	}
	return c
}

var hostedZonesLookup = findHostedZonesByName

// findHostedZonesByName lists every public zone named zoneName in the account.
func findHostedZonesByName(ctx context.Context, profile, zoneName string) ([]hostedZone, error) {
	cfg, err := route53Config(ctx, profile)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config for profile %q: %w", profile, err)
	}
	client := route53.NewFromConfig(cfg)

	want := strings.TrimSuffix(strings.ToLower(zoneName), ".")
	resp, err := client.ListHostedZonesByName(ctx, &route53.ListHostedZonesByNameInput{
		DNSName: aws.String(zoneName),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list hosted zones: %w", err)
	}

	var zones []hostedZone
	for _, zone := range resp.HostedZones {
		if zone.Name == nil || zone.Id == nil {
			continue
		}
		// Private zones never serve the public internet.
		if zone.Config != nil && zone.Config.PrivateZone {
			continue
		}
		if strings.TrimSuffix(strings.ToLower(*zone.Name), ".") != want {
			continue
		}
		ns, nsErr := getZoneNameservers(ctx, client, *zone.Id)
		if nsErr != nil {
			return nil, fmt.Errorf("found zone %s but could not read its nameservers: %w", want, nsErr)
		}
		zones = append(zones, hostedZone{ID: strings.TrimPrefix(*zone.Id, "/hostedzone/"), Nameservers: ns})
	}
	return zones, nil
}

// envTerraformDir is env/<env> relative to the working directory, which is
// the project root during the deploy pre-flight and env/<env> after it.
func envTerraformDir(env string) string {
	if wd, err := os.Getwd(); err == nil &&
		filepath.Base(wd) == env && filepath.Base(filepath.Dir(wd)) == "env" {
		return "."
	}
	return filepath.Join("env", env)
}

var zoneIDInState = regexp.MustCompile(`(?m)^\s*zone_id\s*=\s*"([^"]+)"`)

// terraformInEnv runs terraform in dir with the environment's profile.
func terraformInEnv(purpose tfPurpose, dir, profile string, args ...string) (string, error) {
	cmd, err := newTerraformCmd(context.Background(), purpose, terraformDirOrCwd(dir), args...)
	if err != nil {
		return err.Error(), err
	}
	if profile != "" {
		cmd.Env = append(cmd.Env, "AWS_PROFILE="+profile)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	return out.String(), err
}

// stateZoneLookup reads the domain zone's ID from terraform state. The state
// object itself answers when Terraform cannot: before env/<env> is initialised,
// after its backend changed, and before the first deploy, when Terraform fails
// because there is no state.
var stateZoneLookup = func(e Env) stateZone {
	if zone := terraformStateZone(e); zone.Known {
		return zone
	}
	ctx, cancel := context.WithTimeout(context.Background(), eventsStatePullTimeout)
	defer cancel()
	data, err := eventsRemoteStateReader(ctx, e)
	if errors.Is(err, errRemoteStateAbsent) {
		return stateZone{Known: true}
	}
	if err != nil {
		return stateZone{Err: err}
	}
	id, err := zoneIDOfState(data, e.Domain.zoneAddress())
	if err != nil {
		return stateZone{Err: err}
	}
	addresses, err := terraformStateAddresses(data)
	if err != nil {
		return stateZone{Err: err}
	}
	return stateZone{Known: true, ZoneID: id, Delegates: addresses[delegationRecordAddress]}
}

// zoneIDOfState is the ID of the zone at address in a state document, or "" when
// it holds none.
func zoneIDOfState(data []byte, address string) (string, error) {
	if len(data) == 0 {
		return "", nil
	}
	var f terraformStateFile
	if err := json.Unmarshal(data, &f); err != nil {
		return "", fmt.Errorf("remote state is not valid Terraform state JSON: %w", err)
	}
	for _, r := range f.Resources {
		if r.Mode != "managed" || r.Module+"."+r.Type+"."+r.Name != strings.TrimSuffix(address, "[0]") {
			continue
		}
		for _, raw := range r.Instances {
			var zone struct {
				Attributes struct {
					ZoneID string `json:"zone_id"`
				} `json:"attributes"`
			}
			if err := json.Unmarshal(raw, &zone); err != nil {
				return "", fmt.Errorf("remote state is not valid Terraform state JSON: %w", err)
			}
			if zone.Attributes.ZoneID == "" {
				return "", fmt.Errorf("%s has no zone_id in the state", address)
			}
			return zone.Attributes.ZoneID, nil
		}
	}
	return "", nil
}

// terraformStateZone asks Terraform in env/<env>.
func terraformStateZone(e Env) stateZone {
	dir := envTerraformDir(e.Env)
	if _, err := os.Stat(filepath.Join(dir, ".terraform")); err != nil {
		return stateZone{}
	}
	list, err := terraformInEnv(tfState, dir, e.AWSProfile, "state", "list")
	if err != nil {
		return stateZone{}
	}
	address := e.Domain.zoneAddress()
	if !stateHasAddress(list, address) {
		return stateZone{Known: true}
	}
	show, err := terraformInEnv(tfState, dir, e.AWSProfile, "state", "show", "-no-color", address)
	if err != nil {
		return stateZone{}
	}
	m := zoneIDInState.FindStringSubmatch(show)
	if m == nil {
		return stateZone{}
	}
	return stateZone{Known: true, ZoneID: m[1], Delegates: stateHasAddress(list, delegationRecordAddress)}
}

func stateHasAddress(list, address string) bool {
	for _, line := range strings.Split(list, "\n") {
		if strings.TrimSpace(line) == address {
			return true
		}
	}
	return false
}

// zoneImportFile is the import block written next to the generated terraform
// for the length of one targeted apply.
const zoneImportFile = "meroku_zone_import.tf"

func zoneImportBlock(zoneID string) string {
	return fmt.Sprintf("import {\n  to = %s\n  id = %q\n}\n", zoneTargetAddress, zoneID)
}

// writeZoneImportFile writes the import block for zoneID into dir. remove
// deletes it.
//
// `terraform import` evaluates the whole configuration, and with the zone
// missing from state the for_each keys that derive from it are unknown, so
// it fails. An import block planned with -target evaluates only the zone.
func writeZoneImportFile(dir, zoneID string) (remove func(), err error) {
	path := filepath.Join(dir, zoneImportFile)
	remove = func() { _ = os.Remove(path) }
	if err := os.WriteFile(path, []byte(zoneImportBlock(zoneID)), 0o644); err != nil {
		return remove, fmt.Errorf("writing %s: %w", path, err)
	}
	return remove, nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// adoptDomainZone imports the zone the pre-flight chose. It needs an
// initialised env/<env>, so it runs terraform init there first when needed.
func adoptDomainZone(e Env, res dnsPreflightResult) error {
	dir := envTerraformDir(e.Env)
	// Deploy-time Neon files left by a killed run would make this a Neon dir
	// (isNeonDir) when main.tf is not one, and the import below would then
	// demand a Neon login. Every Neon flow writes them afresh, so they go.
	if err := removeNeonDeployFiles(dir); err != nil {
		return fmt.Errorf("neon: removing old deploy-time files: %w", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".terraform")); err != nil {
		if out, err := terraformInEnv(tfState, dir, e.AWSProfile, "init", "-input=false", "-no-color"); err != nil {
			return fmt.Errorf("terraform init: %w\n%s", err, lastLines(out, 12))
		}
	}
	// The import is a targeted apply: every provider main.tf requires must
	// be locked and every module installed first.
	if err := initIfLockIncomplete(context.Background(), terraformDirOrCwd(dir), os.Stdout); err != nil {
		return err
	}
	if err := ensureActiveNeonSessionFresh(context.Background(), os.Stdout); err != nil {
		return err
	}
	if res.AdoptReplaces != "" {
		fmt.Printf("   terraform state rm %s   (was %s)\n", zoneTargetAddress, res.AdoptReplaces)
	}
	fmt.Printf("   terraform apply -target=%s   (import block, id %s)\n", zoneTargetAddress, res.ZoneID)

	s, due := zoneStage(res)
	if !due || s.Name != stageDNSZoneImport {
		return fmt.Errorf("zone %s is not one to import", res.ZoneID)
	}
	p := &preparedEnv{Name: e.Env, Dir: dir, Env: e, out: os.Stdout}
	return applyStage(context.Background(), p, s, stageRunner{Terraform: func(_ context.Context, o planOptions) error {
		remove, err := writeZoneImportFile(o.Dir, res.ZoneID)
		defer remove()
		if err != nil {
			return err
		}
		out, err := terraformInEnv(tfConfig, o.Dir, e.AWSProfile, "apply", "-input=false", "-no-color", "-auto-approve",
			"-target="+zoneTargetAddress)
		if err != nil {
			return fmt.Errorf("importing %s as %s: %w\n%s", res.ZoneID, zoneTargetAddress, err, lastLines(out, 12))
		}
		return nil
	}})
}
