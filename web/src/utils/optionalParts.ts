import type { YamlInfrastructureConfig } from "../types/yamlConfig";

type Service = NonNullable<YamlInfrastructureConfig["services"]>[number];

export const NO_PUBLIC_ADDRESS =
	"The API has no public address from meroku, because API Gateway and the load balancer are both off.";

export const EVENT_WITHOUT_DEPLOY_FUNCTION =
	"No workflow example is shown: with images from another account it only sends an event, and nothing receives that event while the deploy function is off.";

/** Whether meroku creates the API Gateway. Only an explicit removal stops it. */
export function gatewayCreated(config: YamlInfrastructureConfig): boolean {
	return config.alb?.remove_api_gateway !== true;
}

/** Whether meroku creates the load balancer. An absent key means off. */
export function loadBalancerCreated(config: YamlInfrastructureConfig): boolean {
	return config.alb?.enabled === true;
}

/** Whether anything meroku creates answers the API from the internet. */
export function hasPublicAddress(config: YamlInfrastructureConfig): boolean {
	return loadBalancerCreated(config) || gatewayCreated(config);
}

/** What the backend panel says about the API's address. */
export function apiDomainTexts(config: YamlInfrastructureConfig) {
	if (loadBalancerCreated(config) && !gatewayCreated(config)) {
		return {
			label: "Load Balancer Domain Prefix",
			detail:
				"Serve the backend API from the load balancer on its own subdomain",
			prefixFor: "Subdomain prefix for the load balancer",
			on: "The load balancer will answer on the API subdomain",
			onDetail:
				"Route53 A record will point to the load balancer for backend access",
			off: "No subdomain for the API",
			offDetail:
				"Backend will use the load balancer on the environment's own domain",
		};
	}
	return {
		label: "API Gateway Custom Domain",
		detail:
			"Create API Gateway custom domain and Route53 A record for backend API",
		prefixFor: "Subdomain prefix for API Gateway",
		on: "API Gateway custom domain will be created",
		onDetail: "Route53 A record will point to API Gateway for backend access",
		off: "API Gateway custom domain disabled",
		offDetail: "Backend will use default AWS API Gateway domain",
	};
}

/** Whether meroku creates the function that rolls out new versions. */
export function deployFunctionCreated(
	config: YamlInfrastructureConfig,
): boolean {
	return config.remove_deploy_function !== true;
}

/** How a workflow names one ECS service and the image it just built. */
export interface ImageRollout {
	cluster: string;
	service: string;
	region: string;
	image: string;
}

function workflowLines(script: string): string {
	return script
		.split("\n")
		.map((line) => `          ${line}`)
		.join("\n");
}

/**
 * The shell lines of a workflow step that put a new image of a service live.
 *
 * Without the deploy function the image goes into a copy of the revision the
 * service runs, and that copy is rolled out by its ARN. The family name alone
 * means the newest revision, which can be one the service was rolled back from.
 * Like the deploy function, it only replaces an image from the same repository,
 * and stops when no container uses that repository.
 */
export function imageRolloutCommands(
	config: YamlInfrastructureConfig | undefined,
	{ cluster, service, region, image }: ImageRollout,
): string {
	if (!config || deployFunctionCreated(config)) {
		return workflowLines(`aws ecs update-service \\
  --cluster ${cluster} \\
  --service ${service} \\
  --force-new-deployment \\
  --region ${region}`);
	}
	return workflowLines(`RUNNING=$(aws ecs describe-services \\
  --cluster ${cluster} \\
  --services ${service} \\
  --region ${region} \\
  --query 'services[0].taskDefinition' --output text)
# A copy of the revision that runs now, with the new image
aws ecs describe-task-definition \\
  --task-definition "$RUNNING" \\
  --region ${region} \\
  --query taskDefinition --output json > running.json
jq --arg image ${image} '
  def repository: split("@")[0] | sub(":[^/:]*$"; "");
  def outdated: select((.image | repository) == ($image | repository));
  if any(.containerDefinitions[]; outdated) then
    (.containerDefinitions[] | outdated).image = $image
  else
    error("no container uses the repository of " + $image)
  end
  | del(.taskDefinitionArn, .revision, .status, .requiresAttributes,
        .compatibilities, .registeredAt, .registeredBy, .deregisteredAt,
        .deleteRequestedAt)
' running.json > next.json
NEXT=$(aws ecs register-task-definition \\
  --cli-input-json file://next.json \\
  --region ${region} \\
  --query taskDefinition.taskDefinitionArn --output text)
aws ecs update-service \\
  --cluster ${cluster} \\
  --service ${service} \\
  --task-definition "$NEXT" \\
  --region ${region}`);
}

/** The command that rolls out the version the last infrastructure deploy registered. */
export function rolloutCommand(
	config: YamlInfrastructureConfig,
	service: string,
): string {
	return `aws ecs update-service --cluster ${config.project}_cluster_${config.env} --service ${service} --task-definition ${service} --force-new-deployment`;
}

