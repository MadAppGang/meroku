package main

import (
	"reflect"
	"strconv"
	"strings"
)

// replacementCase is what happened to the setting a replacement rule is about.
// A setting of something that is not deployed, before or after the change, is
// neither changed nor renamed.
type replacementCase int

const (
	// Changed: the value differs and what it belongs to is deployed before
	// and after.
	Changed replacementCase = 1 << iota
	// Removed: what the setting belongs to is gone or switched off.
	Removed
	// Renamed: the entry of a list has another name.
	Renamed
)

// replacementEffect is what the next deploy does because of a change.
type replacementEffect string

const (
	Replaces      replacementEffect = "replaces"
	Deletes       replacementEffect = "deletes"
	Redeploys     replacementEffect = "redeploys"
	Ignored       replacementEffect = "ignored"
	RefusedByPlan replacementEffect = "refused_by_plan"
)

// replacementRule says what a change of one setting does to AWS resources that
// exist. A text with "may" is advice: it depends on the provider or on what is
// deployed.
type replacementRule struct {
	// Path is the setting. For Removed it is the name of a list entry, the
	// enabled switch of a block, or a whole list entry such as kms_keys[].
	Path   string
	When   replacementCase
	Effect replacementEffect
	Loses  string
	Text   string
	// Default is what an absent or empty value means.
	Default string
	// BlockOptional says that a missing block means the defaults of its
	// settings, so adding or removing the block can change them.
	BlockOptional bool
	// CountsWhenOff says that the setting counts while the block it is in is
	// switched off. Without it, a block that is off before or after the change
	// has nothing in AWS that its settings could change.
	CountsWhenOff bool
	// If narrows the rule. before and after are the whole configurations, and
	// was and now are the two values of the setting.
	If func(before, after yamlMapping, was, now string) bool
}

// replacementNote is a rule that applies to a change.
type replacementNote struct {
	Path   string            `json:"path"`
	Effect replacementEffect `json:"effect"`
	Loses  string            `json:"loses,omitempty"`
	Text   string            `json:"text"`
}

const (
	replacementsAuthority = "This list is what meroku knows from its modules. The plan is the authority."
	noKnownReplacement    = "No known replacement. "
)

// replacementsNote is the sentence that goes with a list of notes.
func replacementsNote(notes []replacementNote) string {
	if len(notes) == 0 {
		return noKnownReplacement + replacementsAuthority
	}
	return replacementsAuthority
}

