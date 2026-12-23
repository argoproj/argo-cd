import {models} from 'argo-ui';
import type * as api from './models.gen';

// Types that the UI uses as the API sends them. The types below are not in the generated file, or the UI changes them.
export type {
    ApplicationCondition,
    ApplicationDestination,
    ApplicationDestinationServiceAccount,
    ApplicationSetCondition,
    ApplicationSetSpec,
    ApplicationSource,
    ApplicationSourceDirectory,
    ApplicationSourceHelm,
    ApplicationSourceJsonnet,
    ApplicationSourceKustomize,
    ApplicationSourcePlugin,
    ApplicationSpec,
    ApplicationStatus,
    ApplicationSummary,
    ApplicationTree,
    AppProjectStatus,
    SyncPolicyAutomated as Automated,
    ChartDetails,
    Cluster,
    ClusterCacheInfo,
    ClusterResourceRestrictionItem,
    ConnectionState,
    DrySource,
    EnvEntry,
    GroupKind,
    HealthStatus,
    HelmFileParameter,
    HelmParameter,
    HostResourceInfo,
    HydrateOperation,
    HydrateTo,
    Info,
    InfoItem,
    JsonnetVar,
    JWTToken as JwtToken,
    JWTTokens as JwtTokens,
    LoadBalancerIngress,
    SyncPolicyManualDefaults as ManualDefaults,
    HostInfo as Node,
    NodeSystemInfo,
    Operation,
    OperationInitiator,
    OperationState,
    OrphanedResourceKey as OrphanedResource,
    ApplicationSourcePluginParameter as Parameter,
    AppProject as Project,
    ProjectRole,
    SignatureKey as ProjectSignatureKey,
    SourceIntegrity as ProjectSourceIntegrity,
    AppProjectSpec as ProjectSpec,
    RepoCreds,
    Repository,
    ResourceIgnoreDifferences,
    ResourceNetworkingInfo,
    ResourceNode,
    ResourceRef,
    ResourceResult,
    Backoff as RetryBackoff,
    RetryStrategy,
    RevisionHistory,
    RevisionMetadata,
    SourceHydrator,
    SourceHydratorStatus,
    SourceIntegrityGit,
    SourceIntegrityGitPolicy,
    SourceIntegrityGitPolicyGPG,
    SourceIntegrityGitPolicyRepo,
    SuccessfulHydrateOperation,
    SyncOperation,
    SyncOperationResource,
    SyncOperationResult,
    SyncPolicy,
    SyncSource,
    SyncStatus,
    SyncStrategy,
    InlineSyncWindow as SyncWindow
} from './models.gen';

interface ItemsList<T> {
    /**
     * APIVersion defines the versioned schema of this representation of an object.
     * Servers should convert recognized schemas to the latest internal value, and may reject unrecognized values.
     */
    apiVersion?: string;
    items: T[];
    /**
     * Kind is a string value representing the REST resource this object represents.
     * Servers may infer this from the endpoint the client submits requests to.
     */
    kind?: string;
    metadata: models.ListMeta;
}

export interface AbstractApplicationList extends ItemsList<AbstractApplication> {}
export interface ApplicationList extends ItemsList<Application> {}
export interface ApplicationSetList extends ItemsList<ApplicationSet> {}

export interface RollbackOperation {
    id: number;
    prune: boolean;
    dryRun: boolean;
}

export type OperationPhase = api.OperationState['phase'] | 'Progressing' | 'Pending' | 'Waiting';

export const OperationPhases = {
    Running: 'Running' as OperationPhase,
    Failed: 'Failed' as OperationPhase,
    Error: 'Error' as OperationPhase,
    Succeeded: 'Succeeded' as OperationPhase,
    Terminating: 'Terminating' as OperationPhase,
    Progressing: 'Progressing' as OperationPhase,
    Pending: 'Pending' as OperationPhase,
    Waiting: 'Waiting' as OperationPhase
};

export type OperationStateTitle = 'Deleting' | 'Syncing' | 'Sync error' | 'Sync failed' | 'Sync OK' | 'Terminated' | 'Unknown';

export const OperationStateTitles = {
    Deleting: 'Deleting',
    Syncing: 'Syncing',
    SyncError: 'Sync error',
    SyncFailed: 'Sync failed',
    SyncOK: 'Sync OK',
    Terminated: 'Terminated',
    Unknown: 'Unknown'
} satisfies Record<string, OperationStateTitle>;

