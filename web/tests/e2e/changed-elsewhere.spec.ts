import { rmSync, writeFileSync } from "node:fs";
import type { Locator, Page, Response } from "@playwright/test";
import yaml from "js-yaml";
import { type Config, openPanel, seed } from "./support/config-editors";
import { type EnvYaml, expect, test } from "./support/harness";

// The page of one person, and somebody else who writes the same file: an agent,
// the terminal UI or a second tab.

function change(env: EnvYaml, edit: (config: Config) => void, name = "dev") {
	const config: Config = env.read(name);
	edit(config);
	writeFileSync(env.path(name), yaml.dump(config), "utf8");
}

interface Save {
	env: string;
	digest: string | undefined;
	status: number;
	answer: Config;
}

/** The saves the page made so far, and the digests its reads were answered with. */
function watchServer(page: Page) {
	const saves: Save[] = [];
	const reads: { env: string; digest: string }[] = [];
	page.on("response", async (response: Response) => {
		const url = new URL(response.url());
		const env = url.searchParams.get("name") ?? "";
		if (url.pathname === "/api/environment/update") {
			const { digest } = response.request().postDataJSON();
			const save: Save = { env, digest, status: response.status(), answer: {} };
			saves.push(save);
			save.answer = await response.json();
		} else if (url.pathname === "/api/environment") {
			reads.push({ env, digest: (await response.json()).digest });
		}
	});
	return { saves, reads };
}

const notices = (page: Page): Locator =>
	page.getByRole("listitem").filter({
		hasText: /changed elsewhere|was not saved/,
	});

const healthEndpoint = (page: Page) =>
	page.getByRole("textbox", { name: "Health Endpoint", exact: true });

const backend = (env: EnvYaml, name = "dev") =>
	env.read(name).workload as Config;

test("Another section changed elsewhere · an edit keeps that change, saves, and both are shown", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml, { postgres: { enabled: true, deletion_protection: false } });
	const { saves } = watchServer(page);
	await app.open();
	await openPanel(page, app, "Backend service", "Settings");

	change(envYaml, (config) => {
		config.postgres.deletion_protection = true;
		config.workload.backend_image_port = 9090;
	});
	await healthEndpoint(page).fill("/ready");

	await expect
		.poll(() => backend(envYaml).backend_health_endpoint)
		.toBe("/ready");
	expect(envYaml.read().postgres).toEqual({
		enabled: true,
		deletion_protection: true,
	});
	expect(backend(envYaml).backend_image_port).toBe(9090);
	await expect.poll(() => saves.map((save) => save.status)).toEqual([409, 200]);

	await expect(healthEndpoint(page)).toHaveValue("/ready");
	await expect(page.getByLabel("Container Port", { exact: true })).toHaveValue(
		"9090",
	);
	await expect(notices(page)).toHaveCount(1);
	await expect(notices(page)).toContainText("dev was also changed elsewhere");
	await expect(notices(page)).toContainText("Your own change is saved");
	await expect(notices(page)).toContainText("fields you had open were reset");

	// The page is up to date again: the next edit meets no conflict.
	await healthEndpoint(page).fill("/live");
	await expect
		.poll(() => backend(envYaml).backend_health_endpoint)
		.toBe("/live");
	await expect
		.poll(() => saves.map((save) => save.status))
		.toEqual([409, 200, 200]);
	expect(envYaml.read().postgres).toEqual({
		enabled: true,
		deletion_protection: true,
	});
});

test("The same setting changed elsewhere · that change stays, the page shows it and says what to do", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml);
	await app.open();
	await openPanel(page, app, "Backend service", "Settings");

	change(envYaml, (config) => {
		config.workload.backend_health_endpoint = "/from-agent";
	});
	const changed = envYaml.text();
	await healthEndpoint(page).fill("/mine");

	const dropped = notices(page);
	await expect(dropped).toContainText("Your last change to dev was not saved");
	await expect(dropped).toContainText("changed elsewhere");
	await expect(dropped).toContainText("fields you had open were reset");
	await expect(dropped).toContainText("make your change again");
	await expect(dropped).toBeInViewport({ ratio: 1 });
	await expect(healthEndpoint(page)).toHaveValue("/from-agent");
	expect(envYaml.text()).toBe(changed);

	await healthEndpoint(page).fill("/mine");
	await expect
		.poll(() => backend(envYaml).backend_health_endpoint)
		.toBe("/mine");
	// Nobody has read it yet, so a later save does not close it.
	await expect(dropped).toHaveCount(1);
	await dropped.getByRole("button", { name: "Close toast" }).click();
	await expect(dropped).toHaveCount(0);
});

