import {execFileSync} from 'child_process';
import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {render, screen} from '@testing-library/react';
import {AuthSettingsCtx} from '../../../shared/context';
import * as models from '../../../shared/models';
import {ApplicationTableRow} from './application-table-row';
import {ApplicationTile} from './application-tile';
import {AppSetTile} from './appset-tile';

const metadata = {
    name: 'guestbook',
    namespace: 'team-a',
    creationTimestamp: '2026-01-01T00:00:00Z',
    annotations: {},
    labels: {}
};

const app = {
    metadata,
    spec: {
        project: 'default',
        source: {repoURL: 'https://github.com/example/repo', path: 'manifests/guestbook', targetRevision: 'HEAD'},
        destination: {server: 'https://kubernetes.default.svc', namespace: 'default'}
    },
    status: {
        health: {status: 'Healthy'},
        sync: {status: 'Synced'},
        summary: {}
    }
} as models.Application;

const appSet = {metadata, spec: {}, status: {resourcesCount: 3}} as models.ApplicationSet;

const pref = {appList: {favoritesAppList: []}, appDetails: {view: 'tree'}} as any;
const ctx = {baseHref: '/', navigation: {goto: jest.fn()}, notifications: {show: jest.fn()}} as any;
const actions = {syncApplication: jest.fn(), refreshApplication: jest.fn(), deleteApplication: jest.fn()};

// Jest stubs .scss imports, so compile the real stylesheets with the options webpack uses. Sass takes
// jsdom for a browser and cannot read files there, so it runs in its own process.
const compileScss = (path: string) =>
    execFileSync(
        'node_modules/.bin/sass',
        [
            '--no-source-map',
            '--quiet-deps',
            '--load-path=.',
            '--load-path=node_modules',
            ...['import', 'global-builtin', 'color-functions'].map(id => `--silence-deprecation=${id}`),
            path
        ],
        {encoding: 'utf8'}
    );

// The compiled selectors that set padding on these elements use only classes and pseudo-classes.
const specificity = (selector: string) => (selector.match(/\.[\w-]+|:[\w-]+/g) || []).length;

// jsdom's getComputedStyle ignores selector specificity, which decides between page.scss and
// applications-tiles.scss, so resolve the cascade here.
const cascadedPaddingRight = (element: Element) => {
    let winner = {specificity: -1, value: ''};
    for (const sheet of Array.from(document.styleSheets)) {
        for (const rule of Array.from(sheet.cssRules) as CSSStyleRule[]) {
            const value = rule.style?.getPropertyValue('padding-right');
            if (!value) {
                continue;
            }
            for (const selector of rule.selectorText.split(',').map(s => s.trim())) {
                if (element.matches(selector) && specificity(selector) >= winner.specificity) {
                    winner = {specificity: specificity(selector), value};
                }
            }
        }
    }
    return winner.value;
};

const renderInList = (className: string, children: React.ReactNode) =>
    render(
        <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
            <AuthSettingsCtx.Provider value={{appsInAnyNamespaceEnabled: false} as models.AuthSettings}>
                <div className={`${className} argo-table-list argo-table-list--clickable`}>{children}</div>
            </AuthSettingsCtx.Provider>
        </QueryClientProvider>
    );

describe('space reserved for the row action menu', () => {
    const styles: HTMLStyleElement[] = [];

    beforeAll(() => {
        // page.scss goes last so that the tile styles cannot win by source order alone.
        for (const path of ['src/app/applications/components/applications-list/applications-tiles.scss', 'src/app/shared/components/page/page.scss']) {
            const style = document.createElement('style');
            style.textContent = compileScss(path);
            document.head.appendChild(style);
            styles.push(style);
        }
    });

    afterAll(() => styles.forEach(style => style.remove()));

    it.each([
        ['ApplicationTile', <ApplicationTile key='app' app={app} selected={false} pref={pref} ctx={ctx} {...actions} />],
        ['AppSetTile', <AppSetTile key='appset' appSet={appSet} selected={false} pref={pref} ctx={ctx} />]
    ])('is not taken from the values of %s', (_, tile) => {
        const {container} = renderInList('applications-tiles', tile);

        const createdAt = screen.getByText('Created At:').nextElementSibling;
        expect(createdAt).toHaveTextContent('2026');

        const values = Array.from(container.querySelectorAll('.applications-tiles__field-value'));
        expect(values).toContain(createdAt);
        values.forEach(value => expect(cascadedPaddingRight(value)).toBe('0'));
        expect(cascadedPaddingRight(container.querySelector('.applications-tiles__item'))).toBe('0.9375rem');
    });

    it('is kept on the last column of table rows', () => {
        const {container} = renderInList('applications-table', <ApplicationTableRow app={app} selected={false} pref={pref} ctx={ctx} {...actions} />);

        const lastColumns = Array.from(container.querySelectorAll('.columns:last-child'));
        expect(lastColumns.length).toBeGreaterThan(0);
        lastColumns.forEach(column => expect(cascadedPaddingRight(column)).toBe('40px'));
    });
});
