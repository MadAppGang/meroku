package main

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
)

// fieldRule is what the Go type of a YAML setting does not say: what the
// setting is for, which values it takes, and how a typed change treats it.
type fieldRule struct {
	Description string
	Enum        []any
	Min, Max    *float64
	Pattern     string
	// Secret marks a value that no output shows. See configSecretRules.
	Secret bool
	// Refused is why a typed change does not take the setting.
	Refused string
	// Identity names the keys that tell the entries of a list apart.
	Identity []string
	// WholeList marks a list that a change replaces as a whole.
	WholeList bool
	// RequiredNew marks a key an entry must have when a change creates it.
	RequiredNew bool
}

const (
	refusedIdentity = "it is part of the environment's identity and is chosen when the environment is created"
	refusedState    = "moving the Terraform state needs a state migration"

	refusedTaskEvents = "a task has no queue and cannot subscribe; an event task runs from its rules"
)

// The values that no Go validator checks. They limit what a typed change
// writes; meroku generate accepts any value here. Each list names where the
// values come from.
var (
	// modules/workloads/variables.tf, ecr_strategy
	ecrStrategies = []string{"local", "cross_account"}
	// modules/ses/variables.tf, global_dmarc_policy and domains[].dmarc_policy
	dmarcPolicies = []string{"none", "quarantine", "reject"}
	// aws_amplify_branch, stage
	amplifyStages = []string{"PRODUCTION", "BETA", "DEVELOPMENT", "EXPERIMENTAL"}
	// aws_cloudfront_distribution, and web/src/types/yamlConfig.ts
	cloudFrontOriginTypes     = []string{"s3", "amplify", "alb", "custom"}
	cloudFrontOriginProtocols = []string{"https-only", "http-only", "match-viewer"}
	cloudFrontPriceClasses    = []string{"PriceClass_100", "PriceClass_200", "PriceClass_All"}
	cloudFrontCookieModes     = []string{"none", "whitelist", "all"}
	cloudFrontViewerPolicies  = []string{"redirect-to-https", "https-only", "allow-all"}
	// aws_cognito_user_pool, auto_verified_attributes
	cognitoVerifiedAttributes = []string{"email", "phone_number"}
)

// scheduleMaxRetryAttempts is EventBridge Scheduler's limit, checked in
// modules/ecs_task/variable.tf.
const scheduleMaxRetryAttempts = 185

var configFieldRules = buildConfigFieldRules()

func buildConfigFieldRules() map[string]fieldRule {
	rules := map[string]fieldRule{}
	add := func(prefix string, block map[string]fieldRule) {
		for path, rule := range block {
			path = prefix + path
			if _, dup := rules[path]; dup {
				panic("two rules for the setting " + path)
			}
			rules[path] = rule
		}
	}

	add("", environmentRules)
	add("", networkRules)
	add("workload.", backendRules)
	add("services[].", serviceRules)
	add("scheduled_tasks[].", scheduledTaskRules)
	add("event_processor_tasks[].", eventTaskRules)
	add("", databaseRules)
	add("", storageRules)
	add("", messagingRules)
	add("", webRules)
	add("", computeRules)

	for _, workload := range []string{"workload.", "services[].", "scheduled_tasks[].", "event_processor_tasks[]."} {
		add(workload+"policy", policyRules)
		add(workload+"vaults[].", vaultConnectionRules)
		add(workload+"kms_keys[].", kmsConnectionRules)
		add(workload+"events.", eventsRules)
	}
	for _, list := range []string{"services[].", "scheduled_tasks[].", "event_processor_tasks[]."} {
		add(list+"ecr_config.", ecrConfigRules)
	}
	for _, task := range []string{"scheduled_tasks[].", "event_processor_tasks[]."} {
		add(task+"events.", map[string]fieldRule{
			"subscribes": {Refused: refusedTaskEvents},
			"queue":      {Refused: refusedTaskEvents},
		})
	}
	add("workload.backend_neon.", neonAccessRules)
	add("services[].neon.", neonAccessRules)

	addListIdentities(rules)
	for _, secret := range configSecretRules {
		rule := rules[secret.Path]
		rule.Secret = true
		rules[secret.Path] = rule
	}
	return rules
}

// addListIdentities gives every list of entries the keys envEntryIdentity
// tells its entries apart by.
func addListIdentities(rules map[string]fieldRule) {
	walkConfigFields(reflect.TypeOf(Env{}), func(path string, f reflect.StructField) {
		if !isStructList(f.Type) {
			return
		}
		plain := strings.ReplaceAll(path, "[]", "")
		var identity []string
		switch {
		case plain == "ecr_trusted_accounts":
			identity = []string{"account_id", "env"}
		case strings.HasSuffix(plain, ".events.subscribes"):
			identity = []string{"name"}
		case strings.HasSuffix(plain, ".events.subscribes.filters"):
			identity = []string{"field"}
		case envListKeys[plain] != "":
			identity = []string{envListKeys[plain]}
		default:
			return
		}
		rule := rules[path]
		if rule.WholeList {
			panic(fmt.Sprintf("%s has an identity and is marked as replaced whole", path))
		}
		rule.Identity = identity
		rules[path] = rule
	})
}

func enumOf[T ~string | ~int](values []T) []any {
	out := make([]any, len(values))
	for i, v := range values {
		if r := reflect.ValueOf(v); r.Kind() == reflect.String {
			out[i] = r.String()
			continue
		}
		out[i] = int(reflect.ValueOf(v).Int())
	}
	return out
}

func limit(n int) *float64 {
	f := float64(n)
	return &f
}

// patternOf is a validator's own expression in the form a JSON Schema takes.
func patternOf(re *regexp.Regexp) string { return re.String() }

// healthRange reads the ECS limits of one backend health check setting.
func healthRange(key, description string) fieldRule {
	for _, r := range backendHealthCheckRanges {
		if r.key == key {
			return fieldRule{Description: description, Min: limit(r.min), Max: limit(r.max)}
		}
	}
	panic("no health check range for " + key)
}

func retentionRule(description string) fieldRule {
	return fieldRule{Description: description, Enum: enumOf(cloudWatchRetentionDays)}
}

func text(description string) fieldRule { return fieldRule{Description: description} }

func newEntry(description string) fieldRule {
	return fieldRule{Description: description, RequiredNew: true}
}

func oneOf[T ~string | ~int](description string, values []T) fieldRule {
	return fieldRule{Description: description, Enum: enumOf(values)}
}

func atLeast(description string, n int) fieldRule {
	return fieldRule{Description: description, Min: limit(n)}
}

