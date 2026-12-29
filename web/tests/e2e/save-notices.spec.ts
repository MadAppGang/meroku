import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import type { Locator, Page } from "@playwright/test";
import { openPanel } from "./support/config-editors";
import { expect, test } from "./support/harness";

const services = `services:
  - name: api
    container_port: 8080
  # Owned by the billing team
  - name: worker # nightly invoices
    # Ask before you change the port
    container_port: 9090
`;

function notice(page: Page, title: string | RegExp): Locator {
	return page.getByRole("listitem").filter({ hasText: title });
}

test("Service deletion · its notes in the YAML are shown with the backup until the notice is closed", async ({
	page,
	app,
	envYaml,
}) => {
	const before = envYaml.text().replace("services: []\n", services);
	expect(before).toContain("nightly invoices");
	writeFileSync(envYaml.path(), before, "utf8");
	await app.open();
	await openPanel(page, app, "worker", "Settings");
	page.on("dialog", (dialog) => dialog.accept());
	await page.getByRole("button", { name: "Delete", exact: true }).click();

	const lost = notice(
		page,
		"Your notes on the removed settings are no longer in the file",
	);
	await expect(lost).toBeVisible();
	const notes = lost.getByRole("list", { name: "Removed notes" });
	await expect(notes).toContainText("nightly invoices");
	await expect(notes).toContainText("Ask before you change the port");
	await expect(notes).not.toContainText("#");

	await expect(lost).toContainText("A copy with them is in backup/");
	const backup = (await lost.locator("code").textContent()) ?? "";
	const copy = path.join(path.dirname(envYaml.path()), backup);
	expect(readFileSync(copy, "utf8")).toBe(before);
	expect(envYaml.text()).not.toContain("nightly invoices");

	// The canvas does not show through it, and it is inside the window.
	await expect(lost).not.toHaveCSS("background-color", "rgba(0, 0, 0, 0)");
	await expect(lost).toBeInViewport({ ratio: 1 });

	// "Configuration saved" goes by itself; the notice does not.
	await expect(page.getByText("Configuration saved")).toBeHidden();
	await page.waitForTimeout(5_000);
	await expect(lost).toBeVisible();
	await lost.getByRole("button", { name: "Close toast" }).click();
	await expect(lost).toBeHidden();
});

test("Service deletion · without notes in the YAML there is no notice", async ({
	page,
	app,
	envYaml,
}) => {
	writeFileSync(
		envYaml.path(),
		envYaml.text().replace("services: []\n", services.replace(/ *#.*/g, "")),
		"utf8",
	);
	await app.open();
	await openPanel(page, app, "worker", "Settings");
	page.on("dialog", (dialog) => dialog.accept());
	await page.getByRole("button", { name: "Delete", exact: true }).click();
	await expect(page.getByText("Configuration saved")).toBeVisible();
	await expect(notice(page, "Your notes")).toHaveCount(0);
});

test("Refused save · the page shows the reason until a later save works", async ({
	page,
	app,
	envYaml,
}) => {
	const services = (names: string[]) =>
		names.map((n) => `  - name: ${n}\n    container_port: 8080\n`).join("");
	const text = envYaml
		.text()
		.replace("services: []\n", `services:\n${services(["api", "worker"])}`);
	writeFileSync(envYaml.path(), text, "utf8");
	await app.open();
	page.on("dialog", (dialog) => dialog.accept());

	// Somebody breaks the file in a text editor while the page is open.
	const broken = `${text}workload: {}\n`;
	writeFileSync(envYaml.path(), broken, "utf8");
	const answer = page.waitForResponse("**/api/environment/update**");
	await openPanel(page, app, "worker", "Settings");
	await page.getByRole("button", { name: "Delete", exact: true }).click();
	expect((await answer).ok()).toBe(false);

	const shown = notice(page, "Your change to dev was not saved");
	await expect(shown).toContainText(
		"The file of dev was changed elsewhere, and this page cannot load it: duplicated mapping key",
	);
	// Not the lines of the file around the error.
	await expect(shown).not.toContainText("scheduled_tasks");
	expect(envYaml.text()).toBe(broken);
	await expect(page.getByText("Failed to save configuration")).toBeHidden();
	await page.waitForTimeout(2_000);
	await expect(shown).toBeVisible();

	writeFileSync(envYaml.path(), text, "utf8");
	await openPanel(page, app, "api", "Settings");
	await page.getByRole("button", { name: "Delete", exact: true }).click();
	await expect(page.getByText("Configuration saved")).toBeVisible();
	await expect(shown).toBeHidden();
	expect(envYaml.read().services).toEqual([]);
});
