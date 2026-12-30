import * as React from 'react';
import {fireEvent, render, screen} from '@testing-library/react';
import {createMemoryHistory} from 'history';
import {Context} from '../../../shared/context';
import * as models from '../../../shared/models';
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
        applications: {get: jest.fn(), events: jest.fn(), resourceTree: jest.fn()},
        extensions: {getResourceTabs: jest.fn()}
    }
}));
jest.mock('lodash-es', () => ({omit: jest.fn(), cloneDeep: jest.fn()}));

const applications = services.applications as jest.Mocked<typeof services.applications>;
const getResourceTabs = services.extensions.getResourceTabs as jest.Mock;

const Extension = ({application, tree}: {application: models.Application; tree: models.ApplicationTree}) => (
    <>
        <div>destination: {application.spec.destination?.server}</div>
        <div>tree: {tree.nodes.map(node => node.name).join(',') || 'empty'}</div>
    </>
);

const treeOf = (...names: string[]) => ({nodes: names.map(name => ({name})), orphanedNodes: [], hosts: []}) as unknown as models.ApplicationTree;

const renderGeneratedApp = () => {
    const appSet = {kind: 'ApplicationSet', metadata: {name: 'guestbooks', namespace: 'argocd'}, spec: {}} as unknown as models.Application;
    const node = {group: 'argoproj.io', version: 'v1alpha1', kind: 'Application', name: 'guestbook', namespace: 'argocd'} as models.ResourceNode;
    render(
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
    );
};

describe('a generated application of an application set', () => {
    beforeEach(() => {
        jest.clearAllMocks();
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
});
