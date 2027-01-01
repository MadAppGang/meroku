/**
 * ECR Configuration (Schema v10)
 * Defines how ECR repositories are managed for services, event processors, and scheduled tasks
 */
export interface ECRConfig {
	mode?: "create_ecr" | "manual_repo" | "use_existing";
	repository_uri?: string; // For manual_repo mode
	source_service_name?: string; // For use_existing mode
	source_service_type?:
		| "services"
		| "event_processor_tasks"
		| "scheduled_tasks"; // For use_existing mode
}

/**
 * Where an ECS workload is placed (schema v26).
 *
 * Absent and `"fargate"` render identically, which is what keeps a pre-v26
 * config at a zero plan diff.
 */
export type ComputeRuntime = "fargate" | "ec2";

/**
 * services[].network_access (schema v30). Absent means "public".
 * - public: only through the project's front door (ALB, else API Gateway)
 * - internal: only from inside the VPC
 * - full_open: front door AND the container port open to the internet
 * - none: no inbound connections
 * - public_internal: the front door, and directly from inside the VPC
 */
export type ServiceNetworkAccess =
	| "public"
	| "internal"
	| "full_open"
	| "none"
	| "public_internal";

/**
 * amplify_apps[].custom_rules entry. Exactly one of `target` and `workload` is
 * set. A workload rule proxies to "backend" or a public service; `path`
 * replaces the source path on the workload, and its status is always 200.
 */
export type AmplifyRewriteStatus = "200" | "301" | "302" | "404-200";

export interface AmplifyRewriteRule {
	source: string;
	target?: string;
	workload?: string;
	path?: string;
	status?: AmplifyRewriteStatus;
}

/**
 * A pool's task networking mode (schema v26).
 *
 * A union rather than `string` so the editor's control and the type cannot
 * drift. Absent means `"bridge"`: a task on a bridge-mode instance egresses
 * through the instance's own public ENI, which is the one thing an `awsvpc`
 * task ENI in a public subnet does not get.
 */
export type ComputeNetworkMode = "bridge" | "awsvpc";

export type ComputeCapacityType = "on_demand" | "spot" | "spot_with_base";

export type ComputeAMIFamily = "al2023" | "al2023_arm64" | "al2023_gpu";

/** An extra EBS volume attached to every instance in a pool (schema v26). */
export interface ComputeVolume {
	device_name: string;
	size_gb: number;
	/** Defaults to gp3 in the module when absent. */
	type?: string;
}

/**
 * One Auto Scaling group fronted by an ECS capacity provider (schema v26).
 *
 * Mirrors `ComputePool` in `app/model.go`. Every optional numeric field is
 * genuinely optional rather than defaulted here: `min_size: 0` and
 * `on_demand_base: 0` are meaningful values that must stay distinguishable from
 * an absent key, exactly as the Go side keeps them as pointers.
 */
export interface ComputePool {
	/** `^[a-z][a-z0-9-]{0,31}$`, unique within the environment. */
	name: string;
	enabled?: boolean;
	instance_types?: string[];
	capacity_type?: ComputeCapacityType;
	/**
	 * Counts INSTANCES, not tasks: the ASG's on-demand base capacity, held
	 * before the spot percentage applies to anything above it.
	 */
	on_demand_base?: number;
	min_size?: number;
	max_size?: number;
	/** Managed scaling target, 1..100. */
	target_capacity?: number;
	network_mode?: ComputeNetworkMode;
	/**
	 * The operator's assertion that this pool's subnets have an outbound path,
	 * and the sole unlock for a pool that sets `network_mode: awsvpc` (D-7).
	 * Absent means false. meroku creates no NAT gateway; this only says the
	 * operator has provided egress outside this tool.
	 */
	assume_egress?: boolean;
	ami_family?: ComputeAMIFamily;
	/** Explicit AMI override; wins over `ami_family`. */
	ami_id?: string;
	root_volume_gb?: number;
	user_data_extra?: string;
	/** Rendered, but has no UI editor in this phase (AS-5). */
	extra_volumes?: ComputeVolume[];
	/** Rendered, but has no UI editor in this phase (AS-5). */
	instance_policies?: Array<{
		actions: string[];
		resources: string[];
	}>;
}

/**
 * The EC2 capacity side of an environment (schema v26).
 *
 * Absent on every environment written before v26, and that absence is the
 * point: no pools means no EC2 resources and no plan diff.
 */
export interface ComputeConfig {
	pools?: ComputePool[];
}

export type GitHubRunnerComputeType =
	| "BUILD_GENERAL1_SMALL"
	| "BUILD_GENERAL1_MEDIUM"
	| "BUILD_GENERAL1_LARGE"
	| "BUILD_GENERAL1_XLARGE"
	| "BUILD_GENERAL1_2XLARGE";

/**
 * An environment variable CodeBuild resolves when the build starts. Exactly one
 * of `ssm` (a Parameter Store name) and `secrets_manager`
 * (`name-or-arn[:json-key]`) is set.
 */
