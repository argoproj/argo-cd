import * as React from 'react';
import {QueryClientProvider} from '@tanstack/react-query';
import {fireEvent, render, screen, waitFor} from '@testing-library/react';
import {createMemoryHistory} from 'history';
import {Context} from '../../../shared/context';
import * as models from '../../../shared/models';
import {newQueryClient} from '../../../shared/query-client';
import {services} from '../../../shared/services';
import {ResourceDetails} from './resource-details';

const mockGeneratedApp = {
    kind: 'Application',
    metadata: {name: 'guestbook', namespace: 'argocd'},
    spec: {destination: {server: 'https://generated.example.com'}},
    status: {sync: {status: 'Synced'}, health: {status: 'Healthy'}}
};

jest.mock('../../../shared/services', () => ({
    services: {
        applications: {
            get: jest.fn(),
            events: jest.fn(),
            resourceTree: jest.fn(),
            managedResources: jest.fn(),
            getResource: jest.fn(),
            resourceEvents: jest.fn(),
            getResourceLinks: jest.fn(),
            getResourceActions: jest.fn()
        },
        authService: {settings: jest.fn()},
        accounts: {canI: jest.fn()},
        extensions: {getResourceTabs: jest.fn()}
    }
}));
jest.mock('../application-resources-diff/application-resources-diff', () => ({
    ApplicationResourcesDiff: ({states}: {states: models.ResourceDiff[]}) => <div>diff states: {states.map(state => state.name).join(',')}</div>
}));
jest.mock('../pod-logs-viewer/pod-logs-viewer', () => ({
    PodsLogsViewer: ({
        podName,
        containerGroups,
        onClickContainer
    }: {
        podName: string;
        containerGroups?: Array<{offset: number; containers: Array<{name: string}>}>;
        onClickContainer?: (group: any, i: number, tab: string) => void;
    }) => (
        <div>
            <div>logs-pod-name:{podName}</div>
            <div>{containerGroups ? 'logs-container-selector:visible' : 'logs-container-selector:hidden'}</div>
            <button type='button' onClick={() => onClickContainer?.({offset: 0}, 1, 'logs')}>
                select-container
            </button>
        </div>
    )
}));
const mockTerminalMount = jest.fn();
const mockTerminalUnmount = jest.fn();
jest.mock('../pod-terminal-viewer/pod-terminal-viewer', () => ({
    PodTerminalViewer: ({
        selectedNode,
        containerName,
        disableContainerSelection,
        onClickContainer
    }: {
        selectedNode: models.ResourceNode;
        containerName: string;
        disableContainerSelection?: boolean;
        onClickContainer?: (group: any, i: number, tab: string) => void;
    }) => {
        const latestTarget = React.useRef(`${selectedNode.name}:${containerName}`);
        latestTarget.current = `${selectedNode.name}:${containerName}`;
        React.useEffect(() => {
            mockTerminalMount(latestTarget.current);
            return () => {
                mockTerminalUnmount(latestTarget.current);
            };
        }, []);
        return (
            <div>
                <div>
                    terminal:{selectedNode.name}:{containerName}
                </div>
                <div>{disableContainerSelection ? 'terminal-container-selector:disabled' : 'terminal-container-selector:enabled'}</div>
                <button type='button' onClick={() => onClickContainer?.({offset: 0}, 1, 'exec')}>
                    select-terminal-container
                </button>
            </div>
        );
    }
}));
jest.mock('lodash-es', () => ({omit: jest.fn(), cloneDeep: jest.fn()}));

const applications = services.applications as jest.Mocked<typeof services.applications>;
const authService = services.authService as jest.Mocked<typeof services.authService>;
const accounts = services.accounts as jest.Mocked<typeof services.accounts>;
const getResourceTabs = services.extensions.getResourceTabs as jest.Mock;

const Extension = ({application, tree}: {application: models.Application; tree: models.ApplicationTree}) => (
    <>
        <div>destination: {application.spec.destination?.server}</div>
        <div>tree: {tree.nodes.map(node => node.name).join(',') || 'empty'}</div>
    </>
);

