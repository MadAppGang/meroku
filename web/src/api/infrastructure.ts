import type { PricingResponse } from "../hooks/use-pricing";
import type { SESDNSIssue } from "../lib/sesDnsValidation";
import type { ConfigWarningReport } from "../types/configWarnings";
import type {
	NeonLookupOptions,
	NeonLookupResponse,
	NeonSchemasOptions,
	NeonSchemasResponse,
} from "../types/neon";
import { fetchWithTokenRetry } from "../utils/fetchWithRetry";
import type { DeployedEvents, ShareTargetInfo } from "../utils/workloadEvents";

export interface Environment {
	name: string;
	path: string;
	isActive?: boolean;
	profile?: string;
	accountId?: string;
}

export interface ConfigResponse {
	content: string;
	/** Identifies `content`, for a save that must not overwrite another change. */
	digest: string;
}

export interface ErrorResponse {
	error: string;
	/** Names an error the client tells apart from others. */
	code?: string;
}

/** A save refused because the file changed after the text was read. */
export class ConfigChangedError extends Error {
	constructor(message: string) {
		super(message);
		this.name = "ConfigChangedError";
	}
}

export interface ConfigSaveOptions {
	/** The digest the edited text was read with. Without it the last write wins. */
	digest?: string;
	/** "raw" stores the text as it is. Without it only changed values are written. */
	mode?: "raw";
}

/** A comment of the YAML that went with what a save removed. */
export interface LostComment {
	path: string;
	line?: number;
	/** The comment. What may be a secret in it is masked. */
	text: string;
}

export interface ConfigSaveResult {
	/** The digest of the file after the save. */
	digest: string;
	/** The copy of the file as it was before, when the save made one. */
	backup?: string;
	lost_comments?: LostComment[];
}

export interface AccountInfo {
	profile: string;
	accountId: string;
	region: string;
}

export interface ECSClusterInfo {
	clusterName: string;
	clusterArn: string;
	status: string;
	registeredTasks: number;
	runningTasks: number;
	activeServices: number;
	capacityProviders: string[];
	containerInsights: string;
}

export interface ECSNetworkInfo {
	vpc: VPCInfo;
	availabilityZones: string[];
	subnets: SubnetInfo[];
	serviceDiscovery: ServiceDiscovery;
}

export interface VPCInfo {
	vpcId: string;
	cidrBlock: string;
	state: string;
}

export interface SubnetInfo {
	subnetId: string;
	availabilityZone: string;
	cidrBlock: string;
	availableIpCount: number;
	type: string;
}

export interface ServiceDiscovery {
	namespaceId: string;
	namespaceName: string;
	serviceCount: number;
}

/**
 * GET /api/vpc-cidr — see ai-docs/sessions/dev-feature-vpc-cidr-alloc-20261102-a7c3/api-contract.md.
 * The Go validator is the single source of truth; the UI never re-implements the rules.
 * `message` is technical (CLI/logs); `hint` is the plain-language text the UI shows.
 */
export type VPCCIDRIssueCode =
	| "invalid_format"
	| "not_network_address"
	| "reserved_range"
	| "not_private"
	| "size";

export interface VPCCIDRIssue {
	code: VPCCIDRIssueCode;
	message: string;
	hint: string;
	/** Corrected value when one exists, e.g. "10.5.0.0/16" for "10.5.1.0/16". */
	fix?: string;
}

export interface VPCCIDRWarning {
	message: string;
	hint: string;
	/** `env "staging"` or "another network in this AWS account". */
	source: string;
}

export type VPCCIDRDeployed = "no" | "yes" | "unknown" | "unchecked";

export interface VPCCIDRCandidateResult {
	value: string;
	valid: boolean;
	/** No "/" yet or fewer than 4 numbers: the user is still typing. */
	incomplete: boolean;
	error?: VPCCIDRIssue;
	warnings: VPCCIDRWarning[];
}

export interface VPCCIDRReport {
	env: string;
	useDefaultVpc: boolean;
	/** `allow_vpc_cidr_override: true` in the env YAML. */
	override: boolean;
	configured: string;
	effective: string;
	error?: VPCCIDRIssue;
	warnings: VPCCIDRWarning[];
	suggestions: string[];
	awsChecked: boolean;
	awsNote?: string;
	deployed: VPCCIDRDeployed;
	deployedReason: string;
	candidate?: VPCCIDRCandidateResult;
}

/**
 * GET /api/ses-dns — what one SES domain's DNS records look like: the kind
 * of zone it lives in, what the domain itself publishes now, and the sender
 * (SPF) record meroku suggests. Body built by app/ses_dns_service.go.
 */
export type SESZoneOrigin = "created" | "existing" | "";

export interface SESLiveApex {
	apex_ttl: number | null;
	/** Sender records published now, joined into one string each. */
	spf: string[];
	/** Every other TXT value at the domain itself. */
	apex_other: string[];
	/** Set when AWS could not be read; the other fields are then empty. */
	read_error?: string;
}

export interface SESDNSReport {
	domain: string;
	/** "created": meroku made the zone. "existing": it did not. "": no zone. */
	zone_origin: SESZoneOrigin;
	zone_id: string;
	live: SESLiveApex | null;
	suggested_spf: string;
	issues: SESDNSIssue[];
}

export interface SESDNSReportOptions {
	/** A sender record the user is typing, checked in place of the YAML's. */
	candidate?: string;
	/** false skips the AWS read. */
	live?: boolean;
	signal?: AbortSignal;
}

export interface VPCCIDRReportOptions {
	/** Also check VPCs in the env's AWS account (ignored server-side when `candidate` is set). */
	aws?: boolean;
	/** Number of suggestions, 1..10 (server default 5). */
	count?: number;
	/** A value the user is typing; validated and checked against sibling envs only. */
	candidate?: string;
	signal?: AbortSignal;
}

export interface ECSServicesInfo {
	services: ServiceInfo[];
	scheduledTasks: TaskInfo[];
	eventTasks: TaskInfo[];
	totalTasks: number;
}

export interface DatabaseConfig {
	type: "rds" | "aurora";
	minCapacity?: number;
	maxCapacity?: number;
}

export interface ServiceInfo {
	serviceName: string;
	status: string;
	desiredCount: number;
	runningCount: number;
	pendingCount: number;
	launchType: string;
	taskDefinition: string;
}

export interface TaskInfo {
	taskName: string;
	taskType: string;
	schedule?: string;
	eventPattern?: string;
	enabled: boolean;
}

// ECR Cross-Account interfaces
export interface ECRTrustedAccount {
	account_id: string;
	env: string;
	region: string;
}

export interface ECRSource {
	name: string;
	account_id: string;
	region: string;
	ecr_strategy: string;
	trusted_accounts: ECRTrustedAccount[];
}

export interface ECRSourcesResponse {
	sources: ECRSource[];
}

export interface ConfigureCrossAccountECRRequest {
	source_env: string;
	target_env: string;
}

export interface ConfigureCrossAccountECRResponse {
	success: boolean;
	modified_files: string[];
	source_env: {
		name: string;
		account_id: string;
		region: string;
	};
	target_env: {
		name: string;
		account_id: string;
		region: string;
	};
	next_steps: string[];
}

// Autoscaling interfaces
export interface ServiceAutoscalingInfo {
	serviceName: string;
	enabled: boolean;
	currentDesiredCount: number;
	minCapacity: number;
	maxCapacity: number;
	targetCPU: number;
	targetMemory: number;
	cpu: number;
	memory: number;
	currentCPUUtilization?: number;
	currentMemoryUtilization?: number;
	lastScalingActivity?: {
		time: string;
		description: string;
		cause: string;
	};
}

export interface ServiceScalingHistory {
	serviceName: string;
	events: Array<{
		timestamp: string;
		activityType: string;
		fromCapacity: number;
		toCapacity: number;
		reason: string;
		statusCode: string;
	}>;
}

export interface ServiceMetrics {
	serviceName: string;
	metrics: {
		cpu: Array<{ timestamp: string; value: number }>;
		memory: Array<{ timestamp: string; value: number }>;
		taskCount: Array<{ timestamp: string; value: number }>;
		requestCount?: Array<{ timestamp: string; value: number }>;
	};
}