test("A panel with its own draft · starts again from the settings that were changed elsewhere", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml);
	await app.open();
	await openPanel(page, app, "Backend service", "Env Vars");
	const add = async (name: string, value: string) => {
		await page.getByLabel("Variable Name", { exact: true }).fill(name);
		await page.getByLabel("Value", { exact: true }).fill(value);
		await page.getByRole("button", { name: "Add Variable" }).click();
	};

	change(envYaml, (config) => {
		config.workload.backend_env_variables.FROM_AGENT = "yes";
	});
	const vars = () => backend(envYaml).backend_env_variables;
	await add("FIRST", "1");
	await expect
		.poll(vars)
		.toEqual({ LOG_LEVEL: "info", FROM_AGENT: "yes", FIRST: "1" });
	await expect(page.getByText("FROM_AGENT", { exact: true })).toBeVisible();

	await add("SECOND", "2");
	await expect.poll(vars).toEqual({
		LOG_LEVEL: "info",
		FROM_AGENT: "yes",
		FIRST: "1",
		SECOND: "2",
	});
});

test("Fast typing · saves go one after another without a conflict and end at the last value", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml);
	const { saves, reads } = watchServer(page);
	let running = 0;
	let mostRunning = 0;
	await page.route("**/api/environment/update**", async (route) => {
		mostRunning = Math.max(mostRunning, ++running);
		// Slower than the typing.
		await new Promise((resolve) => setTimeout(resolve, 150));
		const response = await route.fetch();
		running--;
		await route.fulfill({ response });
	});
	await app.open();
	await openPanel(page, app, "Backend service", "Settings");

	const typed = "/health/of/the/service";
	await healthEndpoint(page).fill("/");
	await healthEndpoint(page).press("End");
	await page.keyboard.type(typed.slice(1), { delay: 15 });
	await expect.poll(() => backend(envYaml).backend_health_endpoint).toBe(typed);
	await expect(healthEndpoint(page)).toHaveValue(typed);

	await expect(page.getByText("Configuration saved")).toBeVisible();
	expect(mostRunning).toBe(1);
	expect(saves.length).toBeGreaterThan(1);
	expect(saves.length).toBeLessThan(typed.length);
	expect(saves.every((save) => save.status === 200)).toBe(true);
	// Each save is made from the file the one before it left.
	expect(saves[0].digest).toBe(reads.at(-1)?.digest);
	for (const [i, save] of saves.slice(1).entries()) {
		expect(save.digest).toBe(saves[i].answer.digest);
	}
	await expect(notices(page)).toHaveCount(0);
});

test("Change of environment · a save still running keeps its file and digest, and the other one gets its own", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml);
	change(envYaml, (config) => {
		config.workload.backend_health_endpoint = "/dev";
	});
	const staging: Config = { ...envYaml.read(), env: "staging" };
	staging.workload = {
		...staging.workload,
		backend_health_endpoint: "/staging",
	};
	writeFileSync(envYaml.path("staging"), yaml.dump(staging), "utf8");

	try {
		const { saves, reads } = watchServer(page);
		// The page asks twice for the environments when it starts, because the dev
		// server renders under StrictMode, and offers the choice after each answer.
		// The second answer waits here, so that the choice comes a second time.
		let asked = 0;
		let offerAgain = () => {};
		await page.route("**/api/environments", async (route) => {
			if (++asked === 2) {
				await new Promise<void>((resolve) => {
					offerAgain = resolve;
				});
			}
			await route.continue();
		});
		let releaseDev = () => {};
		await page.route("**/api/environment/update?name=dev", async (route) => {
			await new Promise<void>((resolve) => {
				releaseDev = resolve;
			});
			await route.continue();
		});

		await app.open("dev");
		await openPanel(page, app, "Backend service", "Settings");
		await expect(healthEndpoint(page)).toHaveValue("/dev");
		const devSave = page.waitForRequest("**/api/environment/update?name=dev");
		await healthEndpoint(page).fill("/dev-edited");
		await devSave;

		offerAgain();
		const dialog = page.getByRole("dialog", { name: "Select Environment" });
		await dialog.getByRole("combobox", { name: "Environment" }).click();
		await page.getByRole("option", { name: "staging" }).click();
		await dialog.getByRole("button", { name: "Continue" }).click();
		await expect(healthEndpoint(page)).toHaveValue("/staging");
		await healthEndpoint(page).fill("/staging-edited");
		await expect
			.poll(() => backend(envYaml, "staging").backend_health_endpoint)
			.toBe("/staging-edited");
		expect(backend(envYaml).backend_health_endpoint).toBe("/dev");

		releaseDev();
		await expect
			.poll(() => backend(envYaml).backend_health_endpoint)
			.toBe("/dev-edited");
		await expect.poll(() => saves.length).toBe(2);
		for (const save of saves) {
			expect(save.status).toBe(200);
			expect(save.digest).toBe(
				reads.findLast((read) => read.env === save.env)?.digest,
			);
		}
		expect(saves.map((save) => save.env)).toEqual(["staging", "dev"]);
		expect(saves[0].digest).not.toBe(saves[1].digest);
		await expect(healthEndpoint(page)).toHaveValue("/staging-edited");
		await expect(notices(page)).toHaveCount(0);
	} finally {
		rmSync(envYaml.path("staging"), { force: true });
	}
});

