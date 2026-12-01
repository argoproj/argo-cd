import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {act, render, renderHook, screen, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';
import * as React from 'react';
import {of, Subject} from 'rxjs';

import {AnnotationRefreshKey, Application, ApplicationWatchEvent} from '../../../shared/models';
import {services} from '../../../shared/services';
import {AppsListPaginate, favoritesExceedUrlLimit, ServerAppsListResult, useApplicationsList} from './applications-list-client';
import {AppsListSourceQuery} from './applications-list-source';

jest.mock('../../../shared/services', () => {
    const actual = jest.requireActual('../../../shared/services');
    return {...actual, services: {...actual.services, applications: {list: jest.fn(), watch: jest.fn(), get: jest.fn()}}};
});

const app = (name: string, health = 'Healthy', namespace = 'argocd') =>
    ({
        metadata: {name, namespace},
        spec: {destination: {server: 'https://kubernetes.default.svc'}, source: {}},
        status: {sync: {status: 'Synced'}, health: {status: health}}
    }) as unknown as Application;

const names = (rows: Application[]) => rows.map(row => row.metadata.name);

const pref = (overrides: Partial<AppsListSourceQuery['pref']> = {}) =>
    ({
        syncFilter: [],
        autoSyncFilter: [],
        healthFilter: [],
        hydrationFilter: [],
        namespacesFilter: [],
        clustersFilter: [],
        reposFilter: [],
        targetRevisionFilter: [],
        labelsFilter: [],
        annotationsFilter: [],
        operationFilter: [],
        projectsFilter: [],
        showFavorites: false,
        favoritesAppList: [],
        page: 0,
        search: '',
        ...overrides
    }) as AppsListSourceQuery['pref'];

const query = (overrides: Partial<AppsListSourceQuery['pref']> = {}): AppsListSourceQuery => ({pref: pref(overrides), appNamespace: '', hydratorEnabled: false});

// Serves `dataset` the way the server does: the requested window of rows, with stats over all of it. An offset
// past the end with a page size gets the last page.
let dataset: Application[];
const serve = (offset = 0, limit = 0) => {
    const start = limit > 0 && offset >= dataset.length && dataset.length > 0 ? Math.floor((dataset.length - 1) / limit) * limit : offset;
    const items = limit ? dataset.slice(start, start + limit) : dataset.slice(start);
    return {items, metadata: {resourceVersion: '5'}, stats: {total: dataset.length, totalByHealthStatus: {Healthy: dataset.length}}};
};

let watch: Subject<ApplicationWatchEvent>;
let pageSizes: {[key: string]: number};

const setPageSizes = (sizes: {[key: string]: number}) => {
    pageSizes = sizes;
    jest.spyOn(services.viewPreferences, 'getCurrentPreferences').mockReturnValue({pageSizes} as any);
    jest.spyOn(services.viewPreferences, 'getPreferences').mockReturnValue(of({pageSizes} as any));
};

const setup = (initial: AppsListSourceQuery) => {
    const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
    const wrapper = ({children}: {children: React.ReactNode}) => <QueryClientProvider client={client}>{children}</QueryClientProvider>;
    return renderHook((q: AppsListSourceQuery) => useApplicationsList(q), {wrapper, initialProps: initial});
};

const listCalls = () => jest.mocked(services.applications.list).mock.calls;
const pageCalls = () => listCalls().filter(call => call[2]?.limit !== 0 && call[2]?.limit !== 100);
const statsCalls = () => listCalls().filter(call => call[2]?.limit === 0);

const setHidden = (hidden: boolean) => {
    Object.defineProperty(document, 'hidden', {configurable: true, get: () => hidden});
    document.dispatchEvent(new Event('visibilitychange'));
};

beforeEach(() => {
    jest.clearAllMocks();
    jest.restoreAllMocks();
    dataset = Array.from({length: 30}, (_, i) => app(`app-${String(i).padStart(2, '0')}`));
    watch = new Subject<ApplicationWatchEvent>();
    jest.mocked(services.applications.watch).mockReturnValue(watch);
    jest.mocked(services.applications.list).mockImplementation((_projects, _kind, options) => Promise.resolve(serve(options?.offset, options?.limit) as any));
    setPageSizes({'applications-list': 10});
});

describe('paged mode', () => {
    test('requests the page with offset, limit and server filters', async () => {
        const {result} = setup(query({page: 2, healthFilter: ['Degraded'], projectsFilter: ['p'], search: 'gb'}));
        await waitFor(() => expect(result.current.loading).toBe(false));

        expect(pageCalls()).toHaveLength(1);
        const [projects, kind, options] = pageCalls()[0];
        expect(projects).toEqual(['p']);
        expect(kind).toBe('application');
        expect(options).toEqual(expect.objectContaining({healthStatuses: ['Degraded'], search: 'gb', offset: 20, limit: 10, appNamespace: ''}));
        expect(options.fields).toEqual(expect.arrayContaining(['metadata.resourceVersion', 'items.metadata.name']));
    });

    test('keeps a separate cache entry per page and per filter', async () => {
        const hook = setup(query({page: 0}));
        await waitFor(() => expect(hook.result.current.rows).toHaveLength(10));
        const firstPage = names(hook.result.current.rows);

        hook.rerender(query({page: 1}));
        await waitFor(() => expect(names(hook.result.current.rows)).toEqual(names(dataset.slice(10, 20))));

        jest.mocked(services.applications.list).mockImplementation(() => new Promise(() => {}));
        hook.rerender(query({page: 0}));
        // Served from page 0's own cache entry while it revalidates, not from page 1's.
        expect(names(hook.result.current.rows)).toEqual(firstPage);
    });

    test('makes no stats request on initial load', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(result.current.loading).toBe(false));
        await act(async () => {});

        expect(result.current.stats.total).toBe(30);
        expect(statsCalls()).toHaveLength(0);
    });

    test('waits 500ms after the last keystroke before requesting', async () => {
        const hook = setup(query({search: ''}));
        await waitFor(() => expect(hook.result.current.loading).toBe(false));

        hook.rerender(query({search: 'g'}));
        hook.rerender(query({search: 'gu'}));
        hook.rerender(query({search: 'gue'}));

        await waitFor(() => expect(pageCalls().map(call => call[2].search)).toContain('gue'), {timeout: 2000});
        expect(pageCalls().map(call => call[2].search)).toEqual([undefined, 'gue']);
    });

    test('keeps the current page until the new search applies, then shows its first page', async () => {
        const hook = setup(query({page: 2}));
        await waitFor(() => expect(hook.result.current.rows).toHaveLength(10));
        const before = names(hook.result.current.rows);

        // Typing resets the page in the URL at once (the view does), while the search waits for typing to pause.
        hook.rerender(query({page: 0, search: 'app-0'}));
        await act(async () => {});
        expect(pageCalls().map(call => [call[2].offset, call[2].search])).toEqual([[20, undefined]]);
        expect(names(hook.result.current.rows)).toEqual(before);
        expect(hook.result.current.page).toBe(2);

        await waitFor(() => expect(pageCalls().map(call => [call[2].offset, call[2].search])).toEqual([
            [20, undefined],
            [0, 'app-0']
        ]), {timeout: 2000});
        expect(hook.result.current.page).toBe(0);
    });

    test('AppsListPaginate highlights the page the rows belong to', async () => {
        const list = {rows: dataset.slice(20, 30), stats: {total: 30}, page: 2} as unknown as ServerAppsListResult;
        render(
            <AppsListPaginate list={list} page={0} preferencesKey='applications-list' onPageChange={jest.fn()}>
                {rows => <div>{rows.length} rows shown</div>}
            </AppsListPaginate>
        );

        expect((await screen.findAllByRole('button', {name: '3'}))[0]).toHaveAttribute('aria-current', 'page');
    });

    test('opens the paged watch bounded by the rows once the page settles', async () => {
        const {result} = setup(query({page: 1, projectsFilter: ['p']}));
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));

        const [kind, watchQuery, options] = jest.mocked(services.applications.watch).mock.calls[0];
        expect(kind).toBe('application');
        expect(watchQuery).toEqual({projects: ['p'], appNamespace: ''});
        expect(options).toEqual(expect.objectContaining({minName: 'app-10', maxName: 'app-19'}));
        expect(options.fields).toEqual(expect.arrayContaining(['result.type', 'result.application.metadata.name']));
        expect(result.current.failed).toBe(false);
    });

    test('leaves the watch bounds open at the ends of the list', async () => {
        const first = setup(query({page: 0}));
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));
        expect(jest.mocked(services.applications.watch).mock.calls[0][2]).toEqual(expect.objectContaining({minName: undefined, maxName: 'app-09'}));
        first.unmount();

        const last = setup(query({page: 2}));
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(2));
        expect(jest.mocked(services.applications.watch).mock.calls[1][2]).toEqual(expect.objectContaining({minName: 'app-20', maxName: undefined}));
        last.unmount();
    });

    test('ignores watch events for apps of other pages that share a boundary name', async () => {
        dataset = [...['a', 'b', 'c'].map(ns => app('app-00', 'Healthy', ns)), ...Array.from({length: 27}, (_, i) => app(`app-${String(i + 1).padStart(2, '0')}`))];
        setPageSizes({'applications-list': 2});
        const {result} = setup(query({page: 1}));
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));
        expect(jest.mocked(services.applications.watch).mock.calls[0][2]).toEqual(expect.objectContaining({minName: 'app-00', maxName: 'app-01'}));

        act(() => {
            watch.next({type: 'ADDED', application: app('app-00', 'Healthy', 'a')});
            watch.next({type: 'MODIFIED', application: app('app-00', 'Degraded', 'c')});
        });
        await waitFor(() => expect(result.current.rows[0].status.health.status).toBe('Degraded'));
        expect(result.current.rows.map(row => `${row.metadata.namespace}/${row.metadata.name}`)).toEqual(['c/app-00', 'argocd/app-01']);
    });

    test('applies watch events to the page and refetches stats once per 2s', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));

        act(() => watch.next({type: 'MODIFIED', application: app('app-01', 'Degraded')}));
        await waitFor(() => expect(result.current.rows[1].status.health.status).toBe('Degraded'));
        act(() => watch.next({type: 'DELETED', application: app('app-02')}));
        await waitFor(() => expect(names(result.current.rows)).not.toContain('app-02'));
        act(() => watch.next({type: 'MODIFIED', application: app('app-03', 'Degraded')}));

        await waitFor(() => expect(statsCalls()).toHaveLength(1), {timeout: 4000});
        expect(statsCalls()[0][2]).toEqual(expect.objectContaining({limit: 0, fields: ['stats']}));
        await new Promise(resolve => setTimeout(resolve, 600));
        expect(statsCalls()).toHaveLength(1);
    }, 10000);

    test('neither lists nor watches with favorites on and none selected', async () => {
        const {result} = setup(query({showFavorites: true, favoritesAppList: []}));
        await act(async () => {});

        expect(result.current.loading).toBe(false);
        expect(result.current.rows).toEqual([]);
        expect(result.current.noApplications).toBe(false);
        expect(services.applications.list).not.toHaveBeenCalled();
        expect(services.applications.watch).not.toHaveBeenCalled();
    });

    test('marks an app refreshing and asks the server to refresh it', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(result.current.loading).toBe(false));
        const before = result.current.rows[0];

        act(() => result.current.markRefreshing('app-00', 'argocd'));

        await waitFor(() => expect(result.current.rows[0].metadata.annotations?.[AnnotationRefreshKey]).toBe('refreshing'));
        expect(before.metadata.annotations).toBeUndefined();
        expect(services.applications.get).toHaveBeenCalledWith('app-00', 'argocd', 'application', 'normal');
    });

    test('shows the last page when the offset is past the total', async () => {
        // The server answers a page past the end with its last page, which is the page the paginator shows.
        dataset = dataset.slice(0, 5);
        const {result} = setup(query({page: 3}));
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));

        expect(names(result.current.rows)).toEqual(names(dataset));
        expect(result.current.stats.total).toBe(5);
        // Bounded as the page actually shown (the first, so open at both ends), not as the fourth one requested.
        expect(jest.mocked(services.applications.watch).mock.lastCall[2]).toEqual(expect.objectContaining({minName: undefined, maxName: undefined}));
    });

    test('watches an empty first page, so the first application created shows up', async () => {
        dataset = [];
        setup(query({page: 0}));
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));
    });

    test('does not request or watch while the page is hidden', async () => {
        setHidden(true);
        try {
            const {result} = setup(query());
            await act(async () => {});
            expect(services.applications.list).not.toHaveBeenCalled();
            expect(services.applications.watch).not.toHaveBeenCalled();

            setHidden(false);
            await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1), {timeout: 2000});
            expect(pageCalls()).toHaveLength(1);
            expect(result.current.rows).toHaveLength(10);

            setHidden(true);
            await waitFor(() => expect(watch.observed).toBe(false), {timeout: 2000});
            dataset = dataset.slice(0, 3);
            setHidden(false);
            await waitFor(() => expect(result.current.rows).toHaveLength(3), {timeout: 2000});
            await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(2));
            expect(jest.mocked(services.applications.watch).mock.calls[1][2]).toEqual(expect.objectContaining({maxName: undefined}));
        } finally {
            setHidden(false);
        }
    });

    test('reports noApplications only with no filter, search or favorites', async () => {
        dataset = [];
        const empty = setup(query());
        await waitFor(() => expect(empty.result.current.loading).toBe(false));
        expect(empty.result.current.noApplications).toBe(true);

        empty.rerender(query({healthFilter: ['Degraded']}));
        await waitFor(() => expect(pageCalls()).toHaveLength(2));
        expect(empty.result.current.noApplications).toBe(false);

        // Typing counts as filtering at once, not only when the debounced request goes out.
        empty.rerender(query({search: 'x'}));
        expect(empty.result.current.noApplications).toBe(false);
        await waitFor(() => expect(pageCalls().map(call => call[2].search)).toContain('x'), {timeout: 2000});
        await waitFor(() => expect(empty.result.current.loading).toBe(false));
        expect(empty.result.current.noApplications).toBe(false);
    });

    test('reports a failed load and retries it', async () => {
        jest.mocked(services.applications.list).mockRejectedValueOnce(new Error('boom'));
        const {result} = setup(query());
        await waitFor(() => expect(result.current.failed).toBe(true));

        act(() => {
            result.current.retry();
        });

        await waitFor(() => expect(result.current.rows).toHaveLength(10));
        expect(result.current.failed).toBe(false);
    });

    test('queries with the page size the paginator shows', async () => {
        for (const [sizes, expected] of [
            [{'applications-list': 25}, 25],
            [{}, 10]
        ] as const) {
            jest.mocked(services.applications.list).mockClear();
            setPageSizes(sizes);
            const hook = setup(query());
            await waitFor(() => expect(hook.result.current.loading).toBe(false));
            expect(pageCalls()[0][2].limit).toBe(expected);

            const view = render(
                <AppsListPaginate list={hook.result.current} page={0} preferencesKey='applications-list' onPageChange={jest.fn()}>
                    {rows => <div>{rows.length} rows</div>}
                </AppsListPaginate>
            );
            // The paginator renders above and below the rows.
            expect(await screen.findAllByText(`Items per page: ${expected}`)).toHaveLength(2);
            view.unmount();
            hook.unmount();
        }
    });
});

