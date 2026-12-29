import { describe, expect, test } from "bun:test";
import { rebaseConfig, sameValue } from "./rebaseConfig";

describe("sameValue", () => {
	test("does not look at the order of keys, and does at the order of a list", () => {
		expect(sameValue({ a: 1, b: { c: [1] } }, { b: { c: [1] }, a: 1 })).toBe(
			true,
		);
		expect(sameValue([1, 2], [2, 1])).toBe(false);
		expect(sameValue([1], [1, 2])).toBe(false);
	});

	test("tells an absent key, null, an empty map and an empty list apart", () => {
		const values = [undefined, null, {}, [], "", 0, false];
		for (const [i, a] of values.entries()) {
			for (const [j, b] of values.entries()) {
				expect(sameValue({ a }, { a: b })).toBe(i === j);
			}
		}
	});
});

describe("rebaseConfig", () => {
	const base = {
		region: "us-east-1",
		postgres: { enabled: true, deletion_protection: false },
		workload: { port: 8080, env: { LOG_LEVEL: "info" } } as Record<
			string,
			unknown
		>,
		services: [{ name: "api", cpu: 256 }],
	};

	test("keeps both sides when they changed different settings of one section", () => {
		const edited = { ...base, workload: { port: 8080, env: { A: "1" } } };
		const current = {
			...base,
			postgres: { enabled: true, deletion_protection: true },
			workload: { port: 9090, env: { LOG_LEVEL: "info", B: "2" } },
		};
		expect(rebaseConfig<unknown>(base, edited, current)).toEqual({
			...base,
			postgres: { enabled: true, deletion_protection: true },
			workload: { port: 9090, env: { A: "1", B: "2" } },
		});
	});

	test("takes a list from the one side that changed it", () => {
		const added = [...base.services, { name: "worker", cpu: 512 }];
		const other = { ...base, region: "eu-west-1" };
		expect(rebaseConfig(base, { ...base, services: added }, other)).toEqual({
			...other,
			services: added,
		});
		expect(rebaseConfig(base, other, { ...base, services: added })).toEqual({
			...other,
			services: added,
		});
	});

	test("accepts the same change made on both sides", () => {
		const edited = { ...base, region: "eu-west-1" };
		expect(rebaseConfig(base, edited, { ...edited })).toEqual(edited);
	});

	test("both sides may add the same section with different keys", () => {
		expect(
			rebaseConfig<unknown>({}, { sqs: { a: 1 } }, { sqs: { b: 2 } }),
		).toEqual({ sqs: { a: 1, b: 2 } });
	});

	test("has no answer when both sides changed one setting", () => {
		const cases: [unknown, unknown, unknown][] = [
			[{ a: 1 }, { a: 2 }, { a: 3 }],
			// One removed what the other changed.
			[{ a: { b: 1 } }, {}, { a: { b: 2 } }],
			[{ a: { b: 1 } }, { a: { b: 2 } }, {}],
			// Two entries of one list.
			[{ a: [1, 2] }, { a: [9, 2] }, { a: [1, 9] }],
		];
		for (const [was, edited, current] of cases) {
			expect(rebaseConfig(was, edited, current)).toBeUndefined();
		}
	});
});
