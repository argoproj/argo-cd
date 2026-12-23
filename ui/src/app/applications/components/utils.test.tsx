import * as React from 'react';
import {renderToStaticMarkup} from 'react-dom/server.node';
import {
    Application,
    Automated,
    Cluster,
    HealthStatus,
    HealthStatuses,
    OperationPhases,
    ResourceRef,
    ResourceResult,
    ResultCodes,
    State,
    SyncStatuses
} from '../../shared/models';
import {formatTimestamp} from '../../shared/components/timestamp';
import * as jsYaml from 'js-yaml';
import {
    appRBACName,
    ComparisonStatusIcon,
    getAppDrySource,
    getAppHydrateToSource,
    getAppHydratorSyncSource,
    getAppOfAppsParentRef,
    getApplicationParentRef,
    getSiblingApplications,
    getApplicationDetailsContainerClass,
    hydrationStatusMessage,
    getAppOperationState,
    getAppSpecDefaultSource,
    getClusterOptions,
    getHydratorSyncSourceRepoURL,
    getOperationType,
    getPodStateReason,
    HealthStatusIcon,
    isFavorite,
    formatCreationTimestamp,
    nameConfirmationError,
    OperationState,
    ResourceActionConfirmation,
    ResourceResultIcon,
    toggleFavorite,
    updatedAutomatedSyncPolicy
} from './utils';

const zero = new Date(0).toISOString();

function renderMarkup(element: React.ReactElement) {
  return renderToStaticMarkup(element);
}

test('getAppOperationState.DeletionTimestamp', () => {
    const state = getAppOperationState({metadata: {deletionTimestamp: zero}} as Application);

    expect(state).toStrictEqual({phase: OperationPhases.Running, startedAt: zero});
});

test('getAppOperationState.Operation', () => {
    const state = getAppOperationState({metadata: {}, operation: {}} as Application);

    expect(state.phase).toBe(OperationPhases.Running);
    expect(state.startedAt).toBeDefined();
    expect(state.operation).toStrictEqual({sync: {}});
});

test('getAppOperationState.Status', () => {
    const state = getAppOperationState({
        metadata: {},
        status: {operationState: {phase: OperationPhases.Error, startedAt: zero}},
    } as Application);

    expect(state.phase).toBe(OperationPhases.Error);
});

test('getOperationType.Delete', () => {
    const state = getOperationType({metadata: {deletionTimestamp: zero.toString()}} as Application);

    expect(state).toBe('Delete');
});

test('getOperationType.Sync.Operation', () => {
    const state = getOperationType({metadata: {}, operation: {sync: {}}} as Application);

    expect(state).toBe('Sync');
});

test('getOperationType.DeleteAndRecentSync', () => {
    const state = getOperationType({metadata: {deletionTimestamp: '123'}, status: {operationState: {operation: {sync: {}}}}} as Application);

    expect(state).toBe('Delete');
});

test('getOperationType.Sync.Status', () => {
    const state = getOperationType({metadata: {}, status: {operationState: {operation: {sync: {}}}}} as Application);

    expect(state).toBe('Sync');
});

test('getOperationType.Unknown', () => {
    const state = getOperationType({metadata: {}, status: {}} as Application);

    expect(state).toBe('Unknown');
});

test('OperationState.undefined', () => {
  const tree = renderMarkup(<OperationState app={{metadata: {}, status: {}} as Application} />);

    expect(tree).toMatchSnapshot();
});

test('OperationState.quiet', () => {
  const tree = renderMarkup(<OperationState app={{metadata: {}, status: {operationState: {}}} as Application} quiet={true} />);

    expect(tree).toMatchSnapshot();
});

test('OperationState.Unknown', () => {
  const tree = renderMarkup(<OperationState app={{metadata: {}, status: {operationState: {}}} as Application} />);

    expect(tree).toMatchSnapshot();
});

test('OperationState.Deleting', () => {
  const tree = renderMarkup(<OperationState app={{metadata: {deletionTimestamp: zero}, status: {operationState: {}}} as Application} />);

    expect(tree).toMatchSnapshot();
});

test('OperationState.Sync OK', () => {
  const tree = renderMarkup(<OperationState app={{metadata: {}, status: {operationState: {operation: {sync: {}}, phase: OperationPhases.Succeeded}}} as Application} />);

    expect(tree).toMatchSnapshot();
});

test('OperationState.Sync error', () => {
  const tree = renderMarkup(<OperationState app={{metadata: {}, status: {operationState: {operation: {sync: {}}, phase: OperationPhases.Error}}} as Application} />);

    expect(tree).toMatchSnapshot();
});

test('OperationState.Sync failed', () => {
  const tree = renderMarkup(<OperationState app={{metadata: {}, status: {operationState: {operation: {sync: {}}, phase: OperationPhases.Failed}}} as Application} />);

    expect(tree).toMatchSnapshot();
});

test('OperationState.Syncing', () => {
  const tree = renderMarkup(<OperationState app={{metadata: {}, status: {operationState: {operation: {sync: {}}, phase: OperationPhases.Running}}} as Application} />);

    expect(tree).toMatchSnapshot();
});

test('ComparisonStatusIcon.Synced', () => {
  const tree = renderMarkup(<ComparisonStatusIcon status={SyncStatuses.Synced} />);

    expect(tree).toMatchSnapshot();
});

test('ComparisonStatusIcon.OutOfSync', () => {
  const tree = renderMarkup(<ComparisonStatusIcon status={SyncStatuses.OutOfSync} />);

    expect(tree).toMatchSnapshot();
});

test('ComparisonStatusIcon.Unknown', () => {
  const tree = renderMarkup(<ComparisonStatusIcon status={SyncStatuses.Unknown} />);

    expect(tree).toMatchSnapshot();
});

test('HealthStatusIcon.Unknown', () => {
  const tree = renderMarkup(<HealthStatusIcon state={{status: HealthStatuses.Unknown} as HealthStatus} />);

    expect(tree).toMatchSnapshot();
});
test('HealthStatusIcon.Progressing', () => {
  const tree = renderMarkup(<HealthStatusIcon state={{status: HealthStatuses.Progressing} as HealthStatus} />);

    expect(tree).toMatchSnapshot();
});

