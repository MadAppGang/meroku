import { describe, expect, test } from "bun:test";
import type { YamlInfrastructureConfig } from "../types/yamlConfig";
import { databaseName } from "./databaseName";
import { nodeStateMapping } from "./nodeStateMapping";

describe("databaseName", () => {
	test("is dbname as it is written", () => {
		expect(
			databaseName({
				project: "my-shop",
				postgres: { enabled: true, dbname: "shop-live" },
			}),
		).toBe("shop-live");
	});

	test("is the project with underscores for every hyphen without a dbname", () => {
		expect(
			databaseName({
				project: "my-web-shop",
				postgres: { enabled: true, dbname: "" },
			}),
		).toBe("my_web_shop");
		expect(databaseName({ project: "shop" })).toBe("shop");
	});

	test("is what the Postgres node holds", () => {
		const node = nodeStateMapping.find((n) => n.type === "postgres");
		const config = {
			project: "my-shop",
			postgres: { enabled: true },
		} as YamlInfrastructureConfig;
		expect(node?.properties?.(config).dbname).toBe("my_shop");
	});
});