var environmentRules = map[string]fieldRule{
	"schema_version":   {Refused: "it is set by migrations"},
	"project":          {Refused: refusedIdentity},
	"env":              {Refused: refusedIdentity},
	"region":           {Refused: refusedIdentity},
	"account_id":       {Refused: refusedIdentity},
	"state_bucket":     {Refused: refusedState},
	"state_file":       {Refused: refusedState},
	"state_lock_table": {Refused: refusedState},

	"is_prod":                text("Marks the production environment, which holds the root domain and accepts production deploys from CI."),
	"auto_deploy":            text("Lets a new image or configuration redeploy a workload on its own. Default false; a workload's own auto_deploy wins."),
	"remove_deploy_function": text("Leaves out the deploy function. An apply then rolls nothing out to a service that already runs; the project's own pipeline must. Refused while auto_deploy, slack_webhook or ecr_image_events is set."),
	"aws_profile":            text("Name of the profile in the AWS configuration that meroku uses for this environment."),
	"ecr_strategy":           oneOf("Where images live: local repositories in this account, or cross_account to pull from another one. Default local.", ecrStrategies),
	"ecr_account_id":         {Description: "Account that holds the image repositories when ecr_strategy is cross_account. 12 digits in quotes.", Pattern: "^([0-9]{12})?$"},
	"ecr_account_region":     text("Region of the image repositories when ecr_strategy is cross_account."),
	"ecr_image_events":       text("Receives image-push events from the source account, so a cross_account environment can deploy on push."),

	"ecr_trusted_accounts[].account_id":           {Description: "Account that may pull images from this environment. 12 digits in quotes.", Pattern: "^[0-9]{12}$", RequiredNew: true},
	"ecr_trusted_accounts[].env":                  newEntry("Name of the environment in that account."),
	"ecr_trusted_accounts[].region":               newEntry("Region of the environment in that account."),
	"ecr_trusted_accounts[].forward_image_events": text("Sends this registry's image-push events to that account and region."),

	"manage_dns_records":       text("Lets Terraform write the DNS records of Amplify domains. Only for a zone in another account or outside AWS."),
	"xray.transaction_search":  text("X-Ray Transaction Search for the account and region. Absent turns it on when a workload sends traces."),
	"xray.indexing_percentage": {Description: "Share of spans X-Ray indexes, in percent. Default 1, which is free. The setting is account-wide.", Min: limit(0), Max: limit(100)},
	"log_retention_days":       retentionRule("Days CloudWatch keeps logs, for every log group of the environment. Default 7 for most workloads."),
}

var networkRules = map[string]fieldRule{
	"use_default_vpc":         text("Uses the account's default VPC instead of a VPC of the environment's own."),
	"vpc_cidr":                text("IPv4 range of the environment's own VPC, /16 to /19, for example 10.20.0.0/16."),
	"allow_vpc_cidr_override": text("Turns off the vpc_cidr checks for an environment already deployed with a range they refuse."),
	"egress_strategy":         oneOf("How tasks reach the internet: a public IP each, one NAT gateway, or one per zone. Default public_ip.", ValidEgressStrategies),

	"alb.enabled":              text("Serves the API through a load balancer instead of API Gateway."),
	"alb.idle_timeout":         {Description: "Seconds the load balancer keeps an idle connection open. Default 60; raise it for streaming.", Min: limit(1), Max: limit(4000)},
	"alb.ssl_policy":           {Description: "Security policy of the HTTPS listener. Default ELBSecurityPolicy-2016-08.", Pattern: patternOf(sslPolicyPattern)},
	"alb.deregistration_delay": {Description: "Seconds the load balancer waits before it drops a stopping task. Default 300.", Min: limit(0), Max: limit(maxDeregistrationDelay)},
	"alb.remove_api_gateway":   text("Leaves out the API Gateway. With the load balancer off too, the API has no public address from meroku. Refused while a service, an SNS webhook or the API domain needs the gateway."),

	"domain.enabled":               text("Turns on the environment's domain, its certificate and its API address."),
	"domain.create_domain_zone":    text("Creates the Route 53 zone. Default true. Set false to use the existing zone in zone_id."),
	"domain.domain_name":           text("Root domain, such as example.com, the same in every environment. The environment prefix is added to it."),
	"domain.is_dns_root":           text("This environment owns the root zone that other environments are delegated from."),
	"domain.dns_root_account_id":   text("Account that owns the root zone. 12 digits in quotes."),
	"domain.delegation_role_arn":   text("Role in the root account that writes the delegation records."),
	"domain.api_domain_prefix":     text("Prefix of the API address, for example api in api.dev.example.com."),
	"domain.add_env_domain_prefix": text("Puts the environment name in front of the domain, as in dev.example.com. Default true."),
	"domain.zone_id":               text("Id of the existing Route 53 zone when create_domain_zone is false."),
	"domain.root_zone_id":          text("Id of the root zone that delegates to this environment."),
	"domain.root_account_id":       text("Account of the root zone, for access from another account. 12 digits in quotes."),

	"domain.additional_domains[].domain":             newEntry("Additional domain, for example example.org."),
	"domain.additional_domains[].create_zone":        text("Creates a Route 53 zone for the additional domain."),
	"domain.additional_domains[].zone_id":            text("Id of the existing zone when create_zone is not set."),
	"domain.additional_domains[].create_certificate": text("Creates a certificate for the additional domain. Default true."),
}

