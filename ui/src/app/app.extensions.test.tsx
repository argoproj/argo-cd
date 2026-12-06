import * as React from 'react';
import {act, fireEvent, render, screen} from '@testing-library/react';
import {Link, RouteComponentProps} from 'react-router-dom';
import {App, history} from './app';
import {LayoutProps} from './shared/components/layout/layout';
import {SystemLevelExtension} from './shared/services/extensions-service';

jest.mock('./shared/services', () => {
    const {ViewPreferencesService} = jest.requireActual('./shared/services/view-preferences-service');
    const {ExtensionsService} = jest.requireActual('./shared/services/extensions-service');
    return {
        services: {
            viewPreferences: new ViewPreferencesService(),
            version: {version: () => Promise.resolve({Version: 'v0.0.0'})},
            extensions: new ExtensionsService(),
            authService: {settings: () => Promise.resolve({resourceViewEnabled: true})},
            users: {get: () => Promise.resolve({loggedIn: true, username: 'admin', iss: 'argocd', groups: []})}
        }
    };
});

jest.mock('./shared/components/layout/layout', () => {
    // React Compiler caches the sidebar's navigation using the navItems reference.
    const Navigation = React.memo(({navItems}: Pick<LayoutProps, 'navItems'>) => (
        <nav>
            {navItems.map(item => (
                <Link key={item.path} to={item.path}>
                    {item.title}
                </Link>
            ))}
        </nav>
    ));
    return {
        Layout: ({navItems, children}: LayoutProps) => (
            <>
                <Navigation navItems={navItems} />
                {children}
            </>
        ),
        ThemeWrapper: ({children}: React.PropsWithChildren) => <>{children}</>
    };
});

jest.mock('./applications', () => ({
    __esModule: true,
    default: {
        component: ({location}: RouteComponentProps) => {
            if (location.search === '?broken') {
                throw new Error('Applications page failed');
            }
            return <div>Applications page</div>;
        }
    }
}));
jest.mock('./shared/components/version-info/version-info-panel', () => ({VersionPanel: () => null}));
jest.mock('./ui-banner/ui-banner', () => ({Banner: ({children}: React.PropsWithChildren) => <>{children}</>}));

it('keeps navigation mounted after a page crashes and recovers on navigation within the same route', async () => {
    history.replace('/applications');
    render(<App />, {onCaughtError: () => {}});
    const page = await screen.findByText('Applications page');
    const nav = screen.getByRole('navigation');
    act(() => history.push('/applications?healthy'));
    expect(screen.getByText('Applications page')).toBe(page);

    act(() => history.push('/applications?broken'));
    expect(screen.getByRole('heading', {name: /failed to load this page/i})).toBeInTheDocument();
    expect(screen.getByRole('navigation')).toBe(nav);

    fireEvent.click(screen.getByRole('link', {name: 'Applications'}));
    expect(await screen.findByText('Applications page')).toBeInTheDocument();
    expect(screen.getByRole('navigation')).toBe(nav);
});

it('updates memoized navigation and preserves routes when system extensions register after mount, including in a batch', async () => {
    history.replace('/applications');
    await act(async () => {
        render(<App />);
    });
    expect(await screen.findByText('Applications page')).toBeInTheDocument();
    expect(screen.queryByRole('link', {name: 'First extension'})).not.toBeInTheDocument();

    const {extensionsAPI} = window as typeof window & {
        extensionsAPI: {registerSystemLevelExtension: (component: SystemLevelExtension['component'], title: string, path: string, icon: string) => void};
    };
    act(() => {
        extensionsAPI.registerSystemLevelExtension(() => <div>First extension page</div>, 'First extension', '/extension-first', 'fa-flask');
    });

    expect(screen.getByRole('link', {name: 'First extension'})).toHaveAttribute('href', '/extension-first');

    act(() => {
        extensionsAPI.registerSystemLevelExtension(() => <div>Second extension page</div>, 'Second extension', '/extension-second', 'fa-cog');
        extensionsAPI.registerSystemLevelExtension(() => <div>Third extension page</div>, 'Third extension', '/extension-third', 'fa-star');
    });

    for (const title of ['First', 'Second', 'Third']) {
        fireEvent.click(screen.getByRole('link', {name: `${title} extension`}));
        expect(screen.getByText(`${title} extension page`)).toBeInTheDocument();
    }
    fireEvent.click(screen.getByRole('link', {name: 'Applications'}));
    expect(await screen.findByText('Applications page')).toBeInTheDocument();
});