export interface GitHubRunnerSecret {
	name: string;
	ssm?: string;
	secrets_manager?: string;
}

/**
 * One CodeBuild project acting as a GitHub Actions runner. Exactly one of
 * `repository` (owner/repo) and `organization` is set. Mirrors `GitHubRunner`
 * in `app/model.go`.
 */
export interface GitHubRunner {
	/** `[a-z0-9-]`, at most 40 characters, unique. Part of the project name. */
	name: string;
	repository?: string;
	organization?: string;
	/** Defaults to BUILD_GENERAL1_SMALL. */
	compute_type?: GitHubRunnerComputeType;
	/** Defaults to aws/codebuild/amazonlinux-x86_64-standard:5.0. */
	image?: string;
	/** Privileged mode, needed to run Docker. Defaults to false. */
	docker?: boolean;
	/** 5..2160, defaults to 60. */
	timeout_minutes?: number;
	env_variables?: Array<{ name: string; value: string }>;
	secrets?: GitHubRunnerSecret[];
}

/**
 * `github_runners`: CodeBuild-hosted GitHub Actions runners. Absent, or
 * `enabled: false`, renders nothing. See ai_docs/GITHUB_RUNNERS.md.
 */
export interface GitHubRunnersConfig {
	enabled: boolean;
	/** Name of the Secrets Manager secret holding the GitHub token. */
	token_secret?: string;
	/** GitHub user or organization of every runner; derived when unset. */
	owner?: string;
	/** Run in the private subnets. Needs egress_strategy nat_gateway(_ha). */
	vpc_access?: boolean;
	runners?: GitHubRunner[];
}

/** `workload.backend_health_check`. The command runs inside the container. */
export interface BackendHealthCheck {
	command: string | string[];
	interval?: number;
	timeout?: number;
	retries?: number;
	start_period?: number;
}

/** `workload.backend_circuit_breaker`. */
export interface BackendCircuitBreaker {
	enable?: boolean;
	rollback?: boolean;
}

/** Postgres major versions a reused Neon project may run. */
export type NeonReusePgVersion = 14 | 15 | 16 | 17;

/** Postgres major versions meroku creates a Neon project with. */
export type NeonCreatePgVersion = 15 | 16 | 17;

/** A database on the Neon project's default branch. */
export interface YamlNeonDatabase {
	name: string;
	/** `true`: meroku creates it. `false`: it exists and is read as data. */
	create: boolean;
}

/** Create mode: the project meroku creates. */
export interface YamlNeonProject {
	name: string;
	org_id: string;
	region_id: string;
	/** Absent means 17. */
	pg_version?: NeonCreatePgVersion;
}

/**
 * The env's top-level `neon` block (schema v32): a Neon project and the
 * databases on its default branch.
 */
export interface YamlNeonConfig {
	/** `create`: meroku creates the project. `reuse`: an existing one, read as data. */
	mode: "create" | "reuse";
	/** Reuse mode only. */
	project_id?: string;
	/** Reuse mode only: the project's Postgres major version. */
	pg_version?: NeonReusePgVersion;
	/** Create mode only. */
	project?: YamlNeonProject;
	/** Owns every database, table, sequence and schema. Absent means `neondb_owner`. */
	owner_role?: string;
	databases?: YamlNeonDatabase[];
}

/**
 * A service's Neon database access: `workload.backend_neon` or
 * `services[].neon`. The service gets its own role and a `DATABASE_URL`.
 */
export interface YamlNeonAccess {
	/** Names an entry of `neon.databases`. */
	database: string;
	/** Schemas the role gets rights on, also its search_path. Absent means `["public"]`. */
	schemas?: string[];
	access: "readonly" | "readwrite";
	/** Absent means 1. Raising it rotates the role's password. */
	password_version?: number;
}

/**
 * Complete YAML configuration interface based on YAML_SPECIFICATION.md
 */
/** One condition of an IAM statement: a test applied to a condition key. */
export interface IAMCondition {
	test: string;
	variable: string;
	values: string[];
}

/**
 * One statement of a `policy` block on the backend (`workload.policy`), a
 * service, a scheduled task or an event task. Absent `effect` means Allow.
 * `conditions` are edited in YAML only; editors must carry them through.
 */
export interface IAMStatement {
	effect?: "Allow" | "Deny";
	actions: string[];
	resources: string[];
	conditions?: IAMCondition[];
}

export interface YamlInfrastructureConfig {
	// Core Settings (Required)
	project: string;
	env: string;
	is_prod: boolean;
	/** Default for targets without their own auto_deploy. Absent means false. */
	auto_deploy?: boolean;
	/** True leaves out the function that rolls out new versions. */
	remove_deploy_function?: boolean;
	region: string;
	account_id?: string;
	state_bucket: string;
	state_file: string;