var backendRules = map[string]fieldRule{
	"policies":         {Refused: "meroku generate refuses it; use workload.policy"},
	"backend_policies": {Refused: "meroku generate refuses it; use workload.policy"},

	"backend_health_endpoint":           text("Path the load balancer checks on the backend, for example /health/live."),
	"backend_external_docker_image":     text("Image the backend runs instead of the one in the environment's own repository."),
	"backend_container_command":         text("Command the backend container runs instead of the image's own, one argument per item."),
	"bucket_postfix":                    text("Last part of the backend bucket's name, which makes the name unique in AWS."),
	"bucket_public":                     text("Lets anyone on the internet read the backend bucket. Default false."),
	"backend_image_port":                {Description: "Port the backend container listens on. Default 8080.", Min: limit(1), Max: limit(65535)},
	"backend_remote_access":             text("Allows a shell in the running backend container through ECS Exec. Default true."),
	"setup_fcnsns":                      text("Creates the SNS platform application for Firebase push notifications."),
	"xray_enabled":                      text("Runs the tracing sidecar next to the backend and turns on Transaction Search."),
	"xray_spans":                        text("Lets the backend send spans straight to X-Ray, without the sidecar."),
	"backend_log_retention_days":        retentionRule("Days CloudWatch keeps the backend's logs, instead of the environment's log_retention_days."),
	"backend_env_variables":             text("Environment variables of the backend, by name. ENV is reserved. Put secrets in SSM, not here."),
	"env_files_s3":                      {Description: "Files of environment variables in S3 that the backend loads at start.", WholeList: true},
	"env_files_s3[].bucket":             newEntry("Name of the environment's bucket that holds the file."),
	"env_files_s3[].key":                newEntry("Path of the file in the bucket, for example backend.env."),
	"slack_webhook":                     text("Slack address that deployment messages go to. The value is never shown again."),
	"enable_github_oidc":                text("Creates the role GitHub Actions uses to deploy, without stored AWS keys."),
	"github_push_external_image":        text("Lets that role push backend_external_docker_image when it is a repository in this account and region."),
	"github_oidc_subjects":              text("Repositories and branches that may use the role, for example repo:example/app:ref:refs/heads/main."),
	"github_oidc_create_provider":       text("Creates the account's GitHub identity provider. Set false when another project in the account owns it."),
	"install_pg_admin":                  text("Runs pgAdmin next to the database."),
	"pg_admin_email":                    text("Login email of pgAdmin."),
	"backend_alb_domain_name":           text("Extra host name that the load balancer serves, without the environment's domain."),
	"backend_desired_count":             atLeast("Number of backend tasks when autoscaling is off. Default 1.", 0),
	"backend_autoscaling_enabled":       text("Scales the number of backend tasks with load."),
	"backend_autoscaling_min_capacity":  atLeast("Fewest backend tasks under autoscaling. Default 1.", 0),
	"backend_autoscaling_max_capacity":  atLeast("Most backend tasks under autoscaling. Default 10.", 0),
	"backend_autoscaling_target_cpu":    {Description: "CPU use in percent that autoscaling aims for. Default 70.", Min: limit(1), Max: limit(100)},
	"backend_autoscaling_target_memory": {Description: "Memory use in percent that autoscaling aims for. Default 80.", Min: limit(1), Max: limit(100)},
	"backend_cpu":                       {Description: "CPU units of a backend task, in quotes; \"1024\" is one vCPU. Default \"256\".", Pattern: "^[0-9]+$"},
	"backend_memory":                    {Description: "Memory of a backend task in MiB, in quotes. Fargate allows certain pairs with CPU. Default \"512\".", Pattern: "^[0-9]+$"},
	"backend_runtime":                   oneOf("Where the backend runs. ec2 needs backend_compute_pool. Default fargate.", computeRuntimes),
	"backend_compute_pool":              text("Name of the compute.pools entry the backend runs on when backend_runtime is ec2."),
	"backend_auto_deploy":               text("Lets a new image or configuration redeploy the backend on its own. Absent follows auto_deploy."),

	"backend_health_check.command":      text("Check that runs inside the container: a shell command, or a list such as [\"CMD\", \"/app/healthcheck\"]."),
	"backend_health_check.interval":     healthRange("interval", "Seconds between two checks. ECS default 30."),
	"backend_health_check.timeout":      healthRange("timeout", "Seconds a check may take. ECS default 5."),
	"backend_health_check.retries":      healthRange("retries", "Failed checks in a row before the container is unhealthy. ECS default 3."),
	"backend_health_check.start_period": healthRange("start_period", "Seconds after start in which failed checks do not count."),

	"backend_circuit_breaker.enable":    text("Stops a deployment whose tasks keep failing. Default true in this block. Set false to turn it off."),
	"backend_circuit_breaker.rollback":  text("Returns to the last working deployment when one is stopped. Default true in this block."),
	"backend_health_check_grace_period": {Description: "Seconds a new task has before load balancer checks count. Only with the load balancer.", Min: limit(0), Max: limit(maxGracePeriod)},

	"efs[].name":        newEntry("Name of the top-level efs entry the backend mounts."),
	"efs[].mount_point": text("Path in the container where the file system appears. Default /."),
	"efs[].read_only":   text("Mounts the file system without write access. Default false."),
}

var serviceRules = map[string]fieldRule{
	"name":                  newEntry("Name of the service. It is part of the names of its AWS resources."),
	"enabled":               text("Set false to keep the settings and remove the service from AWS. Default true."),
	"auto_deploy":           text("Lets a new image or configuration redeploy the service on its own. Absent follows the environment's."),
	"docker_image":          text("Image the service runs instead of the one in its own repository."),
	"container_command":     text("Command the container runs instead of the image's own, one argument per item."),
	"container_port":        {Description: "Port the container listens on. Default 3000.", Min: limit(1), Max: limit(65535)},
	"host_port":             {Description: "Port on the host; the same as container_port on Fargate. Default 3000.", Min: limit(0), Max: limit(65535)},
	"cpu":                   atLeast("CPU units of a task; 1024 is one vCPU. Default 256.", 1),
	"memory":                atLeast("Memory of a task in MiB. Fargate allows certain pairs with cpu. Default 512.", 1),
	"desired_count":         atLeast("Number of tasks that run. Default 1.", 0),
	"remote_access":         text("Allows a shell in the running container through ECS Exec. Default false."),
	"xray_enabled":          text("Runs the tracing sidecar next to the service and turns on Transaction Search."),
	"xray_spans":            text("Lets the service send spans straight to X-Ray, without the sidecar."),
	"essential":             text("Stops the task when this container stops. Default true."),
	"env_vars":              text("Environment variables of the service, by name. ENV is reserved. Put secrets in SSM, not here."),
	"env_variables[].name":  newEntry("Name of a variable in the older list form. Prefer env_vars."),
	"env_variables[].value": newEntry("Value of the variable. It is never shown again."),
	"env_files_s3":          {Description: "Files of environment variables in S3 that the service loads at start.", WholeList: true},
	"env_files_s3[].bucket": newEntry("Name of the environment's bucket that holds the file."),
	"env_files_s3[].key":    newEntry("Path of the file in the bucket, for example api.env."),
	"runtime":               oneOf("Where the service runs. ec2 needs compute_pool. Default fargate.", computeRuntimes),
	"compute_pool":          text("Name of the compute.pools entry the service runs on when runtime is ec2."),
	"network_access":        oneOf("Who may connect: public through the API address, internal in the VPC, full_open from anywhere, none, or public_internal both through the API address and in the VPC.", NetworkAccessValues),
	"health_check_command":  text("Check that runs inside the container: a shell command, or a list such as [\"CMD\", \"/app/healthcheck\"]."),
	"log_retention_days":    retentionRule("Days CloudWatch keeps the service's logs, instead of the environment's log_retention_days."),
}

