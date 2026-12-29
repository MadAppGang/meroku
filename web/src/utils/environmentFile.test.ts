import { describe, expect, test } from "bun:test";
import * as yaml from "js-yaml";
import { ConfigChangedError } from "../api/infrastructure";
import type { YamlInfrastructureConfig } from "../types/yamlConfig";
import { EnvironmentFile } from "./environmentFile";

type Config = Record<string, unknown>;

/** A server with one file that checks the digest, as meroku does. */
function fakeServer(initial: Config) {
	let text = yaml.dump(initial);
	let version = 1;
	let held: Promise<void> | null = null;
	const server = {
		saves: [] as { digest: string; config: Config; accepted: boolean }[],
		running: 0,
		mostRunning: 0,
		/** Called when a read arrives, before it is answered. */
		onRead: () => {},
		/** Called when a save arrives, before its digest is checked. */
		onWrite: () => {},
		failure: null as Error | null,
		config: () => yaml.load(text) as Config,
		digest: () => `v${version}`,
		/** Another writer replaces keys of the file. */
		change(keys: Config) {
			text = yaml.dump({ ...server.config(), ...keys });
			version++;
		},
		setText(next: string) {
			text = next;
			version++;
		},
		/** Makes saves wait until the function it returns is called. */
		hold() {
			let release = () => {};
			held = new Promise((resolve) => {
				release = resolve;
			});
			return () => {
				held = null;
				release();
			};
		},
		async read() {
			const answer = { content: text, digest: server.digest() };
			server.onRead();
			await Promise.resolve();
			return answer;
		},
		async write(_: string, content: string, digest: string) {
			server.running++;
			server.mostRunning = Math.max(server.mostRunning, server.running);
			try {
				await (held ?? Promise.resolve());
				if (server.failure) throw server.failure;
				server.onWrite();
				const accepted = digest === server.digest();
				const config = yaml.load(content) as Config;
				server.saves.push({ digest, config, accepted });
				if (!accepted) throw new ConfigChangedError("changed");
				if (text !== content) version++;
				text = content;
				return { digest: server.digest() };
			} finally {
				server.running--;
			}
		},
	};
	return server;
}

/** A page that shows one environment and edits what it shows. */
function openPage(server: ReturnType<typeof fakeServer>, name = "dev") {
	const page = {
		config: {} as Config,
		revision: 0,
		events: [] as string[],
		errors: [] as string[],
	};
	const file = new EnvironmentFile(name, server, {
		show: (_, config, changedElsewhere) => {
			page.config = config as unknown as Config;
			if (changedElsewhere) page.revision++;
		},
		saving: () => {},
		saved: () => page.events.push("saved"),
		saveFailed: (_, error) => {
			page.events.push("failed");
			page.errors.push(String(error));
		},
		savedWithOtherChange: () => page.events.push("other change"),
		droppedForOtherChange: () => page.events.push("dropped"),
	});
	const edit = (keys: Config) => {
		page.config = { ...page.config, ...keys };
		return file.save(page.config as unknown as YamlInfrastructureConfig);
	};
	return { page, file, edit };
}

const initial = { region: "us-east-1", port: 8080, services: ["api"] };

