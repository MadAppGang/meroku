import { openPanel, seed } from "./support/config-editors";
import { type EnvYaml, expect, test } from "./support/harness";

function seedWithoutDependencies(
	envYaml: EnvYaml,
	patch: Record<string, unknown> = {},
) {
	seed(envYaml, {
		alb: { enabled: false },
		auto_deploy: false,
		ecr_image_events: false,
		workload: {
			...(envYaml.read().workload as Record<string, unknown>),
			backend_auto_deploy: false,
		},
		services: [],
		scheduled_tasks: [],
		event_processor_tasks: [],
		...patch,
	});
}

test("API Gateway starts on, saves removal, then drops the override when restored", async ({
	page,
	app,
	envYaml,
}) => {
	seedWithoutDependencies(envYaml);
	const saved = () =>
		(envYaml.read().alb as { remove_api_gateway?: boolean } | undefined)
			?.remove_api_gateway;
	await app.open();
	await app.openNode("API Gateway");

	const toggle = page.getByRole("switch", {
		name: "Create API Gateway",
		exact: true,
	});
	await expect(toggle).toBeChecked();
	await toggle.uncheck();
	await expect.poll(saved).toBe(true);
	await expect(
		page.getByText(/no public (?:api )?(?:address|endpoint|url) from meroku/i),
	).toBeVisible();

	await toggle.check();
	await expect.poll(saved).toBeUndefined();
});

test("Deploy function starts on, saves removal, then drops the override when restored", async ({
	page,
	app,
	envYaml,
}) => {
	seedWithoutDependencies(envYaml);
	await app.open();
	await openPanel(page, app, "Backend service", "CI/CD");

	const toggle = page.getByRole("switch", {
		name: "Deploy function",
		exact: true,
	});
	await expect(toggle).toBeChecked();
	await toggle.uncheck();
	await expect.poll(() => envYaml.read().remove_deploy_function).toBe(true);
	await expect(
		page.getByText(/registers a new version but does not roll it out/),
	).toBeVisible();

	await toggle.check();
	await expect
		.poll(() => envYaml.read().remove_deploy_function)
		.toBeUndefined();
});

test("Turning the load balancer off without an API Gateway says the API loses its address", async ({
	page,
	app,
	envYaml,
}) => {
	seedWithoutDependencies(envYaml, {
		alb: { enabled: true, remove_api_gateway: true },
		domain: { enabled: true, domain_name: "example.com" },
	});
	await app.open();
	await app.openNode("Application Load Balancer");
	const lost = page.getByText(
		/If the load balancer served the API until now, that address is\s+gone with the next deploy\./,
	);
	const toggle = page.getByRole("switch", { name: "Enable ALB", exact: true });
	await expect(toggle).toBeChecked();
	await expect(lost).toHaveCount(0);

	await toggle.uncheck();
	await expect
		.poll(() => (envYaml.read().alb as { enabled?: boolean }).enabled)
		.toBe(false);
	await expect(lost).toBeVisible();
});