var scheduledTaskRules = map[string]fieldRule{
	"name":                  newEntry("Name of the task. It is part of the names of its AWS resources."),
	"enabled":               text("Set false to keep the settings and remove the task from AWS. Default true."),
	"auto_deploy":           text("Lets a new image update the task on its own. Absent follows the environment's auto_deploy."),
	"schedule":              newEntry("When it runs: rate(1 hour), cron(0 9 * * ? *) or at(2030-01-01T09:00:00)."),
	"docker_image":          text("Image the task runs instead of the one in its own repository."),
	"container_command":     text("Command the container runs instead of the image's own, one argument per item."),
	"environment_variables": text("Environment variables of the task, by name. ENV is reserved. Put secrets in SSM, not here."),
	"cpu":                   atLeast("CPU units of the task; 1024 is one vCPU.", 1),
	"memory":                atLeast("Memory of the task in MiB. Fargate allows certain pairs with cpu.", 1),
	"timezone":              text("Time zone the schedule is read in, such as Europe/Berlin. Default UTC."),
	"max_retry_attempts":    {Description: "Retries when the scheduler cannot start the task. 0 means none; absent leaves AWS's 185.", Min: limit(0), Max: limit(scheduleMaxRetryAttempts)},
	"dlq":                   text("Creates a queue for starts the scheduler gives up on."),
	"dlq_arn":               text("ARN of an existing queue for failed starts. Prefer dlq; the two cannot be used together."),
	"log_retention_days":    retentionRule("Days CloudWatch keeps the task's logs, instead of the environment's log_retention_days."),
}

var eventTaskRules = map[string]fieldRule{
	"name":                  newEntry("Name of the task. It is part of the names of its AWS resources."),
	"enabled":               text("Set false to keep the settings and remove the task from AWS. Default true."),
	"rules[].name":          newEntry("Name of the rule, unique in the task."),
	"rules[].sources":       newEntry("Event sources that start the task, for example example.orders."),
	"rules[].detail_types":  newEntry("Event types that start the task, for example order.created."),
	"rules[].bus":           oneOf("Bus the rule listens on. Absent follows event_bus.enabled.", eventBusChoices),
	"rule_name":             text("Name of the rule in the older single-rule form. Prefer rules."),
	"detail_types":          text("Event types in the older single-rule form. Prefer rules."),
	"sources":               text("Event sources in the older single-rule form. Prefer rules."),
	"docker_image":          text("Image the task runs instead of the one in its own repository."),
	"container_command":     text("Command the container runs instead of the image's own, one argument per item."),
	"environment_variables": text("Environment variables of the task, by name. ENV is reserved. Put secrets in SSM, not here."),
	"cpu":                   atLeast("CPU units of the task; 1024 is one vCPU.", 1),
	"memory":                atLeast("Memory of the task in MiB. Fargate allows certain pairs with cpu.", 1),
	"log_retention_days":    retentionRule("Days CloudWatch keeps the task's logs, instead of the environment's log_retention_days."),
}

// eventBusChoices are the values an entry's bus takes.
var eventBusChoices = []string{eventBusProject, eventBusDefault}

var policyRules = map[string]fieldRule{
	"":                         {Description: "IAM statements added to the role. The list is replaced as a whole.", WholeList: true},
	"[].effect":                oneOf("Allow or Deny. Default Allow.", []string{"Allow", "Deny"}),
	"[].actions":               newEntry("IAM actions, for example s3:GetObject."),
	"[].resources":             newEntry("ARNs the statement covers."),
	"[].conditions":            {Description: "Conditions that all have to hold for the statement to apply.", WholeList: true},
	"[].conditions[].test":     newEntry("Condition operator, such as StringEquals."),
	"[].conditions[].variable": newEntry("Condition key, such as aws:RequestedRegion."),
	"[].conditions[].values":   newEntry("Values the key is compared with."),
}

var vaultConnectionRules = map[string]fieldRule{
	"name":   newEntry("Name of the top-level vaults entry to connect."),
	"access": oneOf("read, or read_write to let the application change the values. Default read.", vaultAccessLevels),
	"prefix": {Description: "Prefix of the variable names; PAY turns database_url into PAY_DATABASE_URL.", Pattern: patternOf(vaultPrefixPattern)},
}

var kmsConnectionRules = map[string]fieldRule{
	"name":   newEntry("Name of the top-level kms_keys entry to connect."),
	"access": {Description: "What the workload may do with the key.", Enum: enumOf(kmsAccessLevels), RequiredNew: true},
}

var eventsRules = map[string]fieldRule{
	"subscribes[].name":               {Description: "Key of the subscription. Absent, it is derived from the event type and the bus.", Pattern: patternOf(eventSubscriptionNamePattern)},
	"subscribes[].detail_type":        text("Event type to receive; * matches any text. Give this or detail_type_prefix."),
	"subscribes[].detail_type_prefix": text("Start of the event types to receive. Give this or detail_type."),
	"subscribes[].source":             text("Only events from this source."),
	"subscribes[].filters[].field":    {Description: "Path in the event's detail, such as detail.order.type.", Pattern: patternOf(eventFilterFieldPattern), RequiredNew: true},
	"subscribes[].filters[].values":   newEntry("Values of the field, any of which matches."),
	"subscribes[].bus":                oneOf("Bus to listen on. Absent follows event_bus.enabled.", eventBusChoices),
	"subscribes[].ordered":            text("Keeps the order of events through a FIFO queue. Needs the enhanced project bus."),
	"queue.visibility_timeout":        {Description: "Seconds a received message stays hidden from others. Default 30.", Min: limit(0), Max: limit(eventQueueVisibilityMax)},
	"queue.max_receive_count":         {Description: "Deliveries before a message goes to the dead-letter queue. Default 5.", Min: limit(1), Max: limit(eventQueueMaxReceiveMax)},
	"queue.fifo_retired":              text("Keeps a deployed FIFO queue that nothing fills, to empty it before it is removed."),
	"produces":                        {Description: "Events the workload may publish. The list is replaced as a whole.", WholeList: true},
	"produces[].detail_types":         text("Event types it may publish. Give this or any."),
	"produces[].any":                  text("Allows every event type. Give this or detail_types."),
	"produces[].own_source_only":      text("Allows only the workload's own source. Default true."),
	"produces[].bus":                  oneOf("Bus to publish to. Absent follows event_bus.enabled.", eventBusChoices),
}