export type HookType = api.ResourceResult['hookType'];

export interface OCIMetadata {
    createdAt: string;
    authors: string;
    docsUrl: string;
    sourceUrl: string;
    version: string;
    description: string;
}

export type ResultCode = api.ResourceResult['status'];

export const ResultCodes = {
    Synced: 'Synced',
    SyncFailed: 'SyncFailed',
    Pruned: 'Pruned',
    PruneSkipped: 'PruneSkipped'
};

export type SyncResourceResult = api.ResourceResult & {
    health?: api.HealthStatus;
    syncWave?: number;
};

export const AnnotationRefreshKey = 'argocd.argoproj.io/refresh';
export const AnnotationHookKey = 'argocd.argoproj.io/hook';
export const AnnotationSyncWaveKey = 'argocd.argoproj.io/sync-wave';
export const AnnotationDefaultView = 'pref.argocd.argoproj.io/default-view';
export const AnnotationDefaultPodSort = 'pref.argocd.argoproj.io/default-pod-sort';

/** Either an application or an application set. Use isApp to tell which. */
export type AbstractApplication = Application | ApplicationSet;

export type Application = api.Application & {
    kind?: 'Application';
    isAppOfAppsPattern?: boolean;
};

export type ApplicationSet = api.ApplicationSet & {kind?: 'ApplicationSet'};

export type WatchType = 'ADDED' | 'MODIFIED' | 'DELETED' | 'ERROR';

export interface ApplicationWatchEvent {
    type: WatchType;
    application: Application;
}

export interface ApplicationSetWatchEvent {
    type: WatchType;
    applicationSet: ApplicationSet;
}

export interface ComponentParameter {
    component: string;
    name: string;
    value: string;
}
export type SyncStatusCode = api.SyncStatus['status'];

export const SyncStatuses: {[key: string]: SyncStatusCode} = {
    Unknown: 'Unknown',
    Synced: 'Synced',
    OutOfSync: 'OutOfSync'
};

export const SyncPriority: Record<SyncStatusCode, number> = {
    Unknown: 0,
    OutOfSync: 1,
    Synced: 2
};

export type HealthStatusCode = api.HealthStatus['status'];

export const HealthStatuses: {[key: string]: HealthStatusCode} = {
    Progressing: 'Progressing',
    Suspended: 'Suspended',
    Healthy: 'Healthy',
    Degraded: 'Degraded',
    Missing: 'Missing',
    Unknown: 'Unknown'
};

export const HealthPriority: Record<HealthStatusCode, number> = {
    Missing: 0,
    Degraded: 1,
    Unknown: 2,
    Progressing: 3,
    Suspended: 4,
    Healthy: 5
};

export type State = models.TypeMeta & {metadata: models.ObjectMeta} & {status: any; spec: any};

export type ReadinessGate = {
    conditionType: string;
};

export type ResourceStatus = api.ResourceStatus & {
    createdAt?: models.Time;
    orphaned?: boolean;
};

export interface Resource extends ResourceStatus {
    appProject?: string;
    appName?: string;
    appNamespace?: string;
    clusterName?: string;
    clusterServer?: string;
}

export type AbstractApplicationTree = Pick<api.ApplicationTree, 'nodes'>;

export interface ApplicationSetTree extends AbstractApplicationTree {
    // FFU
    dummyToPlacateLinter: any;
}

export interface ResourceID {
    group: string;
    kind: string;
    namespace: string;
    name: string;
}

/** The API sends the states as JSON, which the applications service parses. */
export type ResourceDiff = Omit<api.ResourceDiff, 'targetState' | 'liveState' | 'predictedLiveState' | 'normalizedLiveState'> & {
    targetState?: State;
    liveState?: State;
    predictedLiveState?: State;
    normalizedLiveState?: State;
};

export type HydrateOperationPhase = api.HydrateOperation['phase'];

export const HydrateOperationPhases = {
    Hydrating: 'Hydrating' as OperationPhase,
    Failed: 'Failed' as OperationPhase,
    Hydrated: 'Hydrated' as OperationPhase
};
export interface LogEntry {
    content: string;
    timeStamp: models.Time;
    // first field is inferred on the fly and indicats first log line received from backend
    first?: boolean;
    last: boolean;
    timeStampStr: string;
    podName: string;
}

// describes plugin settings
export interface Plugin {
    name: string;
}

