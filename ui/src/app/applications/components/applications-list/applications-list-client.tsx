import {hashKey, InfiniteData, keepPreviousData, useInfiniteQuery, useQuery, useQueryClient} from '@tanstack/react-query';
import * as React from 'react';
import {Observable} from 'rxjs';
import {bufferTime, filter, repeat, retry} from 'rxjs/operators';

import {Paginate, PaginateProps} from '../../../shared/components';
import {usePageVisible} from '../../../shared/hooks/use-page-visible';
import {useViewPreferences} from '../../../shared/hooks/use-view-preferences';
import {applyWatchEvents, WatchEvent} from '../../../shared/hooks/use-watched-list';
import * as models from '../../../shared/models';
import {APPLICATIONS_LIST_PAGE_SIZE_KEY, AppsListPreferences, DEFAULT_APPLICATIONS_PAGE_SIZE, services} from '../../../shared/services';
import {QueryOptions} from '../../../shared/services/applications-service';
import * as AppUtils from '../utils';
import {toAppsListFacets, toAppsListStats} from './applications-list-server-stats';
import {AppsListSortOption, getAppsListSortOption} from './applications-list-sort';
import {AppsListSourceQuery, AppsListSourceResult} from './applications-list-source';
import {INFINITE_PAGE_SIZE, isWithinLoadedWindow, LoadMore} from './load-more';

// The applications list/watch API supports only selected set of fields.
// Make sure to register any new fields in the `appFields` map of `pkg/apiclient/application/forwarder_overwrite.go`.
const APP_FIELDS = [
    'metadata.name',
    'metadata.namespace',
    'metadata.annotations',
    'metadata.labels',
    'metadata.creationTimestamp',
    'metadata.deletionTimestamp',
    'spec.destination',
    'spec.project',
    'spec.source',
    'spec.sources',
    'spec.sourceHydrator',
    'spec.syncPolicy',
    'operation.sync',
    'status.sourceHydrator',
    'status.summary',
    'status.sync.status',
    'status.sync.revision',
    'status.health',
    'status.operationState.phase',
    'status.operationState.operation.sync',
    'status.operationState.startedAt',
    'status.operationState.finishedAt'
];
const APP_LIST_FIELDS = ['metadata.resourceVersion', ...APP_FIELDS.map(field => `items.${field}`)];
const APP_WATCH_FIELDS = ['result.type', ...APP_FIELDS.map(field => `result.application.${field}`)];

const SEARCH_DEBOUNCE = 500;
const EVENTS_BUFFER_TIMEOUT = 500;
const WATCH_RETRY_TIMEOUT = 500;
// Minimal interval between refetches triggered by watch events.
const REFRESH_INTERVAL = 2000;
const SUGGESTIONS_LIMIT = 100;

// Favorites are sent as query params, and the watch request is a GET, so the URL length is limited.
const MAX_URL_LENGTH = 70000;
const FAVORITES_QUERY_OVERHEAD = 2048;
export const FAVORITES_URL_LIMIT_MESSAGE = 'Favorites filter cannot be applied because it exceeds the 70k character URL limit. Reduce the number of favorites and try again.';

const FILTER_FIELDS: Array<keyof AppsListPreferences> = [
    'projectsFilter',
    'syncFilter',
    'autoSyncFilter',
    'healthFilter',
    'hydrationFilter',
    'namespacesFilter',
    'clustersFilter',
    'reposFilter',
    'targetRevisionFilter',
    'labelsFilter',
    'annotationsFilter',
    'operationFilter'
];

type ServerFilters = Omit<QueryOptions, 'fields' | 'offset' | 'limit' | 'sortBy'>;
type ListFilterKey = 'syncStatuses' | 'healthStatuses' | 'namespaces' | 'clusters' | 'operationPhases' | 'revisions' | 'repos';

