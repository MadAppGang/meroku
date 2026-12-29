import { expect, test } from "bun:test";
import type { YamlInfrastructureConfig } from "../types/yamlConfig";
import {
	apiDomainTexts,
	gatewayCreated,
	hasPublicAddress,
	loadBalancerCreated,
	removeDeployFunctionProblems,
	removeGatewayProblems,
	taskDefinitionLine,
} from "./optionalParts";

function config(patch: Record<string, unknown>): YamlInfrastructureConfig {
	return {
		project: "example",
		env: "dev",
		is_prod: false,
		region: "us-east-1",
		...patch,
	} as YamlInfrastructureConfig;
}

for (const [name, patch, gateway, reachable] of [
	["default without an ALB section", {}, true, true],
	["off ALB, gateway key omitted", { alb: { enabled: false } }, true, true],
	[
		"explicitly kept gateway",
		{ alb: { enabled: false, remove_api_gateway: false } },
		true,
		true,
	],
	[
		"gateway removed with ALB off",
		{ alb: { enabled: false, remove_api_gateway: true } },
		false,
		false,
	],
	[
		"gateway removed with ALB on",
		{ alb: { enabled: true, remove_api_gateway: true } },
		false,
		true,
	],
] as const) {
	test(`${name}: reports gateway creation and public reachability separately`, () => {
		const input = config(patch);
		expect({
			gateway: gatewayCreated(input),
			publicAddress: hasPublicAddress(input),
		}).toEqual({
			gateway,
			publicAddress: reachable,
		});
	});
}

const publicService = { name: "storefront", network_access: "public" };
const implicitPublic = { name: "default-ui" };
const fullOpen = { name: "legacy-ui", network_access: "full_open" };
const webhooks = {
	sns_topics: [{ name: "invoices", webhooks: [{ path: "/hook" }] }],
};
const apiDomain = {
	enabled: true,
	domain_name: "example.com",
	api_domain_prefix: "api",
};

for (const [name, alb, patch, mentions] of [
	[
		"full_open service even with ALB",
		true,
		{ services: [fullOpen] },
		["legacy-ui"],
	],
	[
		"full_open service without ALB",
		false,
		{ services: [fullOpen] },
		["legacy-ui"],
	],
	[
		"explicit public service without ALB",
		false,
		{ services: [publicService] },
		["storefront"],
	],
	[
		"implicit public service without ALB",
		false,
		{ services: [implicitPublic] },
		["default-ui"],
	],
	["SNS webhooks with ALB", true, { extensions: webhooks }, ["invoices"]],
	["SNS webhooks without ALB", false, { extensions: webhooks }, ["invoices"]],
	["API prefix without ALB", false, { domain: apiDomain }, ["api"]],
	[
		"all conflicts together",
		false,
		{
			services: [implicitPublic, publicService, fullOpen],
			extensions: webhooks,
			domain: { ...apiDomain, api_domain_prefix: "external-api" },
		},
		["default-ui", "storefront", "legacy-ui", "invoices", "api"],
	],
	[
		"private and disabled services and domain without an API prefix",
		false,
		{
			services: [
				{ name: "reports", network_access: "internal" },
				{ name: "worker", network_access: "none" },
				{ ...fullOpen, enabled: false },
			],
			domain: { enabled: true, domain_name: "example.com" },
		},
		[],
	],
	[
		"public service and API prefix with ALB",
		true,
		{ services: [publicService], domain: apiDomain },
		[],
	],
] as const) {
	test(`${name}: reports the applicable gateway conflicts`, () => {
		const problems = removeGatewayProblems(
			config({
				alb: { enabled: alb, remove_api_gateway: true },
				...patch,
			}),
		);
		if (mentions.length === 0) {
			expect(problems).toEqual([]);
		} else {
			const text = problems.join("\n").toLowerCase();
			expect(mentions.filter((item) => !text.includes(item))).toEqual([]);
		}
	});
}

