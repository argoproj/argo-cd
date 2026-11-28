import * as React from 'react';
import {act, fireEvent, render, screen, waitFor} from '@testing-library/react';
import * as models from '../../../shared/models';
import {COLORS} from '../../../shared/components/colors';
import {AuthSettingsCtx, Context} from '../../../shared/context';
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

const withRolledBack = (status: Partial<models.ApplicationStatus>, automated: Record<string, unknown> = {}) =>
    ({
        ...application,
        spec: {...application.spec, syncPolicy: {automated: {prune: false, selfHeal: false, enabled: true, rollbackAware: true, ...automated}}},
        status: {...application.status, ...status}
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

    it('stays silent when rollback-aware automated sync does not apply', () => {
        const {container} = render(<ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: [rolledBackSha]}, {rollbackAware: undefined})} />);
        expect(pauseLine(container)).toBeNull();
    });

    it('speaks up when the instance-wide default enables the feature', () => {
        const {container} = render(
            <AuthSettingsCtx.Provider value={{rollbackAwareAutoSyncEnabled: true} as models.AuthSettings}>
                <ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: [rolledBackSha]}, {rollbackAware: undefined})} />
            </AuthSettingsCtx.Provider>
        );
        expect(pauseLine(container)).toContain('Auto sync skips rolled back revision');
    });

    it('lets an explicit opt-out beat the instance-wide default', () => {
        const {container} = render(
            <AuthSettingsCtx.Provider value={{rollbackAwareAutoSyncEnabled: true} as models.AuthSettings}>
                <ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: [rolledBackSha]}, {rollbackAware: false})} />
            </AuthSettingsCtx.Provider>
        );
        expect(pauseLine(container)).toBeNull();
    });

    it('stays silent while automated sync itself is turned off', () => {
        const {container} = render(<ApplicationStatusPanel application={withRolledBack({rolledBackRevisions: [rolledBackSha]}, {enabled: false})} />);
        expect(pauseLine(container)).toBeNull();
    });

    it('stays silent once the application is Synced again', () => {
        const app = withRolledBack({rolledBackRevisions: [rolledBackSha], sync: {status: 'Synced', revision: 'abc123def456'}} as Partial<models.ApplicationStatus>);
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

    it('shows no trailer once automated sync is no longer paused', () => {
        const app = withRolledBack({
            rolledBackRevisions: [rolledBackSha],
            autoSyncResumeCode: 'k3v9x2m7q4t8w1zp',
            sync: {status: 'Synced', revision: 'abc123def456'}
        } as Partial<models.ApplicationStatus>);
        const {container} = render(<ApplicationStatusPanel application={app} />);
        expect(container.querySelector('.application-status-panel__resume-trailer')).toBeNull();
    });

    it('speaks up when the desired revision cannot be established', () => {
        const app = withRolledBack({rolledBackRevisions: [rolledBackSha], sync: {status: 'Unknown', revision: ''}} as Partial<models.ApplicationStatus>);
        const {container} = render(<ApplicationStatusPanel application={app} />);
        expect(pauseLine(container)).toContain('Auto sync skips rolled back revision');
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
