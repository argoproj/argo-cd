import * as models from '../../../shared/models';

/** The resources of one application that a bulk sync sends in a single sync request. */
export interface AppSyncGroup {
    appName: string;
    appNamespace: string;
    resources: models.SyncOperationResource[];
}

/**
 * Identifies one row of the Resources view. When two applications manage the same object, it
 * is listed once under each of them, so the owning application is part of the key.
 */
export function resourceRowKey(resource: models.Resource): string {
    return [resource.appNamespace, resource.appName, resource.group, resource.kind, resource.namespace, resource.name].join('/');
}

/**
 * Groups resources by the application that owns them, in the order the applications first
 * appear. There is no per-resource sync API: a selective sync is one sync request per
 * application, listing only that application's resources.
 */
export function groupResourcesByApp(resources: models.Resource[]): AppSyncGroup[] {
    const groups = new Map<string, AppSyncGroup>();
    for (const resource of resources) {
        const appKey = `${resource.appNamespace}/${resource.appName}`;
        let group = groups.get(appKey);
        if (!group) {
            group = {appName: resource.appName, appNamespace: resource.appNamespace, resources: []};
            groups.set(appKey, group);
        }
        group.resources.push({group: resource.group, kind: resource.kind, name: resource.name, namespace: resource.namespace});
    }
    return Array.from(groups.values());
}
