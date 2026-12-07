import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {act, fireEvent, render, screen, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';

import {userQueries} from '../../queries';
import {services} from '../../services';
import requests from '../../services/requests';
import {AuthOption, getLoginURL, Page} from './page';

jest.mock('../../services', () => {
    const {ViewPreferencesService} = jest.requireActual('../../services/view-preferences-service');
    return {services: {users: {get: jest.fn()}, viewPreferences: new ViewPreferencesService()}};
});

const renderAuth = (client = new QueryClient()) =>
    render(
        <QueryClientProvider client={client}>
            <AuthOption />
        </QueryClientProvider>
    );

describe('AuthOption', () => {
    beforeEach(() => jest.clearAllMocks());

    it('uses the user info already loaded by the page and follows session changes', async () => {
        jest.mocked(services.users.get)
            .mockResolvedValueOnce({loggedIn: true, username: 'alice', iss: 'argocd', groups: []})
            .mockResolvedValue({loggedIn: false, username: '', iss: '', groups: []});
        const client = new QueryClient();
        await client.fetchQuery(userQueries.info());
        renderAuth(client);

        expect(screen.getByRole('button', {name: 'Log out'})).toBeInTheDocument();
        expect(services.users.get).toHaveBeenCalledTimes(1);

        await act(() => client.invalidateQueries({queryKey: userQueries.info().queryKey}));
        expect(await screen.findByRole('button', {name: 'Log in'})).toBeInTheDocument();
        expect(services.users.get).toHaveBeenCalledTimes(2);
    });

    it('does not offer a session action on remount until the user info is known', async () => {
        jest.mocked(services.users.get)
            .mockResolvedValueOnce({loggedIn: true, username: 'alice', iss: 'argocd', groups: []})
            .mockRejectedValueOnce(new Error('user info unavailable'))
            .mockResolvedValue({loggedIn: false, username: '', iss: '', groups: []});
        const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
        const {queryKey} = userQueries.info();
        const first = renderAuth(client);
        expect(await screen.findByRole('button', {name: 'Log out'})).toBeInTheDocument();
        first.unmount();
        await waitFor(() => expect(client.getQueryState(queryKey)).toBeUndefined());

        renderAuth(client);
        expect(screen.queryByRole('button')).not.toBeInTheDocument();
        await waitFor(() => expect(client.getQueryState(queryKey)?.status).toBe('error'));
        expect(screen.queryByRole('button')).not.toBeInTheDocument();

        await act(() => client.invalidateQueries({queryKey}));
        expect(await screen.findByRole('button', {name: 'Log in'})).toBeInTheDocument();
    });

    it('pauses SSO auto-login when the user logs out', async () => {
        window.localStorage.clear();
        jest.mocked(services.users.get).mockResolvedValue({loggedIn: true, username: 'alice', iss: 'https://idp.example.com', groups: []});
        const consoleError = jest.spyOn(console, 'error').mockImplementation(() => undefined);

        try {
            renderAuth();
            fireEvent.click(await screen.findByText('Log out'));
        } finally {
            consoleError.mockRestore();
        }

        expect(window.localStorage.getItem('argocd.sso.autoLoginPaused:/')).not.toBeNull();
    });
});

test('updates the page wrapper when sidebar visibility changes, not when unrelated preferences change', () => {
    services.viewPreferences.init();
    const onRender = jest.fn();
    const {container} = render(
        <React.Profiler id='page' onRender={onRender}>
            <Page title='Help' />
        </React.Profiler>
    );
    expect(container.firstElementChild).toHaveClass('page-wrapper', 'sb-page-wrapper');
    onRender.mockClear();
    act(() => services.viewPreferences.updatePreferences({theme: 'dark'}));
    expect(onRender).not.toHaveBeenCalled();

    act(() => services.viewPreferences.updatePreferences({hideSidebar: true}));
    expect(container.firstElementChild).toHaveClass('page-wrapper', 'sb-page-wrapper__sidebar-collapsed');
});

test('login URL respects the configured base href', () => {
    requests.setBaseHRef('/argo-cd');
    try {
        expect(getLoginURL('https://example.com/argo-cd/applications')).toBe(
            '/argo-cd/login?return_url=https%3A%2F%2Fexample.com%2Fargo-cd%2Fapplications'
        );
    } finally {
        requests.setBaseHRef('/');
    }
});