	// VPC Configuration
	use_default_vpc?: boolean;
	vpc_cidr?: string;
	/** Turns off meroku's range checks for vpc_cidr (keeps an already-deployed range). */
	allow_vpc_cidr_override?: boolean;

	// API Configuration
	api_domain?: string;

	// Optional ECR configuration
	ecr_strategy?: "local" | "cross_account";
	ecr_account_id?: string;
	ecr_account_region?: string;
	ecr_trusted_accounts?: Array<{
		account_id: string;
		env: string;
		region: string;
		forward_image_events?: boolean;
	}>;
	/** Receive the source registry's image-push events (cross_account only). */
	ecr_image_events?: boolean;

	// EC2 Compute Pools (Schema v26)
	compute?: ComputeConfig;

	// Workload Configuration
	workload?: {
		// Basic backend configuration
		backend_health_endpoint?: string;
		backend_external_docker_image?: string;
		// Grant the GitHub Actions role push access to the external image's
		// repository. Same account and region ECR only. Default false.
		github_push_external_image?: boolean;
		backend_container_command?: string[];
		/**
		 * Container health check for the backend. A string command is a shell
		 * command (`CMD-SHELL`); a list is passed to ECS as written. The numeric
		 * fields are seconds, except `retries`. Absent means no health check.
		 */
		backend_health_check?: BackendHealthCheck;
		/**
		 * ECS deployment circuit breaker for the backend. Absent leaves the
		 * service without one.
		 */
		backend_circuit_breaker?: BackendCircuitBreaker;
		/** The backend's Neon database access. Absent means none. */
		backend_neon?: YamlNeonAccess;
		backend_image_port?: number;
		backend_remote_access?: boolean;
		backend_cpu?: string;
		backend_memory?: string;
		backend_desired_count?: number;
		backend_autoscaling_enabled?: boolean;
		backend_autoscaling_min_capacity?: number;
		backend_autoscaling_max_capacity?: number;
		/**
		 * CI/CD auto-deploy policy for the backend (schema v22). Absent means
		 * true. A manual deploy always works regardless.
		 */
		backend_auto_deploy?: boolean;

		/**
		 * Where the backend is placed (schema v26). Absent means `"fargate"`.
		 * `backend_compute_pool` names a pool in `compute.pools` and is
		 * required when `backend_runtime` is `"ec2"`.
		 */
		backend_runtime?: ComputeRuntime;
		backend_compute_pool?: string;

		// S3 bucket configuration
		bucket_postfix?: string;
		bucket_public?: boolean;

		// Environment configuration
		backend_env_variables?: Record<string, string>;
		env_files_s3?: Array<{
			bucket: string;
			key: string;
		}>;

		// Monitoring and observability
		xray_enabled?: boolean;
		/** XRaySpans on the task role without a sidecar; turns on Transaction Search account-wide. */
		xray_spans?: boolean;

		// Notifications
		setup_fcnsns?: boolean;
		slack_webhook?: string;

		// CI/CD configuration
		enable_github_oidc?: boolean;
		github_oidc_subjects?: string[];
		// AWS holds one GitHub OIDC provider per account. Absent or true means
		// this project creates it; false means another project in the account
		// already owns it and this one federates against that. Schema v28.
		github_oidc_create_provider?: boolean;

		// Database admin tools
		install_pg_admin?: boolean;
		pg_admin_email?: string;

		// IAM policies
		policy?: IAMStatement[];

		// The backend's vault connections.
		vaults?: VaultConnection[];
		/** The backend's KMS key connections. */
		kms_keys?: KmsKeyConnection[];
		/** The backend's events: it subscribes and publishes like a service. */
		events?: WorkloadEvents;

		// EFS mounts
		efs?: Array<{
			name: string;
			mount_point: string;
		}>;

		// ALB configuration
		backend_alb_domain_name?: string;
	};

	// Domain Configuration
	domain?: {
		enabled: boolean;
		create_domain_zone?: boolean;
		domain_name?: string;
		api_domain_prefix?: string;
		add_env_domain_prefix?: boolean;
		zone_id?: string;
		root_zone_id?: string;
		root_account_id?: string;
		is_dns_root?: boolean;
		dns_root_account_id?: string;
		delegation_role_arn?: string;
		// Additional domains for CloudFront and other services
		additional_domains?: AdditionalDomain[];
	};

	// Neon Postgres (schema v32)
	neon?: YamlNeonConfig;

	// Database Configuration
	postgres?: {
		enabled: boolean;
		dbname?: string;
		username?: string;
		public_access?: boolean;
		engine_version?: string;
		aurora?: boolean;
		min_capacity?: number;
		max_capacity?: number;
		// RDS-specific configuration (when aurora is false)
		instance_class?: string; // db.t4g.micro, db.m6i.large, etc.
		allocated_storage?: number; // 20-65536 GB
		storage_type?: string; // gp3 (only option)
		multi_az?: boolean; // High availability deployment
		storage_encrypted?: boolean; // Encryption at rest
		deletion_protection?: boolean; // Prevent accidental deletion
		skip_final_snapshot?: boolean; // Snapshot on delete
		iam_database_authentication_enabled?: boolean; // Enable IAM authentication
	};

