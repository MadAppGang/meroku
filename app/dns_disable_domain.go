package main

import (
	"fmt"

	"madappgang.com/meroku/yamledit"
)

// disableCustomDomain sets domain.enabled to false in the environment's YAML
// and returns the path of the backup it wrote, which is empty when the domain
// was off already.
func disableCustomDomain(envName string) (string, error) {
	f, err := readEnvFile(".", envName)
	if err != nil {
		return "", err
	}
	if _, found := setDomainEnabledFalse(string(f.Data)); !found {
		return "", fmt.Errorf("could not find domain.enabled in %s", f.Path)
	}
	return editEnvFileFields(f, map[string]interface{}{"domain.enabled": false}, envWriteOptions{Backup: true})
}

// applyDNSOutcome acts on what the DNS setup screen returned, and reports
// whether the environment config changed and so needs regenerating.
//
// It stops the deploy on the paths where continuing would produce a deploy the
// operator did not ask for: an error when the config could not be changed,
// errDeployStopped when the operator cancelled. Keeping that decision here
// rather than in the model keeps the TUI free of process control, which is
// what makes it testable.
func applyDNSOutcome(envName string, e *Env, outcome dnsSetupOutcome) (bool, error) {
	switch {
	case outcome.Delegated:
		return false, nil

	case outcome.SkipDomain:
		backup, err := disableCustomDomain(envName)
		if err != nil {
			return false, fmt.Errorf("could not disable the custom domain: %w; "+
				"set domain.enabled to false in %s.yaml by hand, then re-run", err, envName)
		}
		e.Domain.Enabled = false
		fmt.Printf("\n🌐 Custom domain disabled in %s.yaml (backup: %s)\n", envName, backup)
		fmt.Println("   The certificate and hosted zone leave the plan — review it before applying.")
		fmt.Println("   Re-enable it any time by setting domain.enabled back to true.")
		return true, nil

	case outcome.ContinueAnyway:
		fmt.Println("\n⚠️  Continuing without delegation, as requested.")
		fmt.Println("   Certificate validation cannot succeed, so the apply is expected to")
		fmt.Println("   stall on it for 20 minutes and then fail.")
		return false, nil

	default:
		// Cancelled.
		fmt.Println("\n⏸  Delegation is not in place yet — stopping before the apply stalls.")
		fmt.Println("   Re-run the deploy once it resolves. Check with: meroku dns validate")
		return false, errDeployStopped
	}
}

// setDomainEnabledFalse returns an env YAML with domain.enabled off and
// everything else as it was, and whether the document has the key.
func setDomainEnabledFalse(doc string) (string, bool) {
	data, err := yamledit.Decode([]byte(doc))
	if err != nil {
		return doc, false
	}
	domain, ok := asYAMLMapping(data["domain"])
	if !ok || !domain.has("enabled") {
		return doc, false
	}
	if enabled, _ := domain.lookup("enabled"); enabled == false {
		return doc, true
	}
	out, _, err := yamledit.Apply([]byte(doc), []yamledit.Edit{{
		Op: yamledit.Set, Path: yamledit.Keys("domain", "enabled"), Value: false,
	}}, envKeyOrder)
	if err != nil {
		return doc, false
	}
	return string(out), true
}
