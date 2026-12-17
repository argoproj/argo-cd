import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {fireEvent, render, screen, waitFor} from '@testing-library/react';
import {Provider} from '../../../shared/context';
import * as models from '../../../shared/models';
import {services} from '../../../shared/services';
import {ResourcesSyncPanel} from './resources-sync-panel';

// lodash-es ships as untransformed ESM under node_modules and is not covered by the jest
// transform config, so map the single helper the retry options use to a CJS-friendly stub.
jest.mock('lodash-es', () => ({
    __esModule: true,
    omit: (value: any, ...keys: string[]) => Object.fromEntries(Object.entries(value || {}).filter(([key]) => !keys.flat().includes(key)))
}));

jest.mock('../../../shared/services', () => ({
    services: {
        applications: {
            sync: jest.fn(() => Promise.resolve(true))
        },
        authService: {
            settings: jest.fn(() => Promise.resolve({}))
        }
    }
}));

const newApp = (name: string, syncPolicy?: models.SyncPolicy) => ({metadata: {name, namespace: 'argocd'}, spec: {syncPolicy}}) as unknown as models.Application;

const newResource = (appName: string, kind: string, name: string, extra: Partial<models.Resource> = {}) =>
    ({appName, appNamespace: 'argocd', group: '', version: 'v1', kind, name, namespace: 'default', status: 'OutOfSync', ...extra}) as models.Resource;

const guestbook = newApp('guestbook');
const billing = newApp('billing', {manualDefaults: {prune: true}} as models.SyncPolicy);

const web = newResource('guestbook', 'Service', 'web');
const settings = newResource('guestbook', 'ConfigMap', 'settings', {status: 'Synced'});
const migrate = newResource('guestbook', 'Job', 'migrate', {hook: true});
const api = newResource('billing', 'Deployment', 'api', {group: 'apps', namespace: 'billing'});

const ctx = {
    popup: {confirm: jest.fn(), prompt: jest.fn()},
    notifications: {show: jest.fn()},
    navigation: {goto: jest.fn()},
    baseHref: '/',
    history: null
} as any;

const renderPanel = () => {
    // The sync options load the server settings through react-query.
    const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
    render(
        <QueryClientProvider client={client}>
            <Provider value={ctx}>
                <ResourcesSyncPanel show={true} resources={[web, settings, migrate, api]} apps={[guestbook, billing]} hide={jest.fn()} />
            </Provider>
        </QueryClientProvider>
    );
};

const checkboxOf = (text: string) => screen.getByText(text, {exact: false}).closest('label').querySelector('input') as HTMLInputElement;

const syncButton = () => screen.getByRole('button', {name: 'Sync'});

const syncCalls = () => (services.applications.sync as jest.Mock).mock.calls;

describe('ResourcesSyncPanel', () => {
    beforeEach(() => jest.clearAllMocks());

    it('sends one sync per app with only the selected resources of that app', async () => {
        renderPanel();
        await waitFor(() => expect(syncButton()).toBeEnabled());

        fireEvent.click(checkboxOf('Service/web'));
        fireEvent.click(checkboxOf('Deployment/api'));
        fireEvent.click(syncButton());

        await waitFor(() => expect(syncCalls()).toHaveLength(2));
        // name, namespace, revision, prune, dryRun, strategy, resources
        expect(syncCalls()[0].slice(0, 7)).toEqual(['guestbook', 'argocd', '', false, false, {hook: {force: false}}, [{group: '', kind: 'Service', name: 'web', namespace: 'default'}]]);
        // billing's manualDefaults prune applies because the Prune checkbox was left untouched.
        expect(syncCalls()[1].slice(0, 7)).toEqual([
            'billing',
            'argocd',
            '',
            true,
            false,
            {hook: {force: false}},
            [{group: 'apps', kind: 'Deployment', name: 'api', namespace: 'billing'}]
        ]);
        expect(ctx.notifications.show).not.toHaveBeenCalled();
    });

    it('selects only out-of-sync resources with the out of sync shortcut', async () => {
        renderPanel();
        await waitFor(() => expect(syncButton()).toBeEnabled());

        fireEvent.click(screen.getByText('out of sync'));

        expect(checkboxOf('Service/web').checked).toBe(true);
        expect(checkboxOf('Deployment/api').checked).toBe(true);
        expect(checkboxOf('ConfigMap/settings').checked).toBe(false);
    });

    it('does not list hook resources, which a selective sync never runs', async () => {
        renderPanel();
        await waitFor(() => expect(syncButton()).toBeEnabled());

        expect(screen.queryByText('Job/migrate', {exact: false})).toBeNull();
    });

    it('reports a failed app and still syncs the others', async () => {
        (services.applications.sync as jest.Mock).mockRejectedValueOnce(new Error('operation already in progress'));
        renderPanel();
        await waitFor(() => expect(syncButton()).toBeEnabled());

        fireEvent.click(checkboxOf('Service/web'));
        fireEvent.click(checkboxOf('Deployment/api'));
        fireEvent.click(syncButton());

        await waitFor(() => expect(syncCalls()).toHaveLength(2));
        await waitFor(() => expect(ctx.notifications.show).toHaveBeenCalledTimes(1));
    });

    it('does not sync when nothing is selected', async () => {
        renderPanel();
        await waitFor(() => expect(syncButton()).toBeEnabled());

        fireEvent.click(syncButton());

        await waitFor(() => expect(ctx.notifications.show).toHaveBeenCalledWith(expect.objectContaining({content: 'No resources selected'})));
        expect(syncCalls()).toHaveLength(0);
    });
});