// Preferences sent to the server as they are.
const LIST_FILTERS: Array<[keyof AppsListPreferences, ListFilterKey]> = [
    ['syncFilter', 'syncStatuses'],
    ['healthFilter', 'healthStatuses'],
    ['namespacesFilter', 'namespaces'],
    ['clustersFilter', 'clusters'],
    ['operationFilter', 'operationPhases'],
    ['targetRevisionFilter', 'revisions'],
    ['reposFilter', 'repos']
];

interface ListScope {
    projects: string[];
    appNamespace: string;
    filters: ServerFilters;
}

interface WatchBounds {
    minName?: string;
    maxName?: string;
}

// The watch is bounded by name only, while apps with the same name in other namespaces may be on the next or previous
// page. The boundary rows limit the watch events to the page.
interface PageBounds extends WatchBounds {
    first?: models.Application;
    last?: models.Application;
}

interface LoadMoreState {
    hasMore: boolean;
    loading: boolean;
    failed: boolean;
    onLoadMore: () => void;
    // Number of rows fetched so far.
    cursor: number;
}

export interface ServerAppsListResult extends AppsListSourceResult {
    // Page of the rows. Lags behind the URL while the search is debounced.
    page?: number;
    // Set for the "all" page size only.
    loadMore?: LoadMoreState;
}

export function favoritesExceedUrlLimit(favorites: string[] = []): boolean {
    const params = new URLSearchParams();
    new Set(favorites).forEach(name => params.append('names', name));
    return '/applications?'.length + FAVORITES_QUERY_OVERHEAD + params.toString().length > MAX_URL_LENGTH;
}

// Compares filter values as sets: sidebar filters report their state on mount, sometimes in a different order.
export function filtersChanged(prev: AppsListPreferences, next: AppsListPreferences): boolean {
    const differ = (a: string[] = [], b: string[] = []) => {
        const values = new Set(a);
        return values.size !== new Set(b).size || b.some(value => !values.has(value));
    };
    return !!prev.showFavorites !== !!next.showFavorites || FILTER_FIELDS.some(field => differ(prev[field] as string[], next[field] as string[]));
}

function listApplications(scope: ListScope, options: Omit<QueryOptions, 'appNamespace'>): Promise<models.ApplicationList> {
    return services.applications.list(scope.projects, 'application', {...scope.filters, ...options, appNamespace: scope.appNamespace}) as Promise<models.ApplicationList>;
}

function watchApplications(scope: ListScope, resourceVersion: string | undefined, bounds: WatchBounds): Observable<WatchEvent<models.Application>[]> {
    const query = {projects: scope.projects, appNamespace: scope.appNamespace, ...(resourceVersion ? {resourceVersion} : {})};
    return services.applications.watch('application', query, {...scope.filters, ...bounds, fields: APP_WATCH_FIELDS}).pipe(
        repeat(),
        retry({delay: WATCH_RETRY_TIMEOUT}),
        // batch events to avoid constant re-rendering and improve UI performance
        bufferTime(EVENTS_BUFFER_TIMEOUT),
        filter(changes => changes.length > 0)
    );
}

function markRefreshingIn<L extends {items: models.Application[]}>(list: L, appName: string, appNs: string): L {
    const items = list.items.map(app => {
        if (app.metadata.name !== appName || app.metadata.namespace !== appNs) {
            return app;
        }
        const refreshing = {...app, metadata: {...app.metadata, annotations: {...app.metadata.annotations}}};
        AppUtils.setAppRefreshing(refreshing);
        return refreshing;
    });
    return {...list, items};
}