var ecrConfigRules = map[string]fieldRule{
	"mode":                oneOf("Create a repository, use one by address, or share another workload's. Default create_ecr.", ecrConfigModes),
	"repository_uri":      {Description: "Address of the repository for manual_repo.", Pattern: "^$|" + patternOf(ecrURIPattern)},
	"source_service_name": text("Workload whose repository is shared, for use_existing."),
	"source_service_type": oneOf("List that workload is in, for use_existing.", ecrSourceTypes),
}

var neonAccessRules = map[string]fieldRule{
	"database":         newEntry("Name of the neon.databases entry to connect to."),
	"schemas":          text("Schemas the login role may use. Default public."),
	"access":           {Description: "Rights of the login role in those schemas.", Enum: enumOf(neonAccessLevels), RequiredNew: true},
	"password_version": atLeast("Raise it to give the role a new password. Default 1.", 1),
}

var databaseRules = map[string]fieldRule{
	"postgres.enabled":                             text("Creates the RDS database."),
	"postgres.dbname":                              text("Name of the first database. Default is the project name, with _ for a hyphen. Changing it replaces the database."),
	"postgres.username":                            text("Name of the master user. Default postgres. Changing it replaces the database."),
	"postgres.public_access":                       text("Gives the database a public address. Default false."),
	"postgres.engine_version":                      text("Postgres version, for example \"17.5\". Aurora ignores a change on an existing cluster."),
	"postgres.aurora":                              text("Uses Aurora Serverless v2 instead of a standard instance. Changing it replaces the database."),
	"postgres.min_capacity":                        {Description: "Fewest Aurora capacity units. 0 pauses the database when it is idle.", Min: limit(0), Max: limit(256)},
	"postgres.max_capacity":                        {Description: "Most Aurora capacity units.", Min: limit(1), Max: limit(256)},
	"postgres.private_subnets":                     text("Puts a new database in the private subnets. Needs a NAT egress_strategy and no public_access."),
	"postgres.instance_class":                      text("Size of a standard instance. Default db.t4g.micro."),
	"postgres.allocated_storage":                   atLeast("Storage of a standard instance in GB. Default 20. It can grow, not shrink.", 5),
	"postgres.storage_type":                        text("Storage type of a standard instance. Default gp3."),
	"postgres.multi_az":                            text("Keeps a standby of a standard instance in a second zone. It doubles the instance cost. Default false."),
	"postgres.storage_encrypted":                   text("Encrypts a standard instance's storage. Default true. Changing it replaces the database."),
	"postgres.deletion_protection":                 text("Makes AWS refuse to delete the database. Default false."),
	"postgres.skip_final_snapshot":                 text("Deletes a standard instance without keeping a last snapshot. Default true."),
	"postgres.iam_database_authentication_enabled": text("Allows login to the database with IAM instead of a password. Default false."),

	"neon.mode":               oneOf("create makes a new Neon project; reuse takes an existing one.", neonModes),
	"neon.project_id":         {Description: "Id of the existing project, for reuse.", Pattern: patternOf(neonReProject)},
	"neon.pg_version":         {Description: "Postgres major version of the existing project, for reuse.", Min: limit(neonReuseMinPGVersion), Max: limit(neonMaxPGVersion)},
	"neon.project.name":       text("Name of the project meroku creates."),
	"neon.project.org_id":     {Description: "Neon organization, org-..., that owns the new project.", Pattern: patternOf(neonReOrg)},
	"neon.project.region_id":  {Description: "Neon region of the new project, for example aws-us-east-1.", Pattern: patternOf(neonReRegion)},
	"neon.project.pg_version": {Description: "Postgres major version of the new project. Default 17.", Min: limit(neonCreateMinPGVersion), Max: limit(neonMaxPGVersion)},
	"neon.owner_role":         {Description: "Role that owns the databases and their tables. Default neondb_owner.", Pattern: patternOf(neonReIdent)},
	"neon.databases[].name":   newEntry("Name of the database on the project's default branch."),
	"neon.databases[].create": text("true creates the database; false uses one that exists."),

	"valkey.enabled":        text("Creates the serverless Valkey cache."),
	"valkey.engine_version": oneOf("Major version of Valkey. Default \"8\".", valkeyEngineVersions),
	"valkey.max_storage_gb": atLeast("Most data the cache may hold, in GB. Default 1.", valkeyMinStorageGB),
	"valkey.access":         text("Workloads that may connect: backend, or the name of a service or task."),
}

var storageRules = map[string]fieldRule{
	"buckets[].name":                         newEntry("Name of the bucket. The project and the environment are added to it."),
	"buckets[].public":                       text("Lets anyone on the internet read the bucket. Default false."),
	"buckets[].versioning":                   text("Keeps older versions of every file."),
	"buckets[].cors_rules":                   {Description: "Browser access rules. The list is replaced as a whole; [] removes them.", WholeList: true},
	"buckets[].cors_rules[].allowed_headers": text("Request headers a browser may send. * allows all."),
	"buckets[].cors_rules[].allowed_methods": newEntry("HTTP methods a browser may use, such as GET."),
	"buckets[].cors_rules[].allowed_origins": newEntry("Origins that may use the bucket, such as https://example.com."),
	"buckets[].cors_rules[].expose_headers":  text("Response headers a browser may read."),
	"buckets[].cors_rules[].max_age_seconds": atLeast("Seconds a browser keeps the answer to a preflight request.", 0),

	"efs[].name":        newEntry("Name of the file system. A workload mounts it by this name."),
	"efs[].uid":         atLeast("User that owns the root directory when AWS creates it. Default 1000.", 0),
	"efs[].gid":         atLeast("Group that owns the root directory when AWS creates it. Default 1000.", 0),
	"efs[].permissions": {Description: "Mode of the root directory when AWS creates it, in quotes. Default \"755\".", Pattern: "^[0-7]{3,4}$"},
	"efs[].path":        text("Directory of the file system that workloads see as its root. Default /."),

	"data_bucket.shared[].name":       newEntry("Name of the shared folder, shared/<name>/ in the data bucket."),
	"data_bucket.shared[].read_write": text("Workloads that may read and write the folder: backend, or a service or task name."),
	"data_bucket.shared[].read":       text("Workloads that may only read the folder: backend, or a service or task name."),

	"vaults[].name":    {Description: "Name of the vault, a folder of SSM parameters that workloads share.", Pattern: patternOf(vaultNamePattern), RequiredNew: true},
	"vaults[].secrets": newEntry("Names of the vault's secrets. The values live only in SSM. [] is an empty vault."),

	"kms_keys[].name":     {Description: "Name of the key, part of its alias and of its variable names.", Pattern: patternOf(kmsKeyNamePattern), RequiredNew: true},
	"kms_keys[].key_spec": oneOf("Key type: a signing type, or HMAC. Default ECC_NIST_P256. Ignored on an existing key.", kmsKeySpecs),
	"kms_keys[].retired":  text("Removes every connection but keeps the key. The step before the entry is removed."),
}

