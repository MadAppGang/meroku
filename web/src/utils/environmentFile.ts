import * as yaml from "js-yaml";
import {
	ConfigChangedError,
	type ConfigResponse,
	type ConfigSaveResult,
} from "../api/infrastructure";
import type { YamlInfrastructureConfig } from "../types/yamlConfig";
import { pruneUndefined } from "./pruneUndefined";
import { rebaseConfig, sameValue } from "./rebaseConfig";

/** Reads and writes the environment files on the server. */
export interface EnvironmentFileServer {
	read(name: string): Promise<ConfigResponse>;
	/** Throws ConfigChangedError when the file is no longer the one of `digest`. */
	write(
		name: string,
		content: string,
		digest: string,
	): Promise<ConfigSaveResult>;
}

/** Sends a request with which the server may change the environment file. */
export type ChangeOnServer = <T>(request: () => Promise<T>) => Promise<T>;

/** Sends the request and nothing else, for a panel without an environment file. */
export const sendOnly: ChangeOnServer = (request) => request();

/** The page that shows the environments. `name` is the environment. */
export interface EnvironmentFilePage {
	/**
	 * Takes `config` as the one it shows. `changedElsewhere` says that it has
	 * values of another writer, so a draft made from the old ones is out of date.
	 */
	show(
		name: string,
		config: YamlInfrastructureConfig,
		changedElsewhere: boolean,
	): void;
	saving(name: string): void;
	saved(name: string, result: ConfigSaveResult): void;
	/** The change stays on the page, and the next save has it too. */
	saveFailed(name: string, error: unknown): void;
	/** Another writer changed the file, and the change of the page is saved too. */
	savedWithOtherChange(name: string): void;
	/** Another writer changed the same settings. The change of the page is gone. */
	droppedForOtherChange(name: string): void;
}

/**
 * The file of one environment as the page knows it: what it held when it was
 * last read or saved, with the digest that names this state, and the config of
 * the page that is not saved yet. Reads, saves and requests that change the file
 * on the server go one after another.
 */
export class EnvironmentFile {
	private readonly name: string;
	private readonly server: EnvironmentFileServer;
	private readonly page: EnvironmentFilePage;

	private known: { config: YamlInfrastructureConfig; digest: string } | null =
		null;
	private unsaved: YamlInfrastructureConfig | null = null;
	private waitingSave: Promise<void> | null = null;
	private last: Promise<void> = Promise.resolve();

	constructor(
		name: string,
		server: EnvironmentFileServer,
		page: EnvironmentFilePage,
	) {
		this.name = name;
		this.server = server;
		this.page = page;
	}

	/** Reads the file and shows it, with what the page has not saved yet. */
	load(): Promise<void> {
		return this.next(async () => {
			await this.read();
		});
	}

	/**
	 * Saves the config the page shows now. While another save runs, only the
	 * latest config waits. Never rejects: the page is told the outcome.
	 */
	save(config: YamlInfrastructureConfig): Promise<void> {
		this.unsaved = pruneUndefined(config);
		// Also while it waits: it is not in the file yet.
		this.page.saving(this.name);
		this.waitingSave ??= this.next(() => {
			this.waitingSave = null;
			return this.saveUnsaved();
		});
		return this.waitingSave;
	}

	/**
	 * Sends a request with which the server may change the file itself, after the
	 * saves made so far, and reads the file again. A save made meanwhile waits and
	 * goes on top of what the server wrote, so `request` must not wait for a save,
	 * a load or another such request of this file.
	 */
	changeOnServer<T>(request: () => Promise<T>): Promise<T> {
		return this.next(async () => {
			try {
				return await request();
			} finally {
				await this.read({ ownChange: true }).catch((error) =>
					console.error("Failed to load configuration:", error),
				);
			}
		});
	}

	private next<T>(step: () => Promise<T>): Promise<T> {
		const done = this.last.then(step);
		this.last = done.then(
			() => {},
			() => {},
		);
		return done;
	}

	private async saveUnsaved(): Promise<void> {
		// A read since the save was asked for may have dropped the change.
		if (!this.unsaved) return;
		this.page.saving(this.name);
		try {
			try {
				await this.write();
			} catch (error) {
				if (!(error instanceof ConfigChangedError)) throw error;
				await this.saveAfterOtherChange();
			}
		} catch (error) {
			this.page.saveFailed(this.name, error);
		}
	}

	private async write(): Promise<void> {
		const config = this.unsaved;
		if (!config || !this.known) return;
		const content = yaml.dump(config, {
			indent: 2,
			lineWidth: -1,
			noRefs: true,
			sortKeys: false,
		});
		const result = await this.server.write(
			this.name,
			content,
			this.known.digest,
		);
		this.known = { config, digest: result.digest };
		if (this.unsaved === config) this.unsaved = null;
		this.page.saved(this.name, result);
	}

	private async saveAfterOtherChange(): Promise<void> {
		const { changedElsewhere } = await this.readAfterOtherChange();
		if (!this.unsaved) return;
		try {
			await this.write();
		} catch (error) {
			if (!(error instanceof ConfigChangedError)) throw error;
			// Somebody else is writing right now. One more try could go on forever.
			await this.readAfterOtherChange({ dropUnsaved: true });
			return;
		}
		if (changedElsewhere) this.page.savedWithOtherChange(this.name);
	}

	private async readAfterOtherChange(options?: { dropUnsaved: boolean }) {
		try {
			return await this.read(options);
		} catch (error) {
			// The first line: a YAML error also quotes the lines around it.
			const reason = (
				error instanceof Error ? error.message : String(error)
			).split("\n", 1)[0];
			throw new Error(
				`The file of ${this.name} was changed elsewhere, and this page cannot load it: ${reason}`,
			);
		}
	}

	private async read({ dropUnsaved = false, ownChange = false } = {}) {
		const { content, digest } = await this.server.read(this.name);
		const config = (yaml.load(content) ?? null) as YamlInfrastructureConfig;
		// Taken only now: the page may have changed while the server answered.
		const { known, unsaved } = this;
		const kept =
			known && unsaved && !dropUnsaved
				? rebaseConfig(known.config, unsaved, config)
				: undefined;
		const dropped = unsaved !== null && kept === undefined;
		const next = kept ?? config;
		const shown = unsaved ?? known?.config;
		const news = shown !== undefined && !sameValue(next, shown);
		this.known = { config, digest };
		this.unsaved = kept ?? null;
		// A panel stays as it is after a request it made itself.
		this.page.show(this.name, next, dropped || (news && !ownChange));
		if (dropped) this.page.droppedForOtherChange(this.name);
		return { changedElsewhere: news };
	}
}