var replacementRules = []replacementRule{
	{Path: "vpc_cidr", When: Changed, Effect: Replaces, Default: terraformDefaultVPCCIDR, Loses: "the VPC and everything in it, databases included", If: ownVPC,
		Text: "AWS cannot change the range of a VPC, so the VPC and everything in it is replaced."},
	{Path: "use_default_vpc", When: Changed, Effect: Replaces, Default: "false", Loses: "everything in the VPC the environment leaves",
		Text: "The environment moves to another VPC, and what is in the old one is replaced."},
	{Path: "egress_strategy", When: Changed, Effect: Redeploys, Default: string(EgressPublicIP), Loses: "the current outgoing IP addresses",
		Text: "Every task gets new network settings in a rolling redeploy. No data is lost."},
	{Path: "domain.domain_name", When: Changed, Effect: Replaces, Loses: "the DNS records of a zone meroku created",
		Text: "The certificate, the API address and a zone that meroku created are replaced."},
	{Path: "domain.add_env_domain_prefix", When: Changed, Effect: Replaces, Default: "true", Loses: "the DNS records of a zone meroku created",
		Text: "The environment's domain is another one, so the certificate, the API address and a zone that meroku created are replaced."},
	{Path: "domain.enabled", When: Removed, Effect: Deletes, Loses: "the DNS records of a zone meroku created",
		Text: "The certificate, the API address and a zone that meroku created are deleted."},
	{Path: "domain.create_domain_zone", When: Changed, Effect: Deletes, Default: "true", Loses: "the DNS records of the zone",
		If: func(before, _ yamlMapping, was, _ string) bool {
			return Domain{RootZoneID: settingText(before, "domain.root_zone_id"), CreateDomainZone: was == "true"}.zoneOwner() == zoneOfDomain
		},
		Text: "The zone that meroku created is deleted with its records."},
	{Path: "domain.additional_domains[].domain", When: Removed | Renamed, Effect: Deletes, Loses: "the DNS records of a zone meroku created",
		Text: "The certificate of the old domain is deleted, and its zone when meroku created it. The domains below a removed one in the list are created again."},
	{Path: "ecr_strategy", When: Changed, Effect: Deletes, Default: "local", Loses: "every image in the environment's own repositories",
		If:   func(_, _ yamlMapping, was, _ string) bool { return was == "local" },
		Text: "The environment's own image repositories are deleted together with their images."},

	{Path: "remove_deploy_function", When: Changed, Effect: Deletes, Default: "false", Loses: "the deploy function's logs", If: turnedOn,
		Text: "The deploy function, its role and its event rules are deleted. From then on an apply registers a new version of a service but does not roll it out to one that already runs; the project's own pipeline has to."},
	{Path: "alb.remove_api_gateway", When: Changed, Effect: Deletes, Default: "false", BlockOptional: true, CountsWhenOff: true, Loses: "the gateway's address and its access logs", If: turnedOn,
		Text: "The API Gateway is deleted. When the setting is turned off again, the new gateway has another address."},
	{Path: "alb.enabled", When: Removed, Effect: Deletes, Loses: "the API's public address",
		If: func(_, after yamlMapping, _, _ string) bool {
			return settingText(after, "alb.remove_api_gateway") == "true"
		},
		Text: "The load balancer is deleted, and alb.remove_api_gateway leaves no API Gateway to take over, so the API has no public address from meroku."},

	{Path: "postgres.enabled", When: Removed, Effect: Deletes, Loses: "the database and its data",
		Text: "The database is deleted. With deletion_protection on, AWS refuses it and the apply fails."},
	{Path: "postgres.aurora", When: Changed, Effect: Replaces, Default: "false", Loses: "the database and its data; Aurora keeps no final snapshot",
		Text: "A standard instance and an Aurora cluster are different resources, so the database is replaced by an empty one."},
	{Path: "postgres.dbname", When: Changed, Effect: Replaces, Loses: "the database and its data",
		If: func(before, _ yamlMapping, was, now string) bool {
			return databaseName(before, was) != databaseName(before, now)
		},
		Text: "The name is fixed when the database is created, so the database is replaced by an empty one."},
	{Path: "postgres.username", When: Changed, Effect: Replaces, Default: "postgres", Loses: "the database and its data",
		Text: "The master user is fixed when the database is created, so the database is replaced by an empty one."},
	{Path: "postgres.storage_encrypted", When: Changed, Effect: Replaces, Default: "true", Loses: "the database and its data", If: standardPostgres,
		Text: "Encryption is fixed when the database is created, so the database is replaced by an empty one."},
	{Path: "postgres.private_subnets", When: Changed, Effect: RefusedByPlan, Default: "false",
		Text: "AWS cannot move an existing database to other subnets, so the plan refuses the change."},
	{Path: "postgres.engine_version", When: Changed, Effect: Ignored, If: auroraPostgres,
		Text: "An existing Aurora cluster keeps its version; the setting counts only for a new cluster."},

	{Path: "neon.mode", When: Changed, Effect: RefusedByPlan,
		Text: "The environment would leave its Neon project. The plan may refuse it, because meroku never deletes one."},
	{Path: "neon.project", When: Changed, Effect: RefusedByPlan,
		Text: "The plan refuses a change that would replace the Neon project. It may apply another one, such as its name, in place."},
	{Path: "neon.owner_role", When: Changed, Effect: RefusedByPlan, Default: neonDefaultOwnerRole,
		Text: "The owner is fixed when the project and its databases are created, so the plan may refuse the change."},

	{Path: "valkey.enabled", When: Removed, Effect: Deletes, Loses: "the cached data",
		Text: "The cache is deleted."},
	{Path: "valkey.engine_version", When: Changed, Effect: Replaces, Default: valkeyDefaultEngineVersion, Loses: "the cached data", If: lowerVersion,
		Text: "A cache cannot go back to an older version, so it is replaced by an empty one."},

	{Path: "buckets[].name", When: Renamed, Effect: Replaces, Loses: "the files in the old bucket are not copied",
		Text: "The bucket is replaced by a new, empty one. AWS refuses to delete the old one while it holds files, and the apply fails."},
	{Path: "buckets[].name", When: Removed, Effect: Deletes, Loses: "the bucket",
		Text: "The bucket is deleted. AWS refuses it while the bucket holds files, and the apply fails."},
	{Path: "workload.bucket_postfix", When: Changed, Effect: Replaces, Loses: "the files in the backend bucket are not copied",
		Text: "The backend bucket is replaced by a new, empty one. AWS refuses to delete the old one while it holds files, and the apply fails."},
	{Path: "efs[].name", When: Renamed, Effect: Replaces, Loses: "every file in the file system",
		Text: "The file system is deleted and an empty one is created."},
	{Path: "efs[].name", When: Removed, Effect: Deletes, Loses: "every file in the file system",
		Text: "The file system is deleted."},
	{Path: "efs[].path", When: Changed, Effect: Replaces, Default: "/",
		Text: "The access point is replaced and workloads see another directory. The files stay in the file system."},
	{Path: "kms_keys[]", When: Removed | Renamed, Effect: Deletes, Loses: "the key, and with it every check of what it signed",
		Text: "AWS deletes the key after 7 days. Until then aws kms cancel-key-deletion keeps it."},
	{Path: "kms_keys[].key_spec", When: Changed, Effect: Ignored, Default: kmsDefaultKeySpec,
		Text: "An existing key keeps its type. For another type, add a new key."},

	{Path: "services[].ecr_config.mode", When: Changed, Effect: Deletes, Default: ecrConfigModes[0], BlockOptional: true, Loses: "the images in the service's own repository",
		If:   func(_, _ yamlMapping, was, _ string) bool { return was == ecrConfigModes[0] },
		Text: "The service's own image repository is deleted together with its images."},
	{Path: "services[].name", When: Renamed, Effect: Replaces, Loses: "the images in the service's own repository, and its logs",
		Text: "Every resource of the service is created anew under the new name and the old ones are deleted. The new repository is empty."},
	{Path: "services[].name", When: Removed, Effect: Deletes, Loses: "the images in the service's own repository, and its logs",
		Text: "The service and its resources are deleted, its own image repository included."},
	{Path: "scheduled_tasks[].name", When: Renamed, Effect: Replaces, Loses: "the images in the task's own repository, and its logs",
		Text: "Every resource of the task is created anew under the new name and the old ones are deleted. The new repository is empty."},
	{Path: "scheduled_tasks[].name", When: Removed, Effect: Deletes, Loses: "the images in the task's own repository, and its logs",
		Text: "The task and its resources are deleted, its own image repository included."},
	{Path: "event_processor_tasks[].name", When: Renamed, Effect: Replaces, Loses: "the images in the task's own repository, and its logs",
		Text: "Every resource of the task is created anew under the new name and the old ones are deleted. The new repository is empty."},
	{Path: "event_processor_tasks[].name", When: Removed, Effect: Deletes, Loses: "the images in the task's own repository, and its logs",
		Text: "The task and its resources are deleted, its own image repository included."},

	{Path: "workload.backend_runtime", When: Changed, Effect: Replaces, Default: runtimeFargate,
		Text: "The backend's ECS service may be deleted and created again, with downtime in between."},
	{Path: "services[].runtime", When: Changed, Effect: Replaces, Default: runtimeFargate,
		Text: "The ECS service may be deleted and created again, with downtime in between."},
	{Path: "workload.backend_image_port", When: Changed, Effect: Replaces, Default: "8080", If: withALB,
		Text: "The load balancer's target group is replaced, because its port is fixed. The API may be down until the new tasks answer, and the apply may stop while the listener still uses the old group."},
	{Path: "services[].container_port", When: Changed, Effect: Replaces, Default: "3000", If: withALB,
		Text: "The load balancer's target group is replaced, because its port is fixed. The service may be down until the new tasks answer, and the apply may stop while the listener still uses the old group."},

	{Path: "compute.pools[].name", When: Renamed | Removed, Effect: Replaces, Loses: "the pool's instances and what is on their disks",
		Text: "The instances of the pool are deleted, and every task on them has to start somewhere else."},
	{Path: "compute.pools[].network_mode", When: Changed, Effect: Redeploys, Default: computeNetworkBridge,
		Text: "Every task on the pool is replaced, and with the load balancer its target group too. This may cause downtime."},

	{Path: "event_bus.type", When: Changed, Effect: Replaces, Default: eventBusTypeClassic, Loses: "events that arrive during the deploy",
		Text: "The project bus is replaced by one of the other type."},
	{Path: "event_bus.enabled", When: Changed, Effect: Replaces, Default: "false", Loses: "events that arrive during the deploy",
		Text: "Rules and subscriptions that name no bus move to the other bus, so they are replaced. Turning the switch off deletes the project bus."},
	{Path: "workload.events.subscribes[]", When: Removed, Effect: Deletes, Loses: "messages that wait in a queue which is deleted", Text: subscriptionRemovedText},
	{Path: "services[].events.subscribes[]", When: Removed, Effect: Deletes, Loses: "messages that wait in a queue which is deleted", Text: subscriptionRemovedText},
	{Path: "workload.events.subscribes[]", When: Renamed, Effect: Replaces, Loses: "events that arrive during the deploy", Text: subscriptionRenamedText},
	{Path: "services[].events.subscribes[]", When: Renamed, Effect: Replaces, Loses: "events that arrive during the deploy", Text: subscriptionRenamedText},
	{Path: "workload.events.subscribes[].ordered", When: Changed, Effect: Replaces, Default: "false", Loses: "messages that wait in a queue which is deleted", Text: subscriptionOrderedText},
	{Path: "services[].events.subscribes[].ordered", When: Changed, Effect: Replaces, Default: "false", Loses: "messages that wait in a queue which is deleted", Text: subscriptionOrderedText},

	{Path: "sqs.enabled", When: Removed, Effect: Deletes, Loses: "messages in the queue", Text: "The queue is deleted."},
	{Path: "sqs.name", When: Changed, Effect: Replaces, Loses: "messages in the old queue", Text: "The queue is replaced by a new one with another address."},
	{Path: "extensions.sqs_queues[].name", When: Renamed, Effect: Replaces, Loses: "messages in the old queue", Text: "The queue is replaced by a new one with another address."},
	{Path: "extensions.sqs_queues[].name", When: Removed, Effect: Deletes, Loses: "messages in the queue", Text: "The queue is deleted."},
	{Path: "extensions.sqs_queues[].fifo", When: Changed, Effect: Replaces, Default: "false", Loses: "messages in the old queue", Text: "The kind of a queue is fixed, so it is replaced by a new one with another address."},
	{Path: "extensions.sns_topics[].name", When: Renamed, Effect: Replaces, Loses: "subscriptions made outside meroku", Text: "The topic is replaced by a new one with another ARN."},
	{Path: "extensions.sns_topics[].name", When: Removed, Effect: Deletes, Loses: "subscriptions made outside meroku", Text: "The topic is deleted."},
	{Path: "extensions.sns_topics[].fifo", When: Changed, Effect: Replaces, Default: "false", Loses: "subscriptions made outside meroku", Text: "The kind of a topic is fixed, so it is replaced by a new one with another ARN."},
	{Path: "ses.domains[].domain", When: Renamed | Removed, Effect: Deletes, Loses: "the verification of the old domain",
		Text: "SES no longer sends for the old domain."},

	{Path: "cognito.enabled", When: Removed, Effect: Deletes, Loses: "every user in the pool", Text: "The user pool is deleted with its users."},
	{Path: "cognito.user_pool_domain_prefix", When: Changed, Effect: Replaces, Loses: "the old login address",
		If: func(before, after yamlMapping, _, _ string) bool {
			return cognitoDomain(before) && cognitoDomain(after)
		},
		Text: "The login page gets another address."},
	{Path: "pubsub_appsync.enabled", When: Removed, Effect: Deletes, Loses: "the API's address", Text: "The AppSync API is deleted. Turned on again, it has another address."},
	{Path: "amplify_apps[].name", When: Renamed, Effect: Replaces, Loses: "the application's build history and its default address",
		Text: "The Amplify application is deleted and a new one is created."},
	{Path: "amplify_apps[].name", When: Removed, Effect: Deletes, Loses: "the application's build history and its default address",
		Text: "The Amplify application is deleted."},
	{Path: "amplify_apps[].branches[].name", When: Renamed, Effect: Replaces, Loses: "the branch's build history", Text: "The Amplify branch is deleted and a new one is created."},
	{Path: "cloudfront_distributions[].name", When: Renamed, Effect: Replaces, Loses: "the distribution's own cloudfront.net address",
		Text: "The distribution is deleted and a new one is created. An alias may be refused until the old one is gone."},
	{Path: "cloudfront_distributions[].name", When: Removed, Effect: Deletes, Loses: "the distribution's own cloudfront.net address",
		Text: "The distribution is deleted."},
	{Path: "cloudfront_distributions[].additional_zones[].domain", When: Removed | Renamed, Effect: Deletes, Loses: "the DNS records of a zone meroku created",
		Text: "The zone of the old domain is deleted when meroku created it. The zones below a removed one in the list are created again."},
	{Path: "github_runners.runners[].name", When: Renamed, Effect: Replaces,
		Text: "The runner gets a new label. Workflows that use the old one wait until they are changed."},
}