/** What `rolloutCommand` does after a manual rollback. */
export const NEWEST_VERSION_NOTE =
	"It starts the newest version, even one you rolled back from.";

/** Why a service cannot do without API Gateway, or null when it can. */
export function serviceGatewayProblem(
	config: YamlInfrastructureConfig,
	service: Service,
): string | null {
	if (service.enabled === false) return null;
	const albOn = config.alb?.enabled === true;
	const access = service.network_access ?? "public";
	if (access === "full_open") {
		return `Service "${service.name}" has Network Access "Full open", which needs API Gateway. Set it to ${albOn ? "Public, or Public and internal" : "Internal or None"}.`;
	}
	if (access === "public" && !albOn) {
		return `Service "${service.name}" has Network Access "Public", but nothing would make it public. Set it to Internal or None.`;
	}
	if (access === "public_internal" && !albOn) {
		return `Service "${service.name}" has Network Access "Public and internal", but nothing would make it public. Set it to Internal, which keeps calls from your other services, or None.`;
	}
	return null;
}

/** Why an API domain cannot do without API Gateway, or null when it can. */
export function apiDomainGatewayProblem(
	config: YamlInfrastructureConfig,
): string | null {
	if (config.alb?.enabled === true) return null;
	if (!config.domain?.enabled || !config.domain.api_domain_prefix) return null;
	return `The API domain prefix "${config.domain.api_domain_prefix}" needs API Gateway or the load balancer to answer it. Turn off "Create API Gateway Custom Domain" in the Route 53 panel.`;
}

/**
 * What stops alb.remove_api_gateway, by the rules `meroku generate` refuses
 * it with. Empty when the gateway can be removed.
 */
export function removeGatewayProblems(
	config: YamlInfrastructureConfig,
): string[] {
	const services = config.services ?? [];
	const problems = services.map((service) =>
		serviceGatewayProblem(config, service),
	);

	problems.push(apiDomainGatewayProblem(config));

	if (config.alb?.enabled !== true) {
		// Generate leaves out a rule that names a switched-off service.
		const switchedOff = new Set(
			services.filter((s) => s.enabled === false).map((s) => s.name),
		);
		for (const app of config.amplify_apps ?? []) {
			const usesApi = (app.custom_rules ?? []).some(
				(rule) => rule.workload && !switchedOff.has(rule.workload),
			);
			if (usesApi) {
				problems.push(
					`Amplify app "${app.name}" has a rewrite that sends requests to a workload through API Gateway. Remove it in the app's Rewrites tab, or point it at an address of your own.`,
				);
			}
		}
	}

	for (const topic of config.extensions?.sns_topics ?? []) {
		if (topic.webhooks?.length) {
			problems.push(
				`SNS topic "${topic.name}" delivers its webhooks through API Gateway. Remove the webhooks from extensions.sns_topics in the YAML file.`,
			);
		}
	}

	return problems.filter((problem) => problem !== null);
}

/**
 * What stops remove_deploy_function: every setting that only the deploy
 * function reads, by the rules `meroku generate` refuses it with.
 */
export function removeDeployFunctionProblems(
	config: YamlInfrastructureConfig,
): string[] {
	const problems: string[] = [];
	if (config.auto_deploy === true) {
		problems.push(
			"Auto-Deploy is on for the whole environment. Set auto_deploy to false in the YAML file.",
		);
	}
	if (config.workload?.backend_auto_deploy === true) {
		problems.push(
			"Auto-Deploy is on for the backend. Turn it off in the backend's Settings tab.",
		);
	}
	for (const service of config.services ?? []) {
		if (service.enabled !== false && service.auto_deploy === true) {
			problems.push(
				`Auto-Deploy is on for service "${service.name}". Turn it off in the service's Settings tab.`,
			);
		}
	}
	for (const task of config.scheduled_tasks ?? []) {
		if (task.enabled !== false && task.auto_deploy === true) {
			problems.push(
				`Auto-Deploy is on for scheduled task "${task.name}". Turn it off in the task's Settings tab.`,
			);
		}
	}
	if (config.workload?.slack_webhook) {
		problems.push(
			"A Slack webhook is set, and only the deploy function sends messages to it. Clear it in the ECS cluster's Notifications tab.",
		);
	}
	if (config.ecr_image_events === true) {
		problems.push(
			"This environment waits for new images from another account, and only the deploy function reacts to them. Set ecr_image_events to false in the YAML file.",
		);
	}
	return problems;
}

/**
 * What to say next to an Auto-Deploy switch while the deploy function is
 * removed: an error while the switch is on, the reason it is locked while off.
 */
export function autoDeployNote(
	config: YamlInfrastructureConfig,
	autoDeploy: boolean,
): { tone: "error" | "neutral"; text: string } | null {
	if (deployFunctionCreated(config)) return null;
	return autoDeploy
		? {
				tone: "error",
				text: "Auto-Deploy cannot work without the deploy function. Turn it off here, or turn the deploy function on in the backend's CI/CD tab.",
			}
		: {
				tone: "neutral",
				text: "Needs the deploy function, which is turned off in the backend's CI/CD tab.",
			};
}