	// Authentication Configuration
	cognito?: {
		enabled: boolean;
		enable_web_client?: boolean;
		enable_dashboard_client?: boolean;
		dashboard_callback_urls?: string[];
		enable_user_pool_domain?: boolean;
		user_pool_domain_prefix?: string;
		backend_confirm_signup?: boolean;
		auto_verified_attributes?: string[];
	};

	// Email Service Configuration
	ses?: SESConfig;

	// Message Queue Configuration
	sqs?: {
		enabled: boolean;
		name?: string;
	};

	// File Storage Configuration
	efs?: Array<{
		name: string;
		path: string;
	}>;

	// Load Balancer Configuration
	alb?: {
		/** Absent means false. */
		enabled?: boolean;
		/** True leaves out the API Gateway, with the ALB on or off. */
		remove_api_gateway?: boolean;
	};

	/** SNS topics beside meroku's own; edited in YAML only. */
	extensions?: {
		sns_topics?: Array<{
			name: string;
			webhooks?: Array<{ path: string }>;
		}>;
	};

	// Scheduled Tasks
	scheduled_tasks?: Array<{
		name: string;
		enabled?: boolean;
		/**
		 * CI/CD auto-deploy policy (schema v22). Absent means true.
		 *
		 * Distinct from `enabled`: `enabled` decides whether the task exists in
		 * AWS at all, `auto_deploy` decides whether a new image may redeploy it
		 * without anyone asking. Outside `dev` no automatic trigger reaches a
		 * scheduled task in the first place, so `true` there enables only the
		 * manual path.
		 */
		auto_deploy?: boolean;
		schedule: string;
		docker_image?: string;
		/**
		 * A list of arguments, matching Terraform's list(string). This was a
		 * scalar string until schema v25; writing a string here produces a
		 * config the Go loader rejects until the migration rewrites it, so the
		 * UI must always emit an array.
		 */
		container_command?: string[];
		cpu?: number;
		memory?: number;
		environment_variables?: Record<string, string>;
		ecr_config?: ECRConfig;
		/** IANA timezone the schedule is evaluated in. Absent means UTC. */
		timezone?: string;
		/**
		 * Absent leaves AWS's own default of 185; 0 means never retry. The two
		 * are different, so this must never be written as a default.
		 */
		max_retry_attempts?: number;
		/** Creates a dead-letter queue for launches the scheduler gives up on. */
		dlq?: boolean;
		/** An existing queue's ARN. Superseded by dlq; generate warns. Not both. */
		dlq_arn?: string;
		/** The task role's own IAM statements. */
		policy?: IAMStatement[];
		/** The task's vault connections. */
		vaults?: VaultConnection[];
		/** The task's KMS key connections. */
		kms_keys?: KmsKeyConnection[];
		/** A task may only produce; `subscribes` is refused at generate. */
		events?: WorkloadEvents;
	}>;

	// Event-driven Tasks
	event_processor_tasks?: Array<EventProcessorTask>;