// Returns a function that runs fn REFRESH_INTERVAL after the first call, ignoring calls in between.
// A pending run is dropped when deps change.
function useThrottled(fn: () => void, deps: React.DependencyList): () => void {
    const timer = React.useRef<ReturnType<typeof setTimeout>>(null);
    const fnRef = React.useRef(fn);
    React.useEffect(() => {
        fnRef.current = fn;
    });
    React.useEffect(
        () => () => {
            clearTimeout(timer.current);
            timer.current = null;
        },
        deps // eslint-disable-line react-hooks/exhaustive-deps
    );
    return React.useCallback(() => {
        if (timer.current) {
            return;
        }
        timer.current = setTimeout(() => {
            timer.current = null;
            fnRef.current();
        }, REFRESH_INTERVAL);
    }, []);
}

function useListScope(pref: AppsListSourceQuery['pref'], search: string, appNamespace: string, hydratorEnabled: boolean): ListScope {
    const filters: ServerFilters = {};
    if (search) {
        filters.search = search;
        if (pref.searchRegex) {
            filters.searchRegex = true;
        }
    }
    LIST_FILTERS.forEach(([prefKey, serverKey]) => {
        const values = pref[prefKey] as string[];
        if (values?.length) {
            filters[serverKey] = values;
        }
    });
    if (hydratorEnabled && pref.hydrationFilter?.length) {
        filters.hydrationStatuses = pref.hydrationFilter;
    }
    if (pref.labelsFilter?.length) {
        filters.selector = pref.labelsFilter.join(',');
    }
    if (pref.annotationsFilter?.length) {
        filters.annotationsSelector = pref.annotationsFilter.join(',');
    }
    // Both options selected is the same as none.
    if (pref.autoSyncFilter?.length === 1) {
        filters.autoSyncEnabled = pref.autoSyncFilter[0] === 'Enabled';
    }
    if (pref.showFavorites) {
        const favorites = Array.from(new Set((pref.favoritesAppList || []).filter(name => !!name && typeof name === 'string')));
        if (favorites.length > 0) {
            filters.names = favorites;
        }
    }
    const projects = pref.projectsFilter || [];
    // pref is a new object on every render, so memoize on the content.
    const hash = hashKey([projects, appNamespace, filters]);
    return React.useMemo(() => ({projects, appNamespace, filters}), [hash]); // eslint-disable-line react-hooks/exhaustive-deps
}

interface ListStats {
    data?: models.ApplicationListStats;
    seed: (stats?: models.ApplicationListStats) => void;
    total: () => number;
    scheduleRefresh: () => void;
}

// Stats of the whole list. Seeded by list responses and refetched only after watch events.
function useListStats(scope: ListScope, enabled: boolean): ListStats {
    const queryClient = useQueryClient();
    const queryKey = React.useMemo(() => ['applications', 'list', 'server-stats', scope], [scope]);
    const {data} = useQuery({
        queryKey,
        queryFn: () => listApplications(scope, {limit: 0, fields: ['stats']}).then(res => res.stats),
        staleTime: Infinity,
        // Fetch only after a list response has seeded the stats.
        enabled: query => enabled && query.state.data !== undefined
    });

    const seed = React.useCallback((stats?: models.ApplicationListStats) => queryClient.setQueryData(queryKey, stats), [queryClient, queryKey]);
    const total = React.useCallback(() => queryClient.getQueryData<models.ApplicationListStats>(queryKey)?.total || 0, [queryClient, queryKey]);
    const scheduleRefresh = useThrottled(() => queryClient.invalidateQueries({queryKey, exact: true}), [queryKey]);

    return {data, seed, total, scheduleRefresh};
}

interface LoadedRows {
    rows: models.Application[];
    // Stats of the latest list response.
    stats?: models.ApplicationListStats;
    hasData: boolean;
    // Rows are from the previous query while the current one loads.
    isPlaceholder: boolean;
    failed: boolean;
    retry: () => void;
    markRefreshing: (appName: string, appNs: string) => void;
    loadMore?: LoadMoreState;
}

type PagedList = models.ApplicationList & {watchBounds?: PageBounds};