const (
	subscriptionRemovedText = "The subscription is deleted. With the last subscription of a workload, its queues are deleted too."
	subscriptionRenamedText = "The subscription is deleted and created again under the new name. The queue stays."
	subscriptionOrderedText = "The subscription moves to the workload's other queue. A queue that no subscription fills any more is deleted, unless queue.fifo_retired keeps a FIFO queue."
)

func turnedOn(_, _ yamlMapping, _, now string) bool { return now == "true" }

func ownVPC(before, after yamlMapping, _, _ string) bool {
	return settingText(before, "use_default_vpc") != "true" && settingText(after, "use_default_vpc") != "true"
}

func auroraPostgres(before, after yamlMapping, _, _ string) bool {
	return settingText(before, "postgres.aurora") == "true" && settingText(after, "postgres.aurora") == "true"
}

func standardPostgres(before, after yamlMapping, _, _ string) bool {
	return settingText(before, "postgres.aurora") != "true" && settingText(after, "postgres.aurora") != "true"
}

func withALB(before, after yamlMapping, _, _ string) bool {
	return settingText(before, "alb.enabled") == "true" && settingText(after, "alb.enabled") == "true"
}

func cognitoDomain(config yamlMapping) bool {
	return settingText(config, "cognito.enable_user_pool_domain") == "true"
}

