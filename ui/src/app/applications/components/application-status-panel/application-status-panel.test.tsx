import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {act, fireEvent, render as rtlRender, screen, waitFor} from '@testing-library/react';
import * as models from '../../../shared/models';
import {COLORS} from '../../../shared/components/colors';
import {Context} from '../../../shared/context';
import {services} from '../../../shared/services';
import {ApplicationStatusPanel} from './application-status-panel';
import {ApplicationSetStatusPanel} from './appset-status-panel';

jest.mock('../../../shared/services', () => ({
    services: {
        applications: {
            getApplicationSyncWindowState: jest.fn(() => Promise.resolve({})),
            revisionMetadata: jest.fn(() =>
                Promise.resolve({
                    author: 'Test Author',
                    date: '2026-01-01T00:00:00Z',
                    message: 'Test commit message'
                })
            ),
            listApplicationSets: jest.fn(() => Promise.resolve({items: []}))
        },
        extensions: {
            getStatusPanelExtensions: jest.fn(() => [])
        }
    }
}));

const application = {
    metadata: {name: 'test-app', namespace: 'argocd'},
    spec: {
        project: 'default',
        source: {repoURL: 'https://github.com/org/repo.git', path: '.', targetRevision: 'HEAD'},
        destination: {server: 'https://kubernetes.default.svc', namespace: 'default'}
    },
    status: {
        sync: {status: 'OutOfSync', revision: 'abc123def456'},
        health: {status: 'Healthy'},
        conditions: [{type: 'SharedResourceWarning', message: 'shared resource', lastTransitionTime: '2026-01-01T00:00:00Z'}],
        history: []
    }
} as unknown as models.Application;

const appSet = {
    metadata: {name: 'test-appset', namespace: 'argocd'},
    spec: {},
    status: {
        conditions: [{type: 'ResourcesUpToDate', status: 'True', message: 'all good', lastTransitionTime: '2026-01-01T00:00:00Z'}]
    }
} as unknown as models.ApplicationSet;

// A fresh cache per render, so one test's cached metadata doesn't satisfy the next.
const render = (ui: React.ReactElement) => {
    const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
    return rtlRender(ui, {wrapper: ({children}) => <QueryClientProvider client={client}>{children}</QueryClientProvider>});
};