// ECS Task interfaces
export interface ECSTaskInfo {
	taskArn: string;
	taskDefinitionArn: string;
	serviceName: string;
	launchType: string;
	lastStatus: string;
	desiredStatus: string;
	healthStatus?: string;
	createdAt: string;
	startedAt?: string;
	stoppedAt?: string;
	cpu: string;
	memory: string;
	availabilityZone: string;
	connectivityAt?: string;
	pullStartedAt?: string;
	pullStoppedAt?: string;
}

export interface ServiceTasksResponse {
	serviceName: string;
	tasks: ECSTaskInfo[];
}

// SSH interfaces
export interface SSHCapability {
	enabled: boolean;
	reason?: string;
}

export interface SSHMessage {
	type: "input" | "output" | "error" | "connected" | "disconnected";
	data: string;
}

// Logs interfaces
export interface LogEntry {
	timestamp: string;
	message: string;
	level: "info" | "warning" | "error" | "debug";
	stream: string;
}

export interface LogsResponse {
	serviceName: string;
	logs: LogEntry[];
	nextToken?: string;
}

export interface ECSTask {
	taskArn: string;
	taskDefinitionArn: string;
	clusterArn: string;
	containerInstanceArn?: string;
	lastStatus: string;
	desiredStatus: string;
	healthStatus?: string;
	createdAt: string;
	startedAt?: string;
}

export interface ECSTasksResponse {
	tasks: ECSTask[];
}

// SSM Parameter interfaces
export interface SSMParameter {
	name: string;
	value: string;
	type: "String" | "StringList" | "SecureString";
	version: number;
	description?: string;
	lastModifiedDate?: string;
	arn?: string;
}

export interface SSMParameterMetadata {
	name: string;
	type: "String" | "StringList" | "SecureString";
	lastModifiedDate: string;
	version: number;
	description?: string;
}

export interface SSMParameterCreateRequest {
	name: string;
	value: string;
	type: "String" | "StringList" | "SecureString";
	description?: string;
	overwrite?: boolean;
}

/**
 * One secret of a vault: a name the YAML declares, a parameter that exists in
 * AWS, or both. The value is never part of it: vault values are write-only.
 */
export interface VaultSecretStatus {
	name: string;
	/** The name in upper case: the env var a connection without a prefix gets. */
	envName: string;
	/** The name is in the saved YAML's `secrets` list. */
	declared: boolean;
	/** A parameter with this name exists under the vault's path. */
	set: boolean;
	type?: string;
	version?: number;
	lastModified?: string;
}

export interface VaultSecretsListing {
	vault: string;
	path: string;
	secrets: VaultSecretStatus[];
}

/** What a vault secret's PUT answers. */
export interface VaultSecretWritten {
	name: string;
	version: number;
}

/**
 * What a vault secret's DELETE answers. `warning` is there when the saved YAML
 * still lists the name.
 */
export interface VaultSecretDeleted {
	name: string;
	deleted: boolean;
	warning?: string;
}

/** A failed vault secrets request, with the HTTP status the server answered. */
export class VaultSecretsError extends Error {
	readonly status: number;
	constructor(message: string, status: number) {
		super(message);
		this.name = "VaultSecretsError";
		this.status = status;
	}
}

async function vaultSecretsResponse<T>(
	response: Response,
	fallback: string,
): Promise<T> {
	if (!response.ok) {
		let message = fallback;
		try {
			const error: ErrorResponse = await response.json();
			if (error.error) message = error.error;
		} catch {
			// The body was not JSON; keep the fallback message.
		}
		throw new VaultSecretsError(message, response.status);
	}
	return response.json();
}

// S3 interfaces
export interface S3FileContent {
	bucket: string;
	key: string;
	content: string;
	lastModified?: string;
}

export interface S3PutFileRequest {
	bucket: string;
	key: string;
	content: string;
}

export interface NodePosition {
	nodeId: string;
	x: number;
	y: number;
}

export interface EdgeHandlePosition {
	edgeId: string;
	sourceHandle?: string;
	targetHandle?: string;
}

export interface BoardPositions {
	environment: string;
	positions: NodePosition[];
	edgeHandles?: EdgeHandlePosition[];
}

export interface TestEventRequest {
	/** The environment whose profile, region and buses are used. */
	env: string;
	/** "default" or the environment's project bus, <project>-<env>. */
	eventBusName?: string;
	source: string;
	detailType: string;
	detail?: Record<string, unknown>;
	/**
	 * The event group, for ordered subscriptions. Only for the enhanced
	 * project bus; the server refuses it on any other bus.
	 */
	eventGroupId?: string;
}

/**
 * GET /api/event-bus/share-targets: one sibling environment of the same
 * project. Only `ok` entries can be shared with; `accountId` and `region` are
 * set for those only.
 */
export type EventBusShareTarget = ShareTargetInfo;
export type { DeployedEvents };

export interface TestEventResponse {
	success: boolean;
	eventId?: string;
	message: string;
}

export interface EventTaskRuleInfo {
	name: string;
	sources: string[];
	detailTypes: string[];
	eventBusName: string;
}

export interface EventTaskInfo {
	name: string;
	ruleName: string;
	sources: string[];
	detailTypes: string[];
	rules: EventTaskRuleInfo[];
	dockerImage?: string;
}

export interface SESStatusResponse {
	inSandbox: boolean;
	sendingEnabled: boolean;
	dailyQuota: number;
	maxSendRate: number;
	sentLast24Hours: number;
	verifiedDomains: string[];
	verifiedEmails: string[];
	suppressionListEnabled: boolean;
	reputationStatus: string;
	region: string;
}

export interface SESSandboxInfo {
	limitations: string[];
	howToExit: string[];
	requiredInfo: string[];
	tips: string[];
}

export interface S3BucketInfo {
	name: string;
	type: "static" | "configured";
	publicAccess: boolean;
	versioning: string;
	corsRules?: Array<{
		allowedHeaders: string[];
		allowedMethods: string[];
		allowedOrigins: string[];
		exposeHeaders: string[];
		maxAgeSeconds: number;
	}>;
	consoleUrl: string;
	region: string;
	creationDate?: string;
}

export interface FargateCPUOption {
	cpu: number;
	vcpu: string;
	memoryOptions: number[];
}

export interface FargateOptionsResponse {
	options: FargateCPUOption[];
}

// ---------------------------------------------------------------------------
// Compute pools (EC2 capacity) — the three READ-ONLY endpoints of
// architecture.md §3. Pool writes are YAML writes and go through
// /api/environment/update like every other config change (FR-43).
//
// One rule governs every one of these calls: an AWS failure never produces a
// non-200. A degraded answer arrives inside a 200 body and says so in `source`,
// `credentialsState` and `notice` (AC-2), so the UI must read those fields
// rather than assume a successful fetch means live data.
// ---------------------------------------------------------------------------

/** Envelope-level data provenance (FR-12). */
export type ComputeSource = "aws_api" | "fallback" | "partial";

export type ComputeCredentialsState = "ok" | "missing" | "expired" | "denied";

/** Per-type price provenance (FR-5). */
export type ComputePriceSource = "aws_api" | "fallback" | "unavailable";

export type ComputePosture = "performance-first" | "balanced" | "cost-first";

export const COMPUTE_POSTURES: ComputePosture[] = [
	"performance-first",
	"balanced",
	"cost-first",
];

export interface ComputeInstanceTypeInfo {
	instanceType: string;
	vcpu: number;
	memoryMiB: number;
	architectures: string[];
	currentGeneration: boolean;
	networkPerformance: string;
	baselineBandwidthMbps: number | null;
	/**
	 * The raw un-trunked ENI limit exactly as DescribeInstanceTypes reports it.
	 * NOT the task density: density is computed server-side and reported as
	 * `signals.densityBasis` on the recommendation.
	 */
	maximumNetworkInterfaces: number;
	gpuCount: number;
	gpuMemoryMiB: number | null;
	gpuName: string | null;
	burstable: boolean;
	bareMetal: boolean;
	supportedUsageClasses: string[];
	onDemandHourly: number | null;
	priceSource: ComputePriceSource;
}

