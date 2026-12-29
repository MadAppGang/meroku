package main

import (
	"context"
	"fmt"
)

// zoneTargetAddress is the terraform address of the hosted zone created by
// modules/domain.
//
// It is deliberately the only zone phase 1 targets. The zone is a dependency
// free leaf — modules/domain/main.tf creates it with no references to anything
// else — so `-target` on it creates exactly one resource. Targeting the whole
// module would drag in the ACM certificates and their validation, which is the
// very thing that cannot succeed before delegation exists.
const zoneTargetAddress = "module.domain.aws_route53_zone.domain[0]"

// delegatedZoneAddress is the address of the hosted zone of an environment with
// domain.root_zone_id. It is no target: the main apply creates the zone together
// with its delegation, before the certificate.
const delegatedZoneAddress = "module.dns_delegation.aws_route53_zone.subdomain"

// delegationRecordAddress is the address of the record in the root zone that
// delegates to that zone.
const delegationRecordAddress = "module.dns_delegation.aws_route53_record.delegation_ns"

// apexNSTargetAddress is the record that republishes the new zone's own NS set
// at a 300s TTL instead of the 172800s Route53 creates it with.
//
// It has to run in phase 1, not phase 2. Every resolver that answers the
// propagate step's queries caches the child's NS RRset at whatever TTL it is
// served with, and those queries happen minutes before phase 2 exists. Lowering
// the TTL afterwards would leave exactly the resolvers we just consulted holding
// the two-day copy — see modules/domain/main.tf for what that costs on the next
// recreate.
//
// Its only dependency is the zone itself, so it stays a leaf and adds no ACM
// resources to the targeted plan.
const apexNSTargetAddress = "module.domain.aws_route53_record.apex_ns[0]"

// runDNSBootstrapAndDelegate performs phase 1, then drives the delegation flow,
// then re-checks. It reports whether the environment is ready for the full apply.
//
// Returns true when delegation is verified and phase 2 can proceed immediately.
// It drives the full-screen DNS setup screen rather than printing progress, so
// the deploy never drops out of its interface mid-run.
func runDNSBootstrapAndDelegate(ctx context.Context, e Env) (dnsSetupOutcome, error) {
	res, err := checkDNSPreflight(ctx, e)
	if err != nil {
		return dnsSetupOutcome{}, fmt.Errorf("could not inspect DNS state: %w", err)
	}
	return runDNSSetupTUI(e, res)
}