const treeOf = (...names: string[]) => ({nodes: names.map(name => ({name})), orphanedNodes: [], hosts: []}) as unknown as models.ApplicationTree;

const createTestClient = () => {
    const show = jest.fn();
    return {client: newQueryClient({show} as any), show};
};

const renderGeneratedApp = (client = createTestClient().client) => {
    const appSet = {kind: 'ApplicationSet', metadata: {name: 'guestbooks', namespace: 'argocd'}, spec: {}} as unknown as models.Application;
    const node = {group: 'argoproj.io', version: 'v1alpha1', kind: 'Application', name: 'guestbook', namespace: 'argocd'} as models.ResourceNode;
    return render(
        <QueryClientProvider client={client}>
            <Context.Provider value={{history: createMemoryHistory({initialEntries: ['/?tab=extension-0']}), navigation: {goto: jest.fn()}} as any}>
                <ResourceDetails
                    selectedNode={node}
                    updateApp={jest.fn()}
                    application={appSet}
                    isAppSelected={false}
                    tree={treeOf('guestbook')}
                    appCxt={{} as any}
                    generatedAppNode={true}
                />
            </Context.Provider>
        </QueryClientProvider>
    );
};

const makeApplication = (syncStatus: models.SyncStatusCode = 'OutOfSync') =>
    ({
        kind: 'Application',
        metadata: {name: 'guestbook', namespace: 'argocd'},
        spec: {project: 'default', destination: {server: 'https://kubernetes.default.svc', namespace: 'default'}},
        status: {
            sync: {status: syncStatus},
            health: {status: 'Healthy'},
            resources: [
                {group: '', kind: 'Pod', version: 'v1', namespace: 'default', name: 'pod-a', status: 'Synced'},
                {group: '', kind: 'Pod', version: 'v1', namespace: 'default', name: 'pod-b', status: 'OutOfSync'}
            ]
        }
    }) as unknown as models.Application;

const makePodNode = (name: string, uid: string, resourceVersion = '1') =>
    ({
        group: '',
        version: 'v1',
        kind: 'Pod',
        name,
        namespace: 'default',
        uid,
        resourceVersion,
        parentRefs: [],
        info: []
    }) as models.ResourceNode;

const makePodState = (name: string, uid: string) => ({
    kind: 'Pod',
    apiVersion: 'v1',
    metadata: {name, namespace: 'default', uid},
    spec: {containers: [{name: 'app', image: 'nginx:latest'}]}
});

describe('a generated application of an application set', () => {
    beforeEach(() => {
        jest.resetAllMocks();
        applications.get.mockResolvedValue(mockGeneratedApp as any);
        applications.events.mockResolvedValue([]);
        applications.resourceTree.mockResolvedValue(treeOf('guestbook-ui'));
        getResourceTabs.mockReturnValue([{title: 'Extension', component: Extension}]);
    });

    test('extensions get the application and its tree, not those of the application set', async () => {
        renderGeneratedApp();

        expect(await screen.findByText('destination: https://generated.example.com')).toBeInTheDocument();
        expect(screen.getByText('tree: guestbook-ui')).toBeInTheDocument();
        expect(applications.resourceTree).toHaveBeenCalledWith('guestbook', 'argocd', 'application');
    });

    test('extensions get an empty tree when it fails to load', async () => {
        applications.resourceTree.mockRejectedValue(new Error('unavailable'));
        renderGeneratedApp();

        expect(await screen.findByText('tree: empty')).toBeInTheDocument();
    });

    test('the tree is not loaded without extensions', async () => {
        getResourceTabs.mockReturnValue([]);
        renderGeneratedApp();

        expect(await screen.findByText('OPEN APPLICATION')).toBeInTheDocument();
        expect(applications.resourceTree).not.toHaveBeenCalled();
    });

    test('an extension that fails does not affect the other extension tabs', async () => {
        const consoleError = jest.spyOn(console, 'error').mockImplementation(() => undefined);
        const Failing = (): React.ReactElement => {
            throw new Error('extension failure');
        };
        getResourceTabs.mockReturnValue([
            {title: 'Failing', component: Failing},
            {title: 'Working', component: Extension}
        ]);
        renderGeneratedApp();
        expect(await screen.findByText('Something went wrong with Extension for Application')).toBeInTheDocument();

        fireEvent.click(screen.getByText('Working'));

        expect(screen.getByText('tree: guestbook-ui')).toBeInTheDocument();
        expect(screen.queryByText('Something went wrong with Extension for Application')).not.toBeInTheDocument();
        consoleError.mockRestore();
    });

    test.each([403, 404])('shows permission message without notifying or retrying on %s', async status => {
        const {client, show} = createTestClient();
        applications.get.mockRejectedValue({status});

        renderGeneratedApp(client);

        expect(await screen.findByText('You do not have permission to view this Application.')).toBeInTheDocument();
        expect(screen.queryByText('try again')).not.toBeInTheDocument();
        expect(show).not.toHaveBeenCalled();
    });

    test('shows retry UI and notifies once on 504, then recovers on retry', async () => {
        const {client, show} = createTestClient();
        applications.get.mockRejectedValueOnce({status: 504}).mockResolvedValueOnce(mockGeneratedApp as any);

        renderGeneratedApp(client);

        const retry = await screen.findByText('try again');
        expect(show).toHaveBeenCalledTimes(1);

        fireEvent.click(retry);

        expect(await screen.findByText('destination: https://generated.example.com')).toBeInTheDocument();
        expect(applications.get).toHaveBeenCalledTimes(2);
    });
});