describe("EnvironmentFile", () => {
	test("a save sends the digest of the load, and the next one that of the save", async () => {
		const server = fakeServer(initial);
		const { page, file, edit } = openPage(server);
		await file.load();
		await edit({ port: 1 });
		await edit({ port: 2 });
		expect(server.saves.map((s) => s.digest)).toEqual(["v1", "v2"]);
		expect(server.config()).toEqual({ ...initial, port: 2 });
		expect(page.events).toEqual(["saved", "saved"]);
		expect(page.revision).toBe(0);
	});

	test("saves run one after another, and only the latest config waits", async () => {
		const server = fakeServer(initial);
		const { page, file, edit } = openPage(server);
		await file.load();
		const release = server.hold();
		const saves = [edit({ port: 1 })];
		// Until the first save has reached the server.
		await new Promise((resolve) => setTimeout(resolve, 1));
		saves.push(edit({ port: 2 }), edit({ port: 3 }), edit({ port: 4 }));
		release();
		await Promise.all(saves);
		expect(server.saves.map((s) => s.config.port)).toEqual([1, 4]);
		expect(server.saves.every((s) => s.accepted)).toBe(true);
		expect(server.mostRunning).toBe(1);
		expect(page.events).toEqual(["saved", "saved"]);
	});

	test("a removed setting is absent from the file", async () => {
		const server = fakeServer(initial);
		const { file, edit } = openPage(server);
		await file.load();
		await edit({ port: undefined });
		expect(server.config()).toEqual({ region: "us-east-1", services: ["api"] });
	});

	test("a change elsewhere to other settings is kept, and both are shown", async () => {
		const server = fakeServer(initial);
		const { page, file, edit } = openPage(server);
		await file.load();
		server.change({ region: "eu-west-1" });
		await edit({ port: 1 });
		const both = { ...initial, region: "eu-west-1", port: 1 };
		expect(server.config()).toEqual(both);
		expect(page.config).toEqual(both);
		expect(page.events).toEqual(["saved", "other change"]);
		expect(page.revision).toBe(1);
		await edit({ port: 2 });
		expect(server.saves.map((s) => s.accepted)).toEqual([false, true, true]);
	});

	test("a change elsewhere to the same setting wins, and the page says so once", async () => {
		const server = fakeServer(initial);
		const { page, file, edit } = openPage(server);
		await file.load();
		server.change({ services: ["api", "worker"] });
		await edit({ services: [] });
		expect(server.saves.length).toBe(1);
		expect(server.config().services).toEqual(["api", "worker"]);
		expect(page.config).toEqual(server.config());
		expect(page.events).toEqual(["dropped"]);
		expect(page.revision).toBe(1);
		await edit({ services: [] });
		expect(server.config().services).toEqual([]);
		expect(page.events).toEqual(["dropped", "saved"]);
	});

	test("a change made while the page reads the file again is not lost", async () => {
		const server = fakeServer(initial);
		const { page, file, edit } = openPage(server);
		await file.load();
		server.change({ region: "eu-west-1" });
		let typed: Promise<void> | undefined;
		server.onRead = () => {
			typed ??= edit({ port: 12 });
		};
		await edit({ port: 1 });
		await typed;
		expect(server.config()).toEqual({
			...initial,
			region: "eu-west-1",
			port: 12,
		});
		expect(page.config).toEqual(server.config());
	});

	test("a writer that keeps changing the file does not make a save go on forever", async () => {
		const server = fakeServer(initial);
		const { page, file, edit } = openPage(server);
		await file.load();
		let other = 0;
		server.onWrite = () => server.change({ region: `other-${++other}` });
		await edit({ port: 1 });
		expect(server.saves.length).toBe(2);
		expect(page.events).toEqual(["dropped"]);
		expect(page.config).toEqual({ ...initial, region: "other-2" });
		expect(server.config()).toEqual(page.config);
	});

	test("a failed save stays on the page, and the next one has it too", async () => {
		const server = fakeServer(initial);
		const { page, file, edit } = openPage(server);
		await file.load();
		server.failure = new Error("the disk is full");
		await edit({ port: 1 });
		expect(page.errors).toEqual(["Error: the disk is full"]);
		expect(page.config.port).toBe(1);
		server.failure = null;
		server.change({ services: [] });
		await edit({ region: "eu-west-1" });
		expect(server.config()).toEqual({
			region: "eu-west-1",
			port: 1,
			services: [],
		});
	});

	test("a changed file that cannot be read is an error, and nothing is written", async () => {
		const server = fakeServer(initial);
		const { page, file, edit } = openPage(server);
		await file.load();
		server.setText("a: 1\na: 2\n");
		await edit({ port: 1 });
		expect(page.events).toEqual(["failed"]);
		expect(page.errors[0]).toContain("duplicated mapping key");
		expect(server.saves.map((s) => s.accepted)).toEqual([false]);
	});

	test("a save that arrived although its answer was lost is no change elsewhere", async () => {
		const server = fakeServer(initial);
		const { page, file, edit } = openPage(server);
		await file.load();
		server.change({ port: 1 });
		await edit({ port: 1 });
		expect(page.events).toEqual(["saved"]);
		expect(page.revision).toBe(0);
	});

	describe("a request with which the server changes the file", () => {
		test("is sent after the saves, and leaves the page with the new file and digest", async () => {
			const server = fakeServer(initial);
			const { page, file, edit } = openPage(server);
			await file.load();
			edit({ port: 1 });
			const answer = await file.changeOnServer(async () => {
				expect(server.config().port).toBe(1);
				server.change({ provider: false });
				return "done";
			});
			expect(answer).toBe("done");
			expect(page.config).toEqual({ ...initial, port: 1, provider: false });
			await edit({ port: 2 });
			expect(server.config()).toEqual({ ...initial, port: 2, provider: false });
			expect(server.saves.every((s) => s.accepted)).toBe(true);
			expect(page.events).toEqual(["saved", "saved"]);
			expect(page.revision).toBe(0);
		});

		test("does not count as a change elsewhere for an edit made meanwhile", async () => {
			const server = fakeServer(initial);
			const { page, file, edit } = openPage(server);
			await file.load();
			let saved: Promise<void> | undefined;
			await file.changeOnServer(async () => {
				server.change({ provider: false });
				saved = edit({ port: 1 });
			});
			await saved;
			expect(server.config()).toEqual({ ...initial, port: 1, provider: false });
			expect(page.config).toEqual(server.config());
			expect(server.saves.map((s) => s.accepted)).toEqual([true]);
			expect(page.events).toEqual(["saved"]);
			expect(page.revision).toBe(0);
		});

		test("does not undo a save made after it was sent", async () => {
			const server = fakeServer({ ...initial, strategy: "cross_account" });
			const { page, file, edit } = openPage(server);
			await file.load();
			let finish = () => {};
			const request = file.changeOnServer(async () => {
				await new Promise<void>((resolve) => {
					finish = resolve;
				});
				server.change({ strategy: "cross_account", account: "1" });
			});
			await new Promise((resolve) => setTimeout(resolve, 1));
			const saved = edit({ strategy: "local" });
			await new Promise((resolve) => setTimeout(resolve, 1));
			expect(server.saves.length).toBe(0);
			finish();
			await request;
			await saved;
			expect(server.config()).toEqual({
				...initial,
				strategy: "local",
				account: "1",
			});
			expect(page.config).toEqual(server.config());
			expect(server.saves.map((s) => s.accepted)).toEqual([true]);
		});

		test("does not stop the queue when the file cannot be read after it", async () => {
			const server = fakeServer(initial);
			const { page, file, edit } = openPage(server);
			await file.load();
			server.onRead = () => {
				server.onRead = () => {};
				throw new Error("no answer");
			};
			await file.changeOnServer(async () => server.change({ provider: false }));
			await edit({ port: 1 });
			expect(server.config()).toEqual({ ...initial, port: 1, provider: false });
			expect(page.config).toEqual(server.config());
		});

		test("leaves the page with the right digest when it fails half way", async () => {
			const server = fakeServer(initial);
			const { page, file, edit } = openPage(server);
			await file.load();
			const request = file.changeOnServer(async () => {
				server.change({ provider: false });
				throw new Error("half way");
			});
			expect(await request.catch((error) => error.message)).toBe("half way");
			await edit({ port: 1 });
			expect(server.saves.map((s) => s.accepted)).toEqual([true]);
			expect(page.events).toEqual(["saved"]);
		});
	});

	test("each environment has its own digest and its own queue", async () => {
		const servers = { dev: fakeServer(initial), prod: fakeServer(initial) };
		servers.prod.change({ region: "eu-west-1" });
		const dev = openPage(servers.dev, "dev");
		const prod = openPage(servers.prod, "prod");
		await dev.file.load();
		const release = servers.dev.hold();
		const slow = dev.edit({ port: 1 });
		await prod.file.load();
		await prod.edit({ port: 2 });
		release();
		await slow;
		expect(servers.prod.saves.map((s) => s.digest)).toEqual(["v2"]);
		expect(servers.dev.saves.map((s) => s.digest)).toEqual(["v1"]);
		expect(servers.dev.config().region).toBe("us-east-1");
	});
});
