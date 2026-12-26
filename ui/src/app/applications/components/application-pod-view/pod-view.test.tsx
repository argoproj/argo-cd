import * as React from 'react';
import {act, fireEvent, render, screen, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';

import {Context} from '../../../shared/context';
import {Application, ApplicationTree} from '../../../shared/models';
import {PodViewPreferences, services} from '../../../shared/services';
import {PodView} from './pod-view';

let mockUseRealTooltip = false;
jest.mock('argo-ui', () => {
    const argoUi = jest.requireActual<typeof import('argo-ui')>('argo-ui');
    return {
        ...argoUi,
        Tooltip: (props: React.ComponentProps<typeof argoUi.Tooltip>) => (mockUseRealTooltip ? <argoUi.Tooltip {...props} /> : props.children)
    };
});
jest.mock('../../../shared/services', () => {
    const {ViewPreferencesService} = jest.requireActual('../../../shared/services/view-preferences-service');
    return {services: {viewPreferences: new ViewPreferencesService()}};
});

const replicaSet = (name: string, createdAt: string) => ({group: 'apps', version: 'v1', kind: 'ReplicaSet', namespace: 'guestbook', name, uid: name, createdAt});
const pod = (name: string, owner: string, node?: string) => ({
    version: 'v1',
    kind: 'Pod',
    namespace: 'guestbook',
    name,
    uid: name,
    parentRefs: [{group: 'apps', kind: 'ReplicaSet', namespace: 'guestbook', name: owner, uid: owner}],
    info: node ? [{name: 'Node', value: node}] : [],
    health: {status: 'Healthy'}
});

// One pod runs on worker-1; the other has no node yet, so grouping by node puts it under Unschedulable.
const tree = {
    hosts: [{name: 'worker-1', systemInfo: {kernelVersion: '6.1', operatingSystem: 'linux', architecture: 'amd64'}, resourcesInfo: [], labels: {}}],
    nodes: [
        replicaSet('rs-old', '2026-01-01T00:00:00Z'),
        replicaSet('rs-new', '2026-06-01T00:00:00Z'),
        pod('scheduled-pod', 'rs-old', 'worker-1'),
        pod('pending-pod', 'rs-new')
    ]
} as unknown as ApplicationTree;
const app = {metadata: {name: 'guestbook'}, status: {resources: []}} as unknown as Application;

const goto = jest.fn();
// One object for every render, as in App: a new value each time would hide stale memoized output.
const context = {navigation: {goto}} as any;
const podView = () => (
    <Context.Provider value={context}>
        <PodView tree={tree} app={app} onItemClick={jest.fn()} nodeMenu={() => null} quickStarts={() => null} />
    </Context.Provider>
);

const savedPrefs = () => services.viewPreferences.getCurrentPreferences().appDetails.podView;
const savePrefs = (prefs: PodViewPreferences) =>
    services.viewPreferences.updatePreferences({appDetails: {...services.viewPreferences.getCurrentPreferences().appDetails, podView: prefs}});
const replicaSetOrder = () => screen.getAllByText(/^rs-(old|new)$/).map(name => name.textContent);

describe('PodView', () => {
    beforeEach(() => {
        window.localStorage.clear();
        goto.mockClear();
        services.viewPreferences.init();
        // init() keeps the in-memory preferences after the first test, so reset the pod view explicitly.
        savePrefs({sortMode: 'node', hideUnschedulable: true});
    });

    it('shows unschedulable pods on demand and remembers it', () => {
        render(podView());
        expect(screen.getByText('worker-1')).toBeInTheDocument();
        expect(screen.queryByText('Unschedulable')).not.toBeInTheDocument();

        fireEvent.click(screen.getByRole('button', {name: 'UNSCHEDULABLE'}));

        expect(screen.getByText('Unschedulable')).toBeInTheDocument();
        expect(savedPrefs()).toEqual({sortMode: 'node', hideUnschedulable: false});
    });

    it('dismisses the previous tooltip when the pointer moves to another pod', async () => {
        savePrefs({sortMode: 'node', hideUnschedulable: false});
        mockUseRealTooltip = true;
        jest.useFakeTimers();
        const {unmount} = render(podView());
        try {
            const podAnchor = (group: string) => screen.getByText(group).closest('.pod-view__node').querySelector('.pod-view__node__pod--healthy').parentElement;
            const firstPod = podAnchor('worker-1');
            const secondPod = podAnchor('Unschedulable');

            fireEvent.mouseEnter(firstPod);
            const firstTooltip = await screen.findByText('scheduled-pod');
            expect(firstTooltip).toBeVisible();

            fireEvent.mouseLeave(firstPod);
            fireEvent.mouseEnter(secondPod);
            expect(await screen.findByText('pending-pod')).toBeVisible();
            await waitFor(() => expect(firstTooltip).not.toBeVisible());
        } finally {
            await act(async () => {
                unmount();
                jest.runOnlyPendingTimers();
            });
            jest.useRealTimers();
            mockUseRealTooltip = false;
        }
    });

    it('changes the grouping and keeps it in the URL and the preferences', () => {
        render(podView());

        fireEvent.click(screen.getByRole('button', {name: 'Node'}));
        fireEvent.click(screen.getByText('Parent Resource'));

        // Sorted by name until a sort order is chosen.
        expect(replicaSetOrder()).toEqual(['rs-new', 'rs-old']);
        expect(screen.queryByText('worker-1')).not.toBeInTheDocument();
        expect(goto).toHaveBeenCalledWith('.', {podSortMode: 'parentResource'});
        expect(savedPrefs()).toEqual({sortMode: 'parentResource', hideUnschedulable: true});
    });

    it('changes the sort order and keeps it in the URL and the preferences', () => {
        savePrefs({sortMode: 'parentResource', hideUnschedulable: true, sortOrder: 'desc'});
        render(podView());
        expect(replicaSetOrder()).toEqual(['rs-new', 'rs-old']);

        fireEvent.click(screen.getByRole('button', {name: 'Newest First'}));
        fireEvent.click(screen.getByText('Oldest First'));

        expect(replicaSetOrder()).toEqual(['rs-old', 'rs-new']);
        expect(goto).toHaveBeenCalledWith('.', {podSortOrder: 'asc'});
        expect(savedPrefs()).toEqual({sortMode: 'parentResource', hideUnschedulable: true, sortOrder: 'asc'});
    });

    it('follows preferences changed elsewhere, such as in another tab', () => {
        render(podView());

        act(() => savePrefs({sortMode: 'parentResource', hideUnschedulable: true}));

        expect(screen.getByText('rs-old')).toBeInTheDocument();
        expect(screen.queryByText('worker-1')).not.toBeInTheDocument();
    });

    // ApplicationDetails writes podSortMode from the URL into the current preferences without publishing a change, then re-renders.
    it('follows a grouping written into the preferences in place', () => {
        const {rerender} = render(podView());

        savedPrefs().sortMode = 'parentResource';
        rerender(podView());

        expect(screen.getByText('rs-old')).toBeInTheDocument();
        expect(screen.queryByText('worker-1')).not.toBeInTheDocument();
        fireEvent.click(screen.getByRole('button', {name: 'Parent Resource'}));
        const checked = screen.getAllByText(/^(Node|Parent Resource|Top Level Resource)$/, {selector: 'li *, li'}).filter(item => item.querySelector('.fa-check'));
        expect(checked.map(item => item.textContent.trim())).toEqual(['Parent Resource']);
    });
});