describe('managed resource details', () => {
    beforeEach(() => {
        jest.resetAllMocks();
        getResourceTabs.mockReturnValue([]);
        authService.settings.mockResolvedValue({execEnabled: true} as any);
        accounts.canI.mockResolvedValue(true);
        applications.getResourceLinks.mockResolvedValue({items: []} as any);
        applications.getResourceActions.mockResolvedValue([]);
    });

    test('loads pod details, keeps previous node while switching, and reuses cached canI checks', async () => {
        const {client} = createTestClient();
        const app = makeApplication();
        const podA = makePodNode('pod-a', 'uid-a', '1');
        const podB = makePodNode('pod-b', 'uid-b', '2');
        const tree = {nodes: [podA, podB], orphanedNodes: [], hosts: []} as models.ApplicationTree;
        const ctx = {history: createMemoryHistory({initialEntries: ['/?tab=events']}), navigation: {goto: jest.fn()}, baseHref: '/'} as any;

        let resolvePodBManaged!: (value: models.ResourceDiff[]) => void;
        applications.managedResources
            .mockResolvedValueOnce([{group: '', kind: 'Pod', name: 'pod-a', namespace: 'default', targetState: {apiVersion: 'v1'}} as any])
            .mockImplementationOnce(
                () =>
                    new Promise(resolve => {
                        resolvePodBManaged = resolve;
                    })
            );
        applications.getResource.mockImplementation((_appName, _ns, node) => Promise.resolve(makePodState(node.name, node.uid) as any));
        applications.resourceEvents.mockResolvedValue([
            {
                metadata: {uid: 'evt-a'},
                type: 'Normal',
                reason: 'Started',
                message: 'Started pod-a',
                count: 1,
                firstTimestamp: '2026-12-27T00:00:00Z',
                lastTimestamp: '2026-12-27T00:00:00Z'
            } as any
        ]);

        const view = render(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={podA} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(await screen.findByText('pod-a')).toBeInTheDocument();
        expect(screen.getByText('EVENTS')).toBeInTheDocument();
        expect(screen.getByText('LOGS')).toBeInTheDocument();
        expect(screen.getByText('Terminal')).toBeInTheDocument();
        expect(applications.managedResources).toHaveBeenCalledTimes(1);
        expect(applications.getResource).toHaveBeenCalledTimes(1);
        expect(applications.resourceEvents).toHaveBeenCalledWith('guestbook', 'argocd', {name: 'pod-a', namespace: 'default', uid: 'uid-a'});
        expect(authService.settings).toHaveBeenCalledTimes(1);
        expect(accounts.canI).toHaveBeenCalledWith('logs', 'get', 'default/argocd/guestbook');
        expect(accounts.canI).toHaveBeenCalledWith('exec', 'create', 'default/argocd/guestbook');
        expect(applications.getResourceLinks).toHaveBeenCalledTimes(1);
        expect(applications.getResourceActions).toHaveBeenCalledTimes(1);

        applications.resourceEvents.mockResolvedValue([
            {
                metadata: {uid: 'evt-b'},
                type: 'Normal',
                reason: 'Started',
                message: 'Started pod-b',
                count: 1,
                firstTimestamp: '2026-12-27T00:01:00Z',
                lastTimestamp: '2026-12-27T00:01:00Z'
            } as any
        ]);
        view.rerender(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={podB} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        // Previous node remains visible without flashing Loading... while pod-b is pending.
        expect(screen.getByText('pod-a')).toBeInTheDocument();
        expect(screen.queryByText('Loading...')).not.toBeInTheDocument();
        expect(accounts.canI).toHaveBeenCalledTimes(2);

        resolvePodBManaged([{group: '', kind: 'Pod', name: 'pod-b', namespace: 'default', targetState: {apiVersion: 'v1'}} as any]);

        expect(await screen.findByText('pod-b')).toBeInTheDocument();
        await waitFor(() => expect(applications.resourceEvents).toHaveBeenCalledWith('guestbook', 'argocd', {name: 'pod-b', namespace: 'default', uid: 'uid-b'}));
        expect(accounts.canI).toHaveBeenCalledTimes(2);
    });

    test('shows retry UI and notifies once when initial managed resource load fails', async () => {
        const {client, show} = createTestClient();
        const app = makeApplication();
        const podA = makePodNode('pod-a', 'uid-a', '1');
        const tree = {nodes: [podA], orphanedNodes: [], hosts: []} as models.ApplicationTree;
        const ctx = {history: createMemoryHistory({initialEntries: ['/?tab=events']}), navigation: {goto: jest.fn()}, baseHref: '/'} as any;

        applications.managedResources
            .mockRejectedValueOnce(new Error('backend down'))
            .mockResolvedValueOnce([{group: '', kind: 'Pod', name: 'pod-a', namespace: 'default', targetState: {apiVersion: 'v1'}} as any]);
        applications.getResource.mockResolvedValue(makePodState('pod-a', 'uid-a') as any);
        applications.resourceEvents.mockResolvedValue([]);

        render(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={podA} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        const retry = await screen.findByText('try again');
        expect(show).toHaveBeenCalledTimes(1);

        fireEvent.click(retry);

        expect(await screen.findByText('pod-a')).toBeInTheDocument();
        expect(applications.managedResources).toHaveBeenCalledTimes(2);
    });

    test('disables container selection while retained placeholder node data is shown', async () => {
        const {client} = createTestClient();
        const app = makeApplication();
        const podA = makePodNode('pod-a', 'uid-a', '1');
        const podB = makePodNode('pod-b', 'uid-b', '2');
        const tree = {nodes: [podA, podB], orphanedNodes: [], hosts: []} as models.ApplicationTree;
        const goto = jest.fn();
        const history = createMemoryHistory({initialEntries: ['/?tab=logs&node=/Pod/default/pod-a/0']});
        const ctx = {history, navigation: {goto}, baseHref: '/'} as any;

        let resolvePodBManaged!: (value: models.ResourceDiff[]) => void;
        applications.managedResources
            .mockResolvedValueOnce([{group: '', kind: 'Pod', name: 'pod-a', namespace: 'default', targetState: {apiVersion: 'v1'}} as any])
            .mockImplementationOnce(
                () =>
                    new Promise(resolve => {
                        resolvePodBManaged = resolve;
                    })
            );
        applications.getResource.mockImplementation((_appName, _ns, node) =>
            Promise.resolve({
                kind: 'Pod',
                apiVersion: 'v1',
                metadata: {name: node.name, namespace: 'default', uid: node.uid},
                spec: {
                    containers: [
                        {name: 'app', image: 'nginx:latest'},
                        {name: 'sidecar', image: 'busybox:latest'}
                    ]
                }
            } as any)
        );
        applications.resourceEvents.mockResolvedValue([]);

        const view = render(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={podA} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(await screen.findByText('logs-container-selector:visible')).toBeInTheDocument();
        fireEvent.click(screen.getByText('select-container'));
        expect(goto).toHaveBeenCalledWith('.', {node: '/Pod/default/pod-a/1', tab: 'logs'}, {replace: true});

        goto.mockClear();
        history.replace('/?tab=logs&node=/Pod/default/pod-b/0');
        view.rerender(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={podB} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(screen.getByText('pod-a')).toBeInTheDocument();
        expect(screen.getByText('logs-container-selector:hidden')).toBeInTheDocument();
        fireEvent.click(screen.getByText('select-container'));
        expect(goto).not.toHaveBeenCalled();

        resolvePodBManaged([{group: '', kind: 'Pod', name: 'pod-b', namespace: 'default', targetState: {apiVersion: 'v1'}} as any]);

        expect(await screen.findByText('pod-b')).toBeInTheDocument();
        expect(await screen.findByText('logs-container-selector:visible')).toBeInTheDocument();
        goto.mockClear();
        fireEvent.click(screen.getByText('select-container'));
        expect(goto).toHaveBeenCalledWith('.', {node: '/Pod/default/pod-b/1', tab: 'logs'}, {replace: true});
    });

    test('passes disableContainerSelection to PodTerminalViewer during same-pod refresh without unmounting', async () => {
        const {client} = createTestClient();
        const app = makeApplication();
        const podAv1 = makePodNode('pod-a', 'uid-a', '1');
        const podAv2 = makePodNode('pod-a', 'uid-a', '2');
        const tree = {nodes: [podAv1], orphanedNodes: [], hosts: []} as models.ApplicationTree;
        const history = createMemoryHistory({initialEntries: ['/?tab=exec&node=/Pod/default/pod-a/0']});
        const ctx = {history, navigation: {goto: jest.fn()}, baseHref: '/'} as any;

        let resolvePodAv2Managed!: (value: models.ResourceDiff[]) => void;
        applications.managedResources
            .mockResolvedValueOnce([{group: '', kind: 'Pod', name: 'pod-a', namespace: 'default', targetState: {apiVersion: 'v1'}} as any])
            .mockImplementationOnce(
                () =>
                    new Promise(resolve => {
                        resolvePodAv2Managed = resolve;
                    })
            );
        applications.getResource.mockImplementation((_appName, _ns, node) => Promise.resolve(makePodState(node.name, node.uid) as any));
        applications.resourceEvents.mockResolvedValue([]);

        const view = render(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={podAv1} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(await screen.findByText('terminal-container-selector:enabled')).toBeInTheDocument();
        expect(mockTerminalMount).toHaveBeenCalledTimes(1);

        view.rerender(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={podAv2} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(screen.getByText('terminal:pod-a:app')).toBeInTheDocument();
        expect(screen.getByText('terminal-container-selector:disabled')).toBeInTheDocument();
        expect(mockTerminalUnmount).not.toHaveBeenCalled();

        resolvePodAv2Managed([{group: '', kind: 'Pod', name: 'pod-a', namespace: 'default', targetState: {apiVersion: 'v1'}} as any]);

        expect(await screen.findByText('terminal-container-selector:enabled')).toBeInTheDocument();
        expect(mockTerminalMount).toHaveBeenCalledTimes(1);
    });

    test('disconnects old terminal during pod switch without reconnecting to old pod default container, and remounts on cached switch with same container name', async () => {
        const {client} = createTestClient();
        const app = makeApplication();
        const podA = makePodNode('pod-a', 'uid-a', '1');
        const podB = makePodNode('pod-b', 'uid-b', '2');
        const tree = {nodes: [podA, podB], orphanedNodes: [], hosts: []} as models.ApplicationTree;
        const history = createMemoryHistory({initialEntries: ['/?tab=exec&node=/Pod/default/pod-a/1']});
        const ctx = {history, navigation: {goto: jest.fn()}, baseHref: '/'} as any;

        let resolvePodBManaged!: (value: models.ResourceDiff[]) => void;
        applications.managedResources
            .mockResolvedValueOnce([{group: '', kind: 'Pod', name: 'pod-a', namespace: 'default', targetState: {apiVersion: 'v1'}} as any])
            .mockImplementationOnce(
                () =>
                    new Promise(resolve => {
                        resolvePodBManaged = resolve;
                    })
            );
        applications.getResource.mockImplementation((_appName, _ns, node) =>
            Promise.resolve({
                kind: 'Pod',
                apiVersion: 'v1',
                metadata: {name: node.name, namespace: 'default', uid: node.uid},
                spec: {
                    containers: [
                        {name: 'app', image: 'nginx:latest'},
                        {name: 'sidecar', image: 'busybox:latest'}
                    ]
                }
            } as any)
        );
        applications.resourceEvents.mockResolvedValue([]);

        const view = render(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={podA} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(await screen.findByText('terminal:pod-a:app')).toBeInTheDocument();
        // Select non-default container ("sidecar") on pod-a before switching to pod-b.
        fireEvent.click(screen.getByText('select-terminal-container'));
        expect(await screen.findByText('terminal:pod-a:sidecar')).toBeInTheDocument();
        mockTerminalMount.mockClear();
        mockTerminalUnmount.mockClear();

        history.replace('/?tab=exec&node=/Pod/default/pod-b/0');
        view.rerender(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={podB} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(screen.getByText('pod-a')).toBeInTheDocument();
        expect(screen.getByText('Loading...')).toBeInTheDocument();
        expect(screen.queryByText('terminal:pod-a:sidecar')).not.toBeInTheDocument();
        expect(screen.queryByText('terminal:pod-a:app')).not.toBeInTheDocument();
        expect(mockTerminalUnmount).toHaveBeenCalledWith('pod-a:sidecar');
        expect(mockTerminalMount).not.toHaveBeenCalled();

        resolvePodBManaged([{group: '', kind: 'Pod', name: 'pod-b', namespace: 'default', targetState: {apiVersion: 'v1'}} as any]);

        expect(await screen.findByText('terminal:pod-b:app')).toBeInTheDocument();
        expect(mockTerminalMount).toHaveBeenCalledWith('pod-b:app');

        // Switching back to cached pod-a with the same container name ("app") must still remount.
        mockTerminalMount.mockClear();
        mockTerminalUnmount.mockClear();
        history.replace('/?tab=exec&node=/Pod/default/pod-a/0');
        view.rerender(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={podA} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(await screen.findByText('terminal:pod-a:app')).toBeInTheDocument();
        expect(mockTerminalUnmount).toHaveBeenCalledWith('pod-b:app');
        expect(mockTerminalMount).toHaveBeenCalledWith('pod-a:app');
    });

    test('renders LOGS tab with empty podName when liveState is null and a child pod loads', async () => {
        const {client} = createTestClient();
        const app = makeApplication();
        const deployment = {
            group: 'apps',
            version: 'v1',
            kind: 'Deployment',
            name: 'web',
            namespace: 'default',
            uid: 'uid-deploy',
            resourceVersion: '1',
            parentRefs: [],
            info: []
        } as models.ResourceNode;
        const childPod = {
            ...makePodNode('web-pod', 'uid-pod', '1'),
            parentRefs: [{group: 'apps', kind: 'Deployment', name: 'web', namespace: 'default', uid: 'uid-deploy'}]
        } as models.ResourceNode;
        const tree = {nodes: [deployment, childPod], orphanedNodes: [], hosts: []} as models.ApplicationTree;
        const ctx = {history: createMemoryHistory({initialEntries: ['/?tab=logs']}), navigation: {goto: jest.fn()}, baseHref: '/'} as any;

        applications.managedResources.mockResolvedValue([{group: 'apps', kind: 'Deployment', name: 'web', namespace: 'default', targetState: {apiVersion: 'apps/v1'}} as any]);
        applications.getResource.mockImplementation((_appName, _ns, node) =>
            node.kind === 'Pod' ? Promise.resolve(makePodState(node.name, node.uid) as any) : Promise.reject(new Error('not found'))
        );

        render(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={deployment} updateApp={jest.fn()} application={app} isAppSelected={false} tree={tree} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(await screen.findByText('logs-pod-name:')).toBeInTheDocument();
        expect(screen.getByText('web')).toBeInTheDocument();
    });
});

describe('application DIFF tab', () => {
    beforeEach(() => {
        jest.resetAllMocks();
        getResourceTabs.mockReturnValue([]);
        applications.events.mockResolvedValue([]);
    });

    test('loads managedResources lazily when DIFF tab opens and retries on failure', async () => {
        const {client, show} = createTestClient();
        const app = makeApplication('OutOfSync');
        const ctx = {history: createMemoryHistory({initialEntries: ['/?tab=event']}), navigation: {goto: jest.fn()}, baseHref: '/'} as any;

        applications.managedResources
            .mockRejectedValueOnce(new Error('diff unavailable'))
            .mockResolvedValueOnce([{group: 'apps', kind: 'Deployment', namespace: 'default', name: 'guestbook-ui'} as any]);

        render(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={null} updateApp={jest.fn()} application={app} isAppSelected={true} tree={treeOf()} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(await screen.findByText('EVENTS')).toBeInTheDocument();
        expect(applications.managedResources).not.toHaveBeenCalled();

        fireEvent.click(screen.getByText('DIFF'));

        const retry = await screen.findByText('try again');
        expect(show).toHaveBeenCalledTimes(1);
        expect(applications.managedResources).toHaveBeenCalledWith('guestbook', 'argocd', {
            fields: ['items.normalizedLiveState', 'items.predictedLiveState', 'items.group', 'items.kind', 'items.namespace', 'items.name']
        });

        fireEvent.click(retry);

        expect(await screen.findByText('diff states: guestbook-ui')).toBeInTheDocument();
        expect(applications.managedResources).toHaveBeenCalledTimes(2);
    });

    test('hides cached diff when a refetch is refused and does not re-expose it while retrying', async () => {
        const {client, show} = createTestClient();
        const app = makeApplication('OutOfSync');
        const ctx = {history: createMemoryHistory({initialEntries: ['/?tab=event']}), navigation: {goto: jest.fn()}, baseHref: '/'} as any;

        let resolveRetry!: (value: models.ResourceDiff[]) => void;
        applications.managedResources
            .mockResolvedValueOnce([{group: 'apps', kind: 'Deployment', namespace: 'default', name: 'guestbook-ui'} as any])
            .mockRejectedValueOnce({status: 403})
            .mockImplementationOnce(
                () =>
                    new Promise(resolve => {
                        resolveRetry = resolve;
                    })
            );

        render(
            <QueryClientProvider client={client}>
                <Context.Provider value={ctx}>
                    <ResourceDetails selectedNode={null} updateApp={jest.fn()} application={app} isAppSelected={true} tree={treeOf()} appCxt={{} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        expect(await screen.findByText('EVENTS')).toBeInTheDocument();
        fireEvent.click(screen.getByText('DIFF'));
        expect(await screen.findByText('diff states: guestbook-ui')).toBeInTheDocument();

        // Unmount DIFF tab, then reopen when managedResources refuses the refetch.
        fireEvent.click(screen.getByText('EVENTS'));
        fireEvent.click(screen.getByText('DIFF'));

        const retry = await screen.findByText('try again');
        expect(screen.queryByText('diff states: guestbook-ui')).not.toBeInTheDocument();
        expect(show).toHaveBeenCalledTimes(1);

        fireEvent.click(retry);

        expect(await screen.findByText('Loading...')).toBeInTheDocument();
        expect(screen.queryByText('diff states: guestbook-ui')).not.toBeInTheDocument();

        resolveRetry([{group: 'apps', kind: 'Deployment', namespace: 'default', name: 'guestbook-ui'} as any]);
        expect(await screen.findByText('diff states: guestbook-ui')).toBeInTheDocument();
    });
});
