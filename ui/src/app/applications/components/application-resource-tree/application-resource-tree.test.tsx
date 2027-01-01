import * as React from 'react';
import {render} from '@testing-library/react';
import {ApplicationResourceTree, compareNodes, describeNode, getEffectiveParentKey, ResourceTreeNode} from './application-resource-tree';

function node(kind: string, name: string, parent?: ResourceTreeNode): ResourceTreeNode {
    return {
        group: kind === 'Pod' ? '' : 'apps',
        version: 'v1',
        kind,
        name,
        namespace: 'demo',
        uid: `${kind}-${name}`,
        parentRefs: parent ? [{group: parent.group, kind: parent.kind, name: parent.name, namespace: parent.namespace, uid: parent.uid}] : []
    } as ResourceTreeNode;
}

// Mirrors the tree's compact-view rule: a Pod is grouped when it has a parent and is not managed.
const groupedUnlessManaged =
    (managed: Set<string> = new Set()) =>
    (n: ResourceTreeNode) =>
        n.kind === 'Pod' && (n.parentRefs || []).length > 0 && !managed.has(n.uid);

test('getEffectiveParentKey.podOwnedResourceAttachesToPodGroupParentWhenCompact', () => {
    const leaderSts = node('StatefulSet', 'demo-lws');
    const leaderPod = node('Pod', 'demo-lws-0', leaderSts);
    // nodeByKey is keyed by treeNodeKey(), which is the uid when set
    const byKey = new Map<string, ResourceTreeNode>([leaderSts, leaderPod].map(n => [n.uid, n]));

    // grouped view: a resource owned by the leader Pod attaches to the leader StatefulSet
    expect(getEffectiveParentKey(leaderPod, byKey, groupedUnlessManaged())).toBe(leaderSts.uid);
    // normal view: nothing is grouped, so keep the real parent (the leader Pod)
    expect(getEffectiveParentKey(leaderPod, byKey, () => false)).toBe(leaderPod.uid);
});

test('getEffectiveParentKey.managedPodWithParentIsKept', () => {
    // a managed Pod is rendered as a root even if it has an owner, so its children stay under it
    const owner = node('StatefulSet', 'owner');
    const managedPod = node('Pod', 'managed', owner);
    const byKey = new Map<string, ResourceTreeNode>([owner, managedPod].map(n => [n.uid, n]));
    expect(getEffectiveParentKey(managedPod, byKey, groupedUnlessManaged(new Set([managedPod.uid])))).toBe(managedPod.uid);
});

test('getEffectiveParentKey.rootPodIsKept', () => {
    // a Pod with no parent is rendered as its own node, so it stays the parent
    const rootPod = node('Pod', 'standalone');
    expect(getEffectiveParentKey(rootPod, new Map(), groupedUnlessManaged())).toBe(rootPod.uid);
});

test('getEffectiveParentKey.nonPodParentIsKept', () => {
    // a resource whose parent is not a Pod is unaffected, even in compact view
    const deploy = node('Deployment', 'web');
    const rs = node('ReplicaSet', 'web-abc', deploy);
    const byKey = new Map<string, ResourceTreeNode>([deploy, rs].map(n => [n.uid, n]));
    expect(getEffectiveParentKey(rs, byKey, groupedUnlessManaged())).toBe(rs.uid);
});

test('describeNode.NoImages', () => {
    expect(
        describeNode({
            kind: 'my-kind',
            name: 'my-name',
            namespace: 'my-ns',
        } as ResourceTreeNode),
    ).toBe(`Kind: my-kind
Namespace: my-ns
Name: my-name`);
});

test('describeNode.Images', () => {
    expect(
        describeNode({
            kind: 'my-kind',
            name: 'my-name',
            namespace: 'my-ns',
            images: ['my-image:v1'],
        } as ResourceTreeNode),
    ).toBe(`Kind: my-kind
Namespace: my-ns
Name: my-name
Images:
- my-image:v1`);
});

