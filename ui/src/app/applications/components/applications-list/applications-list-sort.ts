import {Application} from '../../../shared/models';
import {SortOption} from '../../../shared/components/paginate/paginate';

// Comparators must match getAppsComparator in server/application/application_list.go.

export type AppsListSortBy = 'name' | 'createdAt' | 'synchronized';

export interface AppsListSortOption extends SortOption<Application> {
    sortBy: AppsListSortBy;
}

function compareStrings(a: string, b: string): number {
    if (a === b) {
        return 0;
    }
    return a < b ? -1 : 1;
}

function compareNames(a: Application, b: Application): number {
    return compareStrings(a.metadata.name, b.metadata.name) || compareStrings(a.metadata.namespace || '', b.metadata.namespace || '');
}

// Newest first, missing values last.
function compareNewest(a: string | undefined, b: string | undefined): number {
    if (!a || !b) {
        return a ? -1 : b ? 1 : 0;
    }
    return compareStrings(b, a);
}

export const APPS_LIST_SORT_OPTIONS: AppsListSortOption[] = [
    {title: 'Name', sortBy: 'name', compare: compareNames},
    {
        title: 'Created At',
        sortBy: 'createdAt',
        compare: (a, b) => compareNewest(a.metadata.creationTimestamp, b.metadata.creationTimestamp) || compareNames(a, b)
    },
    {
        title: 'Synchronized',
        sortBy: 'synchronized',
        compare: (a, b) => compareNewest(a.status.operationState?.finishedAt, b.status.operationState?.finishedAt) || compareNames(a, b)
    }
];

export function getAppsListSortOption(title: string | undefined): AppsListSortOption {
    return APPS_LIST_SORT_OPTIONS.find(option => option.title === title) || APPS_LIST_SORT_OPTIONS[0];
}