describe('ApplicationStatusPanel', () => {
    it('colors the health status text by its status', () => {
        render(<ApplicationStatusPanel application={application} />);
        expect(screen.getByText('Healthy')).toHaveStyle({color: COLORS.health.healthy});
    });

    it('colors the collapsed health status text by its status', () => {
        const degraded = {...application, status: {...application.status, health: {status: 'Degraded'}}} as unknown as models.Application;
        render(<ApplicationStatusPanel application={degraded} collapsed={true} />);
        expect(screen.getByTitle('App Health')).toHaveStyle({color: COLORS.health.degraded});
    });

    it('keeps the themed text color for an Unknown health status', () => {
        const unknown = {...application, status: {...application.status, health: {status: 'Unknown'}}} as unknown as models.Application;
        render(<ApplicationStatusPanel application={unknown} collapsed={true} />);
        expect(screen.getByTitle('App Health')).not.toHaveStyle({color: COLORS.health.unknown});
    });

    it('renders long health messages with break opportunities after colons and shows tooltip only when truncated', () => {
        const message = 'Caused by apiextensions.k8s.io/CustomResourceDefinition:applicationsets.argoproj.io';
        const makeApp = (msg: string) =>
            ({
                ...application,
                status: {...application.status, health: {status: 'Unknown', message: msg}}
            } as unknown as models.Application);
        const {container, rerender} = render(<ApplicationStatusPanel application={makeApp(message)} />);
        const messageEl = container.querySelector('.application-status-panel__item-name--message') as HTMLElement;
        expect(messageEl).not.toBeNull();
        expect(messageEl).toHaveClass('application-status-panel__item-name');
        expect(messageEl).toHaveTextContent(message);
        expect(messageEl.querySelectorAll('wbr').length).toBe(1);
        expect(messageEl).not.toHaveAttribute('tabindex');

        const tippyInstance = (messageEl as unknown as {_tippy?: {popper?: HTMLElement; state?: {isVisible?: boolean}}})._tippy;
        fireEvent.mouseEnter(messageEl);
        expect(tippyInstance?.state?.isVisible).toBe(false);

        Object.defineProperty(messageEl, 'scrollHeight', {value: 80, configurable: true});
        Object.defineProperty(messageEl, 'clientHeight', {value: 48, configurable: true});
        const truncatedMessage = `${message}:longer`;
        rerender(<ApplicationStatusPanel application={makeApp(truncatedMessage)} />);

        fireEvent.mouseEnter(messageEl);
        expect(tippyInstance?.popper).toHaveTextContent(truncatedMessage);
        expect(tippyInstance?.state?.isVisible).toBe(true);
    });

    it.each([
        [0, 0, false],
        [1, 0, false],
        [2, 0, false],
        [0, 1, false],
        [14, 0, true],
        [20, 0, true],
        [0, 20, true]
    ])('enables the message tooltip for height overflow %i and width overflow %i: %s', (heightOverflow, widthOverflow, enabled) => {
        const makeApp = (message: string) =>
            ({...application, status: {...application.status, health: {status: 'Unknown', message}}}) as unknown as models.Application;
        const {container, rerender} = render(<ApplicationStatusPanel application={makeApp('Initial message')} />);
        const messageEl = container.querySelector('.application-status-panel__item-name--message') as HTMLElement;
        messageEl.style.lineHeight = '13.44px';
        Object.defineProperties(messageEl, {
            clientHeight: {value: 27, configurable: true},
            scrollHeight: {value: 27 + heightOverflow, configurable: true},
            clientWidth: {value: 300, configurable: true},
            scrollWidth: {value: 300 + widthOverflow, configurable: true}
        });
        rerender(<ApplicationStatusPanel application={makeApp('Updated message')} />);
        const instance = (messageEl as unknown as {_tippy: {state: {isEnabled: boolean}}})._tippy;
        expect(instance).toBeDefined();
        expect(instance.state.isEnabled).toBe(enabled);

        // A subsequent shorter message must disable an already enabled tooltip.
        Object.defineProperty(messageEl, 'scrollHeight', {value: 27});
        Object.defineProperty(messageEl, 'scrollWidth', {value: 300});
        rerender(<ApplicationStatusPanel application={makeApp('Short message')} />);
        expect(instance.state.isEnabled).toBe(false);
    });

    it('updates truncation on resize and uses viewport boundaries for message tooltips', () => {
        const previousObserver = globalThis.ResizeObserver;
        let onResize: () => void;
        const observe = jest.fn();
        const disconnect = jest.fn();
        globalThis.ResizeObserver = jest.fn().mockImplementation(callback => {
            onResize = callback;
            return {observe, disconnect};
        });
        try {
            const app = {...application, status: {...application.status, health: {status: 'Unknown', message: 'A long status message'}}} as unknown as models.Application;
            const {container, unmount} = render(<ApplicationStatusPanel application={app} />);
            const messageEl = container.querySelector('.application-status-panel__item-name--message') as HTMLElement;
            const instance = (messageEl as unknown as {
                _tippy: {state: {isEnabled: boolean}; props: {placement: string; popperOptions: unknown}}
            })._tippy;
            expect(observe).toHaveBeenCalledWith(messageEl);
            expect(instance.props.placement).toBe('bottom');
            expect(instance.props.popperOptions).toMatchObject({
                modifiers: {
                    preventOverflow: {boundariesElement: 'viewport'},
                    flip: {boundariesElement: 'viewport'}
                }
            });
            Object.defineProperties(messageEl, {
                scrollHeight: {value: 100, configurable: true},
                clientHeight: {value: 48, configurable: true}
            });
            act(() => onResize());
            expect(instance.state.isEnabled).toBe(true);
            Object.defineProperty(messageEl, 'clientHeight', {value: 100});
            act(() => onResize());
            expect(instance.state.isEnabled).toBe(false);
            unmount();
            expect(disconnect).toHaveBeenCalledTimes(1);
        } finally {
            globalThis.ResizeObserver = previousObserver;
        }
    });

    it('renders plain health messages without extra break elements', () => {
        const message = 'Waiting for healthy deployment';
        const progressing = {
            ...application,
            status: {...application.status, health: {status: 'Progressing', message}}
        } as unknown as models.Application;
        const {container} = render(<ApplicationStatusPanel application={progressing} />);
        const messageEl = container.querySelector('.application-status-panel__item-name');
        expect(messageEl).toHaveTextContent(message);
        expect(messageEl?.querySelectorAll('wbr').length).toBe(0);
    });

    it('spaces the expanded condition counters with sync-condition-details', () => {
        const {container} = render(<ApplicationStatusPanel application={application} />);
        expect(container.querySelectorAll('.application-status-panel__item .sync-condition-details').length).toBeGreaterThan(0);
    });

    it('renders the full panel by default', () => {
        const {container} = render(<ApplicationStatusPanel application={application} />);
        expect(screen.getByText('APP HEALTH')).toBeInTheDocument();
        expect(screen.getByText('SYNC STATUS')).toBeInTheDocument();
        expect(container.querySelector('.application-status-panel--collapsed')).toBeNull();
    });

    it('renders a slim summary when collapsed', () => {
        const {container} = render(<ApplicationStatusPanel application={application} collapsed={true} />);
        expect(container.querySelector('.application-status-panel--collapsed')).not.toBeNull();
        expect(screen.getByText('Healthy')).toBeInTheDocument();
        expect(screen.getByText('OutOfSync')).toBeInTheDocument();
        expect(screen.queryByText('APP HEALTH')).toBeNull();
        expect(screen.queryByText('SYNC STATUS')).toBeNull();
    });

    it.each(['Succeeded', 'Failed', 'Running'])('does not color the sync status by a %s last sync result', phase => {
        const withOperation = {
            ...application,
            status: {...application.status, operationState: {phase, startedAt: '2026-01-01T00:00:00Z', finishedAt: '2026-01-01T00:01:00Z'}}
        } as unknown as models.Application;
        render(<ApplicationStatusPanel application={withOperation} />);
        const syncStatus = screen.getByText('SYNC STATUS').closest('.application-status-panel__item');
        const lastSync = screen.getByText('LAST SYNC').closest('.application-status-panel__item');
        expect(syncStatus.querySelector(`.application-status-panel__item-value--${phase}`)).toBeNull();
        expect(lastSync.querySelector(`.application-status-panel__item-value--${phase}`)).not.toBeNull();
    });

    it('opens the diff when the collapsed sync status is clicked', () => {
        const showDiff = jest.fn();
        render(<ApplicationStatusPanel application={application} collapsed={true} showDiff={showDiff} />);
        fireEvent.click(screen.getByText('OutOfSync'));
        expect(showDiff).toHaveBeenCalled();
    });

    it('shows condition counts and opens conditions when clicked while collapsed', () => {
        const showConditions = jest.fn();
        render(<ApplicationStatusPanel application={application} collapsed={true} showConditions={showConditions} />);
        fireEvent.click(screen.getByText('1 Warning'));
        expect(showConditions).toHaveBeenCalled();
    });

    it('shows the source hydrator status and opens its details when clicked while collapsed', () => {
        const hydratorApp = {
            ...application,
            spec: {...application.spec, sourceHydrator: {drySource: {}, syncSource: {}}},
            status: {...application.status, sourceHydrator: {currentOperation: {phase: 'Hydrated', startedAt: '2026-01-01T00:00:00Z'}}}
        } as unknown as models.Application;
        const showHydrateOperation = jest.fn();
        render(<ApplicationStatusPanel application={hydratorApp} collapsed={true} showHydrateOperation={showHydrateOperation} />);
        fireEvent.click(screen.getByText('Hydrated'));
        expect(showHydrateOperation).toHaveBeenCalled();
    });

    it('does not show a source hydrator entry while collapsed when the app has none', () => {
        render(<ApplicationStatusPanel application={application} collapsed={true} />);
        expect(screen.queryByTitle('Source Hydrator')).toBeNull();
    });

    it('does not run the full panel loaders while it has never been expanded', () => {
        (services.applications.revisionMetadata as jest.Mock).mockClear();
        render(<ApplicationStatusPanel application={application} collapsed={true} />);
        expect(services.applications.revisionMetadata).not.toHaveBeenCalled();
    });

    it('does not refresh hidden loaders on application updates while collapsed', async () => {
        (services.applications.listApplicationSets as jest.Mock).mockClear();
        const withOwner = (app: models.Application) =>
            ({...app, metadata: {...app.metadata, ownerReferences: [{kind: 'ApplicationSet', name: 'demo-appset'}]}} as unknown as models.Application);
        const appV1 = withOwner(application);
        const appV2 = withOwner({...application, status: {...application.status, health: {status: 'Degraded'}}} as unknown as models.Application);

        const {rerender} = render(<ApplicationStatusPanel application={appV1} collapsed={false} />);
        await waitFor(() => expect(services.applications.listApplicationSets).toHaveBeenCalledTimes(1));

        // collapsing mounts the visible compact progressive sync loader (one call); its
        // input is the stable owner ref name, so app updates do not refetch anything
        rerender(<ApplicationStatusPanel application={appV1} collapsed={true} />);
        await waitFor(() => expect(services.applications.listApplicationSets).toHaveBeenCalledTimes(2));
        rerender(<ApplicationStatusPanel application={appV2} collapsed={true} />);
        await waitFor(() => expect(screen.getAllByText('Degraded').length).toBeGreaterThan(0));
        expect(services.applications.listApplicationSets).toHaveBeenCalledTimes(2);

        // expanding unmounts the compact loader and refreshes the full-panel one once
        rerender(<ApplicationStatusPanel application={appV2} collapsed={false} />);
        await waitFor(() => expect(services.applications.listApplicationSets).toHaveBeenCalledTimes(3));
    });

    it('refreshes the sync window state on re-expand even when the application is unchanged', async () => {
        (services.applications.getApplicationSyncWindowState as jest.Mock).mockClear();
        (services.applications.revisionMetadata as jest.Mock).mockClear();

        const {rerender} = render(<ApplicationStatusPanel application={application} collapsed={false} />);
        await waitFor(() => expect(services.applications.getApplicationSyncWindowState).toHaveBeenCalledTimes(1));

        rerender(<ApplicationStatusPanel application={application} collapsed={true} />);
        rerender(<ApplicationStatusPanel application={application} collapsed={false} />);
        await waitFor(() => expect(services.applications.getApplicationSyncWindowState).toHaveBeenCalledTimes(2));

        // the revision metadata loaders stay mounted and do not reload
        expect(services.applications.revisionMetadata).toHaveBeenCalledTimes(1);
    });

    it('does not reload revision metadata while collapsed when the revision changes', async () => {
        (services.applications.revisionMetadata as jest.Mock).mockClear();
        const appV2 = {...application, status: {...application.status, sync: {status: 'Synced', revision: 'def456abc789'}}} as unknown as models.Application;

        const {rerender} = render(<ApplicationStatusPanel application={application} collapsed={false} />);
        await waitFor(() => expect(services.applications.revisionMetadata).toHaveBeenCalledWith('test-app', 'argocd', 'abc123def456', 0, null));

        rerender(<ApplicationStatusPanel application={application} collapsed={true} />);
        rerender(<ApplicationStatusPanel application={appV2} collapsed={true} />);
        expect(services.applications.revisionMetadata).toHaveBeenCalledTimes(1);

        rerender(<ApplicationStatusPanel application={appV2} collapsed={false} />);
        await waitFor(() => expect(services.applications.revisionMetadata).toHaveBeenCalledWith('test-app', 'argocd', 'def456abc789', 0, null));
        expect(services.applications.revisionMetadata).toHaveBeenCalledTimes(2);
    });

    it('passes the frozen application to status panel extensions while collapsed', () => {
        const seen: string[] = [];
        const Extension = ({application: app}: {application: models.Application}) => {
            seen.push(app.status.health.status);
            return null;
        };
        (services.extensions.getStatusPanelExtensions as jest.Mock).mockReturnValue([{title: 'ext', id: 'ext', component: Extension}]);
        const degraded = {...application, status: {...application.status, health: {status: 'Degraded'}}} as unknown as models.Application;

        const {rerender} = render(<ApplicationStatusPanel application={application} collapsed={false} />);
        rerender(<ApplicationStatusPanel application={application} collapsed={true} />);
        rerender(<ApplicationStatusPanel application={degraded} collapsed={true} />);
        expect(seen).not.toContain('Degraded');

        rerender(<ApplicationStatusPanel application={degraded} collapsed={false} />);
        expect(seen).toContain('Degraded');
        (services.extensions.getStatusPanelExtensions as jest.Mock).mockReturnValue([]);
    });

    it('does not retain the previous sync window state when switching to another application', async () => {
        const syncWindowMock = services.applications.getApplicationSyncWindowState as jest.Mock;
        syncWindowMock.mockClear();
        syncWindowMock
            .mockImplementationOnce(() => Promise.resolve({assignedWindows: [{kind: 'allow', schedule: '* * * * *', duration: '1h'}]}))
            .mockImplementationOnce(() => new Promise(() => null));

        const withContext = (app: models.Application) => (
            <Context.Provider value={{baseHref: '/'} as any}>
                <ApplicationStatusPanel application={app} collapsed={false} />
            </Context.Provider>
        );
        const {rerender} = render(withContext(application));
        await waitFor(() => expect(screen.getByText('SYNC WINDOWS')).toBeInTheDocument());

        const otherApp = {
            ...application,
            metadata: {...application.metadata, name: 'other-app'},
            spec: {...application.spec, project: 'other-project'}
        } as unknown as models.Application;
        rerender(withContext(otherApp));
        await waitFor(() => expect(screen.queryByText('SYNC WINDOWS')).toBeNull());
    });

    it('does not remount the progressive sync loader on live ownership transitions while collapsed', async () => {
        (services.applications.listApplicationSets as jest.Mock).mockClear();
        const withOwner = {
            ...application,
            metadata: {...application.metadata, ownerReferences: [{kind: 'ApplicationSet', name: 'demo-appset'}]}
        } as unknown as models.Application;

        const {rerender} = render(<ApplicationStatusPanel application={withOwner} collapsed={false} />);
        await waitFor(() => expect(services.applications.listApplicationSets).toHaveBeenCalledTimes(1));

        // ownership transitions only mount/unmount the visible compact loader; the
        // hidden full-panel loader stays frozen (it would add further calls otherwise)
        rerender(<ApplicationStatusPanel application={withOwner} collapsed={true} />);
        await waitFor(() => expect(services.applications.listApplicationSets).toHaveBeenCalledTimes(2));
        rerender(<ApplicationStatusPanel application={application} collapsed={true} />);
        expect(services.applications.listApplicationSets).toHaveBeenCalledTimes(2);
        rerender(<ApplicationStatusPanel application={withOwner} collapsed={true} />);
        await waitFor(() => expect(services.applications.listApplicationSets).toHaveBeenCalledTimes(3));
    });

    it('does not remount the hydrator metadata loader on live hydrator transitions while collapsed', async () => {
        (services.applications.revisionMetadata as jest.Mock).mockClear();
        const hydratorApp = {
            ...application,
            spec: {...application.spec, sourceHydrator: {drySource: {}, syncSource: {}}},
            status: {
                ...application.status,
                sourceHydrator: {
                    currentOperation: {
                        phase: 'Hydrated',
                        startedAt: '2026-01-01T00:00:00Z',
                        drySHA: 'dry123',
                        sourceHydrator: {
                            drySource: {repoURL: 'https://github.com/org/repo.git', targetRevision: 'main', path: '.'},
                            syncSource: {targetBranch: 'env/test', path: '.'}
                        }
                    }
                }
            }
        } as unknown as models.Application;
        const withoutOperation = {...hydratorApp, status: {...hydratorApp.status, sourceHydrator: {}}} as unknown as models.Application;
        const dryCalls = () => (services.applications.revisionMetadata as jest.Mock).mock.calls.filter(call => call[2] === 'dry123').length;

        const {rerender} = render(<ApplicationStatusPanel application={hydratorApp} collapsed={false} />);
        await waitFor(() => expect(dryCalls()).toBe(1));

        rerender(<ApplicationStatusPanel application={hydratorApp} collapsed={true} />);
        rerender(<ApplicationStatusPanel application={withoutOperation} collapsed={true} />);
        rerender(<ApplicationStatusPanel application={hydratorApp} collapsed={true} />);
        expect(dryCalls()).toBe(1);
    });

    it('does not remount the last-sync metadata loader on live operation transitions while collapsed', async () => {
        (services.applications.revisionMetadata as jest.Mock).mockClear();
        const opApp = {
            ...application,
            status: {
                ...application.status,
                operationState: {phase: 'Succeeded', startedAt: '2026-01-01T00:00:00Z', finishedAt: '2026-01-01T00:01:00Z', syncResult: {revision: 'op12345'}}
            }
        } as unknown as models.Application;
        const opCalls = () => (services.applications.revisionMetadata as jest.Mock).mock.calls.filter(call => call[2] === 'op12345').length;

        const {rerender} = render(<ApplicationStatusPanel application={opApp} collapsed={false} />);
        await waitFor(() => expect(opCalls()).toBe(1));

        rerender(<ApplicationStatusPanel application={opApp} collapsed={true} />);
        rerender(<ApplicationStatusPanel application={application} collapsed={true} />);
        rerender(<ApplicationStatusPanel application={opApp} collapsed={true} />);
        expect(opCalls()).toBe(1);
    });

    describe('compact progressive sync entry', () => {
        const withOwner = {
            ...application,
            metadata: {...application.metadata, ownerReferences: [{kind: 'ApplicationSet', name: 'demo-appset'}]}
        } as unknown as models.Application;
        const appSetWith = (overrides: object) => ({
            items: [{metadata: {name: 'demo-appset', namespace: 'argocd'}, spec: {strategy: {type: 'RollingSync'}}, status: {applicationStatus: []}, ...overrides}]
        });

        afterEach(() => (services.applications.listApplicationSets as jest.Mock).mockResolvedValue({items: []}));

        it('ignores a stale pending load after the ApplicationSet owner changes', async () => {
            const resolvers: Array<(value: object) => void> = [];
            (services.applications.listApplicationSets as jest.Mock).mockImplementation(() => new Promise(resolve => resolvers.push(resolve)));
            const ownedBy = (name: string) =>
                ({...application, metadata: {...application.metadata, ownerReferences: [{kind: 'ApplicationSet', name}]}} as unknown as models.Application);
            const itemsFor = (name: string, status: string) => ({
                items: [{metadata: {name, namespace: 'argocd'}, spec: {strategy: {type: 'RollingSync'}}, status: {applicationStatus: [{application: 'test-app', status}]}}]
            });

            const {rerender} = render(<ApplicationStatusPanel application={ownedBy('appset-a')} collapsed={true} />);
            rerender(<ApplicationStatusPanel application={ownedBy('appset-b')} collapsed={true} />);
            await waitFor(() => expect(resolvers.length).toBe(2));

            // the new owner's request resolves first; the stale one afterwards
            await act(async () => resolvers[1](itemsFor('appset-b', 'Progressing')));
            await waitFor(() => expect(screen.getByTitle('Progressive Sync')).toHaveTextContent('Progressing'));
            await act(async () => resolvers[0](itemsFor('appset-a', 'Healthy')));
            expect(screen.getByTitle('Progressive Sync')).toHaveTextContent('Progressing');
        });

        it('shows the progressive sync status while collapsed', async () => {
            (services.applications.listApplicationSets as jest.Mock).mockResolvedValue(
                appSetWith({status: {applicationStatus: [{application: 'test-app', status: 'Progressing', step: 1}]}})
            );
            render(<ApplicationStatusPanel application={withOwner} collapsed={true} />);
            await waitFor(() => expect(screen.getByTitle('Progressive Sync')).toHaveTextContent('Progressing'));
        });

        it('shows Waiting while collapsed when the ApplicationSet has no status for the app', async () => {
            (services.applications.listApplicationSets as jest.Mock).mockResolvedValue(
                appSetWith({status: {applicationStatus: [{application: 'some-other-app', status: 'Healthy'}]}})
            );
            render(<ApplicationStatusPanel application={withOwner} collapsed={true} />);
            await waitFor(() => expect(screen.getByTitle('Progressive Sync')).toHaveTextContent('Waiting'));
        });

        it('ignores a same-named ApplicationSet in another namespace', async () => {
            (services.applications.listApplicationSets as jest.Mock).mockResolvedValue({
                items: [
                    {
                        metadata: {name: 'demo-appset', namespace: 'other-namespace'},
                        spec: {strategy: {type: 'RollingSync'}},
                        status: {applicationStatus: [{application: 'test-app', status: 'Healthy'}]}
                    }
                ]
            });
            render(<ApplicationStatusPanel application={withOwner} collapsed={true} />);
            await waitFor(() => expect(services.applications.listApplicationSets).toHaveBeenCalled());
            await act(async () => undefined);
            expect(screen.queryByTitle('Progressive Sync')).toBeNull();
        });

        it('shows no entry while collapsed when the strategy is not RollingSync', async () => {
            (services.applications.listApplicationSets as jest.Mock).mockResolvedValue(appSetWith({spec: {strategy: {type: 'AllAtOnce'}}}));
            render(<ApplicationStatusPanel application={withOwner} collapsed={true} />);
            await waitFor(() => expect(services.applications.listApplicationSets).toHaveBeenCalled());
            // flush the resolved load so the assertion checks the rendered data, not the loading state
            await act(async () => undefined);
            expect(screen.queryByTitle('Progressive Sync')).toBeNull();
        });
    });
});

