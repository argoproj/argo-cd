import {ApplicationDestination, ApplicationListStats} from '../../../shared/models';
import {AppsListFacets, AppsListStats, DestinationCluster} from './applications-list-stats';

function clusters(destinations?: ApplicationDestination[]): DestinationCluster[] {
    return (destinations || []).map(({name, server}) => ({name, server}));
}

export function toAppsListStats(stats?: ApplicationListStats): AppsListStats {
    return {
        total: stats?.total || 0,
        totalBySyncStatus: stats?.totalBySyncStatus || {},
        totalByHealthStatus: stats?.totalByHealthStatus || {},
        totalByHydrationStatus: stats?.totalByHydrationStatus || {},
        destinations: clusters(stats?.destinations),
        namespaces: stats?.namespaces || []
    };
}

export function toAppsListFacets(stats?: ApplicationListStats): AppsListFacets {
    const facets = stats?.facets;
    return {
        totalBySyncStatus: facets?.totalBySyncStatus || {},
        totalByHealthStatus: facets?.totalByHealthStatus || {},
        totalByHydrationStatus: facets?.totalByHydrationStatus || {},
        totalByOperationStatus: facets?.totalByOperationStatus || {},
        totalByAutoSyncStatus: facets?.totalByAutoSyncStatus || {},
        destinations: clusters(facets?.destinations),
        namespaces: facets?.namespaces || [],
        labels: facets?.labels || [],
        annotations: facets?.annotations || [],
        revisions: facets?.revisions || [],
        repos: facets?.repos || []
    };
}