test('AppsListPaginate pages from the server total', async () => {
    const list = {rows: dataset.slice(0, 10), stats: {total: 42}} as unknown as ServerAppsListResult;
    render(
        <AppsListPaginate list={list} page={0} preferencesKey='applications-list' onPageChange={jest.fn()}>
            {rows => <div>{rows.length} rows shown</div>}
        </AppsListPaginate>
    );

    // All ten rows render (no client-side slicing) and the paginator counts five pages of ten.
    expect(await screen.findByText('10 rows shown')).toBeInTheDocument();
    expect(screen.getAllByRole('button', {name: '5'}).length).toBeGreaterThan(0);
    expect(screen.queryByRole('button', {name: '6'})).toBeNull();
});

describe('all mode', () => {
    // INFINITE_PAGE_SIZE rows per batch.
    const BATCH = 51;
    const pageOffsets = () => pageCalls().map(call => call[2].offset);
    const loadMore = (result: {current: ServerAppsListResult}) => act(() => result.current.loadMore.onLoadMore());

    beforeEach(() => {
        dataset = Array.from({length: 130}, (_, i) => app(`app-${String(i).padStart(3, '0')}`));
        setPageSizes({'applications-list': -1});
    });

    test('loads the next batch from the number of rows actually fetched', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(result.current.rows).toHaveLength(BATCH));
        expect(pageCalls()[0][2]).toEqual(expect.objectContaining({offset: 0, limit: BATCH}));
        expect(result.current.loadMore).toEqual(expect.objectContaining({hasMore: true, loading: false, failed: false}));

        loadMore(result);

        await waitFor(() => expect(result.current.rows).toHaveLength(2 * BATCH));
        expect(pageOffsets()).toEqual([0, BATCH]);
    });

    test('steps the cursor back for each deleted row', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));
        expect(jest.mocked(services.applications.watch).mock.calls[0][1]).toEqual({projects: [], appNamespace: '', resourceVersion: '5'});

        const deleted = dataset.slice(0, 2);
        dataset = dataset.slice(2);
        act(() => deleted.forEach(application => watch.next({type: 'DELETED', application})));
        await waitFor(() => expect(result.current.rows).toHaveLength(BATCH - 2));

        loadMore(result);

        await waitFor(() => expect(pageOffsets()).toEqual([0, BATCH - 2]));
        await waitFor(() => expect(result.current.rows).toHaveLength(2 * BATCH - 2));
        expect(names(result.current.rows)).toEqual(names(dataset.slice(0, 2 * BATCH - 2)));
    });

    test('drops rows repeated across batches', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(result.current.rows).toHaveLength(BATCH));

        // Created between batches, before the loaded rows: every offset shifts by one.
        dataset = [app('app-000a'), ...dataset].sort((a, b) => a.metadata.name.localeCompare(b.metadata.name));
        loadMore(result);

        await waitFor(() => expect(pageOffsets()).toEqual([0, BATCH]));
        await waitFor(() => expect(result.current.rows.length).toBeGreaterThan(BATCH));
        const rows = names(result.current.rows);
        expect(new Set(rows).size).toBe(rows.length);
    });

    test('stops after a batch that brings nothing new', async () => {
        dataset = dataset.slice(0, BATCH);
        jest.mocked(services.applications.list).mockImplementation((_projects, _kind, options) =>
            // The stats overcount: the server says there are more rows than it hands out, and answers the
            // offset past the end with its last page again.
            Promise.resolve({...serve(options?.offset, options?.limit), stats: {total: 200}} as any)
        );
        const {result} = setup(query());
        await waitFor(() => expect(result.current.rows).toHaveLength(BATCH));

        loadMore(result);

        await waitFor(() => expect(result.current.loadMore.hasMore).toBe(false));
        expect(pageOffsets()).toEqual([0, BATCH]);
        expect(result.current.rows).toHaveLength(BATCH);
    });

    test('keeps loaded rows and offers a retry when a batch fails', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(result.current.rows).toHaveLength(BATCH));

        jest.mocked(services.applications.list).mockRejectedValueOnce(new Error('boom'));
        loadMore(result);
        await waitFor(() => expect(result.current.loadMore.failed).toBe(true));
        expect(result.current.rows).toHaveLength(BATCH);
        expect(result.current.failed).toBe(false);

        loadMore(result);

        await waitFor(() => expect(result.current.rows).toHaveLength(2 * BATCH));
        expect(pageOffsets()).toEqual([0, BATCH, BATCH]);
        expect(result.current.loadMore.failed).toBe(false);
    });

    test('keeps the watch open while a batch loads and after one fails', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));

        loadMore(result);
        await waitFor(() => expect(result.current.rows).toHaveLength(2 * BATCH));
        jest.mocked(services.applications.list).mockRejectedValueOnce(new Error('boom'));
        loadMore(result);
        await waitFor(() => expect(result.current.loadMore.failed).toBe(true));
        await act(async () => {});

        expect(services.applications.watch).toHaveBeenCalledTimes(1);
        expect(watch.observed).toBe(true);
    });

    test('keeps watch events that arrive while a batch is loading', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));

        // Hold the next batch until the watch has delivered changes to rows already loaded.
        let release: () => void;
        jest.mocked(services.applications.list).mockImplementationOnce(
            (_projects, _kind, options) => new Promise(resolve => (release = () => resolve(serve(options?.offset, options?.limit) as any)))
        );
        loadMore(result);
        await waitFor(() => expect(result.current.loadMore.loading).toBe(true));

        const deleted = dataset[1];
        dataset = dataset.filter(item => item !== deleted);
        act(() => {
            watch.next({type: 'MODIFIED', application: app('app-000', 'Degraded')});
            watch.next({type: 'DELETED', application: deleted});
        });
        await waitFor(() => expect(names(result.current.rows)).not.toContain('app-001'));

        await act(async () => release());
        await waitFor(() => expect(result.current.loadMore.loading).toBe(false));

        expect(result.current.rows[0].status.health.status).toBe('Degraded');
        expect(names(result.current.rows)).not.toContain('app-001');
        // The deletion still counts, so the next batch starts right after the rows actually held.
        loadMore(result);
        await waitFor(() => expect(pageOffsets()).toEqual([0, BATCH, 2 * BATCH - 1]));
    });

    test('adds a new app from the watch only inside the loaded window', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));

        act(() => {
            watch.next({type: 'ADDED', application: app('app-025a')});
            watch.next({type: 'ADDED', application: app('app-099a')});
        });

        await waitFor(() => expect(names(result.current.rows)).toContain('app-025a'));
        expect(names(result.current.rows)).not.toContain('app-099a');
    });

    test('switching between a page size and all closes the other watch', async () => {
        const watches: Array<Subject<ApplicationWatchEvent>> = [];
        jest.mocked(services.applications.watch).mockImplementation(() => {
            const stream = new Subject<ApplicationWatchEvent>();
            watches.push(stream);
            return stream;
        });
        const open = () => watches.filter(stream => stream.observed).length;

        setPageSizes({'applications-list': 10});
        const hook = setup(query());
        await waitFor(() => expect(watches).toHaveLength(1));
        expect(open()).toBe(1);

        setPageSizes({'applications-list': -1});
        hook.rerender(query());
        expect(open()).toBeLessThanOrEqual(1);
        await waitFor(() => expect(watches).toHaveLength(2));
        expect(open()).toBe(1);
        expect(watches[1].observed).toBe(true);

        setPageSizes({'applications-list': 10});
        hook.rerender(query());
        expect(open()).toBeLessThanOrEqual(1);
        await waitFor(() => expect(watches).toHaveLength(3));
        expect(open()).toBe(1);
        expect(watches[2].observed).toBe(true);
    });

    test('AppsListPaginate shows every loaded row and the load-more button', async () => {
        const hook = setup(query());
        await waitFor(() => expect(hook.result.current.rows).toHaveLength(BATCH));

        render(
            <AppsListPaginate list={hook.result.current} page={0} preferencesKey='applications-list' onPageChange={jest.fn()}>
                {rows => <div>{rows.length} rows shown</div>}
            </AppsListPaginate>
        );

        expect(await screen.findByText(`${BATCH} rows shown`)).toBeInTheDocument();
        expect(screen.getByRole('button', {name: 'Load more'})).toBeInTheDocument();
    });
});