const pausedCondition = {type: 'AutoSyncPausedWarning', message: 'Skipping auto-sync: revision was rolled back', lastTransitionTime: '2026-01-01T00:00:00Z'};

const withRolledBack = (status: Partial<models.ApplicationStatus>) =>
    ({
        ...application,
        spec: {...application.spec, syncPolicy: {automated: {prune: false, selfHeal: false, enabled: true, rollbackAware: true}}},
        status: {...application.status, conditions: [pausedCondition], ...status}
    }) as unknown as models.Application;

const rolledBackSha = '9639592aa0f1e2d3c4b5a6978899aabbccddeeff';

const pauseLine = (container: HTMLElement) => {
    const icon = container.querySelector('.fa-pause-circle');
    return icon && icon.parentElement.textContent.replace(/\s+/g, ' ').trim();
};

describe('ApplicationStatusPanel rolled back revision', () => {
    it('does not mention a rolled back revision when none is recorded', () => {
        const {container} = render(<ApplicationStatusPanel application={application} />);
        expect(pauseLine(container)).toBeNull();
    });

    it('names the paused revision, abbreviated to seven characters', () => {
        const {container} = render(<ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: ['9639592aa0f1e2d3c4b5a6978899aabbccddeeff']})} />);
        expect(pauseLine(container)).toBe('Auto sync skips rolled back revision 9639592 until a new revision is available.');
    });

    it('names the sync path a hydrated application waits on, even with a leftover resume code', () => {
        const app = withRolledBack({rolledBackRevisions: [rolledBackSha], autoSyncResumeCode: 'k3v9x2m7q4t8w1zp'});
        const sourceHydrator: models.SourceHydrator = {
            drySource: {repoURL: 'https://example.com/repo.git', targetRevision: 'main', path: 'apps'},
            syncSource: {targetBranch: 'env/prod', path: 'envs/prod'}
        };
        const hydrated: models.Application = {...app, spec: {...app.spec, sourceHydrator}};
        const {container} = render(<ApplicationStatusPanel application={hydrated} />);
        expect(pauseLine(container)).toBe('Auto sync skips rolled back revision 9639592 until a new revision changes the files under path envs/prod.');
        expect(container.querySelector('.application-status-panel__resume-trailer')).toBeNull();
    });

    it('keeps the full revisions in the tooltip', () => {
        const revision = '9639592aa0f1e2d3c4b5a6978899aabbccddeeff';
        const {container} = render(<ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: [revision]})} />);
        expect(container.querySelector('.fa-pause-circle').parentElement.getAttribute('title')).toBe(revision);
    });

    it('lists one revision per source for a multi-source application', () => {
        const {container} = render(
            <ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: ['9639592aa0f1e2d3c4b5a6978899aabbccddeeff', '112f220bb1c2d3e4f5061728394a5b6c7d8e9f00']})} />
        );
        expect(pauseLine(container)).toBe('Auto sync skips rolled back revision 9639592, 112f220 until a new revision is available.');
    });

    it('falls back to the singular revision field', () => {
        const {container} = render(<ApplicationStatusPanel application={withRolledBack({rolledBackRevision: '112f220bb1c2d3e4f5061728394a5b6c7d8e9f00'})} />);
        expect(pauseLine(container)).toBe('Auto sync skips rolled back revision 112f220 until a new revision is available.');
    });

    it('prefers the plural field when an application carries both', () => {
        const {container} = render(
            <ApplicationStatusPanel
                application={withRolledBack({
                    rolledBackRevision: '112f220bb1c2d3e4f5061728394a5b6c7d8e9f00',
                    rolledBackRevisions: ['9639592aa0f1e2d3c4b5a6978899aabbccddeeff']
                })}
            />
        );
        expect(pauseLine(container)).toBe('Auto sync skips rolled back revision 9639592 until a new revision is available.');
    });

    it('treats an empty plural field as no record rather than falling back', () => {
        const {container} = render(<ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: []})} />);
        expect(pauseLine(container)).toBeNull();
    });

    it('leaves the collapsed panel unchanged', () => {
        const {container} = render(<ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: ['9639592aa0f1e2d3c4b5a6978899aabbccddeeff']})} collapsed={true} />);
        expect(pauseLine(container)).toBeNull();
    });

    it('stays silent when the record outlives the pause and the controller reports none', () => {
        const app = withRolledBack({rolledBackRevisions: [rolledBackSha], sync: {status: 'Synced', revision: 'abc123def456'}, conditions: []} as Partial<models.ApplicationStatus>);
        const {container} = render(<ApplicationStatusPanel application={app} />);
        expect(pauseLine(container)).toBeNull();
    });

    it('ignores other conditions', () => {
        const app = withRolledBack({rolledBackRevisions: [rolledBackSha], conditions: application.status.conditions});
        const {container} = render(<ApplicationStatusPanel application={app} />);
        expect(pauseLine(container)).toBeNull();
    });

    it('shows the trailer that resumes automated sync, with a copy control', () => {
        const {container} = render(<ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: [rolledBackSha], autoSyncResumeCode: 'k3v9x2m7q4t8w1zp'})} />);
        expect(pauseLine(container)).toContain('Auto sync skips rolled back revision 9639592 until a commit carries this trailer in its message:');
        const trailer = container.querySelector('.application-status-panel__resume-trailer');
        expect(trailer.textContent).toContain('Argocd-Resume: k3v9x2m7q4t8w1zp');
        expect(trailer.querySelector('.fa-clipboard')).not.toBeNull();
    });

    it('shows no trailer when the rollback generated no resume code', () => {
        const {container} = render(<ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: [rolledBackSha]})} />);
        expect(container.querySelector('.application-status-panel__resume-trailer')).toBeNull();
    });

    it('stays silent when the controller reports no pause, as it does during an operation', () => {
        const app = withRolledBack({rolledBackRevisions: [rolledBackSha], autoSyncResumeCode: 'k3v9x2m7q4t8w1zp', conditions: []});
        const {container} = render(<ApplicationStatusPanel application={app} />);
        expect(pauseLine(container)).toBeNull();
        expect(container.querySelector('.application-status-panel__resume-trailer')).toBeNull();
    });

});

