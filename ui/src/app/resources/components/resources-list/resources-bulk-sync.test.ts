import {Resource} from '../../../shared/models';
import {groupResourcesByApp, resourceRowKey} from './resources-bulk-sync';

const resource = (appNamespace: string, appName: string, kind: string, name: string, group = '', namespace = 'default') =>
    ({appNamespace, appName, group, kind, name, namespace, version: 'v1'}) as Resource;

test('groups resources by owning app, in the order the apps first appear', () => {
    const groups = groupResourcesByApp([
        resource('argocd', 'guestbook', 'Service', 'web'),
        resource('argocd', 'billing', 'Deployment', 'api', 'apps', 'billing'),
        resource('argocd', 'guestbook', 'ConfigMap', 'settings')
    ]);

    expect(groups).toEqual([
        {
            appName: 'guestbook',
            appNamespace: 'argocd',
            resources: [
                {group: '', kind: 'Service', name: 'web', namespace: 'default'},
                {group: '', kind: 'ConfigMap', name: 'settings', namespace: 'default'}
            ]
        },
        {
            appName: 'billing',
            appNamespace: 'argocd',
            resources: [{group: 'apps', kind: 'Deployment', name: 'api', namespace: 'billing'}]
        }
    ]);
});

test('keeps apps with the same name in different namespaces apart', () => {
    const groups = groupResourcesByApp([resource('team-a', 'guestbook', 'Service', 'web'), resource('team-b', 'guestbook', 'Service', 'web')]);

    expect(groups.map(g => `${g.appNamespace}/${g.appName}`)).toEqual(['team-a/guestbook', 'team-b/guestbook']);
});

test('returns no groups for no resources', () => {
    expect(groupResourcesByApp([])).toEqual([]);
});

test('row key tells apart the same object listed under two apps', () => {
    expect(resourceRowKey(resource('argocd', 'a', 'Service', 'web'))).not.toEqual(resourceRowKey(resource('argocd', 'b', 'Service', 'web')));
});
