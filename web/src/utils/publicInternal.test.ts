import { expect, test } from "bun:test";
import type { YamlInfrastructureConfig } from "../types/yamlConfig";
import { removeGatewayProblems, serviceGatewayProblem } from "./optionalParts";

// Both settings panels must warn when removing the gateway would cut off public access.
for (const enabled of [false, true]) {
	test(`public_internal gateway removal with ALB enabled=${enabled}`, () => {
		const config = {
			project: "example",
			env: "dev",
			region: "us-east-1",
			is_prod: false,
			alb: { enabled, remove_api_gateway: true },
			services: [{ name: "orders", network_access: "public_internal" }],
		} as YamlInfrastructureConfig;
		const message =
			'Service "orders" has Network Access "Public and internal", but nothing would make it public. Set it to Internal, which keeps calls from your other services, or None.';
		expect(serviceGatewayProblem(config, config.services![0]!)).toBe(
			enabled ? null : message,
		);
		expect(removeGatewayProblems(config)).toEqual(enabled ? [] : [message]);
	});
}