	// GraphQL API Configuration
	pubsub_appsync?: {
		enabled: boolean;
		schema?: boolean;
		/**
		 * Package a project-supplied authorizer from custom/appsync/auth_lambda
		 * instead of the one bundled with the module. Only has an effect when
		 * auth_mode is "lambda".
		 */
		auth_lambda?: boolean;
		resolvers?: boolean;

		/**
		 * How AppSync authenticates callers (schema v23). Absent means "lambda",
		 * which is what the module hardcoded before this field existed.
		 *
		 * - "cognito": AWS validates the token against this environment's Cognito
		 *   user pool. Requires cognito.enabled. No Lambda runs.
		 * - "oidc": AWS validates the token against oidc_issuer's discovery
		 *   document and JWKS. No Lambda runs.
		 * - "lambda": the bundled authorizer verifies RS256 JWTs against
		 *   jwks_uri. The only mode that can check claims beyond iss/aud, and it
		 *   puts a Lambda invocation on the request path.
		 */
		auth_mode?: "cognito" | "oidc" | "lambda";

		/**
		 * Attach an API_KEY provider alongside auth_mode (schema v23).
		 *
		 * Defaults to false. An API key BYPASSES auth_mode entirely: whoever
		 * holds it reaches every field the schema marks @aws_api_key without
		 * presenting a token. Existing environments were migrated to true to
		 * preserve a key they already had.
		 */
		api_key_enabled?: boolean;

		/**
		 * Attach an AWS_IAM provider alongside auth_mode. SigV4 callers are
		 * authorized by IAM policy on the field; the field needs @aws_iam in a
		 * custom schema. Absent means false.
		 */
		iam_auth_enabled?: boolean;

		/**
		 * cognito mode: which app clients of the pool are accepted, as a
		 * pipe-separated list ("1F4G9H|1J6L4B").
		 *
		 * Unset accepts EVERY app client in the pool, and meroku's cognito module
		 * creates web, mobile and dashboard clients on one pool. User pool mode
		 * has no separate audience field, so this is it. Matched against `aud` in
		 * an ID token and `client_id` in an access token.
		 */
		cognito_app_id_client_regex?: string;

		/**
		 * oidc mode: issuer URL of the identity provider. Required in that mode.
		 *
		 * Note that on an API whose only authorization type is OPENID_CONNECT,
		 * AppSync skips comparing the token's `iss` against this value; the
		 * signature is still verified against this issuer's JWKS. Use auth_mode
		 * "lambda" with jwt_issuer if `iss` must be asserted. A second
		 * authorization type (api_key_enabled or iam_auth_enabled) makes AppSync
		 * compare `iss` too, so enabling IAM turns that comparison on only when
		 * no API key is already attached.
		 */
		oidc_issuer?: string;
		/**
		 * oidc mode: the client identifier registered with the provider. This is
		 * AppSync's audience check — matched against `aud`, falling back to
		 * `azp`. Pipe-separated for several clients ("1F4G9H|1J6L4B").
		 */
		oidc_client_id?: string;

		/**
		 * JWKS endpoint whose keys sign the JWTs this API accepts (schema v21).
		 * Required in "lambda" mode — the Terraform module has no default,
		 * because an unset value used to mean "trust a hardcoded third party".
		 * Must be an https:// URL.
		 */
		jwks_uri?: string;
		/** lambda mode: expected `iss` claim. Comma-separated list allowed. */
		jwt_issuer?: string;
		/** lambda mode: expected `aud` claim. Comma-separated list allowed. */
		jwt_audience?: string;
		/**
		 * lambda mode: claims a verified token must carry, checked after
		 * signature, issuer and audience (schema v23).
		 *
		 * Claim name to accepted values; an empty list means "must be present".
		 * Rejected at generate time in any other mode, because neither native
		 * mode can enforce it. For policy claims (role, scope, tenant_id), not
		 * for identity — `sub` belongs in resolver logic, not here.
		 */
		required_claims?: Record<string, string[]>;
	};

	// Additional Services
	services?: Array<{
		name: string;
		enabled?: boolean;
		/**
		 * CI/CD auto-deploy policy (schema v22). Absent means true.
		 *
		 * Distinct from `enabled`: `enabled` decides whether the service exists
		 * in AWS at all, `auto_deploy` decides whether an ECR push, an SSM
		 * change or an S3 env-file write may redeploy it without anyone asking.
		 * A manual deploy always works.
		 */
		auto_deploy?: boolean;
		docker_image?: string;
		container_command?: string[];
		container_port?: number;
		host_port?: number;
		cpu?: number;
		memory?: number;
		desired_count?: number;
		remote_access?: boolean;
		xray_enabled?: boolean;
		/** XRaySpans on the task role without a sidecar; turns on Transaction Search account-wide. */
		xray_spans?: boolean;
		essential?: boolean;
		public_access?: boolean;
		health_check_path?: string;
		env_vars?: Record<string, string>;
		environment_variables?: Record<string, string>;
		env_variables?: Array<{
			name: string;
			value: string;
		}>;
		env_files_s3?: Array<{
			bucket: string;
			key: string;
		}>;
		ecr_config?: ECRConfig;
		/**
		 * Where this service is placed (schema v26). Absent means `"fargate"`.
		 * `compute_pool` names a pool in `compute.pools` and is required when
		 * `runtime` is `"ec2"`.
		 */
		runtime?: ComputeRuntime;
		compute_pool?: string;
		/** Who may connect to the container port (schema v30). Absent means "public". */
		network_access?: ServiceNetworkAccess;
		/**
		 * Container health check: a shell command string, or the raw ECS list
		 * form such as ["CMD", "/app/healthcheck"] for images with no shell.
		 */
		health_check_command?: string | string[];
		/** This service's Neon database access. Absent means none. */
		neon?: YamlNeonAccess;
		/** The service task role's own IAM statements. */
		policy?: IAMStatement[];
		/** The service's vault connections. */
		vaults?: VaultConnection[];
		/** The service's KMS key connections. */
		kms_keys?: KmsKeyConnection[];
		/** What the service subscribes to and may publish. */
		events?: WorkloadEvents;
	}>;

	// S3 Buckets
	buckets?: Array<{
		name: string;
		public?: boolean;
		versioning?: boolean;
		cors_rules?: Array<{
			allowed_headers?: string[];
			allowed_methods?: string[];
			allowed_origins?: string[];
			expose_headers?: string[];
			max_age_seconds?: number;
		}>;
	}>;

