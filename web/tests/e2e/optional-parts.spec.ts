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

test("Workflow examples roll out a copy of the running version without the deploy function", async ({
	page,
	context,
	app,
	envYaml,
}) => {
	await context.grantPermissions(["clipboard-read", "clipboard-write"]);

	const examples = [
		{
			node: "Backend service",
			tab: "CI/CD",
			copy: "Copy Workflow",
			image: `"\${{ steps.login-ecr.outputs.registry }}/myapp_backend:\${{ github.sha }}"`,
		},
		{
			node: "GitHub Actions",
			tab: "Example",
			copy: "Copy",
			image: `"$ECR_REGISTRY/$ECR_REPOSITORY:\${{ github.sha }}"`,
		},
	];
	const workflow = page.locator("pre").filter({ hasText: "runs-on:" });

	const read = async (patch: Record<string, unknown>) => {
		seedWithoutDependencies(envYaml, patch);
		await app.open();
		const texts: string[] = [];
		for (const { node, tab, copy } of examples) {
			await openPanel(page, app, node, tab);
			await expect(workflow).toHaveCount(1);
			const shown = (await workflow.textContent()) ?? "";
			await page.getByRole("button", { name: copy, exact: true }).click();
			await expect
				.poll(() => page.evaluate<string>("navigator.clipboard.readText()"))
				.toBe(shown);
			texts.push(shown);
		}
		return texts;
	};

	const withFunction = await read({});
	const without = await read({ remove_deploy_function: true });
	for (const [i, { image }] of examples.entries()) {
		expect(withFunction[i]).toContain("--force-new-deployment");
		expect(withFunction[i]).not.toContain("--task-definition");
		expect(without[i]).toContain(`--arg image ${image} '`);
		expect(without[i]).toContain('--task-definition "$NEXT"');
		expect(without[i]).toContain("aws ecs wait services-stable");
		// Everything before the rollout is the same workflow.
		expect(without[i].split("          RUNNING=")[0]).toBe(
			withFunction[i].split("          aws ecs update-service")[0],
		);
	}

	// With images from another account the example only sends an event.
	const crossAccount = {
		ecr_strategy: "cross_account",
		ecr_account_id: "000000000000",
		ecr_account_region: "us-east-1",
	};
	for (const text of await read({
		...crossAccount,
		remove_deploy_function: false,
	})) {
		expect(text).toContain("aws events put-events");
	}
	seedWithoutDependencies(envYaml, {
		...crossAccount,
		remove_deploy_function: true,
	});
	await app.open();
	for (const { node, tab, copy } of examples) {
		await openPanel(page, app, node, tab);
		await expect(page.getByText(/No workflow example is shown/)).toBeVisible();
		await expect(page.getByText(/even one you rolled back from/)).toBeVisible();
		await expect(
			page.getByText(
				"aws ecs update-service --cluster myapp_cluster_dev --service myapp_service_dev --task-definition myapp_service_dev --force-new-deployment",
			),
		).toBeVisible();
		await expect(workflow).toHaveCount(0);
		await expect(
			page.getByRole("button", { name: copy, exact: true }),
		).toHaveCount(0);
	}
});

test("The DNS tab lists no API record when nothing serves the API", async ({
	page,
	app,
	envYaml,
}) => {
	seedWithoutDependencies(envYaml, { alb: { remove_api_gateway: true } });
	await app.open();
	await openPanel(page, app, "Amazon Route 53", "DNS");
	await expect(page.getByText("Hosted Zone Details")).toBeVisible();
	await expect(
		page.getByText(/API Gateway and the load balancer are both off/),
	).toBeVisible();
	await expect(page.getByText("Application Load Balancer (ALB)")).toHaveCount(
		0,
	);
	await expect(page.getByText("API Gateway endpoint")).toHaveCount(0);
});
