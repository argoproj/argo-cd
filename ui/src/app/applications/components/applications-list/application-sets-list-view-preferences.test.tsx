import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {act, fireEvent, render, screen} from '@testing-library/react';
import '@testing-library/jest-dom';
import {NavigationManager} from 'argo-ui';
import {createMemoryHistory, MemoryHistory} from 'history';

import {AuthSettingsCtx, Context} from '../../../shared/context';
import * as models from '../../../shared/models';
import {AppsListPreferences, services} from '../../../shared/services';
import {ApplicationSetsList} from './application-sets-list';

// Renders the page with the real preferences service, navigation, filters, rows and tiles. Only the data
// source and the page chrome around the list are stubbed.

jest.mock('argo-ui', () => ({...jest.requireActual('argo-ui'), Tooltip: (props: {children: React.ReactNode}) => props.children}));
jest.mock('../../../shared/services', () => {
    const actual = jest.requireActual('../../../shared/services/view-preferences-service');
    return {...actual, services: {viewPreferences: new actual.ViewPreferencesService()}};
});
jest.mock('../../../shared/components', () => ({
    ...jest.requireActual('../../../shared/components'),
    Page: ({children}: {children: React.ReactNode}) => <>{children}</>,
    FlexTopBar: ({toolbar}: {toolbar?: {tools?: React.ReactNode; options?: React.ReactNode}}) => (
        <>
            {toolbar?.tools}
            {toolbar?.options}
        </>
    )
}));
jest.mock('../../../sidebar/sidebar', () => {
    const target = {current: document.body.appendChild(document.createElement('div'))};
    return {useSidebarTarget: () => target};
});

const appSet = (name: string, env: string) =>
    ({
        kind: 'ApplicationSet',
        metadata: {name, namespace: 'argocd', creationTimestamp: '2026-01-01T00:00:00Z', labels: {env}},
        spec: {generators: [], template: {metadata: {}, spec: {project: 'default', source: {}, destination: {}}}},
        status: {}
    }) as unknown as models.ApplicationSet;
const mockAppSets = [appSet('billing', 'prod'), appSet('search', 'staging')];
jest.mock('./application-sets-list-client', () => ({
    useApplicationSetsList: () => ({appSets: mockAppSets, loading: false, failed: false, retry: jest.fn()})
}));

const renderAt = (url: string) => {
    const history = createMemoryHistory({initialEntries: [url]});
    const apis = {navigation: new NavigationManager(history), notifications: {show: jest.fn()}, popup: {confirm: jest.fn()}, baseHref: '/'};
    const {container} = render(
        <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
            <Context.Provider value={{...apis, history} as any}>
                <AuthSettingsCtx.Provider value={{appsInAnyNamespaceEnabled: false} as models.AuthSettings}>
                    <ApplicationSetsList {...({match: {url: '/applicationsets'}} as any)} />
                </AuthSettingsCtx.Provider>
            </Context.Provider>
        </QueryClientProvider>
    );
    return {history, container};
};

const current = () => services.viewPreferences.getCurrentPreferences();
const saveAppList = (change: Partial<AppsListPreferences>) => services.viewPreferences.updatePreferences({appList: {...current().appList, ...change}});
// What another tab does: it writes the stored preferences, and this page hears of it through a storage event.
const saveInAnotherTab = (change: Partial<AppsListPreferences>) => {
    const stored = JSON.parse(window.localStorage.getItem('view_preferences'));
    const newValue = JSON.stringify({...stored, appList: {...stored.appList, ...change}});
    window.localStorage.setItem('view_preferences', newValue);
    window.dispatchEvent(new StorageEvent('storage', {key: 'view_preferences', newValue}));
};
const params = (history: MemoryHistory) => new URLSearchParams(history.location.search);
// Each row and each tile has exactly one link labelled with the ApplicationSet name.
const listed = (name: string) => screen.queryByLabelText(name);
const star = (name: string) => listed(name).closest('.argo-table-list__row').querySelector('.fa-star');
const isFavorite = (name: string) => star(name).classList.contains('fas');
const filtersShown = () => screen.queryByText('ApplicationSet filters') !== null;