// Applies watch changes to a page that is not sorted by name. Rows can move between pages, so it requests a
// refetch when a change may affect the page.
function applyChangesToPage(list: PagedList, changes: WatchEvent<models.Application>[], sort: AppsListSortOption): {list: PagedList; refetch: boolean} {
    const items = list.items.slice();
    let refetch = false;
    changes.forEach(change => {
        const index = items.findIndex(item => AppUtils.appInstanceName(item) === AppUtils.appInstanceName(change.application));
        if (index === -1) {
            refetch = refetch || change.type !== 'DELETED';
        } else if (change.type === 'DELETED') {
            items.splice(index, 1);
            refetch = true;
        } else {
            refetch = refetch || sort.compare(items[index], change.application) !== 0;
            items[index] = change.application;
        }
    });
    return {list: {...list, items}, refetch};
}

// Watch bounds of a name-sorted page. Open-ended on the first and last page so new apps show up there.
function getWatchBounds(items: models.Application[], offset: number, limit: number, total: number): PageBounds {
    if (items.length === 0) {
        return {};
    }
    // Server returns the last page for an offset past the end.
    const start = total > 0 && offset >= total ? Math.floor((total - 1) / limit) * limit : offset;
    const first = start > 0 ? items[0] : undefined;
    const last = total > start + items.length ? items[items.length - 1] : undefined;
    return {first, last, minName: first?.metadata.name, maxName: last?.metadata.name};
}

function isOnPage(app: models.Application, bounds: PageBounds = {}, sort: AppsListSortOption): boolean {
    return (!bounds.first || sort.compare(app, bounds.first) >= 0) && (!bounds.last || sort.compare(app, bounds.last) <= 0);
}

function usePagedApplications(scope: ListScope, sort: AppsListSortOption, offset: number, limit: number, enabled: boolean, stats: ListStats): LoadedRows {
    const queryClient = useQueryClient();
    const queryKey = React.useMemo(() => ['applications', 'list', 'server-view', {...scope, sortBy: sort.sortBy, offset, limit}], [scope, sort.sortBy, offset, limit]);
    const {seed, scheduleRefresh} = stats;
    const byName = sort.sortBy === 'name';
    const list = useQuery({
        queryKey,
        queryFn: async (): Promise<PagedList> => {
            const res = await listApplications(scope, {offset, limit, sortBy: sort.sortBy, fields: APP_LIST_FIELDS});
            seed(res.stats);
            const items = res.items || [];
            const watchBounds = byName ? getWatchBounds(items, offset, limit, res.stats?.total || 0) : undefined;
            return {...res, items, watchBounds};
        },
        placeholderData: keepPreviousData,
        enabled
    });
    const refetchPage = useThrottled(() => queryClient.invalidateQueries({queryKey, exact: true}), [queryKey]);

    // Watch only a settled page so that a reload restarts the watch.
    const watching = enabled && !!list.data && !list.isFetching && !list.isPlaceholderData && !list.isError;
    const {minName, maxName} = list.data?.watchBounds || {};
    React.useEffect(() => {
        if (!watching) {
            return;
        }
        const subscription = watchApplications(scope, undefined, {minName, maxName}).subscribe(changes => {
            if (byName) {
                queryClient.setQueryData<PagedList>(
                    queryKey,
                    current =>
                        current &&
                        applyWatchEvents(
                            current,
                            changes.filter(change => isOnPage(change.application, current.watchBounds, sort))
                        )
                );
            } else {
                let refetch = false;
                queryClient.setQueryData<PagedList>(queryKey, current => {
                    if (!current) {
                        return current;
                    }
                    const result = applyChangesToPage(current, changes, sort);
                    refetch = result.refetch;
                    return result.list;
                });
                if (refetch) {
                    refetchPage();
                }
            }
            scheduleRefresh();
        });
        return () => subscription.unsubscribe();
    }, [queryClient, watching, scope, queryKey, minName, maxName, scheduleRefresh, byName, sort, refetchPage]);

    const markRefreshing = React.useCallback(
        (appName: string, appNs: string) => queryClient.setQueryData<PagedList>(queryKey, current => current && markRefreshingIn(current, appName, appNs)),
        [queryClient, queryKey]
    );
    const {refetch} = list;
    return {
        rows: list.data?.items || [],
        stats: list.data?.stats,
        hasData: !!list.data,
        isPlaceholder: list.isPlaceholderData,
        failed: list.isError,
        retry: () => {
            refetch();
        },
        markRefreshing
    };
}