	// AWS Amplify Apps
	amplify_apps?: Array<{
		name: string;
		github_repository: string;
		branches: Array<{
			name: string;
			stage?: "PRODUCTION" | "DEVELOPMENT" | "BETA" | "EXPERIMENTAL";
			enable_auto_build?: boolean;
			enable_pull_request_preview?: boolean;
			environment_variables?: Record<string, string>;
			custom_subdomains?: string[];
		}>;
		subdomain_prefix?: string;
		custom_domain?: string;
		environment_variables?: Record<string, string>;
		spa_mode?: boolean; // Enable SPA routing (200 rewrite instead of 404-200)
		custom_rules?: AmplifyRewriteRule[];
	}>;

	// CloudFront CDN Configuration (Schema v14 -> v15: changed to array)
	cloudfront_distributions?: CloudFrontConfig[];

	// GitHub Actions runners on CodeBuild
	github_runners?: GitHubRunnersConfig;

	// Shared folders of the private data bucket. The bucket always exists.
	data_bucket?: DataBucketConfig;

	// Shared SSM vaults, /<env>/<project>/vault/<name>/.
	vaults?: VaultDefinition[];
	// KMS signing and HMAC keys, alias/<project>-<env>-<name>.
	kms_keys?: KmsKeyDefinition[];
	// The project bus <project>-<env>. Absent or off keeps everything on the default bus.
	event_bus?: EventBusConfig;
	// Serverless Valkey, reachable by the workloads in `access`.
	valkey?: ValkeyConfig;
	// X-Ray Transaction Search for the account and region: on when a workload has
	// xray_enabled or xray_spans, or transaction_search is true.
	xray?: XRayConfig;
}

/** The top-level `xray` block. `indexing_percentage` absent means 1. */
export interface XRayConfig {
	/**
	 * Absent derives it from the workloads. true turns Transaction Search on;
	 * false leaves it to another owner (refused while a workload has xray_enabled).
	 */
	transaction_search?: boolean;
	/** Percentage of spans indexed as trace summaries, 0 to 100. 1 is indexed free. */
	indexing_percentage?: number;
}

/** One shared SSM vault, `/<env>/<project>/vault/<name>/`. */
export interface VaultDefinition {
	name: string;
	/**
	 * The vault's secret names; each is a parameter directly under the path.
	 * Values live only in AWS. Required by generate; `[]` is a vault with
	 * nothing yet, and an absent key is the older shape the Vaults tab imports.
	 */
	secrets?: string[];
}

/** `read` (the default when absent) or `read_write`. */
export type VaultAccess = "read" | "read_write";

/**
 * A workload's connection to a vault. Every secret the vault lists becomes a
 * secret of the workload, named after it, upper-cased, behind `prefix` and an
 * underscore.
 */
export interface VaultConnection {
	name: string;
	access?: VaultAccess;
	prefix?: string;
}

/**
 * The key types meroku offers (`customer_master_key_spec`): the asymmetric
 * signing types, then the HMAC types. An HMAC_* key is a GENERATE_VERIFY_MAC
 * key and has no public key.
 */
export type KmsKeySpec =
	| "ECC_NIST_P256"
	| "ECC_NIST_P384"
	| "ECC_NIST_P521"
	| "ECC_SECG_P256K1"
	| "RSA_2048"
	| "RSA_3072"
	| "RSA_4096"
	| "HMAC_224"
	| "HMAC_256"
	| "HMAC_384"
	| "HMAC_512";

/** One KMS signing or HMAC key, `alias/<project>-<env>-<name>`. */
export interface KmsKeyDefinition {
	name: string;
	/** Absent means ECC_NIST_P256. AWS cannot change it on an existing key. */
	key_spec?: KmsKeySpec;
	/**
	 * A retired key stays in AWS and keeps working, but no workload may connect
	 * to it. Removing the entry afterwards schedules its deletion.
	 */
	retired?: boolean;
}

/** `sign`, `verify` or `both`. On an HMAC key, sign creates a MAC and verify checks one. */
export type KmsKeyAccess = "sign" | "verify" | "both";

/**
 * A workload's connection to a KMS key. The workload gets the key's ARN as
 * KMS_<NAME>_KEY_ARN and, for a signing key, its public key as
 * KMS_<NAME>_PUBLIC_KEY.
 */
export interface KmsKeyConnection {
	name: string;
	access: KmsKeyAccess;
}

/** The bus an events entry or event-task rule is on. Absent follows `event_bus.enabled`. */
export type EventBusChoice = "project" | "default";

/** The kind of project bus. Absent is `classic`. */
export type EventBusType = "classic" | "enhanced";

/**
 * What a principal an enhanced bus is shared with may do: `publish` sends
 * events, `subscribe` creates its own subscribers (and so reads every event
 * on the bus), `full` does both.
 */
export type EventBusShareAccess = "publish" | "subscribe" | "full";

/**
 * One `event_bus.share` entry. Exactly one of `organization`, `ou`, `account`
 * and `env` is set; `env` names a sibling environment of the same project,
 * whose `account_id` meroku uses.
 */