export interface ComputeInstanceTypesResponse {
	region: string;
	source: ComputeSource;
	credentialsState: ComputeCredentialsState;
	filtered: boolean;
	totalAvailable: number;
	cachedAt: string | null;
	pricingDate: string | null;
	/**
	 * Non-null whenever ANY price in this payload is a fallback value, in which
	 * case the figures are indicative us-east-1 list prices and must never be
	 * rendered as the environment's own (C-18, DEV-22).
	 */
	pricingRegion: string | null;
	instanceDataDate: string | null;
	/** False under fallback: the region's availability was not verified (NFR-7). */
	availabilityVerified: boolean;
	notice: string | null;
	instanceTypes: ComputeInstanceTypeInfo[];
}

export interface ComputeSpotAZPrice {
	az: string;
	hourly: number;
	asOf: string;
}

export interface ComputeSpotQuote {
	instanceType: string;
	byAz: ComputeSpotAZPrice[];
	/** Null rather than zero when there is no spot market for this type (EC-5). */
	min: number | null;
	max: number | null;
	median: number | null;
	spotAvailable: boolean;
}

export interface ComputeSpotPricesResponse {
	region: string;
	source: ComputeSource;
	credentialsState: ComputeCredentialsState;
	asOf: string;
	notice: string | null;
	prices: ComputeSpotQuote[];
}

/**
 * The scoring dimensions, each in [0,1]. Mirrors `computeScores` in
 * `app/api_compute.go`.
 *
 * There are FOUR, not five. `waste` and `headroom` were near-inverses of one
 * axis — one measuring fill, the other slack — so every posture expressed its
 * real preference as the difference between two partly-cancelling terms, and on
 * a fleet with no CloudWatch history `headroom` was identical for every
 * candidate, which ranked nothing at all. They are replaced by one
 * `utilisation` term; `app/recommend/score.go` carries the analysis.
 */
export interface ComputeCandidateScores {
	/** Shape: how closely the instance's memory-per-vCPU matches the workload's. */
	fit: number;
	/** Fill: how close the instance's ACHIEVED occupancy lands to the posture's target. */
	utilisation: number;
	/** Money: the pool this candidate implies, per hour per task, against the cheapest survivor. */
	cost: number;
	/** Generation: newest of its family in this region's catalog scores 1. */
	modernity: number;
}

export interface ComputeCandidate {
	instanceType: string;
	vcpu: number;
	memoryMiB: number;
	architecture: string;
	scores: ComputeCandidateScores;
	total: number;
	effectiveHourly: number;
	tasksPerInstance: number;
	instancesAtFloor: number;
	/**
	 * What this candidate's pool costs per hour, per task it runs:
	 * effectiveHourly × instances ÷ tasks. It replaces `costPerTaskSlot`, which
	 * priced slots no task occupies and so rated an 8 vCPU box the better buy
	 * for a fleet that occupies 4% of it.
	 */
	costPerTask: number;
	spotMedianHourly: number | null;
	reason: string;
}

export interface ComputeMiss {
	instanceType: string;
	failedRule: string;
	needed: number;
	available: number;
	unit: string;
}

export interface ComputeShape {
	vcpu: number;
	memGiB: number;
	ratio: number;
	taskCount?: number;
}

export interface ComputeWeights {
	configured: number;
	actual: number;
}

/** C-10 — the memory-per-vCPU clamp is reported, never applied silently. */
export interface ComputeRatioSignal {
	raw: number;
	effective: number;
	catalogMin: number;
	catalogMax: number;
	clampedTo: "none" | "min" | "max";
}

export interface ComputeServiceSignal {
	name: string;
	datapoints: number;
	cpuAvg: number;
	cpuPeak: number;
	memAvg: number;
	memPeak: number;
	status: string;
	reason?: string;
}

export interface ComputeSignals {
	configured: ComputeShape;
	actual: ComputeShape | null;
	coverage: number;
	weights: ComputeWeights;
	ratio: ComputeRatioSignal;
	cloudwatch: "ok" | "partial" | "no_data" | "unavailable" | "timeout";
	networkMode: "bridge" | "awsvpc";
	trunking: "enabled" | "disabled" | "unknown" | "not_applicable";
	densityBasis: "cpu_memory_only" | "max_enis_minus_one" | "trunked_table";
	/** Candidates removed by the non-finite gate (C-4). Non-empty here is a bug. */
	dropped: ComputeMiss[];
	services: ComputeServiceSignal[];
}

/**
 * A YAML-ready pool. snake_case on purpose: the UI writes it straight into
 * `compute.pools` without translating a single key.
 */
export interface ComputeSuggestedPool {
	name: string;
	enabled: boolean;
	instance_types: string[];
	capacity_type: string;
	on_demand_base: number;
	min_size: number;
	max_size: number;
	target_capacity: number;
	network_mode: string;
	ami_family: string;
	root_volume_gb: number;
	/** EC-6: spot was asked for, spot was unavailable, the pool fell back. */
	downgraded: boolean;
}

export interface ComputeRecommendationResponse {
	region: string;
	source: ComputeSource;
	credentialsState: ComputeCredentialsState;
	posture: ComputePosture;
	classification: string;
	/**
	 * Present only when it differs from `classification`: the class read off
	 * measured utilisation, which the region carries no type able to serve, so
	 * sizing fell back to the ratio class in `classification`. Without it the
	 * fallback is silent and a fleet idling at 9 % CPU is sized memory-heavy with
	 * no hint that the utilisation was read at all.
	 */
	classificationSuppressed?: string;
	basis: "measured" | "configured" | "default";
	unsatisfiable: boolean;
	constraint: string | null;
	primary: ComputeCandidate | null;
	ranked: ComputeCandidate[];
	nearestMisses?: ComputeMiss[];
	signals: ComputeSignals;
	suggestedPool: ComputeSuggestedPool;
	pricingRegion: string | null;
	notice: string | null;
}

export interface ComputeRecommendationQuery {
	env: string;
	posture?: ComputePosture;
	pool?: string;
	services?: string[];
	window?: number;
	limit?: number;
	gpu?: boolean;
	amiFamily?: string;
	networkMode?: string;
}

/**
 * A `sub` claim both this project's subject and another role's subject accept.
 *
 * `witness` is a concrete claim string, so the overlap is demonstrated rather
 * than asserted. It is legitimately the empty string when both patterns are
 * `*`, which callers must render as "any subject" rather than as a blank gap.
 */
export interface GitHubOIDCSubjectOverlap {
	own_subject: string;
	other_subject: string;
	witness: string;
}

/** How the owning project of a conflicting role was determined. */
export type GitHubOIDCAttribution = "tags" | "untagged" | "unavailable";

export interface GitHubOIDCSubjectConflict {
	role_name: string;
	role_arn: string;
	owner_project?: string;
	owner_env?: string;
	attribution: GitHubOIDCAttribution;
	/** The role carries no `sub` condition at all: it trusts all of GitHub. */
	unrestricted: boolean;
	overlaps: GitHubOIDCSubjectOverlap[];
}

/**
 * The scan did not need to run. `checked` is false, but nothing was missed, so
 * the UI stays silent rather than claiming it could not verify.
 */
export type GitHubOIDCNotApplicableReason = "oidc_disabled" | "no_subjects";

/**
 * Something was not evaluated. `checked` is false and the UI must say so: an
 * empty `conflicts` array here is absence of evidence, not evidence of absence.
 */
export type GitHubOIDCScanIncompleteReason =
	| "no_account_id"
	| "no_credentials"
	| "wrong_account"
	| "access_denied"
	| "throttled"
	| "timeout"
	| "env_unreadable"
	| "state_unreadable"
	| "unparseable_policy"
	| "pattern_too_long"
	| "pagination_incomplete"
	| "unevaluatable_claims"
	| "pair_budget_exhausted";

export type GitHubOIDCDegradedReason =
	| GitHubOIDCNotApplicableReason
	| GitHubOIDCScanIncompleteReason;

/**
 * The reasons that mean "nothing was missed". Everything else is incomplete.
 *
 * A fallback, not the rule. The server sends `kind` on every degraded entry and
 * derives it from the reason at one place; this list is a second copy and can go
 * stale, so it is only consulted when `kind` is absent. See
 * {@link isGitHubOIDCNotApplicable}.
 */
