import type { YamlInfrastructureConfig } from "../types/yamlConfig";

type Service = NonNullable<YamlInfrastructureConfig["services"]>[number];

export const NO_PUBLIC_ADDRESS =
	"The API has no public address from meroku, because API Gateway and the load balancer are both off.";

export const EVENT_WITHOUT_DEPLOY_FUNCTION =
	"The workflow example below sends an event that nothing receives while the deploy function is off, so it deploys nothing.";

/** Whether meroku creates the API Gateway. Only an explicit removal stops it. */
export function gatewayCreated(config: YamlInfrastructureConfig): boolean {
	return config.alb?.remove_api_gateway !== true;
}

/** Whether anything meroku creates answers the API from the internet. */
export function hasPublicAddress(config: YamlInfrastructureConfig): boolean {
	return config.alb?.enabled === true || gatewayCreated(config);
}

/** Whether meroku creates the function that rolls out new versions. */
export function deployFunctionCreated(
	config: YamlInfrastructureConfig,
): boolean {
	return config.remove_deploy_function !== true;
}

/** Why a service cannot do without API Gateway, or null when it can. */
export function serviceGatewayProblem(
	config: YamlInfrastructureConfig,
	service: Service,
): string | null {
	if (service.enabled === false) return null;
	const albOn = config.alb?.enabled === true;
	const access = service.network_access ?? "public";
	if (access === "full_open") {
		return `Service "${service.name}" has Network Access "Full open", which needs API Gateway. Set it to ${albOn ? "Public" : "Internal or None"}.`;
	}
	if (access === "public" && !albOn) {
		return `Service "${service.name}" has Network Access "Public", but nothing would make it public. Set it to Internal or None.`;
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