var messagingRules = map[string]fieldRule{
	"sqs.enabled": text("Creates the environment's queue."),
	"sqs.name":    text("Name of the environment's queue."),

	"ses.enabled":             text("Turns on sending email."),
	"ses.domain_name":         text("Sending domain in the older single-domain form. Prefer domains."),
	"ses.test_emails":         text("Addresses that may receive email while the account is in the SES sandbox."),
	"ses.enable_mail_from":    text("Uses a MAIL FROM subdomain, for every domain that sets none. Default true."),
	"ses.mail_from_subdomain": text("Name of the MAIL FROM subdomain. Default bounce."),
	"ses.dmarc_policy":        oneOf("What receivers do with mail that fails DMARC. Default none.", dmarcPolicies),
	"ses.dmarc_rua_email":     text("Address that receives DMARC reports."),

	"ses.domains[].domain":               newEntry("Sending domain, for example mail.example.com."),
	"ses.domains[].zone_id":              text("Id of the Route 53 zone when meroku did not create it."),
	"ses.domains[].enable_mail_from":     text("Uses a MAIL FROM subdomain. Absent follows ses.enable_mail_from."),
	"ses.domains[].mail_from_subdomain":  text("Name of the MAIL FROM subdomain. Absent follows ses.mail_from_subdomain."),
	"ses.domains[].dmarc_policy":         oneOf("What receivers do with mail that fails DMARC. Absent follows ses.dmarc_policy.", dmarcPolicies),
	"ses.domains[].dmarc_rua_email":      text("Address that receives DMARC reports. Absent follows ses.dmarc_rua_email."),
	"ses.domains[].spf_record":           text("Whole SPF value. Default v=spf1 include:amazonses.com ~all."),
	"ses.domains[].spf_ttl":              atLeast("TTL of the SPF record in seconds. Default 600.", 0),
	"ses.domains[].apex_txt_values":      text("Other TXT values of the domain itself, such as a site verification."),
	"ses.domains[].txt_records[].name":   newEntry("Name below the domain, for example google._domainkey."),
	"ses.domains[].txt_records[].values": newEntry("Values of the TXT record."),
	"ses.domains[].txt_records[].ttl":    atLeast("TTL of the record in seconds. Default 600.", 0),

	"extensions.sns_topics[].name":                            newEntry("Name of the topic. The project and the environment are added to it."),
	"extensions.sns_topics[].display_name":                    text("Name shown to subscribers of the topic."),
	"extensions.sns_topics[].add_to_backend_env":              text("Variable of the backend that holds the topic's ARN."),
	"extensions.sns_topics[].fifo":                            text("Keeps the order of messages. Changing it replaces the topic."),
	"extensions.sns_topics[].content_based_dedup":             text("Drops messages with the same content. FIFO topics only. Default false."),
	"extensions.sns_topics[].kms_key_id":                      text("KMS key that encrypts the topic."),
	"extensions.sns_topics[].webhooks[].path":                 newEntry("Path of the API that receives the messages."),
	"extensions.sns_topics[].webhooks[].raw_message_delivery": text("Sends the message without the SNS envelope."),
	"extensions.sns_topics[].webhooks[].filter_policy":        text("SNS filter policy, in SNS's own form. It is replaced as a whole."),

	"extensions.sqs_queues[].name":                   newEntry("Name of the queue. The project and the environment are added to it."),
	"extensions.sqs_queues[].add_to_backend_env":     text("Variable of the backend that holds the queue's URL."),
	"extensions.sqs_queues[].add_arn_to_backend_env": text("Variable of the backend that holds the queue's ARN."),
	"extensions.sqs_queues[].fifo":                   text("Keeps the order of messages. Changing it replaces the queue."),
	"extensions.sqs_queues[].visibility_timeout":     {Description: "Seconds a received message stays hidden. Default 30.", Min: limit(0), Max: limit(43200)},
	"extensions.sqs_queues[].message_retention":      {Description: "Seconds the queue keeps a message. Default 345600, four days.", Min: limit(60), Max: limit(1209600)},
	"extensions.sqs_queues[].max_message_size":       atLeast("Largest message in bytes. Default 262144.", 1024),
	"extensions.sqs_queues[].delay_seconds":          {Description: "Seconds before a new message can be received. Default 0.", Min: limit(0), Max: limit(900)},
	"extensions.sqs_queues[].receive_wait_time":      {Description: "Seconds a receive call waits for a message. Default 0.", Min: limit(0), Max: limit(20)},
	"extensions.sqs_queues[].dlq_enabled":            text("Creates a dead-letter queue for messages that keep failing."),
	"extensions.sqs_queues[].dlq_max_receive":        {Description: "Deliveries before a message goes to the dead-letter queue. Default 3.", Min: limit(1), Max: limit(1000)},
	"extensions.sqs_queues[].dlq_retention":          {Description: "Seconds the dead-letter queue keeps a message. Default 1209600.", Min: limit(60), Max: limit(1209600)},
	"extensions.sqs_queues[].kms_key_id":             text("KMS key that encrypts the queue."),
	"extensions.sqs_queues[].sns_subscriptions":      text("Names of the sns_topics entries that send to this queue."),

	"event_bus.enabled":              text("Creates the project's own event bus."),
	"event_bus.type":                 oneOf("classic, or enhanced for ordered delivery and sharing with other accounts. Default classic.", eventBusTypes),
	"event_bus.share":                {Description: "Who else may use an enhanced bus. The list is replaced as a whole.", WholeList: true},
	"event_bus.share[].organization": text("Shares with the whole AWS Organization. One of organization, ou, account, env."),
	"event_bus.share[].ou":           {Description: "Shares with an organizational unit, such as ou-ab12-cd34ef56.", Pattern: patternOf(eventShareOUPattern)},
	"event_bus.share[].account":      {Description: "Shares with one account. 12 digits in quotes.", Pattern: patternOf(eventShareAccountPattern)},
	"event_bus.share[].env":          text("Shares with the account of another environment of this project."),
	"event_bus.share[].access":       {Description: "What the other side may do.", Enum: enumOf(eventShareAccessLevels), RequiredNew: true},
}

