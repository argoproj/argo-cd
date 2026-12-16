import {act, render, screen} from '@testing-library/react';
import * as React from 'react';
import {NEVER} from 'rxjs';
import {Context} from '../../../shared/context';
import {Application, ApplicationTree, ResourceNode} from '../../../shared/models';
import {services} from '../../../shared/services';
import {ResourcesDetailsPanel} from './resources-details-panel';

jest.mock('argo-ui', () => ({...jest.requireActual('argo-ui'), SlidingPanel: ({children}: {children: React.ReactNode}) => <>{children}</>}));
jest.mock('../../../applications/components/application-details/application-details', () => ({NodeInfo: (key: string) => ({key})}));
jest.mock('../../../applications/components/resource-details/resource-details', () => ({
    ResourceDetails: ({selectedNode}: {selectedNode: ResourceNode}) => <div>{selectedNode.name}</div>
}));

afterEach(() => jest.restoreAllMocks());

test.each(['managed', 'orphan'])('uses the fallback only for a known managed node: %s', async name => {
    const node = {kind: 'ConfigMap', namespace: 'default', name: 'managed'};
    jest.spyOn(services.applications, 'get').mockResolvedValue({status: {resources: [node]}} as Application);
    jest.spyOn(services.applications, 'watchResourceTree').mockReturnValue(NEVER);
    let resolveTree: (tree: ApplicationTree) => void;
    const tree = new Promise<ApplicationTree>(resolve => (resolveTree = resolve));
    jest.spyOn(services.applications, 'resourceTree').mockReturnValue(tree);
    await act(async () => {
        render(
            <Context.Provider value={{navigation: {goto: jest.fn()}} as React.ContextType<typeof Context>}>
                <ResourcesDetailsPanel detailsApp='argocd/demo' node={`/ConfigMap/default/${name}`} />
            </Context.Provider>
        );
    });
    expect(screen.queryByText(/Resource not found/)).toBeNull();
    expect(!!screen.queryByText(name)).toBe(name === 'managed');
    await act(async () => resolveTree({nodes: [node], orphanedNodes: [{...node, name: 'orphan'}], hosts: []} as ApplicationTree));
    await screen.findByText(name);
});