// A batch of the "all" page size. The next offset is the rows fetched minus the rows deleted since; rows added by
// the watch don't move it.
interface Batch {
    items: models.Application[];
    stats?: models.ApplicationListStats;
    resourceVersion?: string;
    fetched: number;
    deleted: number;
    // Last row returned by the server.
    last?: models.Application;
}

function cursorOf(batches: Batch[]): number {
    return batches.reduce((sum, batch) => sum + batch.fetched - batch.deleted, 0);
}

// Returns the offset of the next batch, or undefined when everything is loaded.
function nextOffset(batches: Batch[], total: number, sort: AppsListSortOption): number | undefined {
    const last = batches[batches.length - 1];
    if (!last || last.fetched === 0) {
        return undefined;
    }
    // The server returns the last page for an offset past the end, so a batch that doesn't go further is the end.
    const previous = batches[batches.length - 2];
    if (previous?.last && last.last && sort.compare(last.last, previous.last) <= 0) {
        return undefined;
    }
    const cursor = cursorOf(batches);
    return cursor < total ? cursor : undefined;
}

// Applies watch changes to the loaded batches. Applying the same changes twice is safe.
function applyChangesToBatches(data: InfiniteData<Batch, number>, changes: WatchEvent<models.Application>[], total: number, sort: AppsListSortOption): InfiniteData<Batch, number> {
    const pages = data.pages.map(batch => ({...batch, items: batch.items.slice()}));
    const last = [...pages].reverse().find(batch => batch.last)?.last;
    const complete = nextOffset(pages, total, sort) === undefined;
    changes.forEach(change => {
        const key = AppUtils.appInstanceName(change.application);
        const batch = pages.find(candidate => candidate.items.some(item => AppUtils.appInstanceName(item) === key));
        const index = batch ? batch.items.findIndex(item => AppUtils.appInstanceName(item) === key) : -1;
        if (change.type === 'DELETED') {
            if (batch) {
                batch.items.splice(index, 1);
                batch.deleted += 1;
            }
        } else if (batch) {
            batch.items[index] = change.application;
        } else if (pages.length > 0 && isWithinLoadedWindow(change.application, last, complete, sort.compare)) {
            pages[0].items.unshift(change.application);
        }
    });
    return {...data, pages};
}

