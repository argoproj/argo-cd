import {QueryClient} from '@tanstack/react-query';
import {act, render, waitFor} from '@testing-library/react';
import * as React from 'react';
import {BehaviorSubject} from 'rxjs';

import {ContextApis} from '../../shared/context';
import {Application, ApplicationTree, ResourceNode} from '../../shared/models';
import {services} from '../../shared/services';
import {renderResourceButtons} from './utils';

jest.mock('../../shared/services', () => ({
    services: {
        accounts: {canI: jest.fn()},
        applications: {getResourceActions: jest.fn(), getResourceLinks: jest.fn()}
    }
}));

const app = {kind: 'Application', metadata: {name: 'guestbook', namespace: 'argocd'}, spec: {project: 'default'}, status: {resources: []}} as unknown as Application;
const pod = (name: string) => ({kind: 'Pod', version: 'v1', group: '', namespace: 'default', name, uid: `uid-${name}`, parentRefs: []}) as unknown as ResourceNode;

describe('renderResourceButtons', () => {
    beforeEach(() => {
        jest.mocked(services.accounts.canI).mockReset().mockResolvedValue(true);
        jest.mocked(services.applications.getResourceActions).mockResolvedValue([]);
        jest.mocked(services.applications.getResourceLinks).mockResolvedValue({items: []} as any);
    });

    it('checks the logs permission once across groups and re-renders', async () => {
        const apis = {navigation: {goto: jest.fn()}, queryClient: new QueryClient()} as unknown as ContextApis;
        const pods = ['a', 'b', 'c'].map(pod);
        const tree = {nodes: pods} as unknown as ApplicationTree;
        const view = () => (
            <div>
                {pods.map(p => (
                    <div key={p.uid}>{renderResourceButtons(p, app, tree, apis, new BehaviorSubject(app))}</div>
                ))}
            </div>
        );

        const {rerender, container} = render(view());
        // Each resource-tree update re-renders the Pods view and rebuilds the buttons.
        for (let i = 0; i < 3; i++) {
            await act(async () => rerender(view()));
        }

        // A Logs button shows up for every pod once the permission check resolves.
        await waitFor(() => expect(container.querySelectorAll('.fa-align-left')).toHaveLength(pods.length));
        expect(services.accounts.canI).toHaveBeenCalledTimes(1);
        expect(services.accounts.canI).toHaveBeenCalledWith('logs', 'get', 'default/argocd/guestbook');
    });

    it('gives each quick-start tooltip a DOM element to attach to', async () => {
        const errorSpy = jest.spyOn(console, 'error').mockImplementation(() => {});
        try {
            const apis = {navigation: {goto: jest.fn()}, queryClient: new QueryClient()} as unknown as ContextApis;
            const p = pod('tooltip-pod');
            const tree = {nodes: [p]} as unknown as ApplicationTree;
            const {container} = render(<div>{renderResourceButtons(p, app, tree, apis, new BehaviorSubject(app))}</div>);

            await waitFor(() => expect(container.querySelectorAll('.pod-view__node__quick-start-actions .action-button')).toHaveLength(2));

            const wrappers = container.querySelectorAll('.pod-view__node__quick-start-actions > div');
            expect(wrappers).toHaveLength(2);
            wrappers.forEach(wrapper => expect(wrapper.querySelector(':scope > .action-button')).not.toBeNull());
            expect(errorSpy.mock.calls.flat().join(' ')).not.toContain('Function components cannot be given refs');
        } finally {
            errorSpy.mockRestore();
        }
    });
});
