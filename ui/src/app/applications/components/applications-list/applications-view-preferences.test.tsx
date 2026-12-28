import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {act, fireEvent, render, screen} from '@testing-library/react';
import '@testing-library/jest-dom';

import {AuthSettingsCtx, Context} from '../../../shared/context';
import * as models from '../../../shared/models';
import {services} from '../../../shared/services';
import {ApplicationsTable} from './applications-table';
import {ApplicationTiles} from './applications-tiles';

jest.mock('argo-ui', () => ({...jest.requireActual('argo-ui'), Tooltip: (props: {children: React.ReactNode}) => props.children}));
jest.mock('../../../shared/services', () => {
    const {ViewPreferencesService} = jest.requireActual('../../../shared/services/view-preferences-service');
    return {services: {viewPreferences: new ViewPreferencesService()}};
});

const application = (name: string) =>
    ({
        kind: 'Application',
        metadata: {name, namespace: 'argocd', creationTimestamp: '2026-01-01T00:00:00Z', annotations: {}, labels: {}},
        spec: {
            project: 'default',
            source: {repoURL: 'https://github.com/example/repo', path: '.', targetRevision: 'HEAD'},
            destination: {server: 'https://kubernetes.default.svc', namespace: 'default'}
        },
        status: {health: {status: 'Healthy'}, sync: {status: 'Synced'}, summary: {}}
    }) as models.Application;
const applications = [application('guestbook'), application('helm-guestbook')];

const context = {baseHref: '/', navigation: {goto: jest.fn()}, notifications: {show: jest.fn()}} as any;
const list = (List: typeof ApplicationsTable | typeof ApplicationTiles) => (
    <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
        <Context.Provider value={context}>
            <AuthSettingsCtx.Provider value={{appsInAnyNamespaceEnabled: false} as models.AuthSettings}>
                <List applications={applications} syncApplication={jest.fn()} refreshApplication={jest.fn()} deleteApplication={jest.fn()} />
            </AuthSettingsCtx.Provider>
        </Context.Provider>
    </QueryClientProvider>
);

const current = () => services.viewPreferences.getCurrentPreferences();
const saveFavorites = (favoritesAppList: string[]) => services.viewPreferences.updatePreferences({appList: {...current().appList, favoritesAppList}});
// Each row and each tile has exactly one link labelled with the application name.
const appLink = (name: string) => screen.getByLabelText(name);
const star = (name: string) => appLink(name).closest('.argo-table-list__row').querySelector('.fa-star');
const isFavorite = (name: string) => star(name).classList.contains('fas');

describe.each([
    ['ApplicationsTable', ApplicationsTable],
    ['ApplicationTiles', ApplicationTiles]
])('%s', (_, List) => {
    beforeEach(() => {
        window.localStorage.clear();
        services.viewPreferences.init();
        // init() keeps the in-memory preferences after the first test, so reset what these tests change.
        saveFavorites([]);
        services.viewPreferences.updatePreferences({appDetails: {...current().appDetails, view: 'tree'}});
    });

    it('marks an application as a favorite and remembers it', () => {
        render(list(List));
        expect(isFavorite('helm-guestbook')).toBe(false);

        fireEvent.click(star('helm-guestbook').closest('button'));

        expect(isFavorite('helm-guestbook')).toBe(true);
        expect(isFavorite('guestbook')).toBe(false);
        expect(current().appList.favoritesAppList).toEqual(['argocd/helm-guestbook']);
    });

    it('follows favorites changed elsewhere, such as in another tab', () => {
        render(list(List));
        expect(isFavorite('guestbook')).toBe(false);

        act(() => saveFavorites(['argocd/guestbook']));

        expect(isFavorite('guestbook')).toBe(true);
        expect(isFavorite('helm-guestbook')).toBe(false);
    });

    it('links each application to the view last used on the details page', () => {
        services.viewPreferences.updatePreferences({appDetails: {...current().appDetails, view: 'network'}});
        render(list(List));

        expect(appLink('guestbook')).toHaveAttribute('href', '/applications/argocd/guestbook?view=network');
    });
});