describe('ApplicationSetStatusPanel', () => {
    it('colors the appset health status text by its status', () => {
        render(<ApplicationSetStatusPanel appSet={appSet} />);
        expect(screen.getByText('Healthy')).toHaveStyle({color: COLORS.health.healthy});
    });

    it('colors the collapsed appset health status text by its status', () => {
        render(<ApplicationSetStatusPanel appSet={appSet} collapsed={true} />);
        expect(screen.getByTitle('AppSet Health')).toHaveStyle({color: COLORS.health.healthy});
    });

    it('keeps the themed text color for an Unknown appset health status', () => {
        const unknownAppSet = {...appSet, status: {conditions: []}} as unknown as models.ApplicationSet;
        render(<ApplicationSetStatusPanel appSet={unknownAppSet} collapsed={true} />);
        expect(screen.getByTitle('AppSet Health')).not.toHaveStyle({color: COLORS.health.unknown});
    });

    it('renders the full panel by default', () => {
        const {container} = render(<ApplicationSetStatusPanel appSet={appSet} />);
        expect(screen.getByText('APPSET HEALTH')).toBeInTheDocument();
        expect(container.querySelector('.application-status-panel--collapsed')).toBeNull();
    });

    it('renders a slim summary when collapsed', () => {
        const {container} = render(<ApplicationSetStatusPanel appSet={appSet} collapsed={true} />);
        expect(container.querySelector('.application-status-panel--collapsed')).not.toBeNull();
        expect(screen.getByText('Healthy')).toBeInTheDocument();
        expect(screen.queryByText('APPSET HEALTH')).toBeNull();
    });

    it('opens conditions when the collapsed condition count is clicked', () => {
        const showConditions = jest.fn();
        render(<ApplicationSetStatusPanel appSet={appSet} collapsed={true} showConditions={showConditions} />);
        fireEvent.click(screen.getByText('1 Info'));
        expect(showConditions).toHaveBeenCalled();
    });
});