export interface EventBusShare {
	organization?: boolean;
	ou?: string;
	account?: string;
	env?: string;
	access: EventBusShareAccess;
}

export interface EventBusConfig {
	enabled?: boolean;
	/** `enhanced` needs `enabled: true` and a region that offers it. */
	type?: EventBusType;
	/** Enhanced only. Other accounts the bus is shared with through AWS RAM. */
	share?: EventBusShare[];
}

/**
 * One field condition on an `events.subscribes` entry. `field` is a dotted path
 * starting with `detail.` (e.g. `detail.status`), and `values` has 1 to 10
 * non-empty strings matched with OR.
 */
export interface EventSubscriptionFilter {
	field: string;
	values: string[];
}

/**
 * One `events.subscribes` entry. Exactly one of `detail_type` and
 * `detail_type_prefix` is set. `detail_type` may contain `*` as a wildcard.
 * `name`, when set, is the entry's key; without it the key is derived from the
 * detail-type.
 */
export interface EventSubscription {
	name?: string;
	detail_type?: string;
	detail_type_prefix?: string;
	source?: string;
	filters?: EventSubscriptionFilter[];
	bus?: EventBusChoice;
	/**
	 * Deliver in order, per event group, through the consumer's ordered (FIFO)
	 * queue. The enhanced project bus only.
	 */
	ordered?: boolean;
}

/** A consumer's queue settings. */
export interface EventQueueSettings {
	visibility_timeout?: number;
	max_receive_count?: number;
	/**
	 * Keeps a deployed ordered queue after its last ordered subscription is
	 * gone, so the events still in it can be read. Removing it deletes the queue.
	 */
	fifo_retired?: boolean;
}

/**
 * One `events.produces` entry: a detail-type list or `any: true`.
 * `own_source_only` defaults to true.
 */
export interface EventProduce {
	detail_types?: string[];
	any?: boolean;
	own_source_only?: boolean;
	bus?: EventBusChoice;
}

/** A workload's `events` block. See ai_docs/EVENTS.md. */
export interface WorkloadEvents {
	subscribes?: EventSubscription[];
	queue?: EventQueueSettings;
	produces?: EventProduce[];
}

/** Major versions serverless Valkey offers. */
export type ValkeyEngineVersion = "7" | "8" | "9";

/**
 * The optional serverless Valkey cache. `max_storage_gb` caps the stored data;
 * `access` lists the workloads (`backend` or a service or task name) that may
 * connect and get VALKEY_HOST, VALKEY_PORT and VALKEY_URL.
 */
export interface ValkeyConfig {
	enabled: boolean;
	engine_version?: ValkeyEngineVersion;
	max_storage_gb?: number;
	access?: string[];
}

/**
 * One shared folder of the data bucket, `shared/<name>/`, and the workloads
 * (`backend` or a service or task name) that may use it.
 */
export interface DataBucketSharedFolder {
	name: string;
	read_write?: string[];
	read?: string[];
}

export interface DataBucketConfig {
	shared?: DataBucketSharedFolder[];
}

/**
 * CloudFront CDN Configuration
 * Supports multiple origins (S3, Amplify, ALB, custom) with path-based routing
 */
export interface CloudFrontConfig {
	name: string; // Unique identifier for this distribution
	enabled: boolean;
	origins?: CloudFrontOrigin[];
	domain_aliases?: string[]; // e.g., ["*.app.example.com", "app.example.com"]
	additional_zones?: CloudFrontAdditionalZone[]; // Route 53 zones for non-main domain aliases
	cache_behaviors?: CloudFrontCacheBehavior[];
	price_class?: "PriceClass_100" | "PriceClass_200" | "PriceClass_All";
	default_root_object?: string; // e.g., "index.html"
	spa_mode?: boolean; // Enable SPA error handling (404 -> index.html)
	logging?: CloudFrontLogging;
}

/**
 * CloudFront Origin Configuration
 */
export interface CloudFrontOrigin {
	name: string;
	type: "s3" | "amplify" | "alb" | "custom";
	domain_name?: string; // For custom/alb origins, auto-resolved for amplify/s3
	origin_path?: string;
	protocol_policy?: "https-only" | "http-only" | "match-viewer";
	custom_headers?: Record<string, string>;
	// For S3 origins
	bucket_name?: string;
	create_bucket?: boolean; // Create a new S3 bucket for this origin
	use_oac?: boolean; // Use Origin Access Control
	// For Amplify origins
	amplify_app_name?: string;
}

/**
 * CloudFront Cache Behavior (path-based routing)
 */
export interface CloudFrontCacheBehavior {
	path_pattern: string; // e.g., "/api/*"
	origin_name: string; // Reference to origin name
	allowed_methods?: string[];
	cached_methods?: string[];
	forward_query_string?: boolean;
	forward_headers?: string[];
	forward_cookies?: "none" | "whitelist" | "all";
	viewer_protocol_policy?: "redirect-to-https" | "https-only" | "allow-all";
	min_ttl?: number;
	default_ttl?: number;
	max_ttl?: number;
	compress?: boolean;
}

