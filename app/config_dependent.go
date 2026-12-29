package main

import (
	"fmt"
	"slices"
	"strings"
)

// validateDependentSettingsConfigMap refuses a feature that is turned on without
// a setting it needs, and a reference to something the environment does not
// have. Both render Terraform that no plan or apply accepts, and Terraform's
// own error names a line of main.tf instead of the setting.
func validateDependentSettingsConfigMap(envMap map[string]interface{}) error {
	var p settingProblems
	domainDependencies(envMap, &p)
	sesDependencies(envMap, &p)
	cognitoDependencies(envMap, &p)
	extensionDependencies(envMap, &p)
	efsDependencies(envMap, &p)
	scheduleDependencies(envMap, &p)
	amplifyDependencies(envMap, &p)
	cloudFrontDependencies(envMap, &p)
	if len(p) == 0 {
		return nil
	}
	return fmt.Errorf("settings that need another setting:\n  %s", strings.Join(p, "\n  "))
}

type settingProblems []string

func (p *settingProblems) add(format string, args ...interface{}) {
	*p = append(*p, fmt.Sprintf(format, args...))
}

func domainDependencies(envMap map[string]interface{}, p *settingProblems) {
	domain, _ := yamlSubMap(envMap, "domain")
	if !yamlTrue(domain["enabled"]) {
		return
	}
	if computeStringField(domain, "domain_name") == "" {
		p.add("domain.domain_name is missing: domain.enabled needs the root domain, such as example.com")
	}
	if computeStringField(domain, "root_zone_id") != "" && scalarText(domain["root_account_id"]) == "" {
		p.add("domain.root_account_id is missing: domain.root_zone_id needs the account of that zone")
	}
	for i, extra := range computeMapList(domain, "additional_domains") {
		if yamlTrue(extra["create_zone"]) || extra["create_certificate"] == false || computeStringField(extra, "zone_id") != "" {
			continue
		}
		p.add("domain.additional_domains[%d].zone_id is missing: the certificate of %q is confirmed in its Route 53 zone. Set zone_id, or create_zone: true",
			i, computeStringField(extra, "domain"))
	}
}

func sesDependencies(envMap map[string]interface{}, p *settingProblems) {
	ses, _ := yamlSubMap(envMap, "ses")
	if !yamlTrue(ses["enabled"]) {
		return
	}
	domains := computeMapList(ses, "domains")
	for i, entry := range domains {
		if computeStringField(entry, "domain") == "" {
			p.add("ses.domains[%d].domain is missing: name the domain that sends mail", i)
		}
	}
	if len(domains) > 0 {
		return
	}
	domain, _ := yamlSubMap(envMap, "domain")
	if computeStringField(ses, "domain_name") == "" && computeStringField(domain, "domain_name") == "" {
		p.add("ses.domains is missing: ses.enabled needs the domain that sends mail, in ses.domains[].domain or as a subdomain of domain.domain_name")
	}
}

func cognitoDependencies(envMap map[string]interface{}, p *settingProblems) {
	cognito, _ := yamlSubMap(envMap, "cognito")
	if !yamlTrue(cognito["enabled"]) {
		return
	}
	if yamlTrue(cognito["enable_user_pool_domain"]) && scalarText(cognito["user_pool_domain_prefix"]) == "" {
		p.add("cognito.user_pool_domain_prefix is missing: cognito.enable_user_pool_domain needs the first part of the login page's domain")
	}
	if yamlTrue(cognito["enable_dashboard_client"]) && len(computeStringListField(cognito, "dashboard_callback_urls")) == 0 {
		p.add("cognito.dashboard_callback_urls is missing: cognito.enable_dashboard_client needs at least one address the login may return to")
	}
}

func extensionDependencies(envMap map[string]interface{}, p *settingProblems) {
	extensions, _ := yamlSubMap(envMap, "extensions")
	topics := namesOf(computeMapList(extensions, "sns_topics"))
	for i, queue := range computeMapList(extensions, "sqs_queues") {
		for _, topic := range computeStringListField(queue, "sns_subscriptions") {
			if !slices.Contains(topics, topic) {
				p.add("extensions.sqs_queues[%d].sns_subscriptions names %q, which is not in extensions.sns_topics", i, topic)
			}
		}
	}
}