function useAllApplications(scope: ListScope, sort: AppsListSortOption, enabled: boolean, stats: ListStats): LoadedRows {
    const queryClient = useQueryClient();
    const queryKey = React.useMemo(() => ['applications', 'list', 'server-infinite', {...scope, sortBy: sort.sortBy}], [scope, sort.sortBy]);
    const {seed, total, scheduleRefresh} = stats;
    const batches = useInfiniteQuery({
        queryKey,
        initialPageParam: 0,
        queryFn: async ({pageParam}): Promise<Batch> => {
            const res = await listApplications(scope, {offset: pageParam, limit: INFINITE_PAGE_SIZE, sortBy: sort.sortBy, fields: APP_LIST_FIELDS});
            seed(res.stats);
            const items = res.items || [];
            return {
                items,
                stats: res.stats,
                resourceVersion: res.metadata?.resourceVersion,
                fetched: items.length,
                deleted: 0,
                last: items[items.length - 1]
            };
        },
        getNextPageParam: (_last, pages) => nextOffset(pages, total(), sort),
        placeholderData: keepPreviousData,
        enabled
    });

    // The loaded window grows, so the watch can't be bounded by name. It resumes from the first batch's version
    // and restarts only when the batches reload.
    const resourceVersion = batches.isPlaceholderData ? undefined : batches.data?.pages[0]?.resourceVersion;
    const reloading = batches.isFetching && !batches.isFetchingNextPage;
    const reloadFailed = batches.isError && !batches.isFetchNextPageError;
    const watching = enabled && !!resourceVersion && !reloading && !reloadFailed;
    // react-query overwrites changes applied while the next batch loads, so they are applied again afterwards.
    const changesDuringLoad = React.useRef<WatchEvent<models.Application>[]>(null);
    React.useEffect(() => {
        if (!watching) {
            return;
        }
        const subscription = watchApplications(scope, resourceVersion, {}).subscribe(changes => {
            changesDuringLoad.current?.push(...changes);
            queryClient.setQueryData<InfiniteData<Batch, number>>(queryKey, current => current && applyChangesToBatches(current, changes, total(), sort));
            scheduleRefresh();
        });
        return () => subscription.unsubscribe();
    }, [queryClient, watching, scope, queryKey, resourceVersion, scheduleRefresh, total, sort]);

    const markRefreshing = React.useCallback(
        (appName: string, appNs: string) =>
            queryClient.setQueryData<InfiniteData<Batch, number>>(
                queryKey,
                current => current && {...current, pages: current.pages.map(batch => markRefreshingIn(batch, appName, appNs))}
            ),
        [queryClient, queryKey]
    );
    const {fetchNextPage, refetch} = batches;
    const onLoadMore = React.useCallback(() => {
        changesDuringLoad.current = [];
        fetchNextPage().finally(() => {
            const missed = changesDuringLoad.current;
            changesDuringLoad.current = null;
            if (missed?.length) {
                queryClient.setQueryData<InfiniteData<Batch, number>>(queryKey, current => current && applyChangesToBatches(current, missed, total(), sort));
            }
        });
    }, [fetchNextPage, queryClient, queryKey, total, sort]);

    const pages = batches.data?.pages;
    // Offsets shift when apps are created or deleted between batches, so batches may overlap.
    const rows = React.useMemo(() => {
        const seen = new Set<string>();
        return (pages || []).flatMap(batch =>
            batch.items.filter(item => {
                const key = AppUtils.appInstanceName(item);
                if (seen.has(key)) {
                    return false;
                }
                seen.add(key);
                return true;
            })
        );
    }, [pages]);
    return {
        rows,
        stats: pages?.[0]?.stats,
        hasData: !!batches.data,
        isPlaceholder: batches.isPlaceholderData,
        // A failed next batch keeps the loaded rows; LoadMore shows the error.
        failed: reloadFailed,
        retry: () => {
            refetch();
        },
        markRefreshing,
        loadMore: {
            hasMore: !!batches.hasNextPage,
            loading: batches.isFetchingNextPage,
            failed: batches.isFetchNextPageError,
            onLoadMore,
            cursor: cursorOf(pages || [])
        }
    };
}

function useSearchSuggestions(appNamespace: string, search: string, searchRegex: boolean, enabled: boolean): models.Application[] {
    const {data} = useQuery({
        queryKey: ['applications', 'list', 'server-suggestions', {appNamespace, search, searchRegex}],
        queryFn: () =>
            services.applications
                .list([], 'application', {fields: ['items.metadata.name', 'items.metadata.namespace'], appNamespace, search, searchRegex, limit: SUGGESTIONS_LIMIT})
                .then(res => res.items as models.Application[]),
        placeholderData: keepPreviousData,
        enabled: enabled && !!search
    });
    return search ? data || [] : [];
}

