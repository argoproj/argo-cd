import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {act, fireEvent, render, screen, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';
import {NavigationManager} from 'argo-ui';
import {createMemoryHistory, MemoryHistory} from 'history';
import * as React from 'react';
import {Subject} from 'rxjs';

import {Context} from '../../../shared/context';
import {AbstractApplicationList, ApplicationWatchEvent, Cluster, Project, Resource, ViewPreferences} from '../../../shared/models';
import {services} from '../../../shared/services';
import {RESOURCES_LIST_SORT_KEY} from './resources-sort';

// Use the real view preferences, URL handling and orphan filter. Stub the table, other filters and panels.

jest.mock('../../../shared/services', () => {
    const actual = jest.requireActual('../../../shared/services');
    const {ViewPreferencesService} = jest.requireActual('../../../shared/services/view-preferences-service');
    return {
        ...actual,
        services: {
            viewPreferences: new ViewPreferencesService(),
            applications: {list: jest.fn(), watch: jest.fn(), orphanedResources: jest.fn()},
            projects: {list: jest.fn(() => Promise.resolve([{metadata: {name: 'default'}, spec: {orphanedResources: {warn: false}}}]))},
            clusters: {list: jest.fn(() => Promise.resolve([]))}
        }
    };
});

jest.mock('../../../shared/components', () => ({
    ...jest.requireActual('../../../shared/components'),
    Page: ({children}: {children: React.ReactNode}) => <>{children}</>,
    FlexTopBar: (): null => null,
    Query: (): null => null,
    Paginate: ({data, emptyState, children}: {data: Resource[]; emptyState: () => React.ReactNode; children: (data: Resource[], virtual: boolean) => React.ReactNode}) => (
        <>{data.length === 0 ? emptyState() : children(data, false)}</>
    )
}));

jest.mock('../../../sidebar/sidebar', () => {
    const target = {current: document.body.appendChild(document.createElement('div'))};
    return {useSidebarTarget: () => target};
});

let tableRenders = 0;
jest.mock('./resources-table', () => ({
    ResourcesTable: ({resources}: {resources: Resource[]}) => {
        tableRenders++;
        return (
            <ul>
                {resources.map(r => (
                    <li key={`${r.appNamespace}/${r.appName}/${r.name}`} data-orphaned={!!r.orphaned}>{`${r.kind}/${r.name}`}</li>
                ))}
            </ul>
        );
    }
}));

jest.mock('../../../applications/components/filter/filter', () => {
    const actual = jest.requireActual<typeof import('../../../applications/components/filter/filter')>('../../../applications/components/filter/filter');
    return {
        ...actual,
        Filter: (props: React.ComponentProps<typeof actual.Filter>) =>
            props.radio ? <actual.Filter {...props} /> : props.label === 'KINDS' ? <div data-testid='filter'>{`kinds=${props.selected.join(',')}`}</div> : null
    };
});
jest.mock('./resources-summary', () => ({ResourcesSummary: (): null => null}));
jest.mock('./resources-status-bar', () => ({ResourcesStatusBar: (): null => null}));
jest.mock('./resources-details-panel', () => ({ResourcesDetailsPanel: (): null => null}));

import {ResourcesList} from './resources-list';

const app = {
    metadata: {name: 'guestbook', namespace: 'argocd'},
    spec: {project: 'default', destination: {server: 'https://kubernetes.default.svc'}},
    status: {
        resources: [
            {kind: 'Service', name: 'b-svc', namespace: 'default', version: 'v1', status: 'Synced'},
            {kind: 'Deployment', name: 'a-deploy', namespace: 'default', group: 'apps', version: 'v1', status: 'Synced'}
        ]
    }
};

let defaults: ViewPreferences;
beforeAll(() => {
    window.localStorage.clear();
    services.viewPreferences.init();
    defaults = JSON.parse(JSON.stringify(services.viewPreferences.getCurrentPreferences()));
});

beforeEach(() => {
    tableRenders = 0;
    jest.mocked(services.clusters.list).mockResolvedValue([]);
    jest.mocked(services.applications.orphanedResources).mockReset().mockResolvedValue({});
    jest.mocked(services.applications.list).mockResolvedValue({items: [app], metadata: {resourceVersion: '1'}} as any);
    jest.mocked(services.applications.watch).mockReturnValue(new Subject());
    // The service keeps its state across tests; put back the sections these tests change.
    services.viewPreferences.updatePreferences({
        appDetails: {...defaults.appDetails},
        resourcesList: JSON.parse(JSON.stringify(defaults.resourcesList)),
        hideSidebar: false,
        theme: defaults.theme,
        sortOptions: {},
        sortDirections: {}
    });
});

const renderAt = (url: string) => {
    const history = createMemoryHistory({initialEntries: [url]});
    const apis = {navigation: new NavigationManager(history), notifications: {show: jest.fn()}, popup: {confirm: jest.fn()}, baseHref: '/'};
    const props = {location: history.location, match: {url: '/resources'}} as any;
    render(
        <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
            <Context.Provider value={{...apis, history} as any}>
                <ResourcesList {...props} />
            </Context.Provider>
        </QueryClientProvider>
    );
    return history;
};

const rows = () => screen.getAllByRole('listitem').map(item => item.textContent);

const second = {...app, metadata: {...app.metadata, name: 'second'}, spec: {...app.spec, destination: {name: 'in-cluster'}}, status: {resources: []}};
const orphan = {name: 'unmanaged', kind: 'ConfigMap', namespace: 'default', group: '', version: 'v1', uid: 'one'};

const toggleOrphanFilter = () => fireEvent.click(screen.getByTitle('ORPHANED').parentElement.querySelector('.filter__collapse'));

test.each([[], [{metadata: {name: 'other'}, spec: {}}]].map(projects => ({projects})))('offers orphan preview when the app project is missing from $projects', async ({projects}) => {
    jest.mocked(services.projects.list).mockResolvedValueOnce(projects as Project[]);
    const empty = {...app, status: {resources: []}};
    jest.mocked(services.applications.list).mockResolvedValue({items: [empty], metadata: {resourceVersion: '1'}} as AbstractApplicationList);
    renderAt('/resources');
    await screen.findByTitle('ORPHANED');
    expect(services.applications.orphanedResources).not.toHaveBeenCalled();
    toggleOrphanFilter();
    await screen.findByText('Only');
});

test('hides stale orphans when another app manages the same resource via a cluster alias', async () => {
    jest.mocked(services.clusters.list).mockResolvedValue([{name: 'in-cluster', server: app.spec.destination.server} as Cluster]);
    jest.mocked(services.applications.list).mockResolvedValue({items: [app, second], metadata: {resourceVersion: '1'}} as AbstractApplicationList);
    jest.mocked(services.applications.orphanedResources).mockResolvedValue({'argocd/second': {orphanedNodes: [orphan, {...orphan, kind: 'Service', name: 'b-svc', uid: 'two'}]}});
    renderAt('/resources?orphaned=true');
    await screen.findByText('ConfigMap/unmanaged');
    expect(screen.getAllByText('Service/b-svc')).toHaveLength(1);
});

test('does not move cached orphans with a watched application', async () => {
    const watch = new Subject<ApplicationWatchEvent>();
    jest.mocked(services.applications.watch).mockReturnValue(watch);
    jest.mocked(services.applications.list).mockResolvedValue({items: [app], metadata: {resourceVersion: '1'}} as AbstractApplicationList);
    jest.mocked(services.applications.orphanedResources).mockResolvedValue({'argocd/guestbook': {orphanedNodes: [orphan]}});
    renderAt('/resources?orphaned=true');
    await screen.findByText('ConfigMap/unmanaged');
    const moved = {...app, spec: {...app.spec, destination: {server: 'https://other'}}, status: {resources: [app.status.resources[0]]}};
    watch.next({type: 'MODIFIED', application: moved} as ApplicationWatchEvent);
    await waitFor(() => expect(screen.queryByText('Deployment/a-deploy')).toBeNull());
    expect(screen.queryByText('ConfigMap/unmanaged')).toBeNull();
});

test('previews scoped counts without changing the list, URL or preferences and reuses them for both modes', async () => {
    const getOrphans = jest.mocked(services.applications.orphanedResources);
    getOrphans.mockResolvedValue({'argocd/guestbook': {orphanedNodes: [orphan, orphan, {...orphan, kind: 'Service', name: 'b-svc', uid: 'stale'}]}});
    const url = '/resources?proj=default&appNamespace=argocd';
    const history = renderAt(url);
    await screen.findByTitle('ORPHANED');
    const initial = services.viewPreferences.getCurrentPreferences().resourcesList;
    const renders = tableRenders;
    expect(screen.queryByText('Include')).not.toBeInTheDocument();
    expect(getOrphans).not.toHaveBeenCalled();

    toggleOrphanFilter();
    expect((await screen.findByText('Include')).closest('.filter__item')).toHaveTextContent('Include3');
    expect(screen.getByText('Only').closest('.filter__item')).toHaveTextContent('Only1');
    expect(getOrphans).toHaveBeenCalledWith(['default'], 'argocd');
    expect(rows()).toEqual(['Deployment/a-deploy', 'Service/b-svc']);
    expect(tableRenders).toBe(renders);
    expect(history.location.pathname + history.location.search).toBe(url);
    expect(services.viewPreferences.getCurrentPreferences().resourcesList).toBe(initial);

    act(() => history.push(`${url}&kind=ConfigMap&search=missing`));
    expect(screen.getByText('Only').closest('.filter__item')).toHaveTextContent('Only0');
    act(() => history.push(`${url}&kind=ConfigMap`));
    expect(screen.getByText('Include').closest('.filter__item')).toHaveTextContent('Include1');
    expect(screen.queryByRole('listitem')).not.toBeInTheDocument();
    act(() => history.push(url));
    fireEvent.click(screen.getByText('Only'));
    expect(rows()).toEqual(['ConfigMap/unmanaged']);
    fireEvent.click(screen.getByText('Include'));
    expect(rows()).toHaveLength(3);
    expect(getOrphans).toHaveBeenCalledTimes(1);
});

test('a failed preview offers a retry instead of reporting zero or hiding managed rows', async () => {
    jest.mocked(services.applications.orphanedResources).mockRejectedValueOnce(new Error('cache unavailable'));
    renderAt('/resources');
    await screen.findByTitle('ORPHANED');
    toggleOrphanFilter();
    const retry = await screen.findByText('RETRY');
    expect(screen.queryByText('Only')).not.toBeInTheDocument();
    expect(rows()).toHaveLength(2);
    fireEvent.click(retry);
    expect((await screen.findByText('Only')).closest('.filter__item')).toHaveTextContent('Only0');
    expect(screen.getByText('Include').closest('.filter__item')).toHaveTextContent('Include2');
});

test('keeps the preview open after unchecking either mode or clearing the selection', async () => {
    jest.mocked(services.applications.orphanedResources).mockResolvedValue({'argocd/guestbook': {orphanedNodes: [orphan]}});
    renderAt('/resources');
    await screen.findByTitle('ORPHANED');
    toggleOrphanFilter();
    await screen.findByText('Include');

    for (const option of ['Include', 'Only']) {
        fireEvent.click(screen.getByText(option));
        expect(screen.getByText('ConfigMap/unmanaged')).toBeInTheDocument();
        fireEvent.click(screen.getByText(option));
        expect(screen.getByText('Include').closest('.filter__item')).toHaveTextContent('Include3');
        expect(screen.getByText('Only').closest('.filter__item')).toHaveTextContent('Only1');
        expect(rows()).toEqual(['Deployment/a-deploy', 'Service/b-svc']);
    }
    fireEvent.click(screen.getByText('Include'));
    fireEvent.click(screen.getByRole('button', {name: 'CLEAR'}));
    expect(screen.getByText('Only')).toBeInTheDocument();
    expect(services.applications.orphanedResources).toHaveBeenCalledTimes(1);
    toggleOrphanFilter();
    expect(screen.queryByText('Include')).not.toBeInTheDocument();
});

test('stops refreshing preview counts when the filter is closed or the sidebar is hidden', async () => {
    jest.useFakeTimers();
    try {
        renderAt('/resources');
        await screen.findByTitle('ORPHANED');
        toggleOrphanFilter();
        await screen.findByText('Only');
        toggleOrphanFilter();
        await act(() => jest.advanceTimersByTimeAsync(60_000));
        expect(services.applications.orphanedResources).toHaveBeenCalledTimes(1);
        toggleOrphanFilter();
        await waitFor(() => expect(services.applications.orphanedResources).toHaveBeenCalledTimes(2));
        act(() => services.viewPreferences.updatePreferences({hideSidebar: true}));
        await act(() => jest.advanceTimersByTimeAsync(60_000));
        expect(services.applications.orphanedResources).toHaveBeenCalledTimes(2);
    } finally {
        jest.useRealTimers();
    }
});

test('skips the initial orphan query and preserves managed rows across navigation', async () => {
    jest.mocked(services.applications.orphanedResources).mockResolvedValue({'argocd/guestbook': {orphanedNodes: [orphan]}});
    const history = renderAt('/resources?proj=default&appNamespace=argocd');
    await screen.findByText('Deployment/a-deploy');
    expect(services.applications.orphanedResources).not.toHaveBeenCalled();

    act(() => history.push('/resources?proj=default&appNamespace=argocd&orphaned=true'));
    expect(await screen.findByText('ConfigMap/unmanaged')).toHaveAttribute('data-orphaned', 'true');
    expect(services.applications.orphanedResources).toHaveBeenCalledWith(['default'], 'argocd');
    expect(screen.getByText('Service/b-svc')).toHaveAttribute('data-orphaned', 'false');

    act(() => history.push('/resources?proj=default&appNamespace=argocd&orphaned=false'));
    await waitFor(() => expect(screen.queryByText('ConfigMap/unmanaged')).not.toBeInTheDocument());
    expect(rows()).toEqual(['Deployment/a-deploy', 'Service/b-svc']);
});

test('orphaned-only links exclude managed rows and share the same query as Include', async () => {
    jest.mocked(services.applications.orphanedResources).mockResolvedValue({'argocd/guestbook': {orphanedNodes: [orphan, {...orphan, name: 'other', uid: 'two'}]}});
    const history = renderAt('/resources?orphaned=only&search=unmanaged');
    await screen.findByText('ConfigMap/unmanaged');
    expect(rows()).toEqual(['ConfigMap/unmanaged']);

    act(() => history.push('/resources?orphaned=only'));
    expect(rows()).toEqual(['ConfigMap/other', 'ConfigMap/unmanaged']);
    act(() => history.push('/resources?orphaned=true'));
    expect(rows()).toContain('Deployment/a-deploy');
    expect(services.applications.orphanedResources).toHaveBeenCalledTimes(1);
});

test('shows the filter even with no managed rows and deduplicates overlapping applications', async () => {
    const first = {...app, status: {resources: []}};
    jest.mocked(services.applications.list).mockResolvedValue({items: [first, second], metadata: {resourceVersion: '1'}} as AbstractApplicationList);
    jest.mocked(services.applications.orphanedResources).mockResolvedValue({
        'argocd/guestbook': {orphanedNodes: [orphan]},
        'argocd/second': {orphanedNodes: [orphan]},
        'argocd/not-listed': {orphanedNodes: [{...orphan, name: 'not-visible', uid: 'two'}]}
    });
    const history = renderAt('/resources');
    expect(await screen.findByTestId('filter')).toBeInTheDocument();
    act(() => history.push('/resources?orphaned=true&kind=ConfigMap'));
    await screen.findByText('ConfigMap/unmanaged');
    expect(rows()).toEqual(['ConfigMap/unmanaged']);
});

test('follows the application preference but never replaces a managed row with a stale orphan', async () => {
    services.viewPreferences.updatePreferences({appDetails: {...defaults.appDetails, orphanedResources: true}});
    const stale = {...orphan, name: 'b-svc', kind: 'Service', uid: 'two'};
    jest.mocked(services.applications.list).mockResolvedValue({items: [app, second], metadata: {resourceVersion: '1'}} as AbstractApplicationList);
    jest.mocked(services.applications.orphanedResources).mockResolvedValue({
        'argocd/guestbook': {orphanedNodes: [orphan, stale]},
        'argocd/second': {orphanedNodes: [stale]}
    });

    const history = renderAt('/resources');
    await screen.findByText('ConfigMap/unmanaged');
    expect(screen.getByText('Service/b-svc')).toHaveAttribute('data-orphaned', 'false');
    act(() => history.push('/resources?orphaned=false'));
    await waitFor(() => expect(screen.queryByText('ConfigMap/unmanaged')).not.toBeInTheDocument());
});

test('reuses fresh orphan data on focus and still polls after a minute', async () => {
    jest.useFakeTimers();
    try {
        renderAt('/resources?orphaned=true');
        await screen.findByText('Deployment/a-deploy');
        await act(async () => {
            window.dispatchEvent(new Event('visibilitychange'));
        });
        expect(services.applications.orphanedResources).toHaveBeenCalledTimes(1);
        await act(() => jest.advanceTimersByTimeAsync(60_000));
        expect(services.applications.orphanedResources).toHaveBeenCalledTimes(2);
    } finally {
        jest.useRealTimers();
    }
});

test('keeps managed rows available when the orphan query fails', async () => {
    jest.mocked(services.applications.orphanedResources).mockRejectedValue(new Error('cache unavailable'));
    renderAt('/resources?orphaned=true');
    await screen.findByText('Deployment/a-deploy');
    expect(services.applications.orphanedResources).toHaveBeenCalled();
    expect(rows()).toEqual(['Deployment/a-deploy', 'Service/b-svc']);
});

test('offers a retry instead of showing managed rows when the orphaned-only query fails', async () => {
    const getOrphans = jest.mocked(services.applications.orphanedResources);
    getOrphans.mockRejectedValueOnce(new Error('cache unavailable')).mockResolvedValue({'argocd/guestbook': {orphanedNodes: [orphan]}});
    renderAt('/resources?orphaned=only');
    const retry = await screen.findByRole('button', {name: 'try again'});
    expect(screen.queryByRole('listitem')).not.toBeInTheDocument();
    fireEvent.click(retry);
    await screen.findByText('ConfigMap/unmanaged');
    expect(rows()).toEqual(['ConfigMap/unmanaged']);
});

test('URL filters override the stored filters and follow navigation', async () => {
    services.viewPreferences.updatePreferences({resourcesList: {...services.viewPreferences.getCurrentPreferences().resourcesList, kindFilter: ['Service']}});
    const history = renderAt('/resources?kind=Deployment');

    expect(await screen.findByText('Deployment/a-deploy')).toBeInTheDocument();
    expect(screen.queryByText('Service/b-svc')).not.toBeInTheDocument();

    act(() => history.push('/resources?kind=Service'));
    expect(await screen.findByText('Service/b-svc')).toBeInTheDocument();
    expect(screen.getByTestId('filter')).toHaveTextContent('kinds=Service');
});

test('sorts by the stored sort preference', async () => {
    renderAt('/resources');
    await screen.findByText('Deployment/a-deploy');
    expect(rows()).toEqual(['Deployment/a-deploy', 'Service/b-svc']);

    act(() => services.viewPreferences.updatePreferences({sortDirections: {[RESOURCES_LIST_SORT_KEY]: 'desc'}}));
    expect(rows()).toEqual(['Service/b-svc', 'Deployment/a-deploy']);
});

test('the sidebar filter follows the sidebar preference', async () => {
    renderAt('/resources');
    expect(await screen.findByTestId('filter')).toBeInTheDocument();

    act(() => services.viewPreferences.updatePreferences({hideSidebar: true}));
    expect(screen.queryByTestId('filter')).not.toBeInTheDocument();
});

test('re-renders the list for its own preferences only', async () => {
    renderAt('/resources');
    await screen.findByText('Deployment/a-deploy');
    const settled = tableRenders;

    act(() => services.viewPreferences.updatePreferences({theme: 'dark'}));
    act(() => services.viewPreferences.updatePreferences({hideSidebar: true}));
    expect(tableRenders).toBe(settled);

    act(() => services.viewPreferences.updatePreferences({resourcesList: {...services.viewPreferences.getCurrentPreferences().resourcesList, statusBarView: {showHealthStatusBar: false}}}));
    expect(tableRenders).toBeGreaterThan(settled);
});

test.each(['true', 'only'])('clear filters resets the stored filters and the URL for orphaned=%s', async mode => {
    const history: MemoryHistory = renderAt(`/resources?kind=ConfigMap&orphaned=${mode}`);
    expect(await screen.findByTestId('filter')).toHaveTextContent('kinds=ConfigMap');
    fireEvent.click(await screen.findByText('clear filters'));

    await waitFor(() => expect(screen.getByText('Deployment/a-deploy')).toBeInTheDocument());
    expect(services.viewPreferences.getCurrentPreferences().resourcesList.kindFilter).toEqual([]);
    expect(services.viewPreferences.getCurrentPreferences().resourcesList.orphanedResources).toBe(false);
    expect(new URLSearchParams(history.location.search).has('orphaned')).toBe(false);
    expect(new URLSearchParams(history.location.search).get('kind')).toBeFalsy();
});
