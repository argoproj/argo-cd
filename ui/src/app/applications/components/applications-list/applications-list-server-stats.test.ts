import {ApplicationListStats} from '../../../shared/models';
import {toAppsListFacets, toAppsListStats} from './applications-list-server-stats';

const stats: ApplicationListStats = {
    total: 3,
    totalBySyncStatus: {Synced: 2, OutOfSync: 1},
    totalByHealthStatus: {Healthy: 3},
    totalByHydrationStatus: {None: 3},
    destinations: [{name: 'in-cluster', server: '', namespace: 'ignored'}],
    namespaces: ['', 'default'],
    facets: {
        totalBySyncStatus: {Synced: 5},
        totalByAutoSyncStatus: {Enabled: 1, Disabled: 4},
        destinations: [{name: '', server: 'https://kubernetes.default.svc'}],
        namespaces: ['default', 'kube-system'],
        labels: [{key: 'team', values: ['a', 'b']}],
        repos: ['https://github.com/argoproj/argocd-example-apps']
    }
};

test('toAppsListStats keeps the counts over the matching applications', () => {
    expect(toAppsListStats(stats)).toEqual({
        total: 3,
        totalBySyncStatus: {Synced: 2, OutOfSync: 1},
        totalByHealthStatus: {Healthy: 3},
        totalByHydrationStatus: {None: 3},
        destinations: [{name: 'in-cluster', server: ''}],
        namespaces: ['', 'default']
    });
});

test('toAppsListFacets reads the facets and defaults what the server left out', () => {
    expect(toAppsListFacets(stats)).toEqual({
        totalBySyncStatus: {Synced: 5},
        totalByHealthStatus: {},
        totalByHydrationStatus: {},
        totalByOperationStatus: {},
        totalByAutoSyncStatus: {Enabled: 1, Disabled: 4},
        destinations: [{name: '', server: 'https://kubernetes.default.svc'}],
        namespaces: ['default', 'kube-system'],
        labels: [{key: 'team', values: ['a', 'b']}],
        annotations: [],
        revisions: [],
        repos: ['https://github.com/argoproj/argocd-example-apps']
    });
});

test('an empty answer maps to empty shapes', () => {
    expect(toAppsListStats(undefined).total).toBe(0);
    expect(toAppsListFacets(undefined).labels).toEqual([]);
});
