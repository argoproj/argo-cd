import {ApplicationDestination} from '../../../shared/models';

// The applications list views (filter sidebar, status bar, summary) render from these precomputed
// shapes rather than from the application array, so they don't depend on where the numbers come from.

export type StatusCounts = {[status: string]: number};

/** The part of a destination that identifies its cluster. */
export type DestinationCluster = Pick<ApplicationDestination, 'name' | 'server'>;

export interface MetadataValues {
    key: string;
    values: string[];
}

/** Flat counts over the applications currently shown, i.e. after filters and search. */
export interface AppsListStats {
    total: number;
    totalBySyncStatus: StatusCounts;
    totalByHealthStatus: StatusCounts;
    /** Keyed by the current hydrate operation phase, or 'None' when there is none. */
    totalByHydrationStatus: StatusCounts;
    /** Distinct name/server pairs. */
    destinations: DestinationCluster[];
    /** Distinct destination namespaces, including an unset one. */
    namespaces: string[];
}

/**
 * What the filter sidebar offers. Each `totalBy*` group counts the applications that pass every filter
 * except that group's own, so an option's count doesn't drop to zero as soon as a sibling is selected.
 * The option lists come from every loaded application, regardless of the filters.
 */
export interface AppsListFacets {
    totalBySyncStatus: StatusCounts;
    totalByHealthStatus: StatusCounts;
    /** Keyed by hydration status (None, Hydrating, Hydrated, Failed). */
    totalByHydrationStatus: StatusCounts;
    /** Keyed by getOperationStateTitle; Syncing, Deleting and Terminated are offered as one Syncing option. */
    totalByOperationStatus: StatusCounts;
    /** Keyed by Enabled or Disabled. */
    totalByAutoSyncStatus: StatusCounts;
    /** Distinct name/server pairs. */
    destinations: DestinationCluster[];
    namespaces: string[];
    labels: MetadataValues[];
    annotations: MetadataValues[];
    revisions: string[];
    repos: string[];
}

/** Collects the distinct values of each label or annotation key, in the order they are first seen. */
export function collectMetadataValues(items: Array<{metadata?: {[field: string]: any}}>, field: 'labels' | 'annotations'): MetadataValues[] {
    const byKey = new Map<string, Set<string>>();
    items.forEach(item => {
        const metadata: {[key: string]: string} = item.metadata?.[field];
        if (!metadata) {
            return;
        }
        Object.keys(metadata).forEach(key => {
            let values = byKey.get(key);
            if (!values) {
                values = new Set<string>();
                byKey.set(key, values);
            }
            values.add(metadata[key]);
        });
    });
    return Array.from(byKey.entries()).map(([key, values]) => ({key, values: Array.from(values)}));
}
