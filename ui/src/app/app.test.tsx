import * as React from 'react';
import {act, render} from '@testing-library/react';
import '@testing-library/jest-dom';

import {services} from './shared/services';
import {App} from './app';

jest.mock('./shared/services', () => {
    // Stable snapshot: useSyncExternalStore loops if getCurrentPreferences returns a new object each call.
    const preferences = {theme: 'light'};
    return {
        services: {
            viewPreferences: {
                init: jest.fn(),
                getPreferences: jest.fn(() => ({subscribe: jest.fn(() => ({unsubscribe: jest.fn()}))})),
                getCurrentPreferences: jest.fn(() => preferences)
            },
            version: {version: jest.fn(() => Promise.resolve({Version: 'v0.0.0'}))},
            extensions: {addEventListener: jest.fn(), removeEventListener: jest.fn()},
            authService: {settings: jest.fn()},
            users: {get: jest.fn()}
        }
    };
});

// app.tsx imports the applications page eagerly, which pulls in lodash-es (ESM-only) and many heavy deps.
// These tests only cover the app bootstrap, so stub the page.
jest.mock('./applications', () => ({
    __esModule: true,
    default: {component: () => null}
}));

jest.mock('./shared/services/requests', () => ({
    __esModule: true,
    default: {
        setBaseHRef: jest.fn(),
        toAbsURL: (url: string) => url,
        onError: {subscribe: jest.fn(() => ({unsubscribe: jest.fn()}))}
    }
}));

const pausedKey = 'argocd.sso.autoLoginPaused:/';

const renderApp = async () => {
    await act(async () => {
        render(<App />);
    });
    expect(console.error).not.toHaveBeenCalledWith('Failed to bootstrap app session', expect.anything());
};

beforeEach(() => {
    window.localStorage.clear();
    window.localStorage.setItem(pausedKey, '0');
    jest.mocked(services.authService.settings).mockResolvedValue({oidcConfig: {name: 'Keycloak'}, ssoAutoLogin: true, help: {}} as any);
    jest.spyOn(console, 'error');
});

afterEach(() => {
    jest.mocked(console.error).mockRestore();
});

describe('App bootstrap', () => {
    it('keeps a pause written after the session check started', async () => {
        const pausedAt = String(Number.MAX_SAFE_INTEGER);
        window.localStorage.setItem(pausedKey, pausedAt);
        jest.mocked(services.users.get).mockResolvedValue({loggedIn: true, username: 'alice', iss: 'https://idp.example.com', groups: []});

        await renderApp();

        expect(window.localStorage.getItem(pausedKey)).toBe(pausedAt);
    });

    it('resumes SSO auto-login when the browser holds an SSO session', async () => {
        jest.mocked(services.users.get).mockResolvedValue({loggedIn: true, username: 'alice', iss: 'https://idp.example.com', groups: []});

        await renderApp();

        expect(window.localStorage.getItem(pausedKey)).toBeNull();
    });

    it('keeps SSO auto-login paused for a local account session', async () => {
        jest.mocked(services.users.get).mockResolvedValue({loggedIn: true, username: 'admin', iss: 'argocd', groups: []});

        await renderApp();

        expect(window.localStorage.getItem(pausedKey)).toBe('0');
    });
});

describe('ui.cssurl stylesheet', () => {
    const cssLinks = () => Array.from(document.querySelectorAll('link#argocd-ui-css'));

    const addServerLink = (href: string) => {
        const link = document.createElement('link');
        link.id = 'argocd-ui-css';
        link.rel = 'stylesheet';
        link.setAttribute('href', href);
        document.body.appendChild(link);
    };

    beforeEach(() => {
        jest.mocked(services.users.get).mockResolvedValue({loggedIn: true, username: 'alice', iss: 'https://idp.example.com', groups: []});
    });

    afterEach(() => {
        cssLinks().forEach(link => link.remove());
    });

    const withCSSURL = (uiCssURL: string) =>
        jest.mocked(services.authService.settings).mockResolvedValue({oidcConfig: {name: 'Keycloak'}, ssoAutoLogin: true, help: {}, uiCssURL} as any);

    it('adds the link when the server did not', async () => {
        withCSSURL('custom/styles.css');

        await renderApp();

        expect(cssLinks()).toHaveLength(1);
        expect(cssLinks()[0].getAttribute('href')).toBe('custom/styles.css');
        expect(cssLinks()[0].parentElement).toBe(document.body);
    });

    it('keeps the link the server added', async () => {
        withCSSURL('custom/styles.css');
        addServerLink('custom/styles.css');

        await renderApp();

        expect(cssLinks()).toHaveLength(1);
        expect(cssLinks()[0].parentElement).toBe(document.body);
    });

    it('updates the link when the settings have a newer URL', async () => {
        withCSSURL('custom/new.css');
        addServerLink('custom/old.css');

        await renderApp();

        expect(cssLinks()).toHaveLength(1);
        expect(cssLinks()[0].getAttribute('href')).toBe('custom/new.css');
        expect(cssLinks()[0].parentElement).toBe(document.body);
    });

    it('removes the link when ui.cssurl is no longer set', async () => {
        withCSSURL('');
        addServerLink('custom/old.css');

        await renderApp();

        expect(cssLinks()).toHaveLength(0);
    });
});