export interface AuthSettings {
    url: string;
    statusBadgeEnabled: boolean;
    statusBadgeRootUrl: string;
    googleAnalytics: {
        trackingID: string;
        anonymizeUsers: boolean;
    };
    dexConfig: {
        connectors: {
            id?: string;
            name: string;
            type: string;
        }[];
        dexAuthConnectorID?: string;
    };
    oidcConfig: {
        name: string;
    };
    help: {
        chatUrl: string;
        chatText: string;
        binaryUrls: Record<string, string>;
    };
    userLoginsDisabled: boolean;
    kustomizeVersions: string[];
    uiCssURL: string;
    uiBannerContent: string;
    uiBannerURL: string;
    uiBannerPermanent: boolean;
    uiBannerPosition: string;
    uiLoginButtonText: string;
    execEnabled: boolean;
    appsInAnyNamespaceEnabled: boolean;
    hydratorEnabled: boolean;
    syncWithReplaceAllowed: boolean;
    resourceViewEnabled: boolean;
    ssoAutoLogin: boolean;
    rollbackAwareAutoSyncEnabled: boolean;
    appLabelKey: string;
    trackingMethod: string;
    additionalUrls: string[];
    impersonationEnabled: boolean;
    controllerNamespace: string;
    installationID: string;
}

export interface UserInfo {
    loggedIn: boolean;
    username: string;
    iss: string;
    groups: string[];
}

export type ConnectionStatus = 'Unknown' | 'Successful' | 'Failed';

export const ConnectionStatuses = {
    Unknown: 'Unknown',
    Failed: 'Failed',
    Successful: 'Successful'
};

export interface RepoCert {
    serverName: string;
    certType: string;
    certSubType: string;
    certData: string;
    certInfo: string;
}

export interface RepoCertList extends ItemsList<RepoCert> {}

export interface RepositoryList extends ItemsList<api.Repository> {}

export interface RepoCredsList extends ItemsList<api.RepoCreds> {}

export interface ClusterList extends ItemsList<api.Cluster> {}

export interface HelmChart {
    name: string;
    versions: string[];
}

export type AppSourceType = api.ApplicationStatus['sourceType'];

export interface RepoAppDetails {
    type: AppSourceType;
    path: string;
    helm?: HelmAppSpec;
    kustomize?: KustomizeAppSpec;
    plugin?: PluginAppSpec;
    directory?: {};
}

export interface RefsInfo {
    branches: string[];
    tags: string[];
}

export interface AppInfo {
    type: string;
    path: string;
}

export interface HelmAppSpec {
    name: string;
    path: string;
    valueFiles: string[];
    values?: string;
    parameters: api.HelmParameter[];
    fileParameters: api.HelmFileParameter[];
}

export interface KustomizeAppSpec {
    path: string;
    images?: string[];
    namespace?: string;
}

export interface PluginAppSpec {
    name: string;
    env: api.EnvEntry[];
    parametersAnnouncement?: ParameterAnnouncement[];
}

export interface ParameterAnnouncement {
    name?: string;
    title?: string;
    tooltip?: string;
    required?: boolean;
    itemType?: string;
    collectionType?: string;
    string?: string;
    array?: string[];
    map?: Record<string, string>;
}

export interface ObjectReference {
    kind: string;
    namespace: string;
    name: string;
    uid: string;
    apiVersion: string;
    resourceVersion: string;
    fieldPath: string;
}

export interface EventSource {
    component: string;
    host: string;
}

export interface EventSeries {
    count: number;
    lastObservedTime: models.Time;
    state: string;
}

export interface Event {
    apiVersion?: string;
    kind?: string;
    metadata: models.ObjectMeta;
    involvedObject: ObjectReference;
    reason: string;
    message: string;
    source: EventSource;
    firstTimestamp: models.Time;
    lastTimestamp: models.Time;
    count: number;
    type: string;
    eventTime: models.Time;
    series: EventSeries;
    action: string;
    related: ObjectReference;
    reportingController: string;
    reportingComponent: string;
    reportingInstance: string;
}

export interface EventList extends ItemsList<Event> {}

export type SyncWindows = api.InlineSyncWindow[];

export interface DetailedProjectsResponse {
    project: api.AppProject;
    globalProjects: api.AppProject[];
    repositories: api.Repository[];
    clusters: api.Cluster[];
}

export type ProjectList = ItemsList<api.AppProject>;