test('HealthStatusIcon.Suspended', () => {
  const tree = renderMarkup(<HealthStatusIcon state={{status: HealthStatuses.Suspended} as HealthStatus} />);

    expect(tree).toMatchSnapshot();
});

test('HealthStatusIcon.Healthy', () => {
  const tree = renderMarkup(<HealthStatusIcon state={{status: HealthStatuses.Healthy} as HealthStatus} />);

    expect(tree).toMatchSnapshot();
});

test('HealthStatusIcon.Degraded', () => {
  const tree = renderMarkup(<HealthStatusIcon state={{status: HealthStatuses.Degraded} as HealthStatus} />);

    expect(tree).toMatchSnapshot();
});
test('HealthStatusIcon.Missing', () => {
  const tree = renderMarkup(<HealthStatusIcon state={{status: HealthStatuses.Missing} as HealthStatus} />);

    expect(tree).toMatchSnapshot();
});

test('ResourceResultIcon.Synced', () => {
  const tree = renderMarkup(<ResourceResultIcon resource={{status: ResultCodes.Synced, message: 'my-message'} as ResourceResult} />);

    expect(tree).toMatchSnapshot();
});

test('ResourceResultIcon.Pruned', () => {
  const tree = renderMarkup(<ResourceResultIcon resource={{status: ResultCodes.Pruned} as ResourceResult} />);

    expect(tree).toMatchSnapshot();
});

test('ResourceResultIcon.SyncFailed', () => {
  const tree = renderMarkup(<ResourceResultIcon resource={{status: ResultCodes.SyncFailed} as ResourceResult} />);

    expect(tree).toMatchSnapshot();
});

test('ResourceResultIcon.Hook.Running', () => {
  const tree = renderMarkup(
    <ResourceResultIcon
      resource={
        {
          hookType: 'Sync',
          hookPhase: OperationPhases.Running,
          message: 'my-message',
        } as ResourceResult
      }
    />,
  );

    expect(tree).toMatchSnapshot();
});

test('ResourceResultIcon.Hook.Failed', () => {
  const tree = renderMarkup(<ResourceResultIcon resource={{hookType: 'Sync', hookPhase: OperationPhases.Failed} as ResourceResult} />);

    expect(tree).toMatchSnapshot();
});

test('ResourceResultIcon.Hook.Error', () => {
  const tree = renderMarkup(<ResourceResultIcon resource={{hookType: 'Sync', hookPhase: OperationPhases.Error} as ResourceResult} />);

    expect(tree).toMatchSnapshot();
});

test('ResourceResultIcon.Hook.Succeeded', () => {
  const tree = renderMarkup(<ResourceResultIcon resource={{hookType: 'Sync', hookPhase: OperationPhases.Succeeded} as ResourceResult} />);

    expect(tree).toMatchSnapshot();
});

test('ResourceResultIcon.Hook.Terminating', () => {
  const tree = renderMarkup(<ResourceResultIcon resource={{hookType: 'Sync', hookPhase: OperationPhases.Terminating} as ResourceResult} />);

    expect(tree).toMatchSnapshot();
});