export const GITHUB_OIDC_NOT_APPLICABLE_REASONS: ReadonlySet<string> =
	new Set<GitHubOIDCNotApplicableReason>(["oidc_disabled", "no_subjects"]);

/** Which partition a degraded entry belongs to, decided server-side. */
export type GitHubOIDCDegradedKind = "not_applicable" | "scan_incomplete";

export interface GitHubOIDCDegradedEntry {
	reason: GitHubOIDCDegradedReason;
	/**
	 * The authoritative partition, derived server-side from `reason`. Optional
	 * only because a response predating the field would omit it.
	 */
	kind?: GitHubOIDCDegradedKind;
	detail?: string;
}

/**
 * Whether a degraded entry means "the scan did not need to run", which the UI
 * renders silently rather than as a yellow "could not verify" banner.
 *
 * `kind` wins whenever it is there. The hardcoded set is a fallback for a
 * response that omits it: a not-applicable reason added to the backend later
 * would not be in this bundle's copy of the list, and the UI would paint a
 * spurious warning on every render of an environment that is simply not using
 * the feature.
 *
 * Anything unrecognised counts as scan-incomplete, which is the safe direction:
 * an empty `conflicts` array rendered as reassurance is the one outcome this
 * whole feature exists to prevent.
 */
export function isGitHubOIDCNotApplicable(
	entry: GitHubOIDCDegradedEntry,
): boolean {
	if (entry.kind !== undefined) {
		return entry.kind === "not_applicable";
	}
	return GITHUB_OIDC_NOT_APPLICABLE_REASONS.has(entry.reason);
}

/**
 * One of THIS project's own GitHub Actions roles whose deployed trust policy
 * pins no GitHub claim at all: every repository on GitHub can assume it.
 *
 * Not a conflict — a conflict relates two roles and this is a property of one —
 * and not a degradation either. The scan ran to completion and produced a
 * definite answer; the answer is simply the worst one available, so it arrives
 * with `checked: true` and an empty `degraded`. It outranks every other tier.
 */
export interface GitHubOIDCOwnUnrestrictedRole {
	role_name: string;
	role_arn?: string;
	/** The environment of ours this role belongs to, when it could be attributed. */
	env?: string;
}

/**
 * One of THIS project's own subjects that accepts an entire GitHub
 * organisation, because a wildcard falls at or before the `<repo>` segment of
 * `repo:<org>/<repo>:<ref-spec>`.
 *
 * Like `GitHubOIDCOwnUnrestrictedRole` this is a property of our own
 * configuration rather than a relation between two roles, so it arrives with
 * `checked: true` and an empty `degraded`. It is ranked one tier below that and
 * one above `conflicts`.
 */
export interface GitHubOIDCOrgWideSubject {
	subject: string;
	/**
	 * The organisation segment, and only when it is a literal. Absent when the
	 * organisation itself is wildcarded — broader still, but naming no
	 * organisation.
	 */
	org?: string;
	/**
	 * True when this is meroku's untouched default. It changes only the copy,
	 * never the verdict — but it changes it a lot: that default trusts a
	 * third-party organisation's repositories.
	 */
	shipped_default: boolean;
	/**
	 * True when only the deployed role still carries this subject: the
	 * configured list no longer does, and the next apply removes it.
	 */
	deployed_only: boolean;
}

/**
 * A role this scan deliberately refused to judge: it restricts access by claims
 * other than `sub`, which this scan does not reason about. Neither cleared nor
 * flagged — reported.
 */
export interface GitHubOIDCUnevaluatedRole {
	role_name: string;
	reason: string;
	claim_keys: string[];
}

/** What the scan compared this project's subjects from. */
export type GitHubOIDCOwnSubjectsSource =
	| "yaml"
	| "request"
	| "yaml+deployed"
	| "request+deployed";

export interface GitHubOIDCSubjectConflictsResponse {
	/**
	 * True only if the asserted account was scanned to completion and every
	 * candidate role and subject was evaluated or safely excluded. False with an
	 * empty `conflicts` array means nothing was proven, not that nothing is wrong.
	 */
	checked: boolean;
	account_id?: string;
	roles_scanned?: number;
	own_subjects: string[];
	own_subjects_source?: GitHubOIDCOwnSubjectsSource;
	/** Own roles for this project and account: a declared blind spot, not a fault. */
	excluded_roles: string[];
	excluded_note?: string;
	/**
	 * Our own roles that trust all of GitHub. Independent of `conflicts` and
	 * louder than it: this one is about our own configuration, and `checked` can
	 * be true while it is populated.
	 */
	own_unrestricted_roles: GitHubOIDCOwnUnrestrictedRole[];
	/**
	 * Our own subjects that accept a whole GitHub organisation. Ranked below
	 * `own_unrestricted_roles` and above `conflicts`, and — like both of those —
	 * a finding rather than a degradation, so `checked` can be true beside it.
	 */
	own_org_wide_subjects: GitHubOIDCOrgWideSubject[];
	conflicts: GitHubOIDCSubjectConflict[];
	unevaluated_roles: GitHubOIDCUnevaluatedRole[];
	degraded: GitHubOIDCDegradedEntry[];
}

/**
 * The wire shape, which is not the same thing as the contract. The server
 * promises `[]` for every array, but a Go zero-value slice marshals as `null`
 * and the UI calls `.length` on all of them, so every array is optional and
 * nullable here and coalesced on the way out.
 */
interface GitHubOIDCSubjectConflictsWire
	extends Omit<
		Partial<GitHubOIDCSubjectConflictsResponse>,
		| "own_subjects"
		| "excluded_roles"
		| "own_unrestricted_roles"
		| "own_org_wide_subjects"
		| "conflicts"
		| "unevaluated_roles"
		| "degraded"
	> {
	own_subjects?: string[] | null;
	excluded_roles?: string[] | null;
	own_unrestricted_roles?: GitHubOIDCOwnUnrestrictedRole[] | null;
	own_org_wide_subjects?: GitHubOIDCOrgWideSubject[] | null;
	conflicts?:
		| (Omit<GitHubOIDCSubjectConflict, "overlaps"> & {
				overlaps?: GitHubOIDCSubjectOverlap[] | null;
		  })[]
		| null;
	unevaluated_roles?:
		| (Omit<GitHubOIDCUnevaluatedRole, "claim_keys"> & {
				claim_keys?: string[] | null;
		  })[]
		| null;
	degraded?: GitHubOIDCDegradedEntry[] | null;
}

const API_BASE_URL = import.meta.env.VITE_API_URL || "";