test("Cross-account ECR · the server changes the file, and the next edit meets no conflict", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml);
	const source: Config = {
		...envYaml.read(),
		env: "staging",
		account_id: "000000000001",
	};
	writeFileSync(envYaml.path("staging"), yaml.dump(source), "utf8");
	try {
		const { saves } = watchServer(page);
		await app.open("dev");
		await openPanel(page, app, "Amazon ECR", "Settings");
		await page.getByRole("radio", { name: /Use Cross-Account ECR/ }).click();
		await page
			.getByRole("combobox", { name: "Select ECR Source Environment" })
			.selectOption("staging");
		await expect
			.poll(() => envYaml.read())
			.toMatchObject({
				ecr_strategy: "cross_account",
				ecr_account_id: "000000000001",
				ecr_image_events: true,
			});

		await openPanel(page, app, "Backend service", "Settings");
		await healthEndpoint(page).fill("/ready");
		await expect
			.poll(() => backend(envYaml).backend_health_endpoint)
			.toBe("/ready");
		expect(envYaml.read()).toMatchObject({
			ecr_account_id: "000000000001",
			ecr_image_events: true,
		});
		await expect
			.poll(() => saves.map((save) => save.status))
			.toEqual([200, 200]);
		await expect(notices(page)).toHaveCount(0);
	} finally {
		rmSync(envYaml.path("staging"), { force: true });
	}
});

test("Cross-account ECR · while a source is connected the mode cannot change, a save waits, and the mode shown is the one in the file", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml);
	const source: Config = {
		...envYaml.read(),
		env: "staging",
		account_id: "000000000001",
	};
	writeFileSync(envYaml.path("staging"), yaml.dump(source), "utf8");
	try {
		const { saves } = watchServer(page);
		let release = () => {};
		await page.route("**/configure-cross-account-ecr", async (route) => {
			await new Promise<void>((resolve) => {
				release = resolve;
			});
			// The server ends with another mode than the page had.
			change(envYaml, (config) => {
				config.ecr_strategy = "local";
			});
			await route.fulfill({ status: 500, json: { error: "half way" } });
		});
		await app.open("dev");
		await openPanel(page, app, "Amazon ECR", "Settings");
		const create = page.getByRole("radio", { name: /Create ECR Repository/ });
		const cross = page.getByRole("radio", { name: /Use Cross-Account ECR/ });
		await cross.click();
		const sent = page.waitForRequest("**/configure-cross-account-ecr");
		await page
			.getByRole("combobox", { name: "Select ECR Source Environment" })
			.selectOption("staging");
		await sent;
		await expect(create).toBeDisabled();
		await expect(cross).toBeDisabled();

		// Another panel, and back: the request still runs.
		await openPanel(page, app, "Backend service", "Settings");
		await healthEndpoint(page).fill("/ready");
		await openPanel(page, app, "Amazon ECR", "Settings");
		await expect(create).toBeDisabled();
		await expect(page.getByText("Saving configuration...")).toBeVisible();
		expect(saves.length).toBe(1);
		expect(backend(envYaml).backend_health_endpoint).toBeUndefined();

		release();
		await expect
			.poll(() => backend(envYaml).backend_health_endpoint)
			.toBe("/ready");
		expect(envYaml.read().ecr_strategy).toBe("local");
		await expect(create).toBeEnabled();
		await expect(create).toBeChecked();
		await expect
			.poll(() => saves.map((save) => save.status))
			.toEqual([200, 200]);
		await expect(notices(page)).toHaveCount(0);
	} finally {
		rmSync(envYaml.path("staging"), { force: true });
	}
});

test("GitHub OIDC check · what it records in the file stays, and the next edit meets no conflict", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml);
	const { saves } = watchServer(page);
	// AWS is out of reach here, so the test records the answer as the server does.
	await page.route("**/api/environments/github-oidc-status", async (route) => {
		expect(backend(envYaml).enable_github_oidc).toBe(true);
		change(envYaml, (config) => {
			config.workload.github_oidc_create_provider = false;
		});
		await route.fulfill({
			json: {
				exists: true,
				owned_by_this_env: false,
				create_provider: false,
				changed: true,
				summary: "Another project owns the provider.",
			},
		});
	});
	await app.open();
	await openPanel(page, app, "GitHub Actions", "Settings");
	await page.getByRole("switch", { name: "Enable GitHub OIDC" }).click();
	await expect
		.poll(() => backend(envYaml).github_oidc_create_provider)
		.toBe(false);

	await openPanel(page, app, "Backend service", "Settings");
	await healthEndpoint(page).fill("/ready");
	await expect
		.poll(() => backend(envYaml).backend_health_endpoint)
		.toBe("/ready");
	expect(backend(envYaml)).toMatchObject({
		enable_github_oidc: true,
		github_oidc_create_provider: false,
	});
	expect(saves.every((save) => save.status === 200)).toBe(true);
	await expect(notices(page)).toHaveCount(0);
});
