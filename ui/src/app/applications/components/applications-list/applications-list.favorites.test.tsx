// The list page's favorites behaviour with server-side pagination. Renders the page with the real
// navigation and URL handling, and stubs everything around it.
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {fireEvent, render, screen, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';
import {NavigationManager, NotificationType} from 'argo-ui';
import {createMemoryHistory, MemoryHistory} from 'history';
import * as React from 'react';
import {act} from 'react';
import {BehaviorSubject} from 'rxjs';

import {Context} from '../../../shared/context';
import {Application} from '../../../shared/models';
import {AppsListPreferences, services} from '../../../shared/services';
import {AppFilterProps} from './applications-filter';
import {useApplicationsList} from './applications-list-client';
import {AppsListSourceResult} from './applications-list-source';

jest.mock('../../../shared/services', () => ({
    services: {
        viewPreferences: {getPreferences: jest.fn(), getCurrentPreferences: jest.fn(), updatePreferences: jest.fn()},
        clusters: {list: jest.fn(() => Promise.resolve([]))},
        applications: {get: jest.fn()}
    },
    AppsListViewKey: {List: 'list', Tiles: 'tiles', Summary: 'summary'},
    AppsListPreferences: {clearFilters: jest.fn()}
}));

jest.mock('../../../shared/components', () => ({
    ...jest.requireActual('../../../shared/components'),
    Page: ({children}: {children: React.ReactNode}) => <>{children}</>,
    // Only the toolbar (search, regex toggle) and the view switcher matter here.
    FlexTopBar: ({toolbar}: {toolbar: {tools?: React.ReactNode; options?: React.ReactNode}}) => (
        <>
            {toolbar.tools}
            {toolbar.options}
        </>
    )
}));

jest.mock('../../../sidebar/sidebar', () => {
    const target = {current: document.createElement('div')};
    return {useSidebarTarget: () => target};
});

jest.mock('./applications-list-client', () => ({
    ...jest.requireActual('./applications-list-client'),
    useApplicationsList: jest.fn(),
    AppsListPaginate: (): null => null
}));

// Captures what the page hands the sidebar, so a test can act as the favorites checkbox.
let mockFilterProps: AppFilterProps;
jest.mock('./applications-filter', () => ({
    ApplicationsFilter: (props: AppFilterProps) => {
        mockFilterProps = props;
        return null;
    }
}));
jest.mock('./applications-status-bar', () => ({AppsStatusBar: (): null => null}));
jest.mock('../applications-sync-panel/applications-sync-panel', () => ({ApplicationsSyncPanel: (): null => null}));
jest.mock('../applications-refresh-panel/applications-refresh-panel', () => ({ApplicationsRefreshPanel: (): null => null}));
jest.mock('./applications-table', () => ({ApplicationsTable: (): null => null}));
jest.mock('./applications-tiles', () => ({ApplicationTiles: (): null => null}));
jest.mock('../application-sync-panel/application-sync-panel', () => ({ApplicationSyncPanel: (): null => null}));

import {ApplicationsList} from './applications-list';

const list = {
    loading: false,
    failed: false,
    retry: jest.fn(),
    rows: [] as Application[],
    facets: {},
    stats: {total: 0},
    noApplications: false,
    searchSuggestions: [] as Application[],
    markRefreshing: jest.fn()
} as unknown as AppsListSourceResult;

const emptyFilters = {
    projectsFilter: [] as string[],
    syncFilter: [] as string[],
    autoSyncFilter: [] as string[],
    healthFilter: [] as string[],
    hydrationFilter: [] as string[],
    namespacesFilter: [] as string[],
    clustersFilter: [] as string[],
    reposFilter: [] as string[],
    targetRevisionFilter: [] as string[],
    labelsFilter: [] as string[],
    annotationsFilter: [] as string[],
    operationFilter: [] as string[]
};

let prefs: BehaviorSubject<any>;
let show: jest.Mock;

const renderAt = (url: string, favoritesAppList: string[] = []) => {
    prefs = new BehaviorSubject({appList: {view: 'list', ...emptyFilters, showFavorites: false, favoritesAppList}});
    jest.mocked(services.viewPreferences.getPreferences).mockReturnValue(prefs);
    jest.mocked(services.viewPreferences.getCurrentPreferences).mockImplementation(() => prefs.getValue());
    // The real service publishes every update to the same subject.
    jest.mocked(services.viewPreferences.updatePreferences).mockImplementation(change => prefs.next({...prefs.getValue(), ...change}));
    jest.mocked(useApplicationsList).mockReturnValue(list);
    show = jest.fn();

    const history = createMemoryHistory({initialEntries: [url]});
    const apis = {navigation: new NavigationManager(history), notifications: {show}, popup: {confirm: jest.fn()}, baseHref: '/'};
    render(
        <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
            <Context.Provider value={{...apis, history} as any}>
                <ApplicationsList {...({match: {url: '/applications'}} as any)} />
            </Context.Provider>
        </QueryClientProvider>
    );
    return history;
};

const params = (history: MemoryHistory) => new URLSearchParams(history.location.search);

// What the favorites checkbox does: reports the current preferences with favorites turned on.
const turnFavoritesOn = () => act(() => mockFilterProps.onChange({...mockFilterProps.pref, showFavorites: true} as AppsListPreferences));

beforeEach(() => {
    jest.clearAllMocks();
    mockFilterProps = undefined;
});

test('refuses to turn favorites on when the names would exceed the URL limit', async () => {
    const favorites = Array.from({length: 3000}, (_, i) => `application-name-${String(i).padStart(12, '0')}`);
    const history = renderAt('/applications?view=list', favorites);
    await waitFor(() => expect(mockFilterProps).toBeDefined());
    jest.mocked(services.viewPreferences.updatePreferences).mockClear();

    turnFavoritesOn();

    expect(show).toHaveBeenCalledWith({
        content: 'Favorites filter cannot be applied because it exceeds the 70k character URL limit. Reduce the number of favorites and try again.',
        type: NotificationType.Error
    });
    expect(services.viewPreferences.updatePreferences).not.toHaveBeenCalled();
    expect(params(history).get('showFavorites')).toBeNull();
});

test('turns favorites on when the names fit', async () => {
    const history = renderAt('/applications?view=list', ['team-a/guestbook']);
    await waitFor(() => expect(mockFilterProps).toBeDefined());

    turnFavoritesOn();

    expect(show).not.toHaveBeenCalled();
    await waitFor(() => expect(params(history).get('showFavorites')).toBe('true'));
});

test('goes back to the first page when favorites are turned on', async () => {
    const history = renderAt('/applications?view=list&page=3', ['team-a/guestbook']);
    await waitFor(() => expect(mockFilterProps).toBeDefined());

    turnFavoritesOn();

    await waitFor(() => expect(params(history).get('showFavorites')).toBe('true'));
    expect(params(history).get('page')).toBe('0');
});

test('goes back to the first page when another filter changes', async () => {
    const history = renderAt('/applications?view=list&page=3');
    await waitFor(() => expect(mockFilterProps).toBeDefined());

    act(() => mockFilterProps.onChange({...mockFilterProps.pref, healthFilter: ['Degraded']} as AppsListPreferences));

    await waitFor(() => expect(params(history).get('health')).toBe('Degraded'));
    expect(params(history).get('page')).toBe('0');
});

// Every sidebar filter reports its state when it mounts, so a report that changes nothing must keep the page.
test('keeps the page when the sidebar reports unchanged filters', async () => {
    const history = renderAt('/applications?view=list&page=3&health=Healthy');
    await waitFor(() => expect(mockFilterProps).toBeDefined());

    act(() => mockFilterProps.onChange({...mockFilterProps.pref} as AppsListPreferences));
    await act(async () => {});

    expect(params(history).get('page')).toBe('3');
});

test('keeps the page when the same values come back in another order', async () => {
    const history = renderAt('/applications?view=list&page=3&health=Healthy,Degraded');
    await waitFor(() => expect(mockFilterProps).toBeDefined());

    act(() => mockFilterProps.onChange({...mockFilterProps.pref, healthFilter: ['Degraded', 'Healthy']} as AppsListPreferences));
    await act(async () => {});

    expect(params(history).get('page')).toBe('3');
});

test('goes back to the first page when the search changes', async () => {
    const history = renderAt('/applications?view=list&page=3');

    fireEvent.change(await screen.findByPlaceholderText('Search applications...'), {target: {value: 'guestbook'}});

    await waitFor(() => expect(params(history).get('search')).toBe('guestbook'));
    expect(params(history).get('page')).toBe('0');
});

test('goes back to the first page when regex search is toggled', async () => {
    const history = renderAt('/applications?view=list&page=3');

    fireEvent.click(await screen.findByRole('button', {name: 'Toggle regex search'}));

    await waitFor(() => expect(params(history).get('page')).toBe('0'));
});

test('keeps a favorite starred just before switching view', async () => {
    renderAt('/applications?view=list');
    await screen.findByTitle('Tiles');

    // Starring writes the whole appList with the new favorite, as application-table-row does.
    act(() => services.viewPreferences.updatePreferences({appList: {...prefs.getValue().appList, favoritesAppList: ['team-a/guestbook']}}));
    fireEvent.click(screen.getByTitle('Tiles'));

    await waitFor(() => expect(jest.mocked(services.viewPreferences.updatePreferences).mock.lastCall[0].appList.view).toBe('tiles'));
    expect(jest.mocked(services.viewPreferences.updatePreferences).mock.lastCall[0].appList.favoritesAppList).toEqual(['team-a/guestbook']);
});
