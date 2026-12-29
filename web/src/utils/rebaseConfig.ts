type Fields = Record<string, unknown>;

/** Both sides changed the same setting, to different values. */
class SettingClash extends Error {}

function isFields(value: unknown): value is Fields {
	return value !== null && typeof value === "object" && !Array.isArray(value);
}

function keysOf(...values: (Fields | readonly unknown[])[]): string[] {
	return [...new Set(values.flatMap((value) => Object.keys(value)))];
}

/** Whether two YAML values are equal. The order of the keys of a map does not count. */
export function sameValue(a: unknown, b: unknown): boolean {
	if (Object.is(a, b)) return true;
	if (Array.isArray(a) && Array.isArray(b)) {
		return a.length === b.length && a.every((item, i) => sameValue(item, b[i]));
	}
	return (
		isFields(a) &&
		isFields(b) &&
		keysOf(a, b).every((key) => sameValue(a[key], b[key]))
	);
}

/**
 * `current` with the changes that lead from `base` to `edited`. Maps are
 * compared key by key; a list is one value, because the place of an entry can
 * mean something. Undefined when `current` has another value for something that
 * `edited` changed too.
 */
export function rebaseConfig<T>(base: T, edited: T, current: T): T | undefined {
	try {
		return rebase(base, edited, current) as T;
	} catch (error) {
		if (error instanceof SettingClash) return undefined;
		throw error;
	}
}

function rebase(base: unknown, edited: unknown, current: unknown): unknown {
	if (sameValue(edited, base)) return current;
	if (sameValue(current, base) || sameValue(current, edited)) return edited;
	const was = base ?? {};
	if (!isFields(was) || !isFields(edited) || !isFields(current)) {
		throw new SettingClash();
	}
	const result: Fields = {};
	for (const key of keysOf(current, edited)) {
		const value = rebase(was[key], edited[key], current[key]);
		if (value !== undefined) result[key] = value;
	}
	return result;
}