test('compareNodes', () => {
    const nodes = [
        {
            resourceVersion: '1',
            name: 'a',
            info: [
                {
                    name: 'Revision',
                    value: 'Rev:1',
                },
            ],
        } as ResourceTreeNode,
        {
            orphaned: false,
            resourceVersion: '1',
            name: 'a',
            info: [
                {
                    name: 'Revision',
                    value: 'Rev:1',
                },
            ],
        } as ResourceTreeNode,
        {
            orphaned: false,
            resourceVersion: '1',
            name: 'b',
            info: [
                {
                    name: 'Revision',
                    value: 'Rev:1',
                },
            ],
        } as ResourceTreeNode,
        {
            orphaned: false,
            resourceVersion: '2',
            name: 'a',
            info: [
                {
                    name: 'Revision',
                    value: 'Rev:2',
                },
            ],
        } as ResourceTreeNode,
        {
            orphaned: false,
            resourceVersion: '2',
            name: 'b',
            info: [
                {
                    name: 'Revision',
                    value: 'Rev:2',
                },
            ],
        } as ResourceTreeNode,
        {
            orphaned: true,
            resourceVersion: '1',
            name: 'a',
            info: [
                {
                    name: 'Revision',
                    value: 'Rev:1',
                },
            ],
        } as ResourceTreeNode,
    ];
    expect(compareNodes(nodes[0], nodes[1])).toBe(0);
    expect(compareNodes(nodes[2], nodes[1])).toBe(1);
    expect(compareNodes(nodes[1], nodes[2])).toBe(-1);
    expect(compareNodes(nodes[3], nodes[2])).toBe(-1);
    expect(compareNodes(nodes[2], nodes[3])).toBe(1);
    expect(compareNodes(nodes[4], nodes[3])).toBe(1);
    expect(compareNodes(nodes[3], nodes[4])).toBe(-1);
    expect(compareNodes(nodes[5], nodes[4])).toBe(1);
    expect(compareNodes(nodes[4], nodes[5])).toBe(-1);
    expect(compareNodes(nodes[0], nodes[4])).toBe(-1);
    expect(compareNodes(nodes[4], nodes[0])).toBe(1);
});

describe('ApplicationResourceTree pod grouping help tip', () => {
    const app = {
        kind: 'Application',
        metadata: {name: 'guestbook', namespace: 'argocd', resourceVersion: '1'},
        spec: {destination: {}, source: {repoURL: 'https://example.com/repo.git'}},
        status: {resources: [], sync: {status: 'Synced'}, health: {status: 'Healthy'}, summary: {}}
    } as any;

    const pods = (count: number) =>
        Array.from({length: count}, (_, i) => ({kind: 'Pod', group: '', version: 'v1', name: `pod-${i}`, namespace: 'default', uid: `uid-${i}`, resourceVersion: '1'}));

    const renderTree = (podCount: number, callbacks: {updateUsrHelpTipMsgs: jest.Mock; setShowCompactNodes: jest.Mock}) => (
        <ApplicationResourceTree
            app={app}
            tree={{nodes: pods(podCount)} as any}
            useNetworkingHierarchy={false}
            nodeFilter={() => true}
            onClearFilter={() => undefined}
            showOrphanedResources={false}
            showCompactNodes={false}
            userMsgs={[]}
            zoom={1}
            podGroupCount={15}
            nameDirection={false}
            nameWrap={false}
            setNodeExpansion={() => undefined}
            getNodeExpansion={() => false}
            {...callbacks}
        />
    );

    const newCallbacks = () => ({updateUsrHelpTipMsgs: jest.fn(), setShowCompactNodes: jest.fn()});

    it('does not show the help tip while the pod count is at or below the threshold', () => {
        const callbacks = newCallbacks();
        render(renderTree(15, callbacks));
        expect(callbacks.updateUsrHelpTipMsgs).not.toHaveBeenCalled();
        expect(callbacks.setShowCompactNodes).not.toHaveBeenCalled();
    });

    it('shows the help tip and switches to compact nodes once the pod count exceeds the threshold', () => {
        const callbacks = newCallbacks();
        render(renderTree(16, callbacks));
        expect(callbacks.updateUsrHelpTipMsgs).toHaveBeenCalledTimes(1);
        expect(callbacks.updateUsrHelpTipMsgs).toHaveBeenCalledWith(expect.objectContaining({appName: 'guestbook', msgKey: 'groupNodes'}));
        expect(callbacks.setShowCompactNodes).toHaveBeenCalledWith(true);
    });

    it('only re-runs when the pod count changes, using the latest callbacks', () => {
        const first = newCallbacks();
        const {rerender} = render(renderTree(16, first));
        expect(first.updateUsrHelpTipMsgs).toHaveBeenCalledTimes(1);

        // New callback instances on every render (as the parent creates them) must not re-trigger the effect.
        const second = newCallbacks();
        rerender(renderTree(16, second));
        expect(first.updateUsrHelpTipMsgs).toHaveBeenCalledTimes(1);
        expect(second.updateUsrHelpTipMsgs).not.toHaveBeenCalled();

        // A pod count change re-runs it with the callbacks from the latest render.
        const third = newCallbacks();
        rerender(renderTree(17, third));
        expect(second.updateUsrHelpTipMsgs).not.toHaveBeenCalled();
        expect(third.updateUsrHelpTipMsgs).toHaveBeenCalledTimes(1);
        expect(third.setShowCompactNodes).toHaveBeenCalledWith(true);
    });
});

