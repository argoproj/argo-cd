import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {act, cleanup, fireEvent, render, screen, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';
import {NavigationManager} from 'argo-ui';
import {createBrowserHistory, createMemoryHistory, MemoryHistory} from 'history';
import * as React from 'react';
import {BehaviorSubject} from 'rxjs';

import {Context} from '../../../shared/context';
import {Application} from '../../../shared/models';
import {services} from '../../../shared/services';
import {useApplicationsList} from './applications-list-client';
import {AppsListSourceResult} from './applications-list-source';

// Renders the page with the real navigation and URL handling, and stubs the parts around it: the data
// source, the table and the panels.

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
    // Render the toolbar's tools so the search bar is on the page.
    FlexTopBar: ({toolbar}: {toolbar?: {tools?: React.ReactNode}}) => <>{toolbar?.tools}</>
}));

let mockUseRealTooltip = false;
jest.mock('argo-ui', () => {
    const actual = jest.requireActual('argo-ui');
    const RealTooltip = actual.Tooltip;
    return {
        ...actual,
        Tooltip: (props: {children?: React.ReactNode}) => (mockUseRealTooltip ? <RealTooltip {...(props as any)} /> : <>{props.children}</>)
    };
});

jest.mock('../../../sidebar/sidebar', () => {
    const target = {current: document.createElement('div')};
    return {useSidebarTarget: () => target};
});

jest.mock('./applications-list-client', () => ({
    useApplicationsList: jest.fn(),
    AppsListPaginate: ({list, children}: {list: AppsListSourceResult; children: (rows: Application[], virtual: boolean) => React.ReactNode}) => <>{children(list.rows, false)}</>
}));

jest.mock('./applications-filter', () => ({ApplicationsFilter: () => null}));
jest.mock('./applications-status-bar', () => ({AppsStatusBar: () => null}));
jest.mock('../applications-sync-panel/applications-sync-panel', () => ({ApplicationsSyncPanel: () => null}));
jest.mock('../applications-refresh-panel/applications-refresh-panel', () => ({ApplicationsRefreshPanel: () => null}));
jest.mock('../application-create-panel/application-create-panel', () => ({ApplicationCreatePanel: () => null}));

// Both views render the same stub, so a test can sync from either.
const mockSyncButtons = ({applications, syncApplication}: {applications: Application[]; syncApplication: (name: string, namespace: string) => void}) => (
    <>
        {applications.map(app => (
            <button key={app.metadata.name} onClick={() => syncApplication(app.metadata.name, app.metadata.namespace)}>
                Sync {app.metadata.name}
            </button>
        ))}
    </>
);
jest.mock('./applications-table', () => ({ApplicationsTable: mockSyncButtons}));
jest.mock('./applications-tiles', () => ({ApplicationTiles: mockSyncButtons}));

jest.mock('../application-sync-panel/application-sync-panel', () => ({
    ApplicationSyncPanel: ({application, hide}: {application: Application; hide: () => void}) =>
        application && (
            <div>
                Syncing {application.metadata.name}
                <button onClick={hide}>Close</button>
            </div>
        )
}));

import {ApplicationsList} from './applications-list';

const app = (name: string, namespace: string) => ({metadata: {name, namespace}, spec: {}, status: {}}) as unknown as Application;

const list = (rows: Application[]) =>
    ({
        loading: false,
        failed: false,
        retry: jest.fn(),
        rows,
        facets: {},
        stats: {total: rows.length},
        noApplications: false,
        searchSuggestions: rows,
        markRefreshing: jest.fn()
    }) as unknown as AppsListSourceResult;

const renderAt = (url: string) => {
    const history = createMemoryHistory({initialEntries: [url]});
    const apis = {navigation: new NavigationManager(history), notifications: {show: jest.fn()}, popup: {confirm: jest.fn()}, baseHref: '/'};
    const props = {match: {url: '/applications'}} as any;
    render(
        <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
            <Context.Provider value={{...apis, history} as any}>
                <ApplicationsList {...props} />
            </Context.Provider>
        </QueryClientProvider>
    );
    return history;
};

