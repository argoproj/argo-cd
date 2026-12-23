import {formatSyncResultMessage} from './sync-result-message';

describe('formatSyncResultMessage', () => {
    const resource = {group: '', kind: 'Service', name: 'rabbitmq'};

    test.each([
        ['service/rabbitmq configured', 'configured'],
        ['service/rabbitmq unchanged', 'unchanged'],
        ['service/rabbitmq reconciled', 'reconciled'],
        ['pruned', 'pruned'],
        ['', ''],
        ['service/other unchanged', 'service/other unchanged'],
        ['service/rabbitmq-headless unchanged', 'service/rabbitmq-headless unchanged'],
        ['warning: service/rabbitmq unchanged', 'warning: unchanged'],
        ['warning: service/other unchanged', 'warning: service/other unchanged'],
        ['service/rabbitmq failed: admission denied', 'failed: admission denied']
    ])('formats %s as %s', (message, expected) => {
        expect(formatSyncResultMessage({...resource, message})).toBe(expected);
    });

    test('renders an omitted message as empty', () => {
        expect(formatSyncResultMessage(resource)).toBe('');
    });

    test('removes a repeated reconciliation message from grouped resources', () => {
        expect(
            formatSyncResultMessage({
                group: 'rbac.authorization.k8s.io',
                kind: 'RoleBinding',
                name: 'rabbitmq-endpoint-reader',
                message: 'rolebinding.rbac.authorization.k8s.io/rabbitmq-endpoint-reader reconciledrolebinding.rbac.authorization.k8s.io/rabbitmq-endpoint-reader unchanged'
            })
        ).toBe('unchanged');
    });

    test('formats a normal grouped resource without changing its input', () => {
        const statefulSet = {group: 'apps', kind: 'StatefulSet', name: 'rabbitmq', message: 'statefulset.apps/rabbitmq configured'};

        expect(formatSyncResultMessage(statefulSet)).toBe('configured');
        expect(statefulSet.message).toBe('statefulset.apps/rabbitmq configured');
    });
});