beforeEach(() => {
    window.localStorage.clear();
    services.viewPreferences.init();
    // init() keeps the in-memory preferences after the first test, so reset what these tests change.
    saveAppList({view: 'list', labelsFilter: [], healthFilter: [], showFavorites: false, favoritesAppList: []});
    services.viewPreferences.updatePreferences({hideSidebar: false});
});

describe('ApplicationSetsList layout', () => {
    it('uses the stored layout and follows a change made in another tab', () => {
        saveAppList({view: 'tiles'});
        const {container} = renderAt('/applicationsets');
        expect(container.querySelector('.applications-tiles')).toBeInTheDocument();
        expect(container.querySelector('.applications-table')).not.toBeInTheDocument();

        act(() => saveInAnotherTab({view: 'list'}));

        expect(container.querySelector('.applications-table')).toBeInTheDocument();
        expect(container.querySelector('.applications-tiles')).not.toBeInTheDocument();
    });

    it('prefers the layout in the URL over the stored one', () => {
        saveAppList({view: 'tiles'});
        const {container} = renderAt('/applicationsets?view=list');

        expect(container.querySelector('.applications-table')).toBeInTheDocument();
        expect(container.querySelector('.applications-tiles')).not.toBeInTheDocument();
    });
});

describe('ApplicationSetsList filters', () => {
    it('filters by the stored labels when the URL has none', () => {
        saveAppList({labelsFilter: ['env=staging']});
        renderAt('/applicationsets');

        expect(listed('search')).toBeInTheDocument();
        expect(listed('billing')).not.toBeInTheDocument();
    });

    it('prefers the labels in the URL over the stored ones and follows navigation', () => {
        saveAppList({labelsFilter: ['env=prod']});
        const {history} = renderAt('/applicationsets?labels=env%253Dstaging');
        expect(listed('search')).toBeInTheDocument();
        expect(listed('billing')).not.toBeInTheDocument();

        act(() => history.push('/applicationsets?labels=env%253Dprod'));

        expect(listed('billing')).toBeInTheDocument();
        expect(listed('search')).not.toBeInTheDocument();
    });

    it('clears the filters in the stored preferences and in the URL from the empty state', () => {
        saveAppList({favoritesAppList: ['argocd/billing']});
        const {history} = renderAt('/applicationsets?labels=env%253Dnone&showFavorites=true');
        expect(screen.getByText('No matching application sets found')).toBeInTheDocument();
        // The sidebar filters save what the URL holds when they mount.
        expect(current().appList.labelsFilter).toEqual(['env=none']);
        expect(current().appList.showFavorites).toBe(true);

        fireEvent.click(screen.getByText('clear filters'));

        expect(listed('billing')).toBeInTheDocument();
        expect(listed('search')).toBeInTheDocument();
        expect(current().appList.labelsFilter).toEqual([]);
        expect(current().appList.showFavorites).toBe(false);
        expect(current().appList.favoritesAppList).toEqual(['argocd/billing']);
        expect(params(history).get('labels')).toBe('');
        expect(params(history).get('showFavorites')).toBeNull();
    });

    it('hides the filters while the sidebar is collapsed and shows them again when it is expanded', () => {
        services.viewPreferences.updatePreferences({hideSidebar: true});
        renderAt('/applicationsets');
        expect(filtersShown()).toBe(false);

        act(() => services.viewPreferences.updatePreferences({hideSidebar: false}));

        expect(filtersShown()).toBe(true);
    });
});

describe.each(['list', 'tiles'])('ApplicationSetsList favorites in the %s layout', view => {
    it('marks an ApplicationSet as a favorite and remembers it', () => {
        renderAt(`/applicationsets?view=${view}`);
        expect(isFavorite('search')).toBe(false);

        fireEvent.click(star('search').closest('button'));

        expect(isFavorite('search')).toBe(true);
        expect(isFavorite('billing')).toBe(false);
        expect(current().appList.favoritesAppList).toEqual(['argocd/search']);
    });

    it('follows favorites changed in another tab', () => {
        renderAt(`/applicationsets?view=${view}`);
        expect(isFavorite('billing')).toBe(false);

        act(() => saveInAnotherTab({favoritesAppList: ['argocd/billing']}));

        expect(isFavorite('billing')).toBe(true);
        expect(isFavorite('search')).toBe(false);
    });
});