func lowerVersion(_, _ yamlMapping, was, now string) bool {
	a, errA := strconv.Atoi(was)
	b, errB := strconv.Atoi(now)
	return errA != nil || errB != nil || b < a
}

// databaseName is the name modules/postgres gives the database: dbname, or one
// made from the project name.
func databaseName(config yamlMapping, dbname string) string {
	if dbname != "" {
		return dbname
	}
	return strings.ReplaceAll(settingText(config, "project"), "-", "_")
}

// settingText is the scalar at a path of map keys, as text.
func settingText(config yamlMapping, path string) string {
	keys := strings.Split(path, ".")
	for _, key := range keys[:len(keys)-1] {
		config, _ = config.mapping(key)
	}
	value, _ := config.lookup(keys[len(keys)-1])
	return scalarText(value)
}

// switchedOff reports whether a block or a list entry has an enabled key that
// keeps it out of AWS. t is the type that declares the block under key.
func switchedOff(t reflect.Type, key string, m yamlMapping) bool {
	if t, _ = configStruct(t); t.Kind() == reflect.Struct && key != "" {
		field, ok := fieldByYAMLName(t, key)
		if !ok {
			return false
		}
		t = field.Type
	}
	t, ok := configStruct(t)
	if !ok {
		return false
	}
	field, has := fieldByYAMLName(t, "enabled")
	if !has {
		return false
	}
	value, _ := m.lookup("enabled")
	if value == nil {
		// Absent means on for a service, a task and a pool, and off elsewhere.
		return field.Type.Kind() != reflect.Pointer || t == reflect.TypeOf(EventBus{})
	}
	return scalarText(value) != "true"
}