export const DEFAULT_PROJECT_NAME = 'default';

export interface ManifestResponse {
    manifests: string[];
    namespace: string;
    server: string;
    revision: string;
}

export type ResourceActionParam = api.ResourceActionParam & {
    value?: string;
    type?: string;
    default?: string;
};

export type ResourceAction = Omit<api.ResourceAction, 'params'> & {params?: ResourceActionParam[]};

export interface SyncWindowsState {
    windows: api.InlineSyncWindow[];
}

export interface ApplicationSyncWindowState {
    activeWindows: api.InlineSyncWindow[];
    assignedWindows: api.InlineSyncWindow[];
    canSync: boolean;
}

export interface VersionMessage {
    Version: string;
    BuildDate: string;
    GoVersion: string;
    Compiler: string;
    Platform: string;
    KustomizeVersion: string;
    HelmVersion: string;
    KubectlVersion: string;
    JsonnetVersion: string;
}

export interface Token {
    id: string;
    issuedAt: number;
    expiresAt: number;
}

export interface Account {
    name: string;
    enabled: boolean;
    capabilities: string[];
    tokens: Token[];
}

export interface GnuPGPublicKey {
    keyID?: string;
    fingerprint?: string;
    subType?: string;
    owner?: string;
    keyData?: string;
}

export interface GnuPGPublicKeyList extends ItemsList<GnuPGPublicKey> {}

// https://kubernetes.io/docs/reference/kubectl/overview/#resource-types

export const ResourceKinds = [
    '*',
    'Binding',
    'ComponentStatus',
    'ConfigMap',
    'Endpoints',
    'LimitRange',
    'Namespace',
    'Node',
    'PersistentVolumeClaim',
    'PersistentVolume',
    'Pod',
    'PodTemplate',
    'ReplicationController',
    'ResourceQuota',
    'Secret',
    'ServiceAccount',
    'Service',
    'MutatingWebhookConfiguration',
    'ValidatingWebhookConfiguration',
    'CustomResourceDefinition',
    'APIService',
    'ControllerRevision',
    'DaemonSet',
    'Deployment',
    'ReplicaSet',
    'StatefulSet',
    'TokenReview',
    'LocalSubjectAccessReview',
    'SelfSubjectAccessReview',
    'SelfSubjectRulesReview',
    'SubjectAccessReview',
    'HorizontalPodAutoscaler',
    'CronJob',
    'Job',
    'CertificateSigningRequest',
    'Lease',
    'Event',
    'Ingress',
    'NetworkPolicy',
    'PodDisruptionBudget',
    'ClusterRoleBinding',
    'ClusterRole',
    'RoleBinding',
    'Role',
    'PriorityClass',
    'CSIDriver',
    'CSINode',
    'StorageClass',
    'Volume'
];

export const Groups = [
    'admissionregistration.k8s.io',
    'apiextensions.k8s.io',
    'apiregistration.k8s.io',
    'apps',
    'authentication.k8s.io',
    'authorization.k8s.io',
    'autoscaling',
    'batch',
    'certificates.k8s.io',
    'coordination.k8s.io',
    'events.k8s.io',
    'extensions',
    'networking.k8s.io',
    'node.k8s.io',
    'policy',
    'rbac.authorization.k8s.io',
    'scheduling.k8s.io',
    'stable.example.com',
    'storage.k8s.io'
];

export enum ResourceName {
    ResourceCPU = 'cpu',
    ResourceMemory = 'memory',
    ResourceStorage = 'storage'
}

export interface Pod extends api.ResourceNode {
    fullName: string;
    metadata: models.ObjectMeta;
    spec: PodSpec;
}

export interface PodSpec {
    nodeName: string;
}

export enum PodPhase {
    PodPending = 'Pending',
    PodRunning = 'Running',
    PodSucceeded = 'Succeeded',
    PodFailed = 'Failed',
    PodUnknown = 'Unknown'
}

export interface NotificationChunk {
    name: string;
}

export interface LinkInfo {
    title: string;
    url: string;
    description?: string;
    iconClass?: string;
}

export interface LinksResponse {
    items: LinkInfo[];
}

export interface UserMessages {
    appName: string;
    msgKey: string;
    display: boolean;
    condition?: HealthStatusCode;
    duration?: number;
    animation?: string;
}

export const AppDeletionConfirmedAnnotation = 'argocd.argoproj.io/deletion-approved';