// Delays the search until typing pauses. The page waits for it as well, so rows, page and paginator change together.
function useDebouncedSearch(typed: string, urlPage: number): {search: string; page: number} {
    const [search, setSearch] = React.useState(typed);
    React.useEffect(() => {
        const timer = setTimeout(() => setSearch(typed), SEARCH_DEBOUNCE);
        return () => clearTimeout(timer);
    }, [typed]);
    const [page, setPage] = React.useState(urlPage);
    const settled = typed === search;
    if (settled && page !== urlPage) {
        setPage(urlPage);
    }
    return {search, page: settled ? urlPage : page};
}

export function useApplicationsList({pref, appNamespace, hydratorEnabled}: AppsListSourceQuery): ServerAppsListResult {
    const noFavorites = !!pref.showFavorites && (pref.favoritesAppList || []).length === 0;
    // Uses the typed search so the "no applications" state doesn't flash while typing.
    const filtered = !!pref.search || !!pref.showFavorites || FILTER_FIELDS.some(field => ((pref[field] as string[]) || []).length > 0);

    const visible = usePageVisible();
    const enabled = visible && !noFavorites;

    const pageSize = useViewPreferences(viewPref => viewPref.pageSizes?.[APPLICATIONS_LIST_PAGE_SIZE_KEY]) || DEFAULT_APPLICATIONS_PAGE_SIZE;
    const sort = getAppsListSortOption(useViewPreferences(viewPref => viewPref.sortOptions?.[APPLICATIONS_LIST_PAGE_SIZE_KEY]));
    const infinite = pageSize === -1;

    const {search, page} = useDebouncedSearch(pref.search || '', pref.page || 0);
    const searchSuggestions = useSearchSuggestions(appNamespace, search, !!pref.searchRegex, visible);

    const scope = useListScope(pref, search, appNamespace, hydratorEnabled);
    const stats = useListStats(scope, enabled);

    // Both modes are set up since hooks can't be conditional; only the active one is enabled.
    const paged = usePagedApplications(scope, sort, page * pageSize, pageSize, enabled && !infinite, stats);
    const all = useAllApplications(scope, sort, enabled && infinite, stats);
    const loaded = infinite ? all : paged;
    const serverStats = stats.data || loaded.stats;

    const markRefreshingRow = loaded.markRefreshing;
    const markRefreshing = React.useCallback(
        (appName: string, appNs: string) => {
            // app refreshing might be done too quickly so that UI might miss it due to event batching
            // add refreshing annotation in the UI to improve user experience
            markRefreshingRow(appName, appNs);
            services.applications.get(appName, appNs, 'application', 'normal');
        },
        [markRefreshingRow]
    );

    if (noFavorites) {
        return {
            loading: false,
            failed: false,
            retry: loaded.retry,
            rows: [],
            stats: toAppsListStats(undefined),
            facets: toAppsListFacets(undefined),
            noApplications: false,
            searchSuggestions,
            markRefreshing
        };
    }
    return {
        loading: !loaded.hasData && !loaded.failed,
        failed: loaded.failed,
        retry: loaded.retry,
        rows: loaded.rows,
        stats: toAppsListStats(serverStats),
        facets: toAppsListFacets(serverStats),
        noApplications: loaded.hasData && !loaded.isPlaceholder && (serverStats?.total || 0) === 0 && !filtered,
        searchSuggestions,
        markRefreshing,
        page,
        loadMore: loaded.loadMore
    };
}

export const AppsListPaginate = ({list, ...props}: {list: AppsListSourceResult} & Omit<PaginateProps<models.Application>, 'data'>) => {
    const {loadMore, page} = list as ServerAppsListResult;
    if (!loadMore) {
        return <Paginate {...props} page={page ?? props.page} data={list.rows} total={list.stats.total} />;
    }
    return (
        <>
            <Paginate {...props} data={list.rows} />
            <LoadMore key={loadMore.cursor} hasMore={loadMore.hasMore} loading={loadMore.loading} failed={loadMore.failed} onLoadMore={loadMore.onLoadMore} />
        </>
    );
};