export const infrastructureApi = {
	async getEnvironments(): Promise<Environment[]> {
		const response = await fetchWithTokenRetry(
			`${API_BASE_URL}/api/environments`,
		);
		if (!response.ok) {
			throw new Error("Failed to fetch environments");
		}
		return response.json();
	},

	async getEnvironmentConfig(name: string): Promise<string> {
		const { content } = await infrastructureApi.readEnvironmentConfig(name);
		return content;
	},

	async readEnvironmentConfig(name: string): Promise<ConfigResponse> {
		const response = await fetchWithTokenRetry(
			`${API_BASE_URL}/api/environment?name=${encodeURIComponent(name)}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch environment config");
		}
		return response.json();
	},

	/** Saves the text of an environment's YAML. A refused save throws the server's message. */
	async updateEnvironmentConfig(
		name: string,
		content: string,
		{ digest, mode }: ConfigSaveOptions = {},
	): Promise<ConfigSaveResult> {
		const response = await fetchWithTokenRetry(
			`${API_BASE_URL}/api/environment/update?name=${encodeURIComponent(name)}`,
			{
				method: "POST",
				headers: {
					"Content-Type": "application/json",
				},
				body: JSON.stringify({ content, digest, mode }),
			},
		);
		if (!response.ok) {
			// Not every refusal is JSON: a proxy or the access check answers text.
			const error: Partial<ErrorResponse> = await response
				.json()
				.catch(() => ({}));
			const message = error.error || "Failed to update environment config";
			if (response.status === 409 && error.code === "config_changed") {
				throw new ConfigChangedError(message);
			}
			throw new Error(message);
		}
		return response.json();
	},

	async getAccountInfo(): Promise<AccountInfo> {
		const response = await fetchWithTokenRetry(`${API_BASE_URL}/api/account`);
		if (!response.ok) {
			throw new Error("Failed to fetch account info");
		}
		return response.json();
	},

	async getECSClusterInfo(env: string): Promise<ECSClusterInfo> {
		const response = await fetch(
			`${API_BASE_URL}/api/ecs/cluster?env=${encodeURIComponent(env)}`,
		);
		if (!response.ok) {
			throw new Error("Failed to fetch ECS cluster info");
		}
		return response.json();
	},

	async getECSNetworkInfo(env: string): Promise<ECSNetworkInfo> {
		const response = await fetch(
			`${API_BASE_URL}/api/ecs/network?env=${encodeURIComponent(env)}`,
		);
		if (!response.ok) {
			throw new Error("Failed to fetch ECS network info");
		}
		return response.json();
	},

	/**
	 * GET /api/config-warnings — the configuration warnings `meroku generate`
	 * would print for this env's YAML on disk. Read-only and offline. A YAML
	 * that generate would refuse still answers 200, with `configError` set.
	 */
	async getConfigWarnings(
		env: string,
		signal?: AbortSignal,
	): Promise<ConfigWarningReport> {
		const params = new URLSearchParams({ env });
		const response = await fetch(
			`${API_BASE_URL}/api/config-warnings?${params}`,
			{ signal },
		);
		if (!response.ok) {
			const error: Partial<ErrorResponse> = await response
				.json()
				.catch(() => ({}));
			throw new Error(
				error.error || "Failed to check the configuration for warnings",
			);
		}
		const wire: Partial<ConfigWarningReport> = await response.json();
		return {
			env: wire.env ?? env,
			warnings: Array.isArray(wire.warnings) ? wire.warnings : [],
			...(wire.configError ? { configError: wire.configError } : {}),
		};
	},

	async getVPCCIDRReport(
		env: string,
		opts: VPCCIDRReportOptions = {},
	): Promise<VPCCIDRReport> {
		const params = new URLSearchParams({ env });
		if (opts.aws) params.set("aws", "1");
		if (opts.count !== undefined) params.set("count", String(opts.count));
		if (opts.candidate !== undefined) params.set("candidate", opts.candidate);
		const response = await fetch(`${API_BASE_URL}/api/vpc-cidr?${params}`, {
			signal: opts.signal,
		});
		if (!response.ok) {
			const error: Partial<ErrorResponse> = await response
				.json()
				.catch(() => ({}));
			throw new Error(error.error || "Failed to check the network range");
		}
		return response.json();
	},

	/**
	 * GET /api/neon/lookup — live Neon choices for the Neon panels: the
	 * login state, organizations, projects, and the default branch's databases
	 * and roles. Neon failures come back as 200 with `note`; a thrown error
	 * means the request itself was refused (unknown env, foreign origin).
	 *
	 * The server answers same-origin requests only, so this always uses a
	 * relative URL and never `VITE_API_URL`.
	 */
	async getNeonLookup(
		env: string,
		opts: NeonLookupOptions = {},
	): Promise<NeonLookupResponse> {
		const params = new URLSearchParams({ env });
		if (opts.projectId) params.set("project_id", opts.projectId);
		if (opts.orgId) params.set("org_id", opts.orgId);
		const response = await fetch(`/api/neon/lookup?${params}`, {
			credentials: "same-origin",
			signal: opts.signal,
		});
		if (!response.ok) {
			const error: Partial<ErrorResponse> = await response
				.json()
				.catch(() => ({}));
			throw new Error(error.error || "Failed to read your Neon projects");
		}
		return response.json();
	},

	/**
	 * GET /api/neon/schemas — non-system schemas of one database on the env's
	 * Neon project, sorted. When the database cannot be read, the server still
	 * answers 200 with an empty `schemas` list and a plain-language `note`; a
	 * thrown error means the request itself was refused.
	 *
	 * Like `/api/neon/lookup`, the server answers same-origin requests only,
	 * so this always uses a relative URL and never `VITE_API_URL`.
	 */
	async getNeonSchemas(
		env: string,
		database: string,
		opts: NeonSchemasOptions = {},
	): Promise<NeonSchemasResponse> {
		const params = new URLSearchParams({ env, database });
		const response = await fetch(`/api/neon/schemas?${params}`, {
			credentials: "same-origin",
			signal: opts.signal,
		});
		if (!response.ok) {
			const error: Partial<ErrorResponse> = await response
				.json()
				.catch(() => ({}));
			throw new Error(error.error || "Failed to read the database's schemas");
		}
		const wire: Partial<NeonSchemasResponse> = await response.json();
		return {
			schemas: wire.schemas ?? [],
			note: wire.note ?? "",
		};
	},

	async getSESDNS(
		env: string,
		domain: string,
		opts: SESDNSReportOptions = {},
	): Promise<SESDNSReport> {
		const params = new URLSearchParams({ env, domain });
		if (opts.candidate !== undefined) params.set("candidate", opts.candidate);
		if (opts.live === false) params.set("live", "0");
		const response = await fetch(`${API_BASE_URL}/api/ses-dns?${params}`, {
			signal: opts.signal,
		});
		if (!response.ok) {
			const error: Partial<ErrorResponse> = await response
				.json()
				.catch(() => ({}));
			throw new Error(error.error || "Failed to read the domain's records");
		}
		return response.json();
	},

	async getECSServicesInfo(env: string): Promise<ECSServicesInfo> {
		const response = await fetch(
			`${API_BASE_URL}/api/ecs/services?env=${encodeURIComponent(env)}`,
		);
		if (!response.ok) {
			throw new Error("Failed to fetch ECS services info");
		}
		return response.json();
	},

	async getServiceAutoscaling(
		env: string,
		serviceName: string,
	): Promise<ServiceAutoscalingInfo> {
		const response = await fetch(
			`${API_BASE_URL}/api/ecs/autoscaling?env=${encodeURIComponent(env)}&service=${encodeURIComponent(serviceName)}`,
		);
		if (!response.ok) {
			throw new Error("Failed to fetch autoscaling info");
		}
		return response.json();
	},

	async getServiceScalingHistory(
		env: string,
		serviceName: string,
		hours: number = 24,
	): Promise<ServiceScalingHistory> {
		const response = await fetch(
			`${API_BASE_URL}/api/ecs/scaling-history?env=${encodeURIComponent(env)}&service=${encodeURIComponent(serviceName)}&hours=${hours}`,
		);
		if (!response.ok) {
			throw new Error("Failed to fetch scaling history");
		}
		return response.json();
	},

	async getServiceMetrics(
		env: string,
		serviceName: string,
	): Promise<ServiceMetrics> {
		const response = await fetch(
			`${API_BASE_URL}/api/ecs/metrics?env=${encodeURIComponent(env)}&service=${encodeURIComponent(serviceName)}`,
		);
		if (!response.ok) {
			throw new Error("Failed to fetch service metrics");
		}
		return response.json();
	},

	async getECSTasks(
		clusterName: string,
		serviceName: string,
	): Promise<ECSTasksResponse> {
		const response = await fetch(
			`${API_BASE_URL}/api/ecs/tasks?cluster=${encodeURIComponent(clusterName)}&service=${encodeURIComponent(serviceName)}`,
		);
		if (!response.ok) {
			throw new Error("Failed to fetch ECS tasks");
		}
		return response.json();
	},

	async getServiceLogs(
		env: string,
		serviceName: string,
		limit: number = 100,
		nextToken?: string,
	): Promise<LogsResponse> {
		const params = new URLSearchParams({
			env,
			service: serviceName,
			limit: limit.toString(),
		});
		if (nextToken) {
			params.append("nextToken", nextToken);
		}

		const response = await fetch(`${API_BASE_URL}/api/logs?${params}`);
		if (!response.ok) {
			throw new Error("Failed to fetch logs");
		}
		return response.json();
	},

	// WebSocket connection for real-time logs
	connectToLogStream(
		env: string,
		serviceName: string,
		onMessage: (logs: LogEntry[]) => void,
		onError?: (error: Error) => void,
		onConnect?: () => void,
	): WebSocket {
		// Handle both relative and absolute URLs
		let wsUrl: string;
		if (API_BASE_URL) {
			wsUrl = `${API_BASE_URL.replace(/^http/, "ws")}/ws/logs?env=${encodeURIComponent(env)}&service=${encodeURIComponent(serviceName)}`;
		} else {
			// If no base URL, use current host with ws protocol
			const protocol = window.location.protocol === "https:" ? "wss:" : "ws:";
			const host = window.location.host;
			wsUrl = `${protocol}//${host}/ws/logs?env=${encodeURIComponent(env)}&service=${encodeURIComponent(serviceName)}`;
		}

		const ws = new WebSocket(wsUrl);

		ws.onopen = () => {
			console.log("Connected to log stream");
			onConnect?.();
		};

		ws.onmessage = (event) => {
			try {
				const data = JSON.parse(event.data);
				if (data.type === "logs" && data.data) {
					onMessage(data.data);
				} else if (data.error) {
					onError?.(new Error(data.error));
				}
			} catch (err) {
				console.error("Failed to parse log message:", err);
			}
		};

		ws.onerror = (event) => {
			console.error("WebSocket error:", event);
			onError?.(new Error("WebSocket connection error"));
		};

		ws.onclose = () => {
			console.log("Disconnected from log stream");
		};

		return ws;
	},

	// Get tasks for a service
	async getServiceTasks(
		env: string,
		serviceName: string,
	): Promise<ServiceTasksResponse> {
		const params = new URLSearchParams({
			env,
			service: serviceName,
		});

		const response = await fetch(`${API_BASE_URL}/api/ecs/tasks?${params}`);
		if (!response.ok) {
			throw new Error("Failed to fetch service tasks");
		}
		return response.json();
	},

	// Check SSH capability for a task
	async checkSSHCapability(
		env: string,
		serviceName: string,
		taskArn: string,
	): Promise<SSHCapability> {
		const params = new URLSearchParams({
			env,
			service: serviceName,
			taskArn,
		});

		const response = await fetch(
			`${API_BASE_URL}/api/ssh/capability?${params}`,
		);
		if (!response.ok) {
			throw new Error("Failed to check SSH capability");
		}
		return response.json();
	},

	// Connect to SSH session via WebSocket
	connectToSSH(
		env: string,
		serviceName: string,
		taskArn: string,
		containerName: string | undefined,
		onMessage: (message: SSHMessage) => void,
		onError?: (error: Error) => void,
		onClose?: () => void,
	): WebSocket {
		const params = new URLSearchParams({
			env,
			service: serviceName,
			taskArn,
		});
		if (containerName) {
			params.append("container", containerName);
		}

		// Handle both relative and absolute URLs
		let wsUrl: string;
		if (API_BASE_URL) {
			wsUrl = `${API_BASE_URL.replace(/^http/, "ws")}/ws/ssh?${params}`;
		} else {
			// If no base URL, use current host with ws protocol
			const protocol = window.location.protocol === "https:" ? "wss:" : "ws:";
			const host = window.location.host;
			wsUrl = `${protocol}//${host}/ws/ssh?${params}`;
		}

		console.log("Connecting to SSH WebSocket:", wsUrl);

		// First check if the backend is reachable
		try {
			const ws = new WebSocket(wsUrl);

			// Add a connection timeout
			const connectionTimeout = setTimeout(() => {
				if (ws.readyState !== WebSocket.OPEN) {
					ws.close();
					onError?.(
						new Error(
							"SSH connection timeout. Please check if the backend server is running.",
						),
					);
				}
			}, 5000);

			ws.onopen = () => {
				clearTimeout(connectionTimeout);
				console.log("SSH WebSocket connected");
			};

			ws.onmessage = (event) => {
				try {
					const message: SSHMessage = JSON.parse(event.data);
					onMessage(message);
				} catch (err) {
					console.error("Failed to parse SSH message:", err);
				}
			};

			ws.onerror = (event) => {
				console.error("SSH WebSocket error:", event);
				// Provide more context about the error
				let errorMessage = "SSH WebSocket connection error";
				if (ws.readyState === WebSocket.CLOSED) {
					errorMessage =
						"Unable to connect to SSH WebSocket. The backend server may not be running or the /ws/ssh endpoint is not available.";
				}
				onError?.(new Error(errorMessage));
			};

			ws.onclose = () => {
				console.log("SSH WebSocket disconnected");
				onClose?.();
			};

			// Add send method for input
			(ws as WebSocket & { sendInput?: (input: string) => void }).sendInput = (
				input: string,
			) => {
				if (ws.readyState === WebSocket.OPEN) {
					ws.send(JSON.stringify({ type: "input", data: input }));
				}
			};

			return ws;
		} catch (error) {
			console.error("Failed to create WebSocket:", error);
			onError?.(new Error("Failed to create SSH WebSocket connection"));
			throw error;
		}
	},

	// SSM Parameter Store APIs
	async getSSMParameter(name: string): Promise<SSMParameter> {
		const response = await fetch(
			`${API_BASE_URL}/api/ssm/parameter?name=${encodeURIComponent(name)}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch SSM parameter");
		}
		return response.json();
	},

	async getDatabaseInfo(
		project: string,
		env: string,
	): Promise<{
		endpoint: string;
		port: number;
		isAurora: boolean;
		status: string;
		engine: string;
		engineVersion?: string;
	}> {
		const response = await fetch(
			`${API_BASE_URL}/api/rds/info?project=${encodeURIComponent(project)}&env=${encodeURIComponent(env)}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch database info");
		}
		return response.json();
	},

	async getDatabaseEndpoint(
		project: string,
		env: string,
		isAurora: boolean,
	): Promise<{
		endpoint: string;
		port: number;
		isAurora: boolean;
		status: string;
		engine: string;
		engineVersion?: string;
	}> {
		const response = await fetch(
			`${API_BASE_URL}/api/rds/endpoint?project=${encodeURIComponent(project)}&env=${encodeURIComponent(env)}&aurora=${isAurora}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch database endpoint");
		}
		return response.json();
	},

	async createOrUpdateSSMParameter(
		params: SSMParameterCreateRequest,
	): Promise<void> {
		const response = await fetch(`${API_BASE_URL}/api/ssm/parameter`, {
			method: "PUT",
			headers: {
				"Content-Type": "application/json",
			},
			body: JSON.stringify(params),
		});
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to create/update SSM parameter");
		}
	},

	async deleteSSMParameter(name: string): Promise<void> {
		const response = await fetch(
			`${API_BASE_URL}/api/ssm/parameter?name=${encodeURIComponent(name)}`,
			{
				method: "DELETE",
			},
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to delete SSM parameter");
		}
	},

	async listSSMParameters(prefix?: string): Promise<SSMParameterMetadata[]> {
		const params = new URLSearchParams();
		if (prefix) {
			params.append("prefix", prefix);
		}
		const response = await fetch(
			`${API_BASE_URL}/api/ssm/parameters?${params}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to list SSM parameters");
		}
		return response.json();
	},

	// Vault secrets. Values are write-only: no call returns one.
	async listVaultSecrets(
		env: string,
		vault: string,
	): Promise<VaultSecretsListing> {
		const params = new URLSearchParams({ env, vault });
		const response = await fetch(
			`${API_BASE_URL}/api/vaults/secrets?${params}`,
		);
		const listing = await vaultSecretsResponse<VaultSecretsListing>(
			response,
			"Failed to list the vault's secrets",
		);
		return { ...listing, secrets: listing.secrets ?? [] };
	},

	async setVaultSecret(
		env: string,
		vault: string,
		name: string,
		value: string,
	): Promise<VaultSecretWritten> {
		const params = new URLSearchParams({ env, vault });
		const response = await fetch(
			`${API_BASE_URL}/api/vaults/secrets?${params}`,
			{
				method: "PUT",
				headers: { "Content-Type": "application/json" },
				body: JSON.stringify({ name, value }),
			},
		);
		return vaultSecretsResponse(response, "Failed to set the secret's value");
	},

	async deleteVaultSecret(
		env: string,
		vault: string,
		name: string,
	): Promise<VaultSecretDeleted> {
		const params = new URLSearchParams({ env, vault, name });
		const response = await fetch(
			`${API_BASE_URL}/api/vaults/secrets?${params}`,
			{ method: "DELETE" },
		);
		return vaultSecretsResponse(response, "Failed to delete the secret");
	},

	// S3 File APIs
	async getS3File(bucket: string, key: string): Promise<S3FileContent> {
		const params = new URLSearchParams({ bucket, key });
		const response = await fetch(`${API_BASE_URL}/api/s3/file?${params}`);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch S3 file");
		}
		return response.json();
	},

	async putS3File(params: S3PutFileRequest): Promise<void> {
		const response = await fetch(`${API_BASE_URL}/api/s3/file`, {
			method: "PUT",
			headers: {
				"Content-Type": "application/json",
			},
			body: JSON.stringify(params),
		});
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to update S3 file");
		}
	},

	// Node Positions APIs
	async getNodePositions(environment: string): Promise<BoardPositions> {
		const response = await fetch(
			`${API_BASE_URL}/api/positions?environment=${encodeURIComponent(environment)}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch node positions");
		}
		return response.json();
	},

	async saveNodePositions(positions: BoardPositions): Promise<void> {
		const response = await fetch(`${API_BASE_URL}/api/positions`, {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
			},
			body: JSON.stringify(positions),
		});
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to save node positions");
		}
	},

	// EventBridge APIs
	async sendTestEvent(event: TestEventRequest): Promise<TestEventResponse> {
		const response = await fetch(
			`${API_BASE_URL}/api/eventbridge/send-test-event`,
			{
				method: "POST",
				headers: {
					"Content-Type": "application/json",
				},
				body: JSON.stringify(event),
			},
		);
		if (!response.ok) {
			// The server answers { success: false, message }; older errors use { error }.
			const body: Partial<TestEventResponse & ErrorResponse> = await response
				.json()
				.catch(() => ({}));
			throw new Error(
				body.message || body.error || "Failed to send test event",
			);
		}
		return response.json();
	},

	/** What the environment's deployed state says about its events. */
	async getDeployedEvents(
		env: string,
		opts: { signal?: AbortSignal } = {},
	): Promise<DeployedEvents> {
		const params = new URLSearchParams({ env });
		const response = await fetch(
			`${API_BASE_URL}/api/events/deployed?${params}`,
			{ signal: opts.signal },
		);
		if (!response.ok) {
			const error: Partial<ErrorResponse> = await response
				.json()
				.catch(() => ({}));
			throw new Error(
				error.error || "Failed to read what is deployed for this environment",
			);
		}
		const body: Partial<DeployedEvents> = await response.json();
		const strings = (v: unknown): string[] =>
			Array.isArray(v)
				? v.filter((x): x is string => typeof x === "string")
				: [];
		return {
			known: body.known === true,
			fifoConsumers: strings(body.fifoConsumers),
			sharedPrincipals: strings(body.sharedPrincipals),
			subscribePrincipals: strings(body.subscribePrincipals),
		};
	},

	/** The other environments of this project the enhanced bus can be shared with. */
	async getEventBusShareTargets(
		env: string,
		opts: { signal?: AbortSignal } = {},
	): Promise<EventBusShareTarget[]> {
		const params = new URLSearchParams({ env });
		const response = await fetch(
			`${API_BASE_URL}/api/event-bus/share-targets?${params}`,
			{ signal: opts.signal },
		);
		if (!response.ok) {
			const error: Partial<ErrorResponse> = await response
				.json()
				.catch(() => ({}));
			throw new Error(error.error || "Failed to list the other environments");
		}
		const body: EventBusShareTarget[] | null = await response.json();
		return Array.isArray(body) ? body : [];
	},

	async getEventTasks(env: string): Promise<EventTaskInfo[]> {
		const response = await fetch(
			`${API_BASE_URL}/api/eventbridge/event-tasks?env=${encodeURIComponent(env)}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch event tasks");
		}
		return response.json();
	},

	// SES APIs
	async getSESStatus(): Promise<SESStatusResponse> {
		const response = await fetch(`${API_BASE_URL}/api/ses/status`);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch SES status");
		}
		return response.json();
	},

	async getSESSandboxInfo(): Promise<SESSandboxInfo> {
		const response = await fetch(`${API_BASE_URL}/api/ses/sandbox-info`);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch SES sandbox info");
		}
		return response.json();
	},

	async sendTestEmail(
		env: string,
		to: string,
		subject: string,
		body: string,
	): Promise<{ success: boolean; messageId?: string; error?: string }> {
		const response = await fetch(
			`${API_BASE_URL}/api/ses/send-test-email?env=${encodeURIComponent(env)}`,
			{
				method: "POST",
				headers: {
					"Content-Type": "application/json",
				},
				body: JSON.stringify({ to, subject, body }),
			},
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to send test email");
		}
		return response.json();
	},

	async getProductionAccessPrefill(env: string): Promise<{
		websiteUrl: string;
		useCaseDescription: string;
		mailingListBuildProcess: string;
		bounceComplaintProcess: string;
		additionalInfo: string;
		expectedDailyVolume: string;
		expectedPeakVolume: string;
		domainName: string;
	}> {
		const response = await fetch(
			`${API_BASE_URL}/api/ses/production-access-prefill?env=${encodeURIComponent(env)}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(
				error.error || "Failed to fetch production access prefill",
			);
		}
		return response.json();
	},

	async requestSESProductionAccess(
		env: string,
		data: {
			websiteUrl: string;
			useCaseDescription: string;
			mailingListBuildProcess: string;
			bounceComplaintProcess: string;
			additionalInfo: string;
			expectedDailyVolume: string;
			expectedPeakVolume: string;
			contactLanguage?: string;
		},
	): Promise<{
		success: boolean;
		caseId?: string;
		error?: string;
		message?: string;
	}> {
		const response = await fetch(
			`${API_BASE_URL}/api/ses/request-production?env=${encodeURIComponent(env)}`,
			{
				method: "POST",
				headers: {
					"Content-Type": "application/json",
				},
				body: JSON.stringify(data),
			},
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to request SES production access");
		}
		return response.json();
	},

	// S3 Buckets API
	async getS3Buckets(env: string): Promise<S3BucketInfo[]> {
		const response = await fetch(
			`${API_BASE_URL}/api/s3/buckets?env=${encodeURIComponent(env)}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch S3 buckets");
		}
		return response.json();
	},

	// GitHub OAuth Device Flow APIs
	async initiateGitHubDeviceFlow(params: {
		app_name: string;
		project: string;
		environment: string;
		scope?: string;
	}): Promise<{
		user_code: string;
		verification_uri: string;
		expires_in: number;
		interval: number;
	}> {
		const response = await fetch(`${API_BASE_URL}/api/github/oauth/device`, {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
			},
			body: JSON.stringify(params),
		});
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to initiate GitHub device flow");
		}
		return response.json();
	},

	async checkGitHubAuthStatus(userCode: string): Promise<{
		status: "pending" | "authorized" | "expired" | "error";
		app_name: string;
		created_at: string;
		message?: string;
		error?: string;
	}> {
		const response = await fetch(
			`${API_BASE_URL}/api/github/oauth/status?user_code=${encodeURIComponent(userCode)}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to check GitHub auth status");
		}
		return response.json();
	},

	async deleteGitHubOAuthSession(userCode: string): Promise<void> {
		const response = await fetch(
			`${API_BASE_URL}/api/github/oauth/session?user_code=${encodeURIComponent(userCode)}`,
			{
				method: "DELETE",
			},
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to delete GitHub OAuth session");
		}
	},

	async getPricing(env: string): Promise<PricingResponse> {
		const response = await fetch(
			`${API_BASE_URL}/api/pricing?env=${encodeURIComponent(env)}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch pricing data");
		}
		return response.json();
	},

	// ECR Cross-Account APIs
	async getECRSources(): Promise<ECRSourcesResponse> {
		const response = await fetch(
			`${API_BASE_URL}/api/environments/ecr-sources`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch ECR sources");
		}
		return response.json();
	},

	async configureCrossAccountECR(
		request: ConfigureCrossAccountECRRequest,
	): Promise<ConfigureCrossAccountECRResponse> {
		const response = await fetch(
			`${API_BASE_URL}/api/environments/configure-cross-account-ecr`,
			{
				method: "POST",
				headers: {
					"Content-Type": "application/json",
				},
				body: JSON.stringify(request),
			},
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to configure cross-account ECR");
		}
		return response.json();
	},

	async checkECRTrustPolicy(
		sourceEnv: string,
		targetAccount: string,
	): Promise<{
		deployed: boolean;
		has_trust_for: boolean;
		repository: string;
		target_account?: string;
		reason?: string;
	}> {
		const response = await fetch(
			`${API_BASE_URL}/api/environments/check-ecr-trust-policy`,
			{
				method: "POST",
				headers: {
					"Content-Type": "application/json",
				},
				body: JSON.stringify({
					source_env: sourceEnv,
					target_account: targetAccount,
				}),
			},
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to check ECR trust policy");
		}
		return response.json();
	},

	/**
	 * Resolves how this environment relates to the account's GitHub OIDC provider.
	 *
	 * AWS holds one provider per issuer URL per account, so a second meroku
	 * project sharing an account has to federate against the first project's
	 * rather than create its own. When the answer differs from what is on disk,
	 * the server records it in {env}.yaml and reports `changed` with the backup
	 * it wrote; the caller must show that rather than let the file change
	 * silently.
	 *
	 * Rejects when the environment is unknown or AWS could not be read. A failed
	 * read is not evidence of absence, so callers must not treat a rejection as
	 * "no provider exists".
	 */
	async getGitHubOIDCStatus(env: string): Promise<{
		exists: boolean;
		arn?: string;
		owned_by_this_env: boolean;
		owner_project?: string;
		owner_env?: string;
		create_provider: boolean;
		changed: boolean;
		backup?: string;
		summary: string;
	}> {
		const response = await fetch(
			`${API_BASE_URL}/api/environments/github-oidc-status`,
			{
				method: "POST",
				headers: {
					"Content-Type": "application/json",
				},
				body: JSON.stringify({ env }),
			},
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(
				error.error || "Failed to check the GitHub OIDC provider",
			);
		}
		return response.json();
	},

	/**
	 * Scans the environment's AWS account for another project's GitHub Actions
	 * role whose trust policy accepts a `sub` claim this project's subjects also
	 * accept. Where they overlap, one repository's workflow can assume both
	 * roles, and the second grants `iam:PassRole`, ECR push and
	 * `ecs:UpdateService` over a project it was never meant to touch.
	 *
	 * `ownSubjects` carries the subjects the user is currently looking at, so an
	 * unsaved edit is evaluated instead of whatever is on disk. Omit it and the
	 * server reads `{env}.yaml`. Either way the server echoes back what it
	 * actually compared in `own_subjects`.
	 *
	 * Pass `signal` so a superseded scan can be cancelled; the request paginates
	 * IAM and can outlive the edit that started it.
	 *
	 * Resolves with `checked: false` for every AWS-side failure rather than
	 * rejecting — the verdict is three-valued and an HTTP status carries two.
	 * Rejects only on a bad request, an unknown environment, or a transport
	 * failure, none of which is evidence that no conflict exists.
	 */
	async getGitHubOIDCSubjectConflicts(
		env: string,
		ownSubjects?: string[],
		signal?: AbortSignal,
	): Promise<GitHubOIDCSubjectConflictsResponse> {
		const response = await fetch(
			`${API_BASE_URL}/api/environments/github-oidc-subject-conflicts`,
			{
				method: "POST",
				headers: {
					"Content-Type": "application/json",
				},
				body: JSON.stringify(
					ownSubjects ? { env, own_subjects: ownSubjects } : { env },
				),
				signal,
			},
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json().catch(() => ({
				error: "",
			}));
			throw new Error(
				error.error ||
					`Failed to check for overlapping OIDC subjects (HTTP ${response.status})`,
			);
		}

		const wire: GitHubOIDCSubjectConflictsWire = await response.json();
		// Defence in depth against a null slice: every one of these is measured
		// with `.length` by the renderer, and a crash there would hide the very
		// thing the scan found.
		return {
			...wire,
			checked: wire.checked === true,
			own_subjects: wire.own_subjects ?? [],
			excluded_roles: wire.excluded_roles ?? [],
			own_unrestricted_roles: wire.own_unrestricted_roles ?? [],
			own_org_wide_subjects: wire.own_org_wide_subjects ?? [],
			conflicts: (wire.conflicts ?? []).map((conflict) => ({
				...conflict,
				overlaps: conflict.overlaps ?? [],
			})),
			unevaluated_roles: (wire.unevaluated_roles ?? []).map((role) => ({
				...role,
				claim_keys: role.claim_keys ?? [],
			})),
			degraded: wire.degraded ?? [],
		};
	},

	async getFargateOptions(): Promise<FargateOptionsResponse> {
		const response = await fetch(`${API_BASE_URL}/api/fargate/options`);
		if (!response.ok) {
			throw new Error("Failed to fetch Fargate options");
		}
		return response.json();
	},

	/**
	 * The region's EC2 instance catalog with on-demand prices.
	 *
	 * A rejection here means the caller's own mistake (missing env, unreadable
	 * {env}.yaml) or the server being down — never "AWS was unreachable". That
	 * case arrives as a 200 whose `source` is `fallback` or `partial`.
	 */
	async getComputeInstanceTypes(
		env: string,
		options?: { refresh?: boolean; all?: boolean },
	): Promise<ComputeInstanceTypesResponse> {
		const params = new URLSearchParams({ env });
		if (options?.refresh) params.set("refresh", "true");
		if (options?.all) params.set("all", "true");

		const response = await fetch(
			`${API_BASE_URL}/api/compute/instance-types?${params.toString()}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json().catch(() => ({
				error: "Failed to fetch instance types",
			}));
			throw new Error(error.error || "Failed to fetch instance types");
		}
		return response.json();
	},

	/** Current spot prices per AZ. At most 20 types per request (AC-8). */
	async getComputeSpotPrices(
		env: string,
		types: string[],
	): Promise<ComputeSpotPricesResponse> {
		const params = new URLSearchParams({ env, types: types.join(",") });

		const response = await fetch(
			`${API_BASE_URL}/api/compute/spot-prices?${params.toString()}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json().catch(() => ({
				error: "Failed to fetch spot prices",
			}));
			throw new Error(error.error || "Failed to fetch spot prices");
		}
		return response.json();
	},

	/**
	 * The sizing recommendation for a pool — existing or not yet created.
	 *
	 * `amiFamily` and `networkMode` are sent for a pool that does not exist yet
	 * so the architecture filter and the density rule match what the pool will
	 * actually render with (DEV-23, DEV-24).
	 */
	async getComputeRecommendation(
		query: ComputeRecommendationQuery,
	): Promise<ComputeRecommendationResponse> {
		const params = new URLSearchParams({ env: query.env });
		if (query.posture) params.set("posture", query.posture);
		if (query.pool) params.set("pool", query.pool);
		if (query.services?.length)
			params.set("services", query.services.join(","));
		if (query.window !== undefined) params.set("window", String(query.window));
		if (query.limit !== undefined) params.set("limit", String(query.limit));
		if (query.gpu) params.set("gpu", "true");
		if (query.amiFamily) params.set("ami_family", query.amiFamily);
		if (query.networkMode) params.set("network_mode", query.networkMode);

		const response = await fetch(
			`${API_BASE_URL}/api/compute/recommendation?${params.toString()}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json().catch(() => ({
				error: "Failed to fetch compute recommendation",
			}));
			throw new Error(error.error || "Failed to fetch compute recommendation");
		}
		return response.json();
	},

	async getAPIGatewayInfo(env: string): Promise<{
		defaultEndpoint: string;
		apiGatewayId: string;
		customDomainEnabled: boolean;
		customDomain?: string;
		region: string;
		error?: string;
	}> {
		const response = await fetch(
			`${API_BASE_URL}/api/apigateway/info?env=${encodeURIComponent(env)}`,
		);
		if (!response.ok) {
			const error: ErrorResponse = await response.json();
			throw new Error(error.error || "Failed to fetch API Gateway info");
		}
		return response.json();
	},
};