const params = (history: MemoryHistory) => new URLSearchParams(history.location.search);
const listedNamespace = () => jest.mocked(useApplicationsList).mock.lastCall[0].appNamespace;

beforeEach(() => {
    jest.clearAllMocks();
    // One stable object: useViewPreferences re-renders whenever the snapshot changes identity.
    const prefs = new BehaviorSubject({appList: {view: 'list'}} as any);
    jest.mocked(services.viewPreferences.getPreferences).mockReturnValue(prefs);
    jest.mocked(services.viewPreferences.getCurrentPreferences).mockImplementation(() => prefs.getValue());
    jest.mocked(useApplicationsList).mockReturnValue(list([app('guestbook', 'team-a')]));
    jest.mocked(services.applications.get).mockImplementation((name, namespace) => Promise.resolve(app(name, namespace)));
});

test.each(['list', 'tiles'])('syncing an application from the %s view opens its panel without scoping the list to its namespace', async view => {
    const history = renderAt(`/applications?view=${view}`);
    expect(listedNamespace()).toBeNull();

    fireEvent.click(await screen.findByText('Sync guestbook'));

    expect(await screen.findByText('Syncing guestbook')).toBeInTheDocument();
    expect(services.applications.get).toHaveBeenCalledWith('guestbook', 'team-a', 'application');
    expect(params(history).get('appNamespace')).toBeNull();
    expect(listedNamespace()).toBeNull();

    fireEvent.click(screen.getByText('Close'));

    await waitFor(() => expect(screen.queryByText('Syncing guestbook')).not.toBeInTheDocument());
    expect(params(history).get('syncApp')).toBeNull();
    expect(params(history).get('syncAppNamespace')).toBeNull();
});

test('keeps the list scoped to the namespace in the URL across syncing an application', async () => {
    const history = renderAt('/applications?appNamespace=team-a');
    expect(listedNamespace()).toBe('team-a');

    fireEvent.click(await screen.findByText('Sync guestbook'));
    await screen.findByText('Syncing guestbook');
    fireEvent.click(screen.getByText('Close'));
    await act(async () => {});

    expect(params(history).get('appNamespace')).toBe('team-a');
    expect(listedNamespace()).toBe('team-a');
});

test.each(['list', 'tiles'])('shows the health status bar toggle in the %s view', async view => {
    renderAt(`/applications?view=${view}`);
    expect(await screen.findByLabelText('Toggle regex search')).toBeInTheDocument();
    expect(screen.getByLabelText('Toggle health status bar')).toBeInTheDocument();
});

test('hides the health status bar toggle in the summary view', async () => {
    renderAt('/applications?view=summary');
    expect(await screen.findByLabelText('Toggle regex search')).toBeInTheDocument();
    expect(screen.queryByLabelText('Toggle health status bar')).not.toBeInTheDocument();
});

test('a failed cluster list is not an unhandled rejection outside the summary view', async () => {
    jest.mocked(services.clusters.list).mockRejectedValueOnce(new Error('boom'));
    renderAt('/applications?view=list');
    await screen.findByText('Sync guestbook');
    await act(async () => {});
});

// #31194: opening the New App panel only changes ?new=, so the toolbar's props stay the same. With the React
// Compiler (used in production and, since #31196, in Jest) the search bar element is memoized and must subscribe
// to the URL itself to turn its "/" shortcut off. A browser history keeps window.location in sync, as in the app.
test('the "/" search shortcut is off while the New App panel is open', async () => {
    const history = createBrowserHistory();
    history.replace('/applications?view=list');
    const apis = {navigation: new NavigationManager(history), notifications: {show: jest.fn()}, popup: {confirm: jest.fn()}, baseHref: '/'};
    render(
        <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
            <Context.Provider value={{...apis, history} as any}>
                <ApplicationsList {...({match: {url: '/applications'}} as any)} />
            </Context.Provider>
        </QueryClientProvider>
    );
    const input = await screen.findByPlaceholderText('Search applications...');
    const pressSlash = () => {
        fireEvent.keyDown(document.body, {key: '/', keyCode: 191});
        fireEvent.keyUp(document.body, {key: '/', keyCode: 191});
    };

    pressSlash();
    expect(input).toHaveFocus();
    act(() => input.blur());

    act(() => history.push('/applications?view=list&new=%7B%7D'));
    pressSlash();
    expect(input).not.toHaveFocus();
});