// replacementNotes returns what is known to be replaced, deleted or ignored
// when the configuration changes from before to after.
func (t *configTree) replacementNotes(before map[string]interface{}) []replacementNote {
	notes := []replacementNote{}
	for _, rule := range replacementRules {
		r := replacementRun{rule: rule, tree: t, before: yamlMapping{stringKeyed: before}, after: yamlMapping{stringKeyed: t.data}}
		r.walk(replacementStep{at: configRoot, was: r.before, now: r.after, both: true}, strings.Split(rule.Path, "."))
		notes = append(notes, r.notes...)
	}
	return notes
}

type replacementRun struct {
	rule          replacementRule
	tree          *configTree
	before, after yamlMapping
	notes         []replacementNote
}

// replacementStep is where a rule's path has led so far.
type replacementStep struct {
	at       configPlace
	was, now yamlMapping
	// both is false when one side does not have the mapping at all.
	both bool
	// gone means that the change takes the mapping out of AWS.
	gone bool
}

// walk follows the rest of the rule's path below a step.
func (r *replacementRun) walk(s replacementStep, rest []string) {
	key, isList := strings.CutSuffix(rest[0], "[]")
	place := s.at.key(key)
	if isList {
		r.entries(place, rest[1:], s.was, s.now)
		return
	}
	old, _ := s.was.lookup(key)
	updated, _ := s.now.lookup(key)
	if len(rest) == 1 {
		r.leaf(place, old, updated, s)
		return
	}

	was, wasThere := asYAMLMapping(old)
	now, isThere := asYAMLMapping(updated)
	wasOff, isOff := switchedOff(s.at.t, key, was), switchedOff(s.at.t, key, now)
	isSwitch := len(rest) == 2 && rest[1] == "enabled"
	if !isSwitch && !r.rule.CountsWhenOff && (wasOff || isOff) {
		return
	}
	r.walk(replacementStep{
		at: place, was: was, now: now,
		both: isSwitch || r.rule.BlockOptional || (wasThere && isThere),
		gone: !wasOff && isOff,
	}, rest[1:])
}

