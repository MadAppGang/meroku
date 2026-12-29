import { expect, test } from "bun:test";
import { spawnSync } from "node:child_process";
import {
	existsSync,
	mkdtempSync,
	readFileSync,
	rmSync,
	writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import type { YamlInfrastructureConfig } from "../types/yamlConfig";
import {
	apiDomainTexts,
	gatewayCreated,
	hasPublicAddress,
	imageRolloutCommands,
	loadBalancerCreated,
	removeDeployFunctionProblems,
	removeGatewayProblems,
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

const rollout = {
	cluster: "myapp_cluster_dev",
	service: "myapp_service_dev",
	region: "us-east-1",
	image: "registry.example/myapp_backend:new",
};

for (const patch of [{}, { remove_deploy_function: false }]) {
	test(`a workflow restarts the service with the deploy function: ${JSON.stringify(patch)}`, () => {
		expect(
			imageRolloutCommands(config(patch), rollout),
		).toBe(`          aws ecs update-service \\
            --cluster myapp_cluster_dev \\
            --service myapp_service_dev \\
            --force-new-deployment \\
            --region us-east-1`);
	});
}

/** A service rolled back to revision 17, while the faulty 18 is the newest. */
const FAKE_AWS = `#!/bin/bash
echo "$*" >> calls.log
previous=""
for argument in "$@"; do
  case "$previous" in
  --task-definition) definition=$argument ;;
  --query) query=$argument ;;
  --cli-input-json) input=\${argument#file://} ;;
  esac
  previous=$argument
done
case "$2 $query" in
"describe-services services[0].taskDefinition") echo "arn:myapp_service_dev:17" ;;
"describe-task-definition taskDefinition")
  case "$definition" in *:17) setting=good ;; *) setting=faulty ;; esac
  cat <<JSON
{"taskDefinitionArn": "$definition", "revision": 17, "status": "INACTIVE",
 "requiresAttributes": [], "compatibilities": ["EC2"], "registeredAt": "x",
 "registeredBy": "x", "deregisteredAt": "x", "deleteRequestedAt": "x", "family": "myapp_service_dev",
 "cpu": "256", "containerDefinitions": [
  {"name": "adot-collector", "image": "collector:1"},
  {"name": "myapp_service_dev", "image": "registry.example/myapp_backend:old",
   "environment": [{"name": "SETTING", "value": "$setting"}]}]}
JSON
  ;;
"register-task-definition taskDefinition.taskDefinitionArn")
  cp "$input" registered.json
  echo "arn:myapp_service_dev:19"
  ;;
"update-service ") ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`;

/** Runs the workflow's commands as GitHub does, against the fake `aws`. */
function runRollout(image: string) {
	const dir = mkdtempSync(join(tmpdir(), "rollout-"));
	try {
		writeFileSync(join(dir, "aws"), FAKE_AWS, { mode: 0o755 });
		const { status, stderr } = spawnSync(
			"bash",
			[
				"-e",
				"-c",
				imageRolloutCommands(config({ remove_deploy_function: true }), {
					...rollout,
					image,
				}),
			],
			{
				cwd: dir,
				encoding: "utf8",
				env: { ...process.env, PATH: `${dir}:${process.env.PATH}` },
			},
		);
		const registered = join(dir, "registered.json");
		return {
			status,
			stderr,
			calls: readFileSync(join(dir, "calls.log"), "utf8").trim().split("\n"),
			registered: existsSync(registered)
				? JSON.parse(readFileSync(registered, "utf8"))
				: null,
		};
	} finally {
		rmSync(dir, { recursive: true });
	}
}

test("without the deploy function a new image keeps the settings the service was rolled back to", () => {
	const { status, calls, registered } = runRollout(rollout.image);
	expect(status).toBe(0);
	expect(calls.pop()).toBe(
		"ecs update-service --cluster myapp_cluster_dev --service myapp_service_dev --task-definition arn:myapp_service_dev:19 --region us-east-1",
	);
	expect(registered).toEqual({
		family: "myapp_service_dev",
		cpu: "256",
		containerDefinitions: [
			{ name: "adot-collector", image: "collector:1" },
			{
				name: "myapp_service_dev",
				image: "registry.example/myapp_backend:new",
				environment: [{ name: "SETTING", value: "good" }],
			},
		],
	});
});

test("without the deploy function an image from another repository is not rolled out", () => {
	const { status, stderr, calls, registered } = runRollout(
		"registry.example/other:new",
	);
	expect(status === 0).toBe(false);
	expect(stderr).toContain(
		"no container uses the repository of registry.example/other:new",
	);
	expect(registered).toBe(null);
	expect(calls.some((call) => call.includes("update-service"))).toBe(false);
});

test("the guide shows the same commands as the workflow", () => {
	const guide = readFileSync(
		new URL("../../../ai_docs/DEPLOY_FUNCTION.md", import.meta.url),
		"utf8",
	);
	const commands = imageRolloutCommands(
		config({ remove_deploy_function: true }),
		{ ...rollout, image: '"$IMAGE"' },
	);
	expect(guide).toContain(commands.replace(/^ {10}/gm, ""));
});
