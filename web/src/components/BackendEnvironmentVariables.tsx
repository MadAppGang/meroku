import { Check, Edit2, Lock, Plus, Settings, Trash2, X } from "lucide-react";
import { useId, useState } from "react";
import type { AccountInfo } from "../api/infrastructure";
import type { YamlInfrastructureConfig } from "../types/yamlConfig";
import { databaseName } from "../utils/databaseName";
import { reservedBackendEnvError } from "../utils/reservedEnv";
import { Button } from "./ui/button";
import {
	Card,
	CardContent,
	CardDescription,
	CardHeader,
	CardTitle,
} from "./ui/card";
import { Input } from "./ui/input";
import { Label } from "./ui/label";

interface BackendEnvironmentVariablesProps {
	config: YamlInfrastructureConfig;
	accountInfo?: AccountInfo;
	onConfigChange?: (config: Partial<YamlInfrastructureConfig>) => void;
}

export function BackendEnvironmentVariables({
	config,
	accountInfo,
	onConfigChange,
}: BackendEnvironmentVariablesProps) {
	const uid = useId();
	const [editingPort, setEditingPort] = useState(false);
	const [portValue, setPortValue] = useState(
		config.workload?.backend_image_port?.toString() || "8080",
	);
	const [customVars, setCustomVars] = useState(() => {
		const envVars = config.workload?.backend_env_variables;
		return envVars && typeof envVars === "object" ? envVars : {};
	});
	const [newVarName, setNewVarName] = useState("");
	const [newVarValue, setNewVarValue] = useState("");
	const [editingVar, setEditingVar] = useState<string | null>(null);
	const [editingVarValue, setEditingVarValue] = useState("");
	const newVarNameError = newVarName
		? reservedBackendEnvError(config, newVarName)
		: null;

	// Calculate the API domain URL with proper environment prefix
	const getApiDomainUrl = () => {
		const isALBEnabled = config.alb?.enabled === true;

		// If ALB is enabled and ALB domain is set, use ALB domain
		if (isALBEnabled && config.workload?.backend_alb_domain_name) {
			return config.workload.backend_alb_domain_name;
		}
		// Otherwise, construct from domain config (API Gateway path, matching nodeStateMapping.ts logic)
		if (config.domain?.enabled && config.domain?.domain_name) {
			const baseDomain = config.domain.domain_name;
			const apiPrefix = config.domain.api_domain_prefix || "api";
			const addEnvPrefix = config.domain.add_env_domain_prefix ?? true;
			const envPrefix = addEnvPrefix ? `${config.env}.` : "";
			return `${apiPrefix}.${envPrefix}${baseDomain}`;
		}
		return "";
	};

	// Automatic environment variables (infrastructure-derived)
	const automaticEnvVars = [
		{
			name: "PG_DATABASE_HOST",
			value: `${config.project}-${config.env}-rds.${config.region}.rds.amazonaws.com`,
			description: "RDS Instance Endpoint",
		},
		{
			name: "PG_DATABASE_USERNAME",
			value: config.postgres?.username || "postgres",
			description: "Database Username",
		},
		{
			name: "PG_DATABASE_NAME",
			value: databaseName(config),
			description: "Database Name",
		},
		{
			name: "AWS_S3_BUCKET",
			value: `${config.project}-backend-${config.env}${config.workload?.bucket_postfix ? `-${config.workload.bucket_postfix}` : ""}`,
			description: "S3 Bucket for Backend",
		},
		{ name: "AWS_REGION", value: config.region, description: "AWS Region" },
		{
			name: "URL",
			value: getApiDomainUrl(),
			description: "API Domain URL",
		},
		{
			name: "SQS_QUEUE_URL",
			value: `https://sqs.${config.region}.amazonaws.com/${accountInfo?.accountId || config.ecr_account_id || "<ACCOUNT_ID>"}/${config.project}-${config.env}-${config.sqs?.name || "queue"}`,
			description: "SQS Queue URL",
		},
		{
			name: "AWS_QUEUE_URL",
			value: `https://sqs.${config.region}.amazonaws.com/${accountInfo?.accountId || config.ecr_account_id || "<ACCOUNT_ID>"}/${config.project}-${config.env}-${config.sqs?.name || "queue"}`,
			description: "SQS Queue URL (Alias)",
		},
	];

	// Configurable environment variables
	const configurableEnvVars = [
		{
			name: "PORT",
			value: portValue,
			description: "Application Port",
			editable: true,
		},
	];

	const handleAddCustomVar = () => {
		if (newVarName && newVarValue && !newVarNameError) {
			const updatedVars = {
				...customVars,
				[newVarName]: newVarValue,
			};

			setCustomVars(updatedVars);
			setNewVarName("");
			setNewVarValue("");

			// Update the config
			if (onConfigChange) {
				onConfigChange({
					workload: {
						backend_env_variables: updatedVars,
					},
				});
			}
		}
	};

	const handleDeleteCustomVar = (name: string) => {
		const updatedVars = { ...customVars };
		delete updatedVars[name];

		setCustomVars(updatedVars);

		// Update the config
		if (onConfigChange) {
			onConfigChange({
				workload: {
					backend_env_variables: updatedVars,
				},
			});
		}
	};

	const handleEditCustomVar = (name: string, newValue: string) => {
		const updatedVars = {
			...customVars,
			[name]: newValue,
		};

		setCustomVars(updatedVars);
		setEditingVar(null);

		// Update the config
		if (onConfigChange) {
			onConfigChange({
				workload: {
					backend_env_variables: updatedVars,
				},
			});
		}
	};

	return (
		<div className="space-y-4">
			{/* Automatic Environment Variables */}
			<Card>
				<CardHeader>
					<CardTitle className="flex items-center gap-2">
						<Lock className="w-4 h-4" />
						Automatic Environment Variables
					</CardTitle>
					<CardDescription>
						Variables automatically derived from infrastructure configuration
					</CardDescription>
				</CardHeader>
				<CardContent>
					<div className="space-y-2">
						{automaticEnvVars.map((envVar) => (
							<div key={envVar.name} className="p-2 bg-gray-800 rounded-lg">
								<code className="text-xs font-mono text-blue-400">
									{envVar.name}
								</code>
								<div className="text-xs text-gray-300 font-mono break-all mt-1">
									{envVar.value}
								</div>
								<p className="text-xs text-gray-500 mt-1">
									{envVar.description}
								</p>
							</div>
						))}
					</div>
				</CardContent>
			</Card>

			{/* Configurable Environment Variables */}
			<Card>
				<CardHeader>
					<CardTitle className="flex items-center gap-2">
						<Settings className="w-4 h-4" />
						Configurable Environment Variables
					</CardTitle>
					<CardDescription>Variables you can modify</CardDescription>
				</CardHeader>
				<CardContent>
					<div className="space-y-2">
						{configurableEnvVars.map((envVar) => (
							<div key={envVar.name} className="p-2 bg-gray-800 rounded-lg">
								<div className="flex items-center justify-between">
									<code className="text-xs font-mono text-orange-400">
										{envVar.name}
									</code>
									{envVar.editable && (
										<Button
											size="sm"
											variant="ghost"
											onClick={() => setEditingPort(true)}
											className="h-5 w-5 p-0"
										>
											<Edit2 className="w-3 h-3" />
										</Button>
									)}
								</div>
								{editingPort && envVar.name === "PORT" ? (
									<div className="mt-1">
										<Input
											type="text"
											value={portValue}
											onChange={(e: React.ChangeEvent<HTMLInputElement>) =>
												setPortValue(e.target.value)
											}
											className="w-full h-6 text-xs"
										/>
										<div className="flex items-center gap-1 mt-1">
											<Button
												size="sm"
												variant="ghost"
												onClick={() => setEditingPort(false)}
												className="h-5 w-5 p-0"
											>
												<Check className="w-3 h-3" />
											</Button>
											<Button
												size="sm"
												variant="ghost"
												onClick={() => {
													setPortValue(
														config.workload?.backend_image_port?.toString() ||
															"8080",
													);
													setEditingPort(false);
												}}
												className="h-5 w-5 p-0"
											>
												<X className="w-3 h-3" />
											</Button>
										</div>
									</div>
								) : (
									<div className="text-xs text-gray-300 font-mono mt-1">
										{envVar.value}
									</div>
								)}
								<p className="text-xs text-gray-500 mt-1">
									{envVar.description}
								</p>
							</div>
						))}
					</div>
				</CardContent>
			</Card>

			{/* Custom Environment Variables */}
			<Card>
				<CardHeader>
					<CardTitle>Custom Environment Variables</CardTitle>
					<CardDescription>Add your own environment variables</CardDescription>
				</CardHeader>
				<CardContent>
					<div className="space-y-3">
						{Object.entries(customVars).map(([name, value]) => {
							const nameError = reservedBackendEnvError(config, name);
							return (
								<div key={name} className="p-2 bg-gray-800 rounded">
									<div className="flex items-center justify-between">
										<code className="text-xs font-mono text-green-400">
											{name}
										</code>
										<div className="flex items-center gap-1">
											<Button
												size="sm"
												variant="ghost"
												onClick={() => {
													setEditingVar(name);
													setEditingVarValue(value);
												}}
												className="h-5 w-5 p-0"
											>
												<Edit2 className="w-3 h-3" />
											</Button>
											<Button
												size="sm"
												variant="ghost"
												onClick={() => handleDeleteCustomVar(name)}
												className="h-5 w-5 p-0 text-red-400 hover:text-red-300"
											>
												<Trash2 className="w-3 h-3" />
											</Button>
										</div>
									</div>
									{editingVar === name ? (
										<div className="mt-1">
											<Input
												type="text"
												value={editingVarValue}
												onChange={(e: React.ChangeEvent<HTMLInputElement>) =>
													setEditingVarValue(e.target.value)
												}
												className="w-full h-6 text-xs"
											/>
											<div className="flex items-center gap-1 mt-1">
												<Button
													size="sm"
													variant="ghost"
													onClick={() =>
														handleEditCustomVar(name, editingVarValue)
													}
													className="h-5 w-5 p-0"
												>
													<Check className="w-3 h-3" />
												</Button>
												<Button
													size="sm"
													variant="ghost"
													onClick={() => setEditingVar(null)}
													className="h-5 w-5 p-0"
												>
													<X className="w-3 h-3" />
												</Button>
											</div>
										</div>
									) : (
										<div className="text-xs text-gray-300 font-mono mt-1">
											{value}
										</div>
									)}
									{nameError && (
										<p className="mt-1 text-xs text-danger" role="alert">
											{nameError} Remove it here; generate refuses it.
										</p>
									)}
								</div>
							);
						})}

						{/* Add new variable form */}
						<div className="border-t border-gray-700 pt-3">
							<div className="grid grid-cols-2 gap-2">
								<div>
									<Label
										htmlFor={`${uid}-new-var-name`}
										className="text-xs text-gray-400"
									>
										Variable Name
									</Label>
									<Input
										id={`${uid}-new-var-name`}
										type="text"
										placeholder="VARIABLE_NAME"
										value={newVarName}
										onChange={(e: React.ChangeEvent<HTMLInputElement>) =>
											setNewVarName(
												e.target.value
													.toUpperCase()
													.replace(/[^A-Z0-9_]/g, "_"),
											)
										}
										aria-invalid={newVarNameError !== null}
										aria-describedby={
											newVarNameError ? `${uid}-new-var-name-error` : undefined
										}
										className="mt-1"
									/>
								</div>
								<div>
									<Label
										htmlFor={`${uid}-new-var-value`}
										className="text-xs text-gray-400"
									>
										Value
									</Label>
									<Input
										id={`${uid}-new-var-value`}
										type="text"
										placeholder="value"
										value={newVarValue}
										onChange={(e: React.ChangeEvent<HTMLInputElement>) =>
											setNewVarValue(e.target.value)
										}
										className="mt-1"
									/>
								</div>
							</div>
							{newVarNameError && (
								<p
									id={`${uid}-new-var-name-error`}
									className="mt-1 text-xs text-danger"
									role="alert"
								>
									{newVarNameError}
								</p>
							)}
							<Button
								onClick={handleAddCustomVar}
								disabled={
									!newVarName || !newVarValue || newVarNameError !== null
								}
								className="mt-2 w-full"
								size="sm"
							>
								<Plus className="w-4 h-4 mr-2" />
								Add Variable
							</Button>
						</div>
					</div>
				</CardContent>
			</Card>
		</div>
	);
}
