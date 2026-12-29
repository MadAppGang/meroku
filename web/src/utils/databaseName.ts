import type { YamlInfrastructureConfig } from "../types/yamlConfig";

/**
 * The name modules/postgres gives a database without a `dbname`: the project's
 * name, with underscores for the hyphens a database name cannot have.
 */
export function defaultDatabaseName(project: string): string {
	return project.replaceAll("-", "_");
}

/** The name of the environment's Postgres database, as modules/postgres creates it. */
export function databaseName(
	config: Pick<YamlInfrastructureConfig, "project" | "postgres">,
): string {
	return config.postgres?.dbname || defaultDatabaseName(config.project);
}
