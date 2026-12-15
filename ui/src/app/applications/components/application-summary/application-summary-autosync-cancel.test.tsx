import {QueryClient} from '@tanstack/react-query';
import * as React from 'react';
import {fireEvent, render, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';
import {MemoryRouter} from 'react-router';

import {Provider} from '../../../shared/context';
import {Application} from '../../../shared/models';
import {accountQueries} from '../../../shared/queries';
import {services} from '../../../shared/services';
import {ApplicationSummary} from './application-summary';

jest.mock('../../../shared/components', () => ({
    ...jest.requireActual('../../../shared/components'),
    BadgePanel: () => null,
    EditablePanel: () => null
}));

jest.mock('../../../shared/components/deep-links', () => ({DeepLinks: (): null => null}));

jest.mock('../application-retry-options/application-retry-options', () => ({ApplicationRetryOptions: (): null => null}));

jest.mock('./edit-notification-subscriptions', () => ({
    EditNotificationSubscriptions: (): null => null,
    useEditNotificationSubscriptions: () => ({onResetNotificationSubscriptions: jest.fn(), withNotificationSubscriptions: (fn: any) => fn})
}));

jest.mock('../../../shared/services', () => ({
    services: {
        accounts: {canI: jest.fn(() => Promise.resolve(true))},
        applications: {runResourceAction: jest.fn(() => Promise.resolve({})), getLinks: jest.fn(() => Promise.resolve({items: []}))},
        projects: {list: jest.fn(() => Promise.resolve([]))},
        clusters: {list: jest.fn(() => Promise.resolve([]))}
    }
}));

const baseApp = {
    metadata: {name: 'my-app', namespace: 'argocd'},
    spec: {
        project: 'default',
        source: {repoURL: 'https://github.com/example/repo.git', path: '.'},
        destination: {server: 'https://kubernetes.default.svc', namespace: 'default'}
    },
    status: {
        sync: {status: 'Synced'},
        health: {status: 'Healthy'},
        summary: {images: []},
        resources: [],
        history: []
    }
} as Application;

const summaryJsx = (app: Application, popupConfirm: jest.Mock, updateApp: jest.Mock, queryClient = new QueryClient()) => (
    <Provider value={{notifications: {show: jest.fn()}, navigation: {goto: jest.fn()}, popup: {confirm: popupConfirm}, queryClient} as any}>
        <MemoryRouter>
            <ApplicationSummary app={app} updateApp={updateApp} />
        </MemoryRouter>
    </Provider>
);

describe('ApplicationSummary enable auto-sync checkbox', () => {
    beforeEach(() => jest.clearAllMocks());

    it('reverts to unchecked when the confirmation is cancelled', async () => {
        const popupConfirm = jest.fn(() => Promise.resolve(false));
        const updateApp = jest.fn(() => Promise.resolve({}));
        render(summaryJsx(baseApp, popupConfirm, updateApp));

        const checkbox = document.querySelector('#enable-auto-sync') as HTMLInputElement;
        expect(checkbox).not.toBeNull();
        expect(checkbox.checked).toBe(false);

        fireEvent.click(checkbox);

        await waitFor(() => expect(popupConfirm).toHaveBeenCalledWith('Enable Auto-Sync?', expect.anything()));
        expect(updateApp).not.toHaveBeenCalled();
        expect(checkbox.checked).toBe(false);
    });

    it('stays checked and updates the app when the confirmation is accepted', async () => {
        const popupConfirm = jest.fn(() => Promise.resolve(true));
        const updateApp = jest.fn(() => Promise.resolve({}));
        const {rerender} = render(summaryJsx(baseApp, popupConfirm, updateApp));

        const checkbox = document.querySelector('#enable-auto-sync') as HTMLInputElement;
        expect(checkbox.checked).toBe(false);

        fireEvent.click(checkbox);

        await waitFor(() => expect(updateApp).toHaveBeenCalled());
        const updated = updateApp.mock.calls[0][0] as Application;
        expect(updated.spec.syncPolicy.automated.enabled).toBe(true);

        // Simulate the parent applying the update: the checkbox then shows enabled.
        rerender(summaryJsx(updated, popupConfirm, updateApp));
        expect((document.querySelector('#enable-auto-sync') as HTMLInputElement).checked).toBe(true);
    });

    it('rechecks the update permission instead of using a cached answer', async () => {
        const queryClient = new QueryClient();
        queryClient.setQueryData(accountQueries.canI('applications', 'update', 'default/argocd/my-app').queryKey, false);
        const updateApp = jest.fn(() => Promise.resolve({}));
        render(
            summaryJsx(
                baseApp,
                jest.fn(() => Promise.resolve(true)),
                updateApp,
                queryClient
            )
        );

        fireEvent.click(document.querySelector('#enable-auto-sync'));

        await waitFor(() => expect(updateApp).toHaveBeenCalled());
        expect(services.accounts.canI).toHaveBeenCalledWith('applications', 'update', 'default/argocd/my-app');
        expect(services.applications.runResourceAction).not.toHaveBeenCalled();
    });
});
