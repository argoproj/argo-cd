import * as React from 'react';
import {act, cleanup, fireEvent, render, screen, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';
import {BehaviorSubject, of} from 'rxjs';
import type {ApplicationSet} from '../../../shared/models';
import {services} from '../../../shared/services';
import {VIRTUAL_THRESHOLD} from './virtual-scroll';

let mockUseRealTooltip = false;
jest.mock('argo-ui', () => {
    const actual = jest.requireActual('argo-ui');
    const RealTooltip = actual.Tooltip;
    return {
        ...actual,
        DataLoader: ({load, children}: {load: () => any; children: (data: unknown) => React.ReactNode}) => {
            let value: unknown = {appList: {favoritesAppList: []}};
            const result = load?.();
            if (result && typeof result.subscribe === 'function') {
                const sub = result.subscribe((v: unknown) => {
                    value = v;
                });
                sub?.unsubscribe?.();
            }
            return children(value);
        },
        Tooltip: (props: {children?: React.ReactNode}) => (mockUseRealTooltip ? <RealTooltip {...(props as any)} /> : <>{props.children}</>)
    };
});

jest.mock('argo-ui/v2', () => ({
    Key: {RIGHT: 'ArrowRight', LEFT: 'ArrowLeft', DOWN: 'ArrowDown', UP: 'ArrowUp', ENTER: 'Enter', ESCAPE: 'Escape'},
    NumKey: {},
    NumPadKey: {},
    NumKeyToNumber: () => 0,
    KeybindingContext: React.createContext({registerKeybinding: jest.fn()}),
    KeybindingProvider: ({children}: {children: React.ReactNode}) => <>{children}</>,
    useNav: () => [-1, jest.fn(), jest.fn()]
}));

jest.mock('../../../shared/context', () => ({
    Consumer: ({children}: {children: (ctx: {navigation: {goto: jest.Mock}}) => React.ReactNode}) => children({navigation: {goto: jest.fn()}}),
    Context: React.createContext({navigation: {goto: jest.fn()}}),
    AuthSettingsCtx: React.createContext({})
}));

const mockPrefs = new BehaviorSubject<any>({
    appList: {
        favoritesAppList: [],
        labelsFilter: [],
        healthFilter: [],
        annotationsFilter: [],
        view: 'list'
    }
});

jest.mock('../../../shared/services', () => ({
    services: {
        viewPreferences: {
            getPreferences: () => mockPrefs,
            updatePreferences: jest.fn()
        }
    },
    AppsListViewKey: {List: 'list', Tiles: 'tiles', Summary: 'summary'},
    AppSetsListPreferences: {clearFilters: jest.fn()}
}));

jest.mock('../../../shared/components', () => ({
    ...jest.requireActual('../../../shared/components'),
    Page: ({children}: {children: React.ReactNode}) => <>{children}</>,
    FlexTopBar: ({toolbar}: {toolbar?: {tools?: React.ReactNode}}) => <>{toolbar?.tools}</>,
    Paginate: ({children, data}: {children: (rows: ApplicationSet[], virtual: boolean) => React.ReactNode; data: ApplicationSet[]}) => <>{children(data, false)}</>,
    SearchBar: (): null => null
}));

jest.mock('../../../shared/hooks/query', () => ({
    useObservableQuery: () => of(new URLSearchParams())
}));

jest.mock('../../../sidebar/sidebar', () => {
    const target = {current: document.createElement('div')};
    return {useSidebarTarget: () => target};
});

jest.mock('./application-sets-list-client', () => ({
    useApplicationSetsList: jest.fn()
}));

jest.mock('./applications-filter', () => ({
    AppSetsFilter: () => null,
    getAppSetFilterResults: (appSets: ApplicationSet[]) => appSets.map(app => ({...app, filterResult: {health: true, labels: true, annotations: true, favorites: true}}))
}));

jest.mock('./appset-tile', () => ({
    AppSetTile: ({appSet}: {appSet: ApplicationSet}) => <div data-testid={`appset-tile-${appSet.metadata.name}`}>{appSet.metadata.name}</div>
}));

jest.mock('./appset-table-row', () => ({
    AppSetTableRow: ({appSet}: {appSet: ApplicationSet}) => <div data-testid={`appset-row-${appSet.metadata.name}`}>{appSet.metadata.name}</div>
}));

const mockVirtualizedTilesGrid = jest.fn(({applications}: {applications: ApplicationSet[]}) => <div data-testid='virtualized-tiles-grid' data-count={applications.length} />);

jest.mock('./applications-tiles', () => ({
    VirtualizedTilesGrid: (props: {applications: ApplicationSet[]}) => mockVirtualizedTilesGrid(props)
}));

jest.mock('react-virtualized/dist/commonjs/AutoSizer', () => ({
    __esModule: true,
    default: ({children}: {children: (size: {width: number}) => React.ReactNode}) => children({width: 1200})
}));

jest.mock('react-virtualized/dist/commonjs/WindowScroller', () => ({
    __esModule: true,
    default: ({children}: {children: (props: object) => React.ReactNode}) => children({height: 600, isScrolling: false, onChildScroll: jest.fn(), scrollTop: 0})
}));

jest.mock('react-virtualized/dist/commonjs/List', () => ({
    __esModule: true,
    default: ({rowCount, rowRenderer}: {rowCount: number; rowRenderer: (props: {index: number; key: string; style: React.CSSProperties}) => React.ReactNode}) => (
        <div data-testid='virtualized-table-list' data-count={rowCount}>
            {Array.from({length: Math.min(rowCount, 3)}, (_, index) => rowRenderer({index, key: String(index), style: {}}))}
        </div>
    )
}));

import {ApplicationSetsList, ApplicationSetsToolbar, ApplicationSetTable, ApplicationSetTiles} from './application-sets-list';
import {useApplicationSetsList} from './application-sets-list-client';

const makeAppSets = (count: number): ApplicationSet[] =>
    Array.from({length: count}, (_, i) => ({
        kind: 'ApplicationSet',
        metadata: {name: `appset-${i}`, namespace: 'argocd'},
        spec: {generators: [], template: {metadata: {}, spec: {project: 'default', source: {}, destination: {}}}}
    })) as ApplicationSet[];

describe('ApplicationSetTiles virtual scrolling', () => {
    afterEach(() => {
        cleanup();
        jest.clearAllMocks();
    });

    it('uses VirtualizedTilesGrid when Items per page is all and count is above the threshold', () => {
        const appSets = makeAppSets(VIRTUAL_THRESHOLD + 1);
        render(<ApplicationSetTiles appSets={appSets} useVirtualScrolling={true} />);

        expect(screen.getByTestId('virtualized-tiles-grid')).toHaveAttribute('data-count', String(appSets.length));
        expect(screen.queryByTestId('appset-tile-appset-0')).toBeNull();
        expect(mockVirtualizedTilesGrid).toHaveBeenCalled();
    });

    it('renders all tiles without VirtualizedTilesGrid below the threshold', () => {
        const appSets = makeAppSets(VIRTUAL_THRESHOLD);
        render(<ApplicationSetTiles appSets={appSets} useVirtualScrolling={true} />);

        expect(screen.queryByTestId('virtualized-tiles-grid')).toBeNull();
        expect(screen.getByTestId('appset-tile-appset-0')).toBeInTheDocument();
        expect(screen.getByTestId(`appset-tile-appset-${VIRTUAL_THRESHOLD - 1}`)).toBeInTheDocument();
    });

    it('renders all tiles without VirtualizedTilesGrid when Items per page is not all', () => {
        const appSets = makeAppSets(VIRTUAL_THRESHOLD + 1);
        render(<ApplicationSetTiles appSets={appSets} useVirtualScrolling={false} />);

        expect(screen.queryByTestId('virtualized-tiles-grid')).toBeNull();
        expect(screen.getByTestId('appset-tile-appset-0')).toBeInTheDocument();
    });
});

describe('ApplicationSetTable virtual scrolling', () => {
    afterEach(() => {
        cleanup();
        jest.clearAllMocks();
    });

    it('uses a virtualized List when Items per page is all and count is above the threshold', () => {
        const appSets = makeAppSets(VIRTUAL_THRESHOLD + 1);
        render(<ApplicationSetTable appSets={appSets} useVirtualScrolling={true} />);

        expect(screen.getByTestId('virtualized-table-list')).toHaveAttribute('data-count', String(appSets.length));
        // Mock List only mounts a few rows (overscan stand-in); not every AppSet row.
        expect(screen.getByTestId('appset-row-appset-0')).toBeInTheDocument();
        expect(screen.queryByTestId(`appset-row-appset-${VIRTUAL_THRESHOLD}`)).toBeNull();
    });

    it('renders all rows without a virtualized List below the threshold', () => {
        const appSets = makeAppSets(VIRTUAL_THRESHOLD);
        render(<ApplicationSetTable appSets={appSets} useVirtualScrolling={true} />);

        expect(screen.queryByTestId('virtualized-table-list')).toBeNull();
        expect(screen.getByTestId('appset-row-appset-0')).toBeInTheDocument();
        expect(screen.getByTestId(`appset-row-appset-${VIRTUAL_THRESHOLD - 1}`)).toBeInTheDocument();
    });
});

describe('ApplicationSetsList accessibility', () => {
    beforeEach(() => {
        jest.clearAllMocks();
        mockPrefs.next({
            appList: {
                favoritesAppList: [],
                labelsFilter: [],
                healthFilter: [],
                annotationsFilter: [],
                view: 'list'
            }
        });
        jest.mocked(useApplicationSetsList).mockReturnValue({
            loading: false,
            failed: false,
            retry: jest.fn(),
            appSets: makeAppSets(1)
        });
    });

    afterEach(() => {
        cleanup();
    });

    it('renders the health status bar toggle with accessible name, aria-pressed state, and hidden icon', () => {
        render(<ApplicationSetsList {...({match: {url: '/applicationsets'}} as any)} />);
        const accordionButton = screen.getByRole('button', {name: 'Toggle health status bar'});

        expect(accordionButton).toHaveClass('applications-list__accordion');
        expect(accordionButton).toHaveAttribute('type', 'button');
        expect(accordionButton).toHaveAttribute('aria-pressed', 'false');
        expect(accordionButton).not.toHaveAttribute('aria-expanded');
        expect(accordionButton.querySelector('i')).toHaveAttribute('aria-hidden', 'true');

        fireEvent.click(accordionButton);
        expect(services.viewPreferences.updatePreferences).toHaveBeenCalledWith(
            expect.objectContaining({
                appList: expect.objectContaining({
                    statusBarView: expect.objectContaining({showHealthStatusBar: true})
                })
            })
        );
    });

    it('reports aria-pressed="true" when health status bar preference is enabled even with one item', () => {
        mockPrefs.next({
            appList: {
                favoritesAppList: [],
                labelsFilter: [],
                healthFilter: [],
                annotationsFilter: [],
                view: 'list',
                statusBarView: {showHealthStatusBar: true}
            }
        });

        render(<ApplicationSetsList {...({match: {url: '/applicationsets'}} as any)} />);
        const accordionButton = screen.getByRole('button', {name: 'Toggle health status bar'});

        expect(accordionButton).toHaveAttribute('aria-pressed', 'true');
        expect(accordionButton).not.toHaveAttribute('aria-expanded');
    });
});

describe('ApplicationSetsToolbar health status bar toggle', () => {
    afterEach(() => {
        cleanup();
    });

    const renderToolbar = (view: string) => {
        const pref = {view, search: '', searchRegex: false, page: 0} as any;
        render(<ApplicationSetsToolbar appSets={[]} pref={pref} ctx={{navigation: {goto: jest.fn()}} as any} healthBarPrefs={{showHealthStatusBar: true}} />);
    };

    it.each(['list', 'tiles'])('is shown in the %s view', view => {
        renderToolbar(view);
        expect(screen.getByLabelText('Toggle regex search')).toBeInTheDocument();
        expect(screen.getByLabelText('Toggle health status bar')).toBeInTheDocument();
    });

    it('is hidden in the summary view', () => {
        renderToolbar('summary');
        expect(screen.getByLabelText('Toggle regex search')).toBeInTheDocument();
        expect(screen.queryByLabelText('Toggle health status bar')).not.toBeInTheDocument();
    });

    it('keeps real tooltip interactive without aria-expanded on hover', async () => {
        mockUseRealTooltip = true;
        try {
            await act(async () => {
                renderToolbar('list');
            });
            const accordionButton = screen.getByRole('button', {name: 'Toggle health status bar'}) as HTMLElement & {
                _tippy?: {props: {interactive: boolean}};
            };

            await waitFor(() => expect(accordionButton._tippy?.props.interactive).toBe(true));
            await waitFor(() => expect(accordionButton).not.toHaveAttribute('aria-expanded'));

            await act(async () => {
                fireEvent.mouseEnter(accordionButton);
            });
            await waitFor(() => expect(accordionButton).not.toHaveAttribute('aria-expanded'));
        } finally {
            await act(async () => {
                cleanup();
            });
            mockUseRealTooltip = false;
        }
    });
});