func (r *replacementRun) leaf(place configPlace, old, updated interface{}, s replacementStep) {
	was, now := r.text(old), r.text(updated)
	switch {
	case r.rule.When&Removed != 0 && s.gone:
	case r.rule.When&Changed != 0 && s.both && was != now:
	default:
		return
	}
	if r.rule.If != nil && !r.rule.If(r.before, r.after, was, now) {
		return
	}
	r.add(place.path)
}

// text is a setting as text, with the rule's default for none. A block is its
// content.
func (r *replacementRun) text(value interface{}) string {
	if m, ok := asYAMLMapping(value); ok {
		var b strings.Builder
		for _, key := range unionKeys(m, yamlMapping{}) {
			child, _ := m.lookup(key)
			b.WriteString(key + "=" + strconv.Quote(scalarText(child)) + ";")
		}
		return b.String()
	}
	if text := scalarText(value); text != "" {
		return text
	}
	return r.rule.Default
}

func (r *replacementRun) entries(list configPlace, rest []string, was, now yamlMapping) {
	key := list.last()
	entryType := configFieldType(list.t).Elem()
	kept := map[uintptr]yamlMapping{}
	for _, raw := range now.list(key) {
		if entry, ok := asYAMLMapping(raw); ok && !switchedOff(entryType, "", entry) {
			if origin, ok := r.tree.origin[mappingID(entry)]; ok {
				kept[mappingID(origin.before)] = entry
			}
		}
	}

	whole := len(rest) == 0 || (len(rest) == 1 && rest[0] == list.identityKey())
	for i, raw := range was.list(key) {
		old, ok := asYAMLMapping(raw)
		if !ok || switchedOff(entryType, "", old) {
			continue
		}
		updated, isKept := kept[mappingID(old)]
		if !whole {
			if isKept {
				place := list.entry(updated, i)
				r.walk(replacementStep{at: place, was: old, now: updated, both: true}, rest)
			}
			continue
		}
		oldName, _ := list.identity(old)
		name, _ := list.identity(updated)
		switch {
		case !isKept && r.rule.When&Removed != 0:
			r.add(list.entry(old, i).path)
		case isKept && name != oldName && r.rule.When&Renamed != 0:
			r.add(list.entry(updated, i).path)
		}
	}
}

func (r *replacementRun) add(path string) {
	r.notes = append(r.notes, replacementNote{Path: path, Effect: r.rule.Effect, Loses: r.rule.Loses, Text: r.rule.Text})
}