// These tests are equivalent to those in controller/cache/info_test.go. If you change a test here, update the corresponding test there.
describe('getPodStateReason', () => {
    it('TestGetPodInfo', () => {
      const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: helm-guestbook-pod
    namespace: default
    ownerReferences:
    - apiVersion: extensions/v1beta1
      kind: ReplicaSet
      name: helm-guestbook-rs
    resourceVersion: "123"
    labels:
      app: guestbook
  spec:
    nodeName: minikube
    containers:
    - image: bar
      resources:
        requests:
          memory: 128Mi
      `

        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);

        expect(reason).toBe('Unknown');
    });

    it('TestGetPodWithInitialContainerInfo', () => {
        const podYaml = `
  apiVersion: "v1"
  kind: "Pod"
  metadata: 
    labels: 
      app: "app-with-initial-container"
    name: "app-with-initial-container-5f46976fdb-vd6rv"
    namespace: "default"
    ownerReferences: 
    - apiVersion: "apps/v1"
      kind: "ReplicaSet"
      name: "app-with-initial-container-5f46976fdb"
  spec: 
    containers: 
    - image: "alpine:latest"
      imagePullPolicy: "Always"
      name: "app-with-initial-container"
    initContainers: 
    - image: "alpine:latest"
      imagePullPolicy: "Always"
      name: "app-with-initial-container-logshipper"
    nodeName: "minikube"
  status: 
    containerStatuses: 
    - image: "alpine:latest"
      name: "app-with-initial-container"
      ready: true
      restartCount: 0
      started: true
      state: 
        running: 
          startedAt: "2024-10-08T08:44:25Z"
    initContainerStatuses: 
    - image: "alpine:latest"
      name: "app-with-initial-container-logshipper"
      ready: true
      restartCount: 0
      started: false
      state: 
        terminated: 
          exitCode: 0
          reason: "Completed"
    phase: "Running"
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);
            expect(reason).toBe('Running');
    });

    it('TestGetPodWithInitialContainerInfoWithResources', () => {
      const podYaml = `
        apiVersion: "v1"
        kind: "Pod"
        metadata:
            labels:
                app: "app-with-initial-container"
            name: "app-with-initial-container-5f46976fdb-vd6rv"
            namespace: "default"
            ownerReferences:
            - apiVersion: "apps/v1"
              kind: "ReplicaSet"
              name: "app-with-initial-container-5f46976fdb"
        spec:
            containers:
            - image: "alpine:latest"
              imagePullPolicy: "Always"
              name: "app-with-initial-container"
              resources:
                requests:
                  cpu: "100m"
                  memory: "128Mi"
                limits:
                  cpu: "500m"
                  memory: "512Mi"
            initContainers:
            - image: "alpine:latest"
              imagePullPolicy: "Always"
              name: "app-with-initial-container-logshipper"
              resources:
                requests:
                  cpu: "50m"
                  memory: "64Mi"
                limits:
                  cpu: "250m"
                  memory: "256Mi"
            nodeName: "minikube"
        status:
            containerStatuses:
            - image: "alpine:latest"
              name: "app-with-initial-container"
              ready: true
              restartCount: 0
              started: true
              state:
                running:
                  startedAt: "2024-10-08T08:44:25Z"
            initContainerStatuses:
            - image: "alpine:latest"
              name: "app-with-initial-container-logshipper"
              ready: true
              restartCount: 0
              started: false
              state:
                terminated:
                  exitCode: 0
                  reason: "Completed"
            phase: "Running"
`;

        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);
            expect(reason).toBe('Running');
    });

    it('TestGetPodInfoWithSidecar', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    labels:
      app: app-with-sidecar
    name: app-with-sidecar-6664cc788c-lqlrp
    namespace: default
    ownerReferences:
      - apiVersion: apps/v1
        kind: ReplicaSet
        name: app-with-sidecar-6664cc788c
  spec:
    containers:
    - image: 'docker.m.daocloud.io/library/alpine:latest'
      imagePullPolicy: Always
      name: app-with-sidecar
    initContainers:
    - image: 'docker.m.daocloud.io/library/alpine:latest'
      imagePullPolicy: Always
      name: logshipper
      restartPolicy: Always
    nodeName: minikube
  status:
    containerStatuses:
    - image: 'docker.m.daocloud.io/library/alpine:latest'
      name: app-with-sidecar
      ready: true
      restartCount: 0
      started: true
      state:
        running:
          startedAt: '2024-10-08T08:39:43Z'
    initContainerStatuses:
    - image: 'docker.m.daocloud.io/library/alpine:latest'
      name: logshipper
      ready: true
      restartCount: 0
      started: true
      state:
        running:
          startedAt: '2024-10-08T08:39:40Z'
    phase: Running
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);
            expect(reason).toBe('Running');
    });

    it('TestGetPodInfoWithInitialContainer', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    generateName: myapp-long-exist-56b7d8794d-
    labels:
      app: myapp-long-exist
    name: myapp-long-exist-56b7d8794d-pbgrd
    namespace: linghao
    ownerReferences:
      - apiVersion: apps/v1
        kind: ReplicaSet
        name: myapp-long-exist-56b7d8794d
  spec:
    containers:
      - image: alpine:latest
        imagePullPolicy: Always
        name: myapp-long-exist
    initContainers:
      - image: alpine:latest
        imagePullPolicy: Always
        name: myapp-long-exist-logshipper
    nodeName: minikube
  status:
    containerStatuses:
      - image: alpine:latest
        name: myapp-long-exist
        ready: false
        restartCount: 0
        started: false
        state:
          waiting:
            reason: PodInitializing
    initContainerStatuses:
      - image: alpine:latest
        name: myapp-long-exist-logshipper
        ready: false
        restartCount: 0
        started: true
        state:
          running:
            startedAt: '2024-10-09T08:03:45Z'
    phase: Pending
    startTime: '2024-10-09T08:02:39Z'
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);
            expect(reason).toBe('Init:0/1');
    });

    it('TestGetPodInfoWithRestartableInitContainer', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test1
  spec:
    initContainers:
      - name: restartable-init-1
        restartPolicy: Always
      - name: restartable-init-2
        restartPolicy: Always
    containers:
      - name: container
    nodeName: minikube
  status:
    phase: Pending
    initContainerStatuses:
      - name: restartable-init-1
        ready: false
        restartCount: 3
        state:
          running: {}
        started: false
        lastTerminationState:
          terminated:
            finishedAt: "2023-10-01T00:00:00Z" # Replace with actual time
      - name: restartable-init-2
        ready: false
        state:
          waiting: {}
        started: false
    containerStatuses:
      - ready: false
        restartCount: 0
        state:
          waiting: {}
    conditions:
      - type: PodInitialized
        status: "False"
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);
            expect(reason).toBe('Init:0/2');
    });

    it('TestGetPodInfoWithPartiallyStartedInitContainers', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test1
  spec:
    initContainers:
      - name: restartable-init-1
        restartPolicy: Always
      - name: restartable-init-2
        restartPolicy: Always
    containers:
      - name: container
    nodeName: minikube
  status:
    phase: Pending
    initContainerStatuses:
      - name: restartable-init-1
        ready: false
        restartCount: 3
        state:
          running: {}
        started: true
        lastTerminationState:
          terminated:
            finishedAt: "2023-10-01T00:00:00Z" # Replace with actual time
      - name: restartable-init-2
        ready: false
        state:
          running: {}
        started: false
    containerStatuses:
      - ready: false
        restartCount: 0
        state:
          waiting: {}
    conditions:
      - type: PodInitialized
        status: "False"
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);
        expect(reason).toBe('Init:1/2');
    });

    it('TestGetPodInfoWithStartedInitContainers', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test2
  spec:
    initContainers:
      - name: restartable-init-1
        restartPolicy: Always
      - name: restartable-init-2
        restartPolicy: Always
    containers:
      - name: container
    nodeName: minikube
  status:
    phase: Running
    initContainerStatuses:
      - name: restartable-init-1
        ready: false
        restartCount: 3
        state:
          running: {}
        started: true
        lastTerminationState:
          terminated:
            finishedAt: "2023-10-01T00:00:00Z" # Replace with actual time
      - name: restartable-init-2
        ready: false
        state:
          running: {}
        started: true
    containerStatuses:
      - ready: true
        restartCount: 4
        state:
          running: {}
        lastTerminationState:
          terminated:
            finishedAt: "2023-10-01T00:00:00Z" # Replace with actual time
    conditions:
      - type: PodInitialized
        status: "True"
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);
            expect(reason).toBe('Running');
    });

    it('TestGetPodInfoWithNormalInitContainer', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test7
  spec:
    initContainers:
      - name: init-container
    containers:
      - name: main-container
    nodeName: minikube
  status:
    phase: podPhase
    initContainerStatuses:
      - ready: false
        restartCount: 3
        state:
          running: {}
        lastTerminationState:
          terminated:
            finishedAt: "2023-10-01T00:00:00Z" # Replace with the actual time
    containerStatuses:
      - ready: false
        restartCount: 0
        state:
          waiting: {}
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);
            expect(reason).toBe('Init:0/1');
    });

    it('TestGetPodInfoWithFailedInitContainer', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test8
  spec:
    initContainers:
      - name: init-container
    containers:
      - name: main-container
    nodeName: minikube
  status:
    phase: Pending
    initContainerStatuses:
      - name: init-container
        ready: false
        restartCount: 0
        state:
          terminated:
            reason: OOMKilled
            exitCode: 137
            message: out of memory
    containerStatuses:
      - ready: false
        restartCount: 0
        state:
          waiting:
            reason: PodInitializing
`;
        const pod = jsYaml.load(podYaml);

        const {reason, message} = getPodStateReason(pod as State);
        expect(reason).toBe('Init:OOMKilled');
        expect(message).toBe('out of memory');
    });

    it('TestGetPodInfoWithFailedInitContainerWithoutReason', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test8
  spec:
    initContainers:
      - name: init-container
    containers:
      - name: main-container
    nodeName: minikube
  status:
    phase: Pending
    initContainerStatuses:
      - name: init-container
        ready: false
        restartCount: 0
        state:
          terminated:
            exitCode: 2
            message: boom
    containerStatuses:
      - ready: false
        restartCount: 0
        state:
          waiting:
            reason: PodInitializing
`;
        const pod = jsYaml.load(podYaml);

        const {reason, message} = getPodStateReason(pod as State);
        expect(reason).toBe('Init:ExitCode:2');
        expect(message).toBe('boom');
    });

    it('TestPodConditionSucceeded', () => {
        const podYaml = `
apiVersion: v1
kind: Pod
metadata:
  name: test8
spec:
  nodeName: minikube
  containers:
    - name: container
status:
  phase: Succeeded
  containerStatuses:
    - ready: false
      restartCount: 0
      state:
        terminated:
          reason: Completed
          exitCode: 0
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);

            expect(reason).toBe('Completed');
    });

    it('TestPodConditionSucceededWithResources', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test8
  spec:
    nodeName: minikube
    containers:
      - name: container
        resources:
          requests:
            cpu: "50m"
            memory: "64Mi"
          limits:
            cpu: "250m"
            memory: "256Mi"
  status:
    phase: Succeeded
    containerStatuses:
      - ready: false
        restartCount: 0
        state:
          terminated:
            reason: Completed
            exitCode: 0
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);

            expect(reason).toBe('Completed');
    });

    it('TestPodConditionFailed', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test9
  spec:
    nodeName: minikube
    containers:
      - name: container
  status:
    phase: Failed
    containerStatuses:
      - ready: false
        restartCount: 0
        state:
          terminated:
            reason: Error
            exitCode: 1
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);

            expect(reason).toBe('Error');
    });

    it('TestPodConditionFailedWithResources', () => {
      const podYaml = `
apiVersion: v1
kind: Pod
metadata:
  name: test9
spec:
  nodeName: minikube
  containers:
    - name: container
      resources:
        requests:
          cpu: "50m"
          memory: "64Mi"
        limits:
          cpu: "250m"
          memory: "256Mi"
status:
  phase: Failed
  containerStatuses:
    - ready: false
      restartCount: 0
      state:
        terminated:
          reason: Error
          exitCode: 1
`;
      const pod = jsYaml.load(podYaml);

      const {reason} = getPodStateReason(pod as State);

          expect(reason).toBe('Error');
  });

    it('TestPodConditionSucceededWithDeletion', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test10
    deletionTimestamp: "2023-10-01T00:00:00Z"
  spec:
    nodeName: minikube
    containers:
      - name: container
  status:
    phase: Succeeded
    containerStatuses:
      - ready: false
        restartCount: 0
        state:
          terminated:
            reason: Completed
            exitCode: 0
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);

            expect(reason).toBe('Completed');
    });

    it('TestPodConditionRunningWithDeletion', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test11
    deletionTimestamp: "2023-10-01T00:00:00Z"
  spec:
    nodeName: minikube
    containers:
      - name: container
  status:
    phase: Running
    containerStatuses:
      - ready: false
        restartCount: 0
        state:
          running: {}
`;
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);

            expect(reason).toBe('Terminating');
    });

    it('TestPodConditionPendingWithDeletion', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test12
    deletionTimestamp: "2023-10-01T00:00:00Z"
  spec:
    nodeName: minikube
    containers:
      - name: container
  status:
    phase: Pending
        `
        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);

            expect(reason).toBe('Terminating');
    });

    it('TestPodScheduledWithSchedulingGated', () => {
        const podYaml = `
  apiVersion: v1
  kind: Pod
  metadata:
    name: test13
  spec:
    nodeName: minikube
    containers:
      - name: container1
      - name: container2
  status:
    phase: podPhase
    conditions:
      - type: PodScheduled
        status: "False"
        reason: SchedulingGated
          `

        const pod = jsYaml.load(podYaml);

        const {reason} = getPodStateReason(pod as State);

        expect(reason).toBe('SchedulingGated');
    });
});

describe('appRBACName', () => {
    it('returns project/namespace/name when namespace is defined', () => {
        const app = {
            metadata: {
                name: 'my-app',
                namespace: 'my-namespace'
            },
            spec: {
                project: 'my-project'
            }
        } as Application;

        const result = appRBACName(app);

        expect(result).toBe('my-project/my-namespace/my-app');
    });

    it('returns project/name when namespace is undefined', () => {
        const app = {
            metadata: {
                name: 'my-app'
            },
            spec: {
                project: 'my-project'
            }
        } as Application;

        const result = appRBACName(app);

        expect(result).toBe('my-project/my-app');
    });

    it('handles empty namespace string as undefined', () => {
        const app = {
            metadata: {
                name: 'test-app',
                namespace: ''
            },
            spec: {
                project: 'test-project'
            }
        } as Application;

        // Note: The function uses a falsy check on namespace, so empty string is treated the same as undefined
        const result = appRBACName(app);

        expect(result).toBe('test-project/test-app');
    });
});

describe('getAppDrySource', () => {
    it('returns null for undefined app', () => {
        expect(getAppDrySource(undefined)).toBeNull();
    });

    it('returns full source for non-hydrator app', () => {
        const app = {
            spec: {
                source: {
                    repoURL: 'https://github.com/example/repo.git',
                    path: 'helm-chart',
                    targetRevision: 'HEAD',
                    helm: {
                        parameters: [{name: 'replicaCount', value: '2'}],
                    },
                },
            },
        } as Application;

        const result = getAppDrySource(app);

        expect(result).toEqual(app.spec.source);
        expect(result.helm).toBeDefined();
        expect(result.helm.parameters).toHaveLength(1);
    });

    it('returns stripped drySource for hydrator app', () => {
        const app = {
            spec: {
                source: {
                    repoURL: 'https://github.com/example/repo.git',
                    path: 'helm-chart',
                    targetRevision: 'HEAD',
                    helm: {
                        parameters: [{name: 'replicaCount', value: '2'}],
                    },
                },
                sourceHydrator: {
                    drySource: {
                        repoURL: 'https://github.com/example/dry-repo.git',
                        path: 'dry-path',
                        targetRevision: 'main',
                    },
                },
            },
        } as Application;

        const result = getAppDrySource(app);

        expect(result).toEqual({
            repoURL: 'https://github.com/example/dry-repo.git',
            path: 'dry-path',
            targetRevision: 'main',
        });
        expect(result).not.toHaveProperty('helm');
    });
});

describe('getHydratorSyncSourceRepoURL', () => {
    it('uses syncSource repoURL when set', () => {
        expect(
            getHydratorSyncSourceRepoURL({
                drySource: {repoURL: 'https://github.com/example/dry.git', targetRevision: 'main'},
                syncSource: {repoURL: 'https://github.com/example/hydrated.git', targetBranch: 'env/test', path: 'out'}
            })
        ).toBe('https://github.com/example/hydrated.git');
    });

    it('falls back to drySource repoURL when syncSource repoURL is unset', () => {
        expect(
            getHydratorSyncSourceRepoURL({
                drySource: {repoURL: 'https://github.com/example/dry.git', targetRevision: 'main'},
                syncSource: {targetBranch: 'env/test', path: 'out'}
            })
        ).toBe('https://github.com/example/dry.git');
    });

    it('returns empty string when sourceHydrator is undefined', () => {
        expect(getHydratorSyncSourceRepoURL(undefined)).toBe('');
    });
});

describe('getAppHydratorSyncSource', () => {
    it('returns the sync source with resolved repo URL', () => {
        expect(
            getAppHydratorSyncSource({
                drySource: {repoURL: 'https://github.com/example/dry.git', targetRevision: 'main', path: 'in'},
                syncSource: {repoURL: 'https://github.com/example/hydrated.git', targetBranch: 'env/test', path: 'out'}
            })
        ).toEqual({
            repoURL: 'https://github.com/example/hydrated.git',
            targetRevision: 'env/test',
            path: 'out'
        });
    });
});

describe('getAppHydrateToSource', () => {
    it('uses hydrateTo.targetBranch when set', () => {
        expect(
            getAppHydrateToSource({
                drySource: {repoURL: 'https://github.com/example/dry.git', targetRevision: 'main', path: 'in'},
                syncSource: {repoURL: 'https://github.com/example/hydrated.git', targetBranch: 'env/test', path: 'out'},
                hydrateTo: {targetBranch: 'env/test-hydrate'}
            })
        ).toEqual({
            repoURL: 'https://github.com/example/hydrated.git',
            targetRevision: 'env/test-hydrate',
            path: 'out'
        });
    });

    it('falls back to the sync source branch when hydrateTo is unset', () => {
        expect(
            getAppHydrateToSource({
                drySource: {repoURL: 'https://github.com/example/dry.git', targetRevision: 'main', path: 'in'},
                syncSource: {targetBranch: 'env/test', path: 'out'}
            })
        ).toEqual({
            repoURL: 'https://github.com/example/dry.git',
            targetRevision: 'env/test',
            path: 'out'
        });
    });
});

describe('hydrationStatusMessage', () => {
    it('shows hydrateTo as the destination while hydrating', () => {
        const html = renderMarkup(
            hydrationStatusMessage({
                status: {
                    sourceHydrator: {
                        currentOperation: {
                            phase: 'Hydrating',
                            sourceHydrator: {
                                drySource: {repoURL: 'https://github.com/example/dry.git', targetRevision: 'main'},
                                syncSource: {targetBranch: 'env/test', path: 'out'},
                                hydrateTo: {targetBranch: 'env/test-hydrate'}
                            }
                        }
                    }
                }
            } as Application)
        );
        expect(html).toContain('env/test-hydrate');
        expect(html).not.toContain('env/test)');
        expect(html).not.toMatch(/>env\/test</);
    });
});

describe('nameConfirmationError', () => {
    const emptyMsg = 'Enter the resource name to confirm the deletion';
    const mismatchMsg = 'Resource name does not match';

    it('returns false when entered value matches expected', () => {
        expect(nameConfirmationError('my-app', 'my-app', emptyMsg, mismatchMsg)).toBe(false);
    });

    it('returns empty message when field is empty', () => {
        expect(nameConfirmationError('', 'my-app', emptyMsg, mismatchMsg)).toBe(emptyMsg);
    });

    it('returns mismatch message when field has a wrong value', () => {
        expect(nameConfirmationError('wrong-name', 'my-app', emptyMsg, mismatchMsg)).toBe(mismatchMsg);
    });

    it('returns mismatch message when field has a partial value', () => {
        expect(nameConfirmationError('my-ap', 'my-app', emptyMsg, mismatchMsg)).toBe(mismatchMsg);
    });

    it('returns false when both entered and expected are empty strings', () => {
        expect(nameConfirmationError('', '', emptyMsg, mismatchMsg)).toBe(false);
    });

    it('uses the provided message strings (application delete variant)', () => {
        const appEmpty = 'Enter the application name to confirm the deletion';
        const appMismatch = 'Application name does not match';
        expect(nameConfirmationError('', 'guestbook', appEmpty, appMismatch)).toBe(appEmpty);
        expect(nameConfirmationError('guestbook-typo', 'guestbook', appEmpty, appMismatch)).toBe(appMismatch);
        expect(nameConfirmationError('guestbook', 'guestbook', appEmpty, appMismatch)).toBe(false);
    });
});

describe('ResourceActionConfirmation', () => {
    it('shows the namespace of a namespaced resource', () => {
        const resource = {kind: 'Deployment', name: 'guestbook-ui', namespace: 'default'} as ResourceRef;
        const markup = renderMarkup(<ResourceActionConfirmation actionLabel='restart' resource={resource} />);

        expect(markup).toBe('<div>Are you sure you want to perform the <strong>restart</strong> action on <strong>Deployment</strong> <kbd>guestbook-ui</kbd> in namespace default?</div>');
    });

    it('marks a resource without a namespace as cluster-scoped', () => {
        const resource = {kind: 'ClusterRole', name: 'viewer', namespace: ''} as ResourceRef;
        const markup = renderMarkup(<ResourceActionConfirmation actionLabel='restart' resource={resource} />);

        expect(markup).toBe('<div>Are you sure you want to perform the <strong>restart</strong> action on <strong>ClusterRole</strong> <kbd>viewer</kbd> (cluster-scoped)?</div>');
    });
});

describe('getAppSpecDefaultSource', () => {
    it('returns sync source for hydrator apps', () => {
        expect(
            getAppSpecDefaultSource({
                sourceHydrator: {
                    drySource: {repoURL: 'https://github.com/example/dry.git', targetRevision: 'main', path: 'in'},
                    syncSource: {repoURL: 'https://github.com/example/hydrated.git', targetBranch: 'env/test', path: 'out'}
                }
            })
        ).toEqual({
            repoURL: 'https://github.com/example/hydrated.git',
            targetRevision: 'env/test',
            path: 'out'
        });
    });
});

describe('getApplicationDetailsContainerClass', () => {
    it('keeps the static application-details class and adds a prefixed per-application class', () => {
        expect(getApplicationDetailsContainerClass('guestbook')).toBe('application-details user-app-guestbook');
    });

    it('prefixes the per-application class so an app named after a component class does not collide (#24220)', () => {
        const classes = getApplicationDetailsContainerClass('login').split(' ');
        // the per-application hook is present, but namespaced...
        expect(classes).toContain('user-app-login');
        // ...and must NOT emit a bare `login` class that would pull in the login page's `.login` styles.
        expect(classes).not.toContain('login');
    });
});

describe('getAppOfAppsParentRef', () => {
    const app = (metadata: any) => ({kind: 'Application', metadata: {name: 'child-app', namespace: 'argocd', ...metadata}}) as Application;

    it('resolves the parent from the tracking-id annotation by default', () => {
        const ref = getAppOfAppsParentRef(app({annotations: {'argocd.argoproj.io/tracking-id': 'parent-app:argoproj.io/Application:argocd/child-app'}}));
        expect(ref).toEqual({name: 'parent-app'});
    });

    it('resolves the parent from the annotation for annotation+label tracking', () => {
        const ref = getAppOfAppsParentRef(
            app({annotations: {'argocd.argoproj.io/tracking-id': 'parent-app:argoproj.io/Application:argocd/child-app'}}),
            undefined,
            'annotation+label'
        );
        expect(ref).toEqual({name: 'parent-app'});
    });

    it('uses the instance label only when the tracking method is label', () => {
        const ref = getAppOfAppsParentRef(app({labels: {'app.kubernetes.io/instance': 'parent-app'}}), undefined, 'label');
        expect(ref).toEqual({name: 'parent-app'});
    });

    it('parses the namespace and name from a namespaced instance label value', () => {
        const ref = getAppOfAppsParentRef(app({labels: {'app.kubernetes.io/instance': 'other-ns_parent-app'}}), undefined, 'label');
        expect(ref).toEqual({name: 'parent-app', namespace: 'other-ns'});
    });

    it('parses the namespace and name from a namespaced tracking-id annotation', () => {
        const ref = getAppOfAppsParentRef(app({annotations: {'argocd.argoproj.io/tracking-id': 'other-ns_parent-app:argoproj.io/Application:argocd/child-app'}}));
        expect(ref).toEqual({name: 'parent-app', namespace: 'other-ns'});
    });

    it('uses a custom instance label key when provided with label tracking', () => {
        const ref = getAppOfAppsParentRef(app({labels: {'argocd.argoproj.io/instance': 'parent-app'}}), 'argocd.argoproj.io/instance', 'label');
        expect(ref).toEqual({name: 'parent-app'});
    });

    it('ignores the instance label when the tracking method is not label', () => {
        const ref = getAppOfAppsParentRef(app({labels: {'app.kubernetes.io/instance': 'label-parent'}}), undefined, 'annotation');
        expect(ref).toBeNull();
    });

    it('ignores the annotation when the tracking method is label', () => {
        const ref = getAppOfAppsParentRef(
            app({annotations: {'argocd.argoproj.io/tracking-id': 'annotation-parent:argoproj.io/Application:argocd/child-app'}}),
            undefined,
            'label'
        );
        expect(ref).toBeNull();
    });

    it('returns null when there is no tracking metadata', () => {
        expect(getAppOfAppsParentRef(app({}))).toBeNull();
    });

    it('returns null when the tracking metadata refers to the application itself', () => {
        const ref = getAppOfAppsParentRef(app({annotations: {'argocd.argoproj.io/tracking-id': 'child-app:argoproj.io/Application:argocd/child-app'}}));
        expect(ref).toBeNull();
    });

    it.each([
        ['another name', 'parent-app:argoproj.io/Application:argocd/original'],
        ['another namespace', 'parent-app:argoproj.io/Application:other-ns/child-app'],
        ['another kind', 'parent-app:argoproj.io/ApplicationSet:argocd/child-app'],
        ['another group', 'parent-app:example.com/Application:argocd/child-app']
    ])('returns null when the tracking id was copied from a resource with %s', (_, trackingId) => {
        expect(getAppOfAppsParentRef(app({annotations: {'argocd.argoproj.io/tracking-id': trackingId}}))).toBeNull();
    });

    it('does not validate the identity for label tracking', () => {
        const ref = getAppOfAppsParentRef(app({labels: {'app.kubernetes.io/instance': 'parent-app'}}), undefined, 'label');
        expect(ref).toEqual({name: 'parent-app'});
    });

    it('accepts a tracking id without a namespace and a resource without a kind', () => {
        const noKind = {
            metadata: {name: 'child-app', namespace: 'argocd', annotations: {'argocd.argoproj.io/tracking-id': 'parent-app:argoproj.io/Application:/child-app'}}
        } as unknown as Application;
        expect(getAppOfAppsParentRef(noKind)).toEqual({name: 'parent-app'});
    });

    it('does not treat an ApplicationSet as a self-reference when it shares the parent Application name and namespace', () => {
        const appSet = {
            kind: 'ApplicationSet',
            metadata: {
                name: 'shared-name',
                namespace: 'argocd',
                annotations: {'argocd.argoproj.io/tracking-id': 'shared-name:argoproj.io/ApplicationSet:argocd/shared-name'}
            }
        } as any;
        expect(getAppOfAppsParentRef(appSet)).toEqual({name: 'shared-name'});
    });
});

describe('getApplicationParentRef', () => {
    it('prefers the ApplicationSet owner over app-of-apps tracking metadata', () => {
        const app = {
            metadata: {
                name: 'child-app',
                namespace: 'argocd',
                ownerReferences: [{kind: 'ApplicationSet', name: 'my-appset'}],
                annotations: {'argocd.argoproj.io/tracking-id': 'parent-app:argoproj.io/Application:argocd/child-app'}
            }
        } as unknown as Application;
        expect(getApplicationParentRef(app)).toEqual({name: 'my-appset', namespace: 'argocd', kind: 'ApplicationSet'});
    });

    it('falls back to the app-of-apps parent Application (no namespace) for a bare instance name', () => {
        const app = {
            metadata: {
                name: 'child-app',
                namespace: 'argocd',
                annotations: {'argocd.argoproj.io/tracking-id': 'parent-app:argoproj.io/Application:argocd/child-app'}
            }
        } as unknown as Application;
        // A bare instance name has no encoded namespace, so the parent resolves to the namespace-less form.
        expect(getApplicationParentRef(app)).toEqual({name: 'parent-app', kind: 'Application'});
    });

    it('targets the parent namespace encoded in the instance name when it differs from the child', () => {
        const app = {
            metadata: {
                name: 'child-app',
                namespace: 'child-ns',
                annotations: {'argocd.argoproj.io/tracking-id': 'parent-ns_parent-app:argoproj.io/Application:child-ns/child-app'}
            }
        } as unknown as Application;
        expect(getApplicationParentRef(app)).toEqual({name: 'parent-app', namespace: 'parent-ns', kind: 'Application'});
    });

    it('does not guess the child namespace for a bare instance name when the child is in another namespace', () => {
        const app = {
            metadata: {
                name: 'child-app',
                namespace: 'child-ns',
                annotations: {'argocd.argoproj.io/tracking-id': 'parent-app:argoproj.io/Application:child-ns/child-app'}
            }
        } as unknown as Application;
        expect(getApplicationParentRef(app)).toEqual({name: 'parent-app', kind: 'Application'});
    });

    it('returns null when the application has no parent', () => {
        const app = {metadata: {name: 'child-app', namespace: 'argocd'}} as unknown as Application;
        expect(getApplicationParentRef(app)).toBeNull();
    });

    it('resolves the app-of-apps parent Application for a managed ApplicationSet', () => {
        const appSet = {
            kind: 'ApplicationSet',
            metadata: {
                name: 'child-appset',
                namespace: 'argocd',
                annotations: {'argocd.argoproj.io/tracking-id': 'parent-app:argoproj.io/ApplicationSet:argocd/child-appset'}
            }
        } as any;
        expect(getApplicationParentRef(appSet)).toEqual({name: 'parent-app', kind: 'Application'});
    });
});

describe('getSiblingApplications', () => {
    const appSetChild = (name: string, appSet = 'my-appset', namespace = 'argocd') =>
        ({metadata: {name, namespace, ownerReferences: [{kind: 'ApplicationSet', name: appSet}]}}) as unknown as Application;
    const appOfAppsChild = (name: string, instance: string, namespace = 'argocd') =>
        ({metadata: {name, namespace, annotations: {'argocd.argoproj.io/tracking-id': `${instance}:argoproj.io/Application:${namespace}/${name}`}}}) as unknown as Application;

    it('returns apps owned by the same ApplicationSet', () => {
        const current = appSetChild('a');
        const apps = [current, appSetChild('b'), appSetChild('c', 'other-appset'), appSetChild('d', 'my-appset', 'other-ns')];
        const result = getSiblingApplications(current, apps);
        expect(result.parent).toEqual({name: 'my-appset', namespace: 'argocd', kind: 'ApplicationSet'});
        expect(result.siblings.map(a => a.metadata.name)).toEqual(['a', 'b']);
    });

    it('returns apps with the same app-of-apps parent', () => {
        const current = appOfAppsChild('a', 'parent');
        const apps = [current, appOfAppsChild('b', 'parent'), appOfAppsChild('c', 'other-parent')];
        const result = getSiblingApplications(current, apps);
        expect(result.parent).toEqual({name: 'parent', kind: 'Application'});
        expect(result.siblings.map(a => a.metadata.name)).toEqual(['a', 'b']);
    });

    it('distinguishes app-of-apps parents by encoded namespace', () => {
        const current = appOfAppsChild('a', 'ns1_parent');
        const apps = [current, appOfAppsChild('b', 'ns1_parent'), appOfAppsChild('c', 'ns2_parent'), appOfAppsChild('d', 'parent')];
        expect(getSiblingApplications(current, apps).siblings.map(a => a.metadata.name)).toEqual(['a', 'b']);
    });

    it('uses the instance label when the tracking method is label', () => {
        const withLabel = (name: string, instance: string) => ({metadata: {name, namespace: 'argocd', labels: {'app.kubernetes.io/instance': instance}}}) as unknown as Application;
        const current = withLabel('a', 'parent');
        const apps = [current, withLabel('b', 'parent'), withLabel('c', 'other')];
        expect(getSiblingApplications(current, apps, undefined, 'label').siblings.map(a => a.metadata.name)).toEqual(['a', 'b']);
    });

    it('gives ApplicationSet ownership precedence over app-of-apps tracking', () => {
        const current = {
            metadata: {...appSetChild('a').metadata, annotations: {'argocd.argoproj.io/tracking-id': 'parent:argoproj.io/Application:argocd/a'}}
        } as unknown as Application;
        const apps = [current, appSetChild('b'), appOfAppsChild('c', 'parent')];
        expect(getSiblingApplications(current, apps).siblings.map(a => a.metadata.name)).toEqual(['a', 'b']);
    });

    it('returns null when the app has no parent', () => {
        const current = {metadata: {name: 'a', namespace: 'argocd'}} as Application;
        expect(getSiblingApplications(current, [current, appSetChild('b')])).toBeNull();
    });
});

describe('favorites', () => {
    const app = {metadata: {name: 'guestbook', namespace: 'ns1'}} as Application;
    const sameNameOtherNamespace = {metadata: {name: 'guestbook', namespace: 'ns2'}} as Application;

    it('stores favorites namespace-qualified', () => {
        expect(toggleFavorite([], app)).toEqual(['ns1/guestbook']);
    });

    it('does not match the same name in another namespace', () => {
        const favorites = toggleFavorite([], app);
        expect(isFavorite(favorites, app)).toBe(true);
        expect(isFavorite(favorites, sameNameOtherNamespace)).toBe(false);
    });

    it('removes only the favorited application', () => {
        const favorites = toggleFavorite(toggleFavorite([], app), sameNameOtherNamespace);
        expect(favorites).toEqual(['ns1/guestbook', 'ns2/guestbook']);
        expect(toggleFavorite(favorites, app)).toEqual(['ns2/guestbook']);
    });

    it('keeps matching favorites stored before the list became namespace-qualified', () => {
        expect(isFavorite(['guestbook'], app)).toBe(true);
        expect(isFavorite(['guestbook'], sameNameOtherNamespace)).toBe(true);
    });

    it('qualifies a legacy favorite when it is toggled off and on again', () => {
        expect(toggleFavorite(['guestbook'], app)).toEqual([]);
        expect(toggleFavorite(toggleFavorite(['guestbook'], app), app)).toEqual(['ns1/guestbook']);
    });

    it('handles an undefined favorites list', () => {
        expect(isFavorite(undefined, app)).toBe(false);
        expect(toggleFavorite(undefined, app)).toEqual(['ns1/guestbook']);
    });
});

describe('formatCreationTimestamp', () => {
    it('renders the absolute timestamp and a relative fromNow string', () => {
        const html = renderMarkup(formatCreationTimestamp('2020-06-15T12:00:00Z') as React.ReactElement);
        expect(html).toMatch(/2020/);
        expect(html).toMatch(/ago/i);
        expect(html).not.toContain('<time');
    });

    it('formats the creation time in the browser locale', () => {
        const date = '2026-09-03T12:00:00Z';
        const html = renderMarkup(formatCreationTimestamp(date) as React.ReactElement);
        expect(html).toContain(formatTimestamp(date));
    });
});

describe('getClusterOptions', () => {
    const clusters = [
        {name: 'zeta-prod', server: 'https://zeta.example.com'},
        {name: 'alpha-dev', server: 'https://alpha.example.com'},
        {name: 'mike-staging', server: 'https://mike.example.com'}
    ] as Cluster[];

    it('sorts cluster names', () => {
        expect(getClusterOptions(clusters, 'name')).toEqual(['alpha-dev', 'mike-staging', 'zeta-prod']);
    });

    it('sorts cluster server URLs', () => {
        expect(getClusterOptions(clusters, 'server')).toEqual(['https://alpha.example.com', 'https://mike.example.com', 'https://zeta.example.com']);
    });

    it('does not reorder the input', () => {
        getClusterOptions(clusters, 'name');
        expect(clusters.map(cluster => cluster.name)).toEqual(['zeta-prod', 'alpha-dev', 'mike-staging']);
    });
});

describe('updatedAutomatedSyncPolicy', () => {
    it('keeps fields the editor does not own', () => {
        const current = {prune: true, selfHeal: false, enabled: true, rollbackAware: true} as Automated;
        expect(updatedAutomatedSyncPolicy(current, {enabled: false})).toEqual({prune: true, selfHeal: false, enabled: false, rollbackAware: true});
    });

    it('keeps rollbackAware when prune and selfHeal are rewritten', () => {
        const current = {prune: false, selfHeal: false, enabled: true, rollbackAware: true} as Automated;
        expect(updatedAutomatedSyncPolicy(current, {prune: true, selfHeal: true, enabled: true})).toEqual({
            prune: true,
            selfHeal: true,
            enabled: true,
            rollbackAware: true
        });
    });

    it('keeps rollbackAware when it is turned off explicitly', () => {
        const current = {prune: false, selfHeal: false, enabled: true, rollbackAware: false} as Automated;
        expect(updatedAutomatedSyncPolicy(current, {enabled: false})).toEqual({prune: false, selfHeal: false, enabled: false, rollbackAware: false});
    });

    it('defaults prune and selfHeal to false when there is no policy yet', () => {
        expect(updatedAutomatedSyncPolicy(undefined, {enabled: true})).toEqual({prune: false, selfHeal: false, enabled: true});
    });

    it('treats an absent enabled as on', () => {
        const current = {prune: true, selfHeal: true} as Automated;
        expect(updatedAutomatedSyncPolicy(current, {})).toEqual({prune: true, selfHeal: true, enabled: true});
    });
});