var webRules = map[string]fieldRule{
	"cognito.enabled":                  text("Creates the Cognito user pool."),
	"cognito.enable_web_client":        text("Creates an app client for the web application. Default true."),
	"cognito.enable_dashboard_client":  text("Creates an app client for the dashboard. Default false."),
	"cognito.dashboard_callback_urls":  text("Addresses the dashboard login may return to."),
	"cognito.enable_user_pool_domain":  text("Creates the hosted login page's domain. Default false."),
	"cognito.user_pool_domain_prefix":  text("First part of that domain. Changing it replaces the domain."),
	"cognito.backend_confirm_signup":   text("Lets the backend confirm new users itself."),
	"cognito.auto_verified_attributes": {Description: "What Cognito verifies with a code.", Enum: enumOf(cognitoVerifiedAttributes)},

	"pubsub_appsync.enabled":                     text("Creates the AppSync API for live updates."),
	"pubsub_appsync.schema":                      text("Uses the project's own GraphQL schema from custom/appsync."),
	"pubsub_appsync.auth_lambda":                 text("Uses the project's own authorizer from custom/appsync. Only when auth_mode is lambda."),
	"pubsub_appsync.resolvers":                   text("Uses the project's own resolvers from custom/appsync."),
	"pubsub_appsync.auth_mode":                   oneOf("How callers sign in. cognito and oidc need no Lambda. Default lambda.", appSyncAuthModes),
	"pubsub_appsync.api_key_enabled":             text("Also accepts an API key, which goes around auth_mode. Keep it false."),
	"pubsub_appsync.iam_auth_enabled":            text("Also accepts calls signed with AWS credentials."),
	"pubsub_appsync.cognito_app_id_client_regex": text("App clients that may call the API, separated by |. Only for cognito."),
	"pubsub_appsync.oidc_issuer":                 text("Address of the identity provider. Required for oidc."),
	"pubsub_appsync.oidc_client_id":              text("Client ids that may call the API, separated by |. Only for oidc."),
	"pubsub_appsync.jwks_uri":                    text("Address of the signing keys that tokens are checked with. Required for lambda."),
	"pubsub_appsync.jwt_issuer":                  text("Issuer a token must name. Only for lambda."),
	"pubsub_appsync.jwt_audience":                text("Audience a token must name. Only for lambda."),
	"pubsub_appsync.required_claims":             text("Claims a token must have, each with its accepted values; [] means any value. Only for lambda."),

	"amplify_apps[].name":                                   newEntry("Name of the web application."),
	"amplify_apps[].github_repository":                      newEntry("Address of the repository, https://github.com/example/web."),
	"amplify_apps[].github_oauth_token":                     text("Older place for a GitHub token. Leave it out; the token comes from SSM."),
	"amplify_apps[].subdomain_prefix":                       text("Name in front of the environment's domain, for example app."),
	"amplify_apps[].custom_domain":                          text("Whole domain of the application, instead of subdomain_prefix."),
	"amplify_apps[].environment_variables":                  text("Variables of every branch's build, by name. The values are never shown again."),
	"amplify_apps[].spa_mode":                               text("Serves index.html for every path that is not a file."),
	"amplify_apps[].branches[].name":                        newEntry("Name of the git branch."),
	"amplify_apps[].branches[].stage":                       oneOf("Kind of the branch in Amplify. Default DEVELOPMENT.", amplifyStages),
	"amplify_apps[].branches[].enable_auto_build":           text("Builds on every push."),
	"amplify_apps[].branches[].enable_pull_request_preview": text("Builds a preview for every pull request."),
	"amplify_apps[].branches[].environment_variables":       text("Variables of this branch's build, by name. The values are never shown again."),
	"amplify_apps[].branches[].custom_subdomains":           text("Subdomains that serve this branch."),
	"amplify_apps[].custom_rules":                           {Description: "Redirects and rewrites, in order. The list is replaced as a whole.", WholeList: true},
	"amplify_apps[].custom_rules[].source":                  newEntry("Path pattern, for example /api/<*>."),
	"amplify_apps[].custom_rules[].target":                  text("Where the request goes. Give this or workload."),
	"amplify_apps[].custom_rules[].workload":                text("backend or a public service that answers. Give this or target."),
	"amplify_apps[].custom_rules[].path":                    text("Path on that workload. Absent keeps the source path."),
	"amplify_apps[].custom_rules[].status":                  oneOf("200 rewrites, 301 and 302 redirect, 404-200 rewrites missing files. Default 200.", amplifyRuleStatuses),

	"cloudfront_distributions[].name":                                     newEntry("Name of the distribution."),
	"cloudfront_distributions[].enabled":                                  text("Creates the distribution."),
	"cloudfront_distributions[].domain_aliases":                           text("Domains the distribution serves."),
	"cloudfront_distributions[].price_class":                              oneOf("Regions CloudFront serves from. Default PriceClass_100, the cheapest.", cloudFrontPriceClasses),
	"cloudfront_distributions[].default_root_object":                      text("File served for /. Default index.html."),
	"cloudfront_distributions[].spa_mode":                                 text("Serves index.html for paths that do not exist."),
	"cloudfront_distributions[].logging.enabled":                          text("Writes access logs to a bucket."),
	"cloudfront_distributions[].logging.bucket_name":                      text("Bucket the access logs go to."),
	"cloudfront_distributions[].logging.prefix":                           text("Folder of the logs in that bucket."),
	"cloudfront_distributions[].logging.include_cookies":                  text("Writes cookies to the logs. Default false."),
	"cloudfront_distributions[].origins[].name":                           newEntry("Name that cache_behaviors refer to."),
	"cloudfront_distributions[].origins[].type":                           {Description: "What the origin is.", Enum: enumOf(cloudFrontOriginTypes), RequiredNew: true},
	"cloudfront_distributions[].origins[].domain_name":                    text("Host of an alb or custom origin."),
	"cloudfront_distributions[].origins[].origin_path":                    text("Path put in front of every request to the origin."),
	"cloudfront_distributions[].origins[].protocol_policy":                oneOf("How CloudFront connects to the origin.", cloudFrontOriginProtocols),
	"cloudfront_distributions[].origins[].custom_headers":                 text("Headers sent to the origin, by name. The values are never shown again."),
	"cloudfront_distributions[].origins[].bucket_name":                    text("Bucket of an s3 origin."),
	"cloudfront_distributions[].origins[].create_bucket":                  text("Creates that bucket."),
	"cloudfront_distributions[].origins[].use_oac":                        text("Keeps the bucket private to CloudFront. Default true."),
	"cloudfront_distributions[].origins[].amplify_app_name":               text("Name of the amplify_apps entry of an amplify origin."),
	"cloudfront_distributions[].additional_zones[].domain":                newEntry("Domain of an alias outside the main domain."),
	"cloudfront_distributions[].additional_zones[].zone_id":               text("Id of the existing Route 53 zone of that domain."),
	"cloudfront_distributions[].additional_zones[].create_zone":           text("Creates the zone instead."),
	"cloudfront_distributions[].cache_behaviors":                          {Description: "Rules by path, in order. The list is replaced as a whole.", WholeList: true},
	"cloudfront_distributions[].cache_behaviors[].path_pattern":           newEntry("Paths the rule covers, for example /api/*."),
	"cloudfront_distributions[].cache_behaviors[].origin_name":            newEntry("Name of the origin that answers."),
	"cloudfront_distributions[].cache_behaviors[].allowed_methods":        text("HTTP methods that are passed on."),
	"cloudfront_distributions[].cache_behaviors[].cached_methods":         text("HTTP methods whose answers are cached."),
	"cloudfront_distributions[].cache_behaviors[].forward_query_string":   text("Passes the query string on. Default true."),
	"cloudfront_distributions[].cache_behaviors[].forward_headers":        text("Request headers that are passed on."),
	"cloudfront_distributions[].cache_behaviors[].forward_cookies":        oneOf("Cookies that are passed on. Default none.", cloudFrontCookieModes),
	"cloudfront_distributions[].cache_behaviors[].viewer_protocol_policy": oneOf("What happens to plain HTTP. Default redirect-to-https.", cloudFrontViewerPolicies),
	"cloudfront_distributions[].cache_behaviors[].min_ttl":                atLeast("Fewest seconds an answer is cached. Default 0.", 0),
	"cloudfront_distributions[].cache_behaviors[].default_ttl":            atLeast("Seconds an answer is cached when the origin does not say. Default 0.", 0),
	"cloudfront_distributions[].cache_behaviors[].max_ttl":                atLeast("Most seconds an answer is cached. Default 0.", 0),
	"cloudfront_distributions[].cache_behaviors[].compress":               text("Compresses answers. Default true."),
}

