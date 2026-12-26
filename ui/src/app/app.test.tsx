import * as fs from 'fs';
import * as path from 'path';
import * as React from 'react';
import {act, render, screen} from '@testing-library/react';
import '@testing-library/jest-dom';

import {services} from './shared/services';
import {App} from './app';

const mockListeners = new Set<() => void>();
let mockPreferences = {theme: 'light'};

const setMockTheme = (theme: string) => {
    mockPreferences = {theme};
    mockListeners.forEach(listener => listener());
};

jest.mock('./shared/services', () => {
    return {
        services: {
            viewPreferences: {
                init: jest.fn(),
                getPreferences: jest.fn(() => ({
                    subscribe: jest.fn((cb: () => void) => {
                        mockListeners.add(cb);
                        return {unsubscribe: () => mockListeners.delete(cb)};
                    })
                })),
                // Stable snapshot: useSyncExternalStore loops if getCurrentPreferences returns a new object each call.
                getCurrentPreferences: jest.fn(() => mockPreferences)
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

const resetDocumentTheme = () => {
    delete document.documentElement.dataset.theme;
    document.documentElement.style.backgroundColor = '';
    document.documentElement.style.colorScheme = '';
    document.body.style.background = '';
};

const createMatchMedia = (prefersDark: boolean) =>
    jest.fn((query: string) => ({
        matches: query === '(prefers-color-scheme: dark)' ? prefersDark : !prefersDark,
        media: query,
        addEventListener: jest.fn(),
        removeEventListener: jest.fn()
    })) as unknown as typeof window.matchMedia;

describe('App theme during session check', () => {
    const originalMatchMedia = window.matchMedia;

    beforeEach(() => {
        resetDocumentTheme();
        setMockTheme('light');
        window.matchMedia = createMatchMedia(false);
        jest.mocked(services.authService.settings).mockReturnValue(new Promise(() => {}));
        jest.mocked(services.users.get).mockReturnValue(new Promise(() => {}));
    });

    afterEach(() => {
        resetDocumentTheme();
        setMockTheme('light');
        window.matchMedia = originalMatchMedia;
    });

    it('applies dark theme styles while checking session when theme is dark', () => {
        setMockTheme('dark');
        const {unmount} = render(<App />);

        expect(screen.getByText('Checking session…')).toBeInTheDocument();
        expect(document.documentElement.dataset.theme).toBe('dark');
        expect(document.documentElement.style.colorScheme).toBe('dark');
        expect(document.documentElement.style.backgroundColor).toBe('rgb(16, 15, 15)');
        expect(document.body.style.background).toBe('rgb(16, 15, 15)');
        unmount();
    });

    it('follows auto theme during session check and updates when preference changes to light', () => {
        window.matchMedia = createMatchMedia(true);
        setMockTheme('auto');
        const {unmount} = render(<App />);

        expect(screen.getByText('Checking session…')).toBeInTheDocument();
        expect(document.documentElement.dataset.theme).toBe('dark');
        expect(document.documentElement.style.colorScheme).toBe('dark');
        expect(document.documentElement.style.backgroundColor).toBe('rgb(16, 15, 15)');
        expect(document.body.style.background).toBe('rgb(16, 15, 15)');

        act(() => setMockTheme('light'));

        expect(document.documentElement.dataset.theme).toBeUndefined();
        expect(document.documentElement.style.backgroundColor).toBe('');
        expect(document.documentElement.style.colorScheme).toBe('light');
        expect(document.body.style.background).toBe('rgb(222, 230, 235)');
        unmount();
    });
});

describe('index.html theme bootstrap script', () => {
    const originalMatchMedia = window.matchMedia;
    const html = fs.readFileSync(path.join(__dirname, 'index.html'), 'utf8');
    const headMatch = html.match(/<head>[\s\S]*?<script>([\s\S]*?)<\/script>[\s\S]*?<\/head>/);

    const runBootstrapScript = () => {
        expect(headMatch).not.toBeNull();
        new Function(headMatch[1])();
    };

    beforeEach(() => {
        window.localStorage.clear();
        resetDocumentTheme();
        window.matchMedia = createMatchMedia(false);
    });

    afterEach(() => {
        window.localStorage.clear();
        resetDocumentTheme();
        window.matchMedia = originalMatchMedia;
    });

    it('applies dark theme when stored preference is dark', () => {
        window.localStorage.setItem('view_preferences', JSON.stringify({version: 5, theme: 'dark'}));

        runBootstrapScript();

        expect(document.documentElement.dataset.theme).toBe('dark');
        expect(document.documentElement.style.backgroundColor).toBe('rgb(16, 15, 15)');
        expect(document.documentElement.style.colorScheme).toBe('dark');
    });

    it('applies dark theme when stored preference is auto and OS prefers dark', () => {
        window.matchMedia = createMatchMedia(true);
        window.localStorage.setItem('view_preferences', JSON.stringify({version: 5, theme: 'auto'}));

        runBootstrapScript();

        expect(document.documentElement.dataset.theme).toBe('dark');
        expect(document.documentElement.style.backgroundColor).toBe('rgb(16, 15, 15)');
        expect(document.documentElement.style.colorScheme).toBe('dark');
    });

    it('defaults to auto and applies dark theme on first visit when OS prefers dark', () => {
        window.matchMedia = createMatchMedia(true);

        runBootstrapScript();

        expect(document.documentElement.dataset.theme).toBe('dark');
        expect(document.documentElement.style.backgroundColor).toBe('rgb(16, 15, 15)');
        expect(document.documentElement.style.colorScheme).toBe('dark');
    });

    it('keeps default light canvas when stored preference is light even if OS prefers dark', () => {
        window.matchMedia = createMatchMedia(true);
        window.localStorage.setItem('view_preferences', JSON.stringify({version: 5, theme: 'light'}));

        runBootstrapScript();

        expect(document.documentElement.dataset.theme).toBeUndefined();
        expect(document.documentElement.style.backgroundColor).toBe('');
        expect(document.documentElement.style.colorScheme).toBe('');
    });

    it('ignores outdated preferences and falls back to auto', () => {
        window.matchMedia = createMatchMedia(true);
        window.localStorage.setItem('view_preferences', JSON.stringify({version: 4, theme: 'light'}));

        runBootstrapScript();

        expect(document.documentElement.dataset.theme).toBe('dark');
        expect(document.documentElement.style.backgroundColor).toBe('rgb(16, 15, 15)');
        expect(document.documentElement.style.colorScheme).toBe('dark');
    });

    it('handles malformed JSON without throwing and falls back to auto', () => {
        window.matchMedia = createMatchMedia(true);
        window.localStorage.setItem('view_preferences', '{invalid json');

        expect(() => runBootstrapScript()).not.toThrow();
        expect(document.documentElement.dataset.theme).toBe('dark');
        expect(document.documentElement.style.backgroundColor).toBe('rgb(16, 15, 15)');
        expect(document.documentElement.style.colorScheme).toBe('dark');
    });

    it('recognizes preferences written by ViewPreferencesService', () => {
        const {ViewPreferencesService} = jest.requireActual('./shared/services/view-preferences-service');
        const viewPrefs = new ViewPreferencesService();
        viewPrefs.init();
        viewPrefs.updatePreferences({theme: 'dark'});

        runBootstrapScript();

        expect(document.documentElement.dataset.theme).toBe('dark');
        expect(document.documentElement.style.backgroundColor).toBe('rgb(16, 15, 15)');
        expect(document.documentElement.style.colorScheme).toBe('dark');
    });
});