func efsDependencies(envMap map[string]interface{}, p *settingProblems) {
	workload, _ := yamlSubMap(envMap, "workload")
	fileSystems := namesOf(computeMapList(envMap, "efs"))
	for i, mount := range computeMapList(workload, "efs") {
		if name := computeStringField(mount, "name"); !slices.Contains(fileSystems, name) {
			p.add("workload.efs[%d].name is %q, which is not in the environment's efs list", i, name)
		}
		if computeStringField(mount, "mount_point") == "" {
			p.add("workload.efs[%d].mount_point is missing: name the directory of the container the file system appears in", i)
		}
	}
}

func scheduleDependencies(envMap map[string]interface{}, p *settingProblems) {
	for i, task := range computeMapList(envMap, "scheduled_tasks") {
		if enabled, set := task["enabled"]; set && enabled != true {
			continue
		}
		if computeStringField(task, "schedule") == "" {
			p.add("scheduled_tasks[%d].schedule is missing: say when %q runs, for example rate(1 day)", i, computeStringField(task, "name"))
		}
	}
}

func amplifyDependencies(envMap map[string]interface{}, p *settingProblems) {
	for i, app := range computeMapList(envMap, "amplify_apps") {
		if len(computeMapList(app, "branches")) == 0 {
			p.add("amplify_apps[%d].branches is missing: %q needs at least one branch to build", i, computeStringField(app, "name"))
		}
	}
}

func cloudFrontDependencies(envMap map[string]interface{}, p *settingProblems) {
	domain, _ := yamlSubMap(envMap, "domain")
	alb, _ := yamlSubMap(envMap, "alb")
	apps := namesOf(computeMapList(envMap, "amplify_apps"))

	for i, distribution := range computeMapList(envMap, "cloudfront_distributions") {
		if !yamlTrue(distribution["enabled"]) {
			continue
		}
		at := fmt.Sprintf("cloudfront_distributions[%d]", i)
		if !yamlTrue(domain["enabled"]) {
			if len(computeStringListField(distribution, "domain_aliases")) > 0 {
				p.add("%s.domain_aliases needs domain.enabled: true, whose zone confirms the certificate", at)
			}
			if len(computeMapList(domain, "additional_domains")) > 0 {
				p.add("%s needs domain.enabled: true, because domain.additional_domains is set", at)
			}
		}

		origins := computeMapList(distribution, "origins")
		if len(origins) == 0 {
			p.add("%s.origins is missing: a distribution needs at least one origin", at)
		}
		for j, origin := range origins {
			cloudFrontOriginDependencies(fmt.Sprintf("%s.origins[%d]", at, j), origin, apps, yamlTrue(alb["enabled"]), p)
		}
		names := namesOf(origins)
		for j, behavior := range computeMapList(distribution, "cache_behaviors") {
			if name := computeStringField(behavior, "origin_name"); !slices.Contains(names, name) {
				p.add("%s.cache_behaviors[%d].origin_name is %q, which is not one of the distribution's origins", at, j, name)
			}
		}
		for j, zone := range computeMapList(distribution, "additional_zones") {
			if !yamlTrue(zone["create_zone"]) && computeStringField(zone, "zone_id") == "" {
				p.add("%s.additional_zones[%d].zone_id is missing: set the id of the zone of %q, or create_zone: true", at, j, computeStringField(zone, "domain"))
			}
		}
		logging, _ := yamlSubMap(distribution, "logging")
		if yamlTrue(logging["enabled"]) && computeStringField(logging, "bucket_name") == "" {
			p.add("%s.logging.bucket_name is missing: name the bucket the access logs go to", at)
		}
	}
}

// cloudFrontOriginDependencies checks where an origin's address comes from. A
// domain_name always wins.
func cloudFrontOriginDependencies(at string, origin map[string]interface{}, apps []string, albEnabled bool, p *settingProblems) {
	if computeStringField(origin, "domain_name") != "" {
		return
	}
	switch kind := computeStringField(origin, "type"); kind {
	case "s3":
		if !yamlTrue(origin["create_bucket"]) && computeStringField(origin, "bucket_name") == "" {
			p.add("%s.bucket_name is missing: name the bucket of the s3 origin, or set create_bucket: true", at)
		}
	case "alb":
		if !albEnabled {
			p.add("%s.domain_name is missing: the environment's load balancer is off, so an alb origin needs the address of another one, or alb.enabled: true", at)
		}
	case "amplify":
		if name := computeStringField(origin, "amplify_app_name"); !slices.Contains(apps, name) {
			p.add("%s.amplify_app_name is %q, which is not in amplify_apps", at, name)
		}
	default:
		p.add("%s.domain_name is missing: an origin of type %q needs the host it reads from", at, kind)
	}
}

func namesOf(entries []map[string]interface{}) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, computeStringField(entry, "name"))
	}
	return names
}
