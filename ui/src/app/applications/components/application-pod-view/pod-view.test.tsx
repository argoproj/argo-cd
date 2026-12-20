import * as React from 'react';
import {act, fireEvent, render, screen, waitFor} from '@testing-library/react';
import {Application, ApplicationTree} from '../../../shared/models';
import {ResourceTreeNode} from '../application-resource-tree/application-resource-tree';
import {PodView} from './pod-view';

jest.mock('../../../shared/services', () => ({
    services: {
        viewPreferences: {
            getPreferences: jest.fn().mockResolvedValue({appDetails: {podView: {sortMode: 'node'}}})
        }
    }
}));

const app = {metadata: {name: 'test-app'}, status: {resources: []}} as Application;

const nodes: ResourceTreeNode[] = ([
    {name: 'pod-a', status: 'Healthy'},
    {name: 'pod-b', status: 'Degraded'}
] as const).map(({name, status}) => ({
    uid: name,
    kind: 'Pod',
    name,
    namespace: 'default',
    group: '',
    version: 'v1',
    parentRefs: [],
    info: [],
    resourceVersion: '1',
    health: {status, message: ''}
}));

const tree: ApplicationTree = {hosts: [], orphanedNodes: [], nodes};

it('does not let a pod tooltip intercept the pointer over a neighboring pod', async () => {
    const {container, unmount} = render(<PodView app={app} tree={tree} onItemClick={jest.fn()} nodeMenu={() => null} />);

    const firstPod = await waitFor(() => {
        const icon = container.querySelector('.pod-view__node__pod--healthy');
        expect(icon).toBeInTheDocument();
        return icon.parentElement;
    });
    const secondPod = container.querySelector('.pod-view__node__pod--degraded').parentElement;

    fireEvent.mouseEnter(firstPod);
    const firstTooltip = await screen.findByText('pod-a');
    expect(firstTooltip).toBeVisible();

    fireEvent.mouseLeave(firstPod);
    fireEvent.mouseEnter(secondPod);
    expect(await screen.findByText('pod-b')).toBeVisible();
    await waitFor(() => expect(firstTooltip).not.toBeVisible());

    await act(async () => unmount());
});