const webhook = "https://example.invalid/pretend-hook/private-marker";
const service = { name: "storefront", auto_deploy: true };
const task = {
	name: "housekeeping",
	schedule: "rate(1 day)",
	auto_deploy: true,
};

for (const [name, patch, mentions] of [
	["environment auto-deploy", { auto_deploy: true }, [/\bauto[_ -]?deploy\b/i]],
	[
		"backend auto-deploy",
		{ workload: { backend_auto_deploy: true } },
		[/backend/i, /auto[_ -]?deploy/i],
	],
	["named service auto-deploy", { services: [service] }, [/storefront/i]],
	["named task auto-deploy", { scheduled_tasks: [task] }, [/housekeeping/i]],
	["Slack webhook", { workload: { slack_webhook: webhook } }, [/slack/i]],
	["ECR image events", { ecr_image_events: true }, [/ecr/i]],
	[
		"all dependencies together",
		{
			auto_deploy: true,
			workload: { backend_auto_deploy: true, slack_webhook: webhook },
			services: [service],
			scheduled_tasks: [task],
			ecr_image_events: true,
		},
		[
			/auto[_ -]?deploy/i,
			/backend/i,
			/storefront/i,
			/housekeeping/i,
			/slack/i,
			/ecr/i,
		],
	],
	["no dependencies", {}, []],
	[
		"dependencies explicitly disabled",
		{
			auto_deploy: false,
			workload: { backend_auto_deploy: false, slack_webhook: "" },
			services: [{ ...service, auto_deploy: false }],
			scheduled_tasks: [{ ...task, auto_deploy: false }],
			ecr_image_events: false,
		},
		[],
	],
] as const) {
	test(`${name}: reports the applicable deploy function conflicts`, () => {
		const problems = removeDeployFunctionProblems(
			config({ remove_deploy_function: true, ...patch }),
		);
		if (mentions.length === 0) {
			expect(problems).toEqual([]);
		} else {
			const text = problems.join("\n");
			expect({
				missing: mentions.filter((item) => !item.test(text)),
				exposesWebhook: text.includes("private-marker"),
			}).toEqual({ missing: [], exposesWebhook: false });
		}
	});
}

for (const [name, patch, expected] of [
	["no ALB section", {}, false],
	["ALB key omitted", { alb: { remove_api_gateway: true } }, false],
	["ALB off", { alb: { enabled: false } }, false],
	["ALB on", { alb: { enabled: true } }, true],
] as const) {
	test(`${name}: reports whether the load balancer is created`, () => {
		expect(loadBalancerCreated(config(patch))).toBe(expected);
	});
}

test("the API address texts name the load balancer when it is the only way in", () => {
	const texts = Object.values(
		apiDomainTexts(
			config({ alb: { enabled: true, remove_api_gateway: true } }),
		),
	).join("\n");
	expect(texts).toMatch(/load balancer/i);
	expect(texts).not.toMatch(/gateway/i);
});

for (const [name, patch] of [
	["default", {}],
	["ALB on, gateway kept", { alb: { enabled: true } }],
	["both off", { alb: { remove_api_gateway: true } }],
] as const) {
	test(`${name}: the API address texts stay about API Gateway`, () => {
		expect(apiDomainTexts(config(patch))).toEqual({
			label: "API Gateway Custom Domain",
			detail:
				"Create API Gateway custom domain and Route53 A record for backend API",
			prefixFor: "Subdomain prefix for API Gateway",
			on: "API Gateway custom domain will be created",
			onDetail: "Route53 A record will point to API Gateway for backend access",
			off: "API Gateway custom domain disabled",
			offDetail: "Backend will use default AWS API Gateway domain",
		});
	});
}

test("a workflow names the task definition only without the deploy function", () => {
	const name = "example_service_dev";
	expect(taskDefinitionLine(config({}), name)).toBe("");
	expect(
		taskDefinitionLine(config({ remove_deploy_function: false }), name),
	).toBe("");
	expect(
		taskDefinitionLine(config({ remove_deploy_function: true }), name),
	).toBe("\n            --task-definition example_service_dev \\");
});