describe('server query', () => {
    test('maps the sidebar filters onto the server query', async () => {
        const {result} = setup(query({autoSyncFilter: ['Disabled'], labelsFilter: ['team=a', 'env'], annotationsFilter: ['owner=x', '!skip']}));
        await waitFor(() => expect(result.current.loading).toBe(false));

        expect(pageCalls()[0][2]).toEqual(expect.objectContaining({autoSyncEnabled: false, selector: 'team=a,env', annotationsSelector: 'owner=x,!skip', sortBy: 'name'}));
    });

    test('does not filter on auto sync with both options selected', async () => {
        const {result} = setup(query({autoSyncFilter: ['Enabled', 'Disabled']}));
        await waitFor(() => expect(result.current.loading).toBe(false));

        expect(pageCalls()[0][2]).not.toHaveProperty('autoSyncEnabled');
    });
});

describe('sorted by another field than the name', () => {
    beforeEach(() => {
        const viewPref = {pageSizes: {'applications-list': 10}, sortOptions: {'applications-list': 'Created At'}} as any;
        jest.spyOn(services.viewPreferences, 'getCurrentPreferences').mockReturnValue(viewPref);
        jest.spyOn(services.viewPreferences, 'getPreferences').mockReturnValue(of(viewPref));
    });

    test('sorts on the server and watches without name bounds', async () => {
        setup(query({page: 1}));
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));

        expect(pageCalls()[0][2]).toEqual(expect.objectContaining({sortBy: 'createdAt', offset: 10, limit: 10}));
        expect(jest.mocked(services.applications.watch).mock.calls[0][2]).toEqual(expect.objectContaining({minName: undefined, maxName: undefined}));
    });

    test('updates rows in place and refetches the page when rows may move between pages', async () => {
        const {result} = setup(query());
        await waitFor(() => expect(services.applications.watch).toHaveBeenCalledTimes(1));

        act(() => watch.next({type: 'MODIFIED', application: app('app-01', 'Degraded')}));
        await waitFor(() => expect(result.current.rows[1].status.health.status).toBe('Degraded'));
        // Not on this page: it may belong here, which only the server knows.
        act(() => watch.next({type: 'ADDED', application: app('new-app')}));
        expect(names(result.current.rows)).not.toContain('new-app');

        await waitFor(() => expect(pageCalls()).toHaveLength(2), {timeout: 4000});
        await new Promise(resolve => setTimeout(resolve, 600));
        expect(pageCalls()).toHaveLength(2);
    }, 10000);
});

describe('favoritesExceedUrlLimit', () => {
    test('accepts a favorites list that fits in the request URL', () => {
        expect(favoritesExceedUrlLimit(['team-a/guestbook', 'team-b/guestbook'])).toBe(false);
        expect(favoritesExceedUrlLimit(undefined)).toBe(false);
    });

    test('rejects a favorites list that would exceed 70k characters', () => {
        const favorites = Array.from({length: 3000}, (_, i) => `application-name-${String(i).padStart(12, '0')}`);
        expect(favoritesExceedUrlLimit(favorites)).toBe(true);
    });

    test('counts each favorite once', () => {
        const name = 'x'.repeat(40000);
        expect(favoritesExceedUrlLimit([name, name])).toBe(false);
    });
});