/**
 * CloudFront Logging Configuration
 */
export interface CloudFrontLogging {
	enabled: boolean;
	bucket_name?: string;
	prefix?: string;
	include_cookies?: boolean;
}

/**
 * Additional Domain Configuration
 * For managing additional domains in Route53 (centralized domain management)
 * These domains can be used by CloudFront, services, etc.
 */
export interface AdditionalDomain {
	domain: string; // The domain name (e.g., "otherdomain.com")
	create_zone?: boolean; // Whether to create a new Route 53 zone
	zone_id?: string; // Existing zone ID (if not creating)
	create_certificate?: boolean; // Create ACM certificate (default: true)
}

/**
 * CloudFront Additional Zone Configuration
 * @deprecated Use domain.additional_domains instead for centralized domain management
 * For domain aliases that are not subdomains of the main domain
 */
export interface CloudFrontAdditionalZone {
	domain: string; // The domain name (e.g., "otherdomain.com")
	zone_id?: string; // Existing zone ID (if not creating)
	create_zone?: boolean; // Whether to create a new Route 53 zone
}

/**
 * EventBridge Rule (Schema v13)
 * Defines a single EventBridge rule pattern for event-driven tasks
 */
export interface EventBridgeRule {
	name: string;
	sources: string[];
	detail_types: string[];
	/** The bus the rule is on. Absent follows `event_bus.enabled`. */
	bus?: EventBusChoice;
}

/**
 * Event Processor Task Configuration
 * Supports both legacy single-rule format and new multi-rule format (Schema v13)
 */
export interface EventProcessorTask {
	name: string;
	enabled?: boolean;
	// New multi-rule support (Schema v13) - preferred format
	rules?: EventBridgeRule[];
	// Legacy single-rule fields (Schema <= 12) - kept for backward compatibility
	rule_name?: string;
	detail_types?: string[];
	sources?: string[];
	// Container configuration
	docker_image?: string;
	container_command?: string[];
	cpu?: number;
	memory?: number;
	environment_variables?: Record<string, string>;
	ecr_config?: ECRConfig;
	/** The task role's own IAM statements. */
	policy?: IAMStatement[];
	/** The task's vault connections. */
	vaults?: VaultConnection[];
	/** The task's KMS key connections. */
	kms_keys?: KmsKeyConnection[];
	/** A task may only produce; `subscribes` is refused at generate. */
	events?: WorkloadEvents;
}

/**
 * SES Email Domain Configuration (Schema v18)
 * Defines a single email domain with optional per-domain settings
 * Note: test_emails are at global SES level (account-wide in AWS)
 */
export interface SESDomain {
	domain: string; // Required: The email domain (e.g., "example.com")
	zone_id?: string; // Optional: Route53 zone ID for automatic DNS record creation
	// Per-domain overrides (optional, defaults to global settings)
	enable_mail_from?: boolean; // Enable custom MAIL FROM domain
	mail_from_subdomain?: string; // Subdomain for MAIL FROM (e.g., "bounce")
	dmarc_policy?: "none" | "quarantine" | "reject"; // DMARC policy
	dmarc_rua_email?: string; // Email for DMARC reports
	// The domain's one sender (SPF) record. Empty means
	// "v=spf1 include:amazonses.com ~all".
	spf_record?: string;
	spf_ttl?: number; // TTL of the TXT record set at the domain itself
	apex_txt_values?: string[]; // Other TXT values at the domain itself
	txt_records?: SESTXTRecord[]; // TXT records at names under the domain
}

/**
 * A TXT record at a name under an SES domain, for example
 * google._domainkey. name is relative to the domain.
 */
export interface SESTXTRecord {
	name: string;
	values: string[];
	ttl?: number;
}

/**
 * SES Configuration (Schema v18)
 * Supports both legacy single domain and new multi-domain format
 */
export interface SESConfig {
	enabled: boolean;
	// New multi-domain support (Schema v17+) - preferred format
	domains?: SESDomain[];
	// Test emails - account-wide for SES sandbox mode (Schema v18)
	test_emails?: string[];
	// Settings for every domain unless a domain overrides them. These are the
	// keys the generated Terraform reads (app/model.go Ses).
	enable_mail_from?: boolean;
	mail_from_subdomain?: string;
	dmarc_policy?: "none" | "quarantine" | "reject";
	dmarc_rua_email?: string;
	// Keys earlier versions of this app wrote. Nothing reads them; they are
	// shown as the current value until the setting is saved under its real
	// key, and removed on that save.
	global_enable_mail_from?: boolean;
	global_mail_from_subdomain?: string;
	global_dmarc_policy?: "none" | "quarantine" | "reject";
	global_dmarc_rua_email?: string;
	// Legacy single domain configuration (backward compatibility)
	domain_name?: string;
}
