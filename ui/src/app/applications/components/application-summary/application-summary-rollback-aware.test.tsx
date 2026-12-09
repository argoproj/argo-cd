import * as React from 'react';
import {NotificationType} from 'argo-ui';
import {fireEvent, render, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';
import {MemoryRouter} from 'react-router';

import {AuthSettingsCtx, Provider} from '../../../shared/context';
import {Application, AuthSettings, Automated} from '../../../shared/models';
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

const appWithAutomated = (automated?: Automated) =>
    ({
        metadata: {name: 'my-app', namespace: 'argocd'},
        spec: {
            project: 'default',
            source: {repoURL: 'https://github.com/example/repo.git', path: '.'},
            destination: {server: 'https://kubernetes.default.svc', namespace: 'default'},
            syncPolicy: automated ? {automated} : undefined
        },
        status: {
            sync: {status: 'Synced'},
            health: {status: 'Healthy'},
            summary: {images: []},
            resources: [],
            history: []
        }
    }) as Application;

const summaryJsx = (app: Application, popupConfirm: jest.Mock, updateApp: jest.Mock, rollbackAwareAutoSyncEnabled = false, showNotification: jest.Mock = jest.fn()) => (
    <Provider value={{notifications: {show: showNotification}, navigation: {goto: jest.fn()}, popup: {confirm: popupConfirm}} as any}>
        <AuthSettingsCtx.Provider value={{rollbackAwareAutoSyncEnabled} as AuthSettings}>
            <MemoryRouter>
                <ApplicationSummary app={app} updateApp={updateApp} />
            </MemoryRouter>
        </AuthSettingsCtx.Provider>
    </Provider>
);

const rollbackAwareCheckbox = () => document.querySelector('#rollback-aware') as HTMLInputElement;

describe('ApplicationSummary pause after rollback checkbox', () => {
    beforeEach(() => jest.clearAllMocks());

    it('shows the instance-wide default when the application does not set it', () => {
        render(summaryJsx(appWithAutomated({prune: false, selfHeal: false, enabled: true}), jest.fn(), jest.fn(), true));
        expect(rollbackAwareCheckbox()).not.toBeNull();
        expect(rollbackAwareCheckbox().checked).toBe(true);
    });

    it('shows the application value over the instance-wide default', () => {
        render(summaryJsx(appWithAutomated({prune: false, selfHeal: false, enabled: true, rollbackAware: false}), jest.fn(), jest.fn(), true));
        expect(rollbackAwareCheckbox().checked).toBe(false);
    });

    it('sets rollbackAware and keeps the other automated options when confirmed', async () => {
        const popupConfirm = jest.fn(() => Promise.resolve(true));
        const updateApp = jest.fn(() => Promise.resolve({}));
        render(summaryJsx(appWithAutomated({prune: true, selfHeal: true, enabled: false}), popupConfirm, updateApp));

        fireEvent.click(rollbackAwareCheckbox());

        await waitFor(() => expect(updateApp).toHaveBeenCalled());
        expect(popupConfirm).toHaveBeenCalledWith('Enable Pause After Rollback?', expect.anything());
        const updated = updateApp.mock.calls[0][0] as Application;
        expect(updated.spec.syncPolicy.automated).toEqual({prune: true, selfHeal: true, enabled: false, rollbackAware: true});
    });

    it('does not enable auto-sync on an application without an automated policy', async () => {
        const popupConfirm = jest.fn(() => Promise.resolve(true));
        const updateApp = jest.fn(() => Promise.resolve({}));
        render(summaryJsx(appWithAutomated(), popupConfirm, updateApp));

        fireEvent.click(rollbackAwareCheckbox());

        await waitFor(() => expect(updateApp).toHaveBeenCalled());
        const updated = updateApp.mock.calls[0][0] as Application;
        expect(updated.spec.syncPolicy.automated).toEqual({prune: false, selfHeal: false, enabled: false, rollbackAware: true});
    });

    it('does not update the application when the confirmation is cancelled', async () => {
        const popupConfirm = jest.fn(() => Promise.resolve(false));
        const updateApp = jest.fn(() => Promise.resolve({}));
        render(summaryJsx(appWithAutomated({prune: false, selfHeal: false, enabled: true}), popupConfirm, updateApp));

        fireEvent.click(rollbackAwareCheckbox());

        await waitFor(() => expect(popupConfirm).toHaveBeenCalled());
        expect(updateApp).not.toHaveBeenCalled();
    });

    it('writes an explicit false and keeps auto-sync enabled when unchecked against an enabled default', async () => {
        const popupConfirm = jest.fn((_title: string, _text: string) => Promise.resolve(true));
        const updateApp = jest.fn((_app: Application) => Promise.resolve({}));
        render(summaryJsx(appWithAutomated({prune: false, selfHeal: false, enabled: true}), popupConfirm, updateApp, true));
        expect(rollbackAwareCheckbox().checked).toBe(true);

        fireEvent.click(rollbackAwareCheckbox());

        await waitFor(() => expect(updateApp).toHaveBeenCalledTimes(1));
        expect(popupConfirm).toHaveBeenCalledWith('Disable Pause After Rollback?', expect.stringContaining('Rollbacks are then rejected while auto-sync is enabled'));
        expect(updateApp.mock.calls[0][0].spec.syncPolicy.automated).toEqual({prune: false, selfHeal: false, enabled: true, rollbackAware: false});
    });

    it('shows an error notification when the update fails', async () => {
        const popupConfirm = jest.fn(() => Promise.resolve(true));
        const updateApp = jest.fn(() => Promise.reject(new Error('forbidden')));
        const showNotification = jest.fn();
        render(summaryJsx(appWithAutomated({prune: false, selfHeal: false, enabled: true}), popupConfirm, updateApp, false, showNotification));

        fireEvent.click(rollbackAwareCheckbox());

        await waitFor(() => expect(showNotification).toHaveBeenCalledTimes(1));
        expect(showNotification).toHaveBeenCalledWith(expect.objectContaining({type: NotificationType.Error}));
    });
});
