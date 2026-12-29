import { openPanel, seed } from "./support/config-editors";
import { expect, test } from "./support/harness";

test("Postgres · a project with a hyphen shows the database name that is created", async ({
	page,
	app,
	envYaml,
}) => {
	seed(envYaml, {
		project: "my-web-shop",
		postgres: { enabled: true, engine_version: "16" },
	});
	await app.open();

	await openPanel(page, app, "PostgreSQL Database", "Connection");
	await expect(
		page.getByText("Value: my_web_shop", { exact: true }),
	).toBeVisible();
	await page
		.getByRole("button", { name: "Settings", exact: true })
		.last()
		.click();
	await expect(page.getByText("Default: my_web_shop")).toBeVisible();

	for (const workload of ["Backend service", "api"]) {
		await openPanel(page, app, workload, "Env Vars");
		await expect(
			page.getByText("my_web_shop", { exact: true }).first(),
			`PG_DATABASE_NAME of ${workload}`,
		).toBeVisible();
	}
});
