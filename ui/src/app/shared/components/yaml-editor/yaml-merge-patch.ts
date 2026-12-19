import * as jsYaml from 'js-yaml';

const jsonMergePatch = require('json-merge-patch');

function deepClone<T>(input: T): T {
    return JSON.parse(JSON.stringify(input)) as T;
}

// js-yaml folds strings longer than 80 characters by default (into `>` or `>-` blocks),
// which makes long values such as JVM options look split across lines.
const dumpOptions: jsYaml.DumpOptions = {lineWidth: -1};

// toYaml renders a value as YAML for display, keeping long strings on a single line.
export function toYaml(input: unknown): string {
    return jsYaml.dump(input, dumpOptions);
}

export function cloneAndDumpYaml<T>(input: T): {snapshot: T; yaml: string} {
    const snapshot = deepClone(input);
    return {snapshot, yaml: toYaml(snapshot)};
}

export function dumpYaml(input: unknown): string {
    return input ? toYaml(input) : '';
}

export function buildYamlMergePatch(base: unknown, yamlText: string): object {
    const updated = jsYaml.load(yamlText);
    return jsonMergePatch.generate(base, updated) || {};
}

export function isEmptyPatch(patch: object | null): boolean {
    return !patch || Object.keys(patch).length === 0;
}