test('applications-list accordion button exposes an accessible name, aria-pressed state, and hides decorative icon', async () => {
    renderAt('/applications?view=list');
    const accordionButton = await screen.findByRole('button', {name: 'Toggle health status bar'});

    expect(accordionButton).toHaveClass('applications-list__accordion');
    expect(accordionButton).toHaveAttribute('type', 'button');
    expect(accordionButton).toHaveAttribute('aria-pressed', 'false');
    expect(accordionButton).not.toHaveAttribute('aria-expanded');
    expect(accordionButton.querySelector('i')).toHaveAttribute('aria-hidden', 'true');

    fireEvent.click(accordionButton);
    expect(services.viewPreferences.updatePreferences).toHaveBeenCalledWith(
        expect.objectContaining({
            appList: expect.objectContaining({
                statusBarView: expect.objectContaining({showHealthStatusBar: true})
            })
        })
    );
});

test('applications-list accordion button reports aria-pressed="true" when health status bar preference is enabled', async () => {
    const prefs = new BehaviorSubject({appList: {view: 'list', statusBarView: {showHealthStatusBar: true}}} as any);
    jest.mocked(services.viewPreferences.getPreferences).mockReturnValue(prefs);
    jest.mocked(services.viewPreferences.getCurrentPreferences).mockImplementation(() => prefs.getValue());

    renderAt('/applications?view=list');
    const accordionButton = await screen.findByRole('button', {name: 'Toggle health status bar'});

    expect(accordionButton).toHaveAttribute('aria-pressed', 'true');
    expect(accordionButton).not.toHaveAttribute('aria-expanded');
});

test('applications-list accordion button keeps DOM node and keyboard focus when toggled', async () => {
    const prefs = new BehaviorSubject({appList: {view: 'list', statusBarView: {showHealthStatusBar: false}}} as any);
    jest.mocked(services.viewPreferences.getPreferences).mockReturnValue(prefs);
    jest.mocked(services.viewPreferences.getCurrentPreferences).mockImplementation(() => prefs.getValue());
    jest.mocked(services.viewPreferences.updatePreferences).mockImplementation(next => prefs.next({...prefs.getValue(), ...next}));

    renderAt('/applications?view=list');
    const accordionButton = await screen.findByRole('button', {name: 'Toggle health status bar'});
    accordionButton.focus();
    expect(accordionButton).toHaveFocus();

    fireEvent.click(accordionButton);

    const updatedButton = screen.getByRole('button', {name: 'Toggle health status bar'});
    expect(updatedButton).toBe(accordionButton);
    expect(updatedButton).toHaveAttribute('aria-pressed', 'true');
    expect(updatedButton).toHaveFocus();
});

test('applications-list health status bar toggle keeps real tooltip interactive without aria-expanded on hover', async () => {
    mockUseRealTooltip = true;
    try {
        await act(async () => {
            renderAt('/applications?view=list');
        });
        const accordionButton = (await screen.findByRole('button', {name: 'Toggle health status bar'})) as HTMLElement & {
            _tippy?: {props: {interactive: boolean}};
        };

        await waitFor(() => expect(accordionButton._tippy?.props.interactive).toBe(true));
        await waitFor(() => expect(accordionButton).not.toHaveAttribute('aria-expanded'));

        await act(async () => {
            fireEvent.mouseEnter(accordionButton);
        });
        await waitFor(() => expect(accordionButton).not.toHaveAttribute('aria-expanded'));
    } finally {
        await act(async () => {
            cleanup();
        });
        mockUseRealTooltip = false;
    }
});