var computeRules = map[string]fieldRule{
	"compute.pools[].name":                          newEntry("Name of the pool of EC2 instances. Workloads choose it by this name."),
	"compute.pools[].enabled":                       text("Set false to keep the settings and remove the pool from AWS. Default true."),
	"compute.pools[].instance_types":                newEntry("EC2 instance types the pool may use, for example t3.medium."),
	"compute.pools[].capacity_type":                 oneOf("On-demand instances, spot, or spot above an on-demand base. Default on_demand.", computeCapacityTypes),
	"compute.pools[].on_demand_base":                atLeast("Instances that are always on demand. Only for spot_with_base.", 0),
	"compute.pools[].min_size":                      atLeast("Fewest instances. 0 lets the pool go to nothing when idle.", 0),
	"compute.pools[].max_size":                      atLeast("Most instances. Default 6.", 0),
	"compute.pools[].target_capacity":               {Description: "Share of the pool's room that tasks should fill, in percent. Default 100.", Min: limit(1), Max: limit(100)},
	"compute.pools[].network_mode":                  oneOf("How tasks connect to the network. awsvpc needs a NAT or assume_egress. Default bridge.", computeNetworkModes),
	"compute.pools[].assume_egress":                 text("States that the pool's subnets reach the internet, which awsvpc needs."),
	"compute.pools[].ami_family":                    oneOf("Amazon Linux image of the instances; it must fit the instance types. Default al2023.", computeAMIFamilies),
	"compute.pools[].ami_id":                        text("Exact image to use instead of ami_family."),
	"compute.pools[].root_volume_gb":                atLeast("Size of an instance's root disk in GB. Default 30.", 1),
	"compute.pools[].user_data_extra":               text("Shell commands added to an instance's start script. The value is never shown again."),
	"compute.pools[].extra_volumes[].device_name":   newEntry("Device name of the extra disk, for example /dev/xvdf."),
	"compute.pools[].extra_volumes[].size_gb":       {Description: "Size of the extra disk in GB.", Min: limit(1), RequiredNew: true},
	"compute.pools[].extra_volumes[].type":          text("Type of the extra disk. Default gp3."),
	"compute.pools[].instance_policies":             {Description: "IAM statements added to the instances' role. The list is replaced as a whole.", WholeList: true},
	"compute.pools[].instance_policies[].actions":   newEntry("IAM actions, for example s3:GetObject."),
	"compute.pools[].instance_policies[].resources": newEntry("ARNs the statement covers."),

	"github_runners.enabled":                             text("Creates the CodeBuild runners for GitHub Actions."),
	"github_runners.token_secret":                        text("Name or ARN of the Secrets Manager secret that holds the GitHub token."),
	"github_runners.owner":                               text("GitHub user or organization of the runners. Usually left out, since it follows from them."),
	"github_runners.vpc_access":                          text("Runs jobs in the private subnets. Needs a NAT egress_strategy. Default false."),
	"github_runners.runners[].name":                      {Description: "Name of the runner, part of the workflow label. Up to 40 characters.", Pattern: patternOf(gitHubRunnerNamePattern), RequiredNew: true},
	"github_runners.runners[].repository":                {Description: "Repository it serves, example/app. Give this or organization.", Pattern: patternOf(gitHubRepositoryPattern)},
	"github_runners.runners[].organization":              {Description: "Organization it serves. Give this or repository.", Pattern: patternOf(gitHubOrganizationPattern)},
	"github_runners.runners[].compute_type":              oneOf("Size of the build machine. Default BUILD_GENERAL1_SMALL.", gitHubRunnerComputeTypes),
	"github_runners.runners[].image":                     text("CodeBuild image of the runner. Default is the Amazon Linux x86_64 standard image."),
	"github_runners.runners[].docker":                    text("Lets jobs build container images. Default false."),
	"github_runners.runners[].timeout_minutes":           {Description: "Minutes a job may take. Default 60.", Min: limit(gitHubRunnerMinTimeout), Max: limit(gitHubRunnerMaxTimeout)},
	"github_runners.runners[].env_variables[].name":      {Description: "Name of a variable of the build.", Pattern: patternOf(gitHubRunnerEnvNamePattern), RequiredNew: true},
	"github_runners.runners[].env_variables[].value":     newEntry("Value of the variable. It is never shown again."),
	"github_runners.runners[].secrets[].name":            {Description: "Name of a variable that is filled from a secret store.", Pattern: patternOf(gitHubRunnerEnvNamePattern), RequiredNew: true},
	"github_runners.runners[].secrets[].ssm":             text("SSM parameter that holds the value. Give this or secrets_manager."),
	"github_runners.runners[].secrets[].secrets_manager": text("Secrets Manager secret that holds the value, name or ARN with an optional JSON key."),
}