describe('ApplicationResourceTree network view cloud.google.com/neg-status', () => {
    const app = {
        kind: 'Application',
        metadata: {name: 'neg-app', namespace: 'argocd', resourceVersion: '1', creationTimestamp: '2026-01-01T00:00:00Z'},
        spec: {destination: {}, source: {repoURL: 'https://example.com/repo.git'}},
        status: {resources: [], sync: {status: 'Synced'}, health: {status: 'Healthy'}, summary: {externalURLs: []}}
    } as any;

    const renderNetworkTree = (nodes: ResourceTreeNode[]) =>
        render(
            <ApplicationResourceTree
                app={app}
                tree={{nodes} as any}
                useNetworkingHierarchy={true}
                nodeFilter={() => true}
                onClearFilter={() => undefined}
                showOrphanedResources={false}
                showCompactNodes={false}
                userMsgs={[]}
                zoom={1}
                podGroupCount={15}
                nameDirection={false}
                nameWrap={false}
                setNodeExpansion={() => undefined}
                getNodeExpansion={() => true}
                updateUsrHelpTipMsgs={() => undefined}
                setShowCompactNodes={() => undefined}
            />
        );

    const makeServiceNode = (name: string, networkingInfo: ResourceTreeNode['networkingInfo']): ResourceTreeNode =>
        ({
            group: '',
            version: 'v1',
            kind: 'Service',
            name,
            namespace: 'default',
            uid: `svc-${name}`,
            resourceVersion: '1',
            parentRefs: [],
            info: [],
            networkingInfo
        }) as ResourceTreeNode;

    const makePodNode = (name: string, labels: {[key: string]: string}): ResourceTreeNode =>
        ({
            group: '',
            version: 'v1',
            kind: 'Pod',
            name,
            namespace: 'default',
            uid: `pod-${name}`,
            resourceVersion: '1',
            parentRefs: [],
            info: [],
            networkingInfo: {
                labels
            }
        }) as ResourceTreeNode;

    it('renders cloud, NEG boxes with ports, and zone boxes for a ClusterIP service with negStatus', () => {
        const svc = makeServiceNode('my-svc', {
            targetLabels: {app: 'web'},
            targetRefs: [],
            ingress: [],
            externalURLs: [],
            negStatus: {
                networkEndpointGroups: {'443': 'neg-apple', '80': 'neg-banana'},
                zones: ['region1-a', 'region1-b', 'region1-q']
            }
        } as any);
        const pod = makePodNode('pod-1', {app: 'web'});

        const {container} = renderNetworkTree([svc, pod]);

        expect(container.querySelector('.fa-cloud')).toBeInTheDocument();

        const negNodes = Array.from(container.querySelectorAll('.application-resource-tree__node--neg'));
        expect(negNodes).toHaveLength(2);
        expect(negNodes.map(el => el.querySelector('.application-resource-tree__node-title')?.textContent)).toEqual(['neg-banana', 'neg-apple']);
        expect(negNodes.map(el => el.querySelector('.application-resource-tree__node-status-icon')?.textContent)).toEqual([':80', ':443']);

        const zoneNodes = Array.from(container.querySelectorAll('.application-resource-tree__node--zone'));
        expect(zoneNodes).toHaveLength(3);
        expect(zoneNodes.map(el => el.querySelector('.application-resource-tree__node-title')?.textContent)).toEqual(['region1-a', 'region1-b', 'region1-q']);

        // Cloud->2 NEGs (2) + 2 NEGs*3 Zones (6) + 3 Zones->Service (3) + Service->Pod (1) = 12 edges
        const edges = container.querySelectorAll('.application-resource-tree__edge');
        expect(edges).toHaveLength(12);

        // Arrow polygons must always receive a single CSS color string, never a comma-joined list
        const arrowSvgs = Array.from(container.querySelectorAll('.application-resource-tree__edge svg'));
        expect(arrowSvgs.length).toBeGreaterThan(0);
        arrowSvgs.forEach(svg => {
            expect(svg.getAttribute('fill')).not.toContain(',');
        });
    });

    it('prefers loadBalancer ingress over negStatus when ingress is already present', () => {
        const svc = makeServiceNode('lb-svc', {
            ingress: [{hostname: '', ip: '34.120.1.2'}],
            negStatus: {
                networkEndpointGroups: {'80': 'neg-ignored'},
                zones: ['region1-a']
            }
        } as any);

        const {container} = renderNetworkTree([svc]);

        expect(container.querySelector('.fa-cloud')).toBeInTheDocument();
        expect(container.querySelectorAll('.application-resource-tree__node--neg')).toHaveLength(0);
        expect(container.querySelectorAll('.application-resource-tree__node--zone')).toHaveLength(0);
        expect(container.querySelector('.application-resource-tree__node--load-balancer')?.textContent).toContain('34.120.1.2');
    });

    it('keeps service as internal when negStatus has no NEGs and no zones', () => {
        const svc = makeServiceNode('internal-svc', {
            ingress: [],
            negStatus: {networkEndpointGroups: {}, zones: []}
        } as any);

        const {container} = renderNetworkTree([svc]);

        expect(container.querySelector('.application-resource-tree__node--service')).toBeInTheDocument();
        expect(container.querySelector('.fa-cloud')).not.toBeInTheDocument();
        expect(container.querySelectorAll('.application-resource-tree__node--neg')).toHaveLength(0);
        expect(container.querySelectorAll('.application-resource-tree__node--zone')).toHaveLength(0);
    });

    it('merges ports sharing a NEG name, connects directly when zones are absent, and isolates zones per service', () => {
        const svcNoZones = makeServiceNode('svc-no-zones', {
            ingress: [],
            negStatus: {
                networkEndpointGroups: {'443': 'shared-neg', '80': 'shared-neg'},
                zones: []
            }
        } as any);
        const svcA = makeServiceNode('svc-a', {
            ingress: [],
            negStatus: {
                networkEndpointGroups: {'80': 'neg-a'},
                zones: ['us-central1-a']
            }
        } as any);
        const svcB = makeServiceNode('svc-b', {
            ingress: [],
            negStatus: {
                networkEndpointGroups: {'80': 'neg-b'},
                zones: ['us-central1-a']
            }
        } as any);

        const {container} = renderNetworkTree([svcNoZones, svcA, svcB]);

        const negNodes = Array.from(container.querySelectorAll('.application-resource-tree__node--neg'));
        expect(negNodes).toHaveLength(3);
        const sharedNegNode = negNodes.find(el => el.querySelector('.application-resource-tree__node-title')?.textContent === 'shared-neg');
        expect(sharedNegNode?.querySelector('.application-resource-tree__node-status-icon')?.textContent).toBe(':80, :443');

        // svc-a and svc-b each get their own isolated us-central1-a zone node (2 total, not 1 shared node)
        const zoneNodes = Array.from(container.querySelectorAll('.application-resource-tree__node--zone'));
        expect(zoneNodes).toHaveLength(2);
    });
});
