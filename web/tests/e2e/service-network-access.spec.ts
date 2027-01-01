import {
	choose,
	expectChoice,
	openPanel,
	seed,
	workload,
} from "./support/config-editors";
import { expect, test } from "./support/harness";

const orders = {
	name: "orders",
	container_port: 8080,
	cpu: 256,
	memory: 512,
	desired_count: 1,
	network_access: "public_internal",
};

test("Network Access saves Public and internal and explains both routes after reload", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml, { services: [{ ...orders, network_access: "internal" }] });
	await app.open();
	await app.openNode("orders");
	const combo = page.getByRole("combobox", {
		name: "Network Access",
		exact: true,
	});
	const label = "Public and internal";
	await expectChoice(combo, "Internal");
	const native = await combo.evaluate(
		(element) => element.tagName === "SELECT",
	);
	if (!native) await combo.click();
	const options = (native ? combo : page).getByRole("option");
	await expect(options).toHaveCount(5);
	await expect(options.last()).toHaveText(label);
	if (native) {
		await combo.selectOption({ label });
	} else {
		await options.last().click();
	}
	await expect
		.poll(() => workload(envYaml.read(), "services", "orders").network_access)
		.toBe("public_internal");

	await page.reload();
	await app.open();
	await app.openNode("orders");
	await expectChoice(combo, label);
	const explanation = page
		.getByText(/front door/i)
		.filter({ hasText: /private network|VPC/i })
		.filter({
			hasText:
				/(?:port.*(?:never|not|isn.t|closed).*internet|internet.*(?:cannot|can.t|never).*port)/i,
		});
	await expect(explanation).toBeVisible();
});

test("Amplify offers a public_internal workload and saves it as the rewrite target", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml, {
		services: [orders],
		amplify_apps: [
			{
				name: "web",
				github_repository: "example/web",
				branches: [{ name: "main" }],
				custom_rules: [],
			},
		],
	});
	await app.open();
	await openPanel(page, app, "web", "Rewrites");
	await page.getByRole("button", { name: "Add rule", exact: true }).click();
	const list = page.getByRole("list", { name: "Rewrite rules" });
	await choose(
		page,
		list.getByRole("combobox", { name: "Send to" }),
		"workload",
		"A workload",
	);
	await choose(
		page,
		list.getByRole("combobox", { name: "Workload", exact: true }),
		"orders",
		/orders/,
	);
	const source = list.getByRole("textbox", { name: "Source", exact: true });
	await source.fill("/shop/<*>");
	await source.press("Tab");
	await expect
		.poll(() => workload(envYaml.read(), "amplify_apps", "web").custom_rules)
		.toMatchObject([{ source: "/shop/<*>", workload: "orders" }]);
});

test("service properties explain why orders needs a gateway without an ALB", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml, {
		services: [orders],
		alb: { enabled: false, remove_api_gateway: true },
		domain: { enabled: false },
	});
	await app.open();
	await app.openNode("orders");
	await expect(
		page.getByText(
			'Service "orders" has Network Access "Public and internal", but nothing would make it public.',
		),
	).toBeVisible();
});
