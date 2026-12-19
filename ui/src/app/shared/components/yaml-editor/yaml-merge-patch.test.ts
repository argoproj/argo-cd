import * as jsYaml from 'js-yaml';

import {buildYamlMergePatch, cloneAndDumpYaml, dumpYaml} from './yaml-merge-patch';

describe('dumpYaml', () => {
    // https://github.com/argoproj/argo-cd/issues/8636
    const jvmOpts = '-javaagent:/opt/sonarqube/data/jmx_prometheus_javaagent.jar=8000:/opt/sonarqube/conf/prometheus-config.yaml -javaagent:./extensions/plugins/branch-plugin.jar=web';
    const values = {jvmOpts, image: {repository: 'registry.example.com/team/really/long/path/to/an/image/that/goes/past/eighty/chars'}};

    test.each([
        ['dumpYaml', () => dumpYaml(values)],
        ['cloneAndDumpYaml', () => cloneAndDumpYaml(values).yaml]
    ])('%s keeps long strings on a single line', (_, dump) => {
        const yaml = dump();

        expect(yaml).toContain(`jvmOpts: ${jvmOpts}\n`);
        expect(yaml).toContain(`repository: ${values.image.repository}\n`);
        expect(yaml).not.toContain('>-');
        expect(jsYaml.load(yaml)).toEqual(values);
    });

    test('keeps multi-line Helm values as a literal block', () => {
        // The values block from the issue: by default js-yaml folds it into a `>` block that
        // puts each long value on its own line, below its key.
        const helmValues = ['fullnameOverride: sonarqube', '', `jvmOpts: "${jvmOpts}"`, ''].join('\n');
        const app = {spec: {source: {helm: {values: helmValues}}}};

        const yaml = dumpYaml(app);

        expect(yaml).toContain('values: |\n');
        expect(yaml).toContain(`        jvmOpts: "${jvmOpts}"\n`);
        expect(yaml).not.toMatch(/: >-?\n/);
        expect(jsYaml.load(yaml)).toEqual(app);
    });
});

describe('buildYamlMergePatch', () => {
    const snapshot = {
        apiVersion: 'apps/v1',
        kind: 'Deployment',
        metadata: {
            name: 'guestbook-ui',
            resourceVersion: '100',
            annotations: {tick: '1'}
        },
        spec: {replicas: 1},
        status: {readyReplicas: 1}
    };

    test('replica-only edit omits resourceVersion and status', () => {
        const yaml = [
            'apiVersion: apps/v1',
            'kind: Deployment',
            'metadata:',
            '  name: guestbook-ui',
            '  resourceVersion: "100"',
            '  annotations:',
            '    tick: "1"',
            'spec:',
            '  replicas: 3',
            'status:',
            '  readyReplicas: 1',
            ''
        ].join('\n');

        const patch = buildYamlMergePatch(snapshot, yaml) as any;

        expect(patch.spec).toEqual({replicas: 3});
        expect(patch.metadata).toBeUndefined();
        expect(patch.status).toBeUndefined();
        expect(JSON.stringify(patch)).not.toContain('resourceVersion');
    });

    test('uses the snapshot even if live object has moved on', () => {
        const live = {
            ...snapshot,
            metadata: {...snapshot.metadata, resourceVersion: '200', annotations: {tick: '9'}},
            status: {readyReplicas: 2}
        };
        const yaml = [
            'apiVersion: apps/v1',
            'kind: Deployment',
            'metadata:',
            '  name: guestbook-ui',
            '  resourceVersion: "100"',
            '  annotations:',
            '    tick: "1"',
            'spec:',
            '  replicas: 3',
            'status:',
            '  readyReplicas: 1',
            ''
        ].join('\n');

        const fromSnapshot = buildYamlMergePatch(snapshot, yaml) as any;
        const fromLive = buildYamlMergePatch(live, yaml) as any;

        expect(fromSnapshot.spec).toEqual({replicas: 3});
        expect(fromSnapshot.metadata).toBeUndefined();
        expect(fromSnapshot.status).toBeUndefined();
        expect(fromLive.metadata?.resourceVersion).toBe('100');
        expect(fromLive.status?.readyReplicas).toBe(1);
    });
});
