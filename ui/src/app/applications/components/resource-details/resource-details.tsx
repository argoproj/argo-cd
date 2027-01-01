import {keepPreviousData, useQuery} from '@tanstack/react-query';
import {DropDown, MenuItem, MockupList, Tab, Tabs} from 'argo-ui';
import * as React from 'react';
import {useState} from 'react';
import {BehaviorSubject} from 'rxjs';
import {EventsList} from '../../../shared/components';
import {YamlEditor} from '../../../shared/components/yaml-editor/yaml-editor';
import * as models from '../../../shared/models';
import {ErrorBoundary} from '../../../shared/components/error-boundary/error-boundary';
import {lazyWithBoundary} from '../../../shared/components/lazy-with-boundary';
import {AppContext, Context, ContextApis} from '../../../shared/context';
import {Application, ApplicationTree, Event, ResourceNode, State, SyncStatuses} from '../../../shared/models';
import {services} from '../../../shared/services';
import {accountQueries, applicationQueries, settingsQueries} from '../../../shared/queries';
import {loadFailed, loading} from '../../../shared/query-client';
import {ResourceTabExtension} from '../../../shared/services/extensions-service';
import {NodeInfo, SelectNode} from '../application-details/application-details';
import {ApplicationNodeInfo} from '../application-node-info/application-node-info';
import {ApplicationParameters} from '../application-parameters/application-parameters';
import type {ResourceTreeNode} from '../application-resource-tree/application-resource-tree';
import {ApplicationSummary} from '../application-summary/application-summary';
import {AppSetResourceNodePreview} from './appset-resource-node-preview';
import {ResourceIcon} from '../resource-icon';
import {ResourceLabel} from '../resource-label';
import * as AppUtils from '../utils';
import {usePolledEvents} from './use-polled-events';
import './resource-details.scss';

const ApplicationResourcesDiff = lazyWithBoundary(
    React.lazy(() =>
        import(/* webpackChunkName: "app-resources-diff" */ '../application-resources-diff/application-resources-diff').then(m => ({default: m.ApplicationResourcesDiff}))
    ),
    'Failed to load diff. Please reload and try again.'
);
const PodsLogsViewer = lazyWithBoundary(
    React.lazy(() => import(/* webpackChunkName: "pod-logs" */ '../pod-logs-viewer/pod-logs-viewer').then(m => ({default: m.PodsLogsViewer}))),
    'Failed to load logs viewer. Please reload and try again.'
);
const PodTerminalViewer = lazyWithBoundary(
    React.lazy(() => import(/* webpackChunkName: "pod-terminal" */ '../pod-terminal-viewer/pod-terminal-viewer').then(m => ({default: m.PodTerminalViewer}))),
    'Failed to load terminal. Please reload and try again.'
);

const jsonMergePatch = require('json-merge-patch');

type ControlledState = {summary: models.ResourceStatus; state: models.ResourceDiff} | null;

interface ResourceNodeDetailsData {
    controlledState: ControlledState;
    liveState: State;
    events: Event[];
    podState: State;
    execEnabled: boolean;
    execAllowed: boolean;
    logsAllowed: boolean;
    links: models.LinksResponse;
    childResources: models.ResourceNode[];
    resourceActionsMenuItems: Array<MenuItem & {disabled?: boolean; tooltip?: string}>;
    denied: boolean;
    generatedAppTree: ApplicationTree | null;
}

const ApplicationDiffTab = ({name, namespace}: {name: string; namespace: string}) => {
    const managedResources = useQuery(applicationQueries.managedResourcesDiff(name, namespace));
    if (managedResources.isError) {
        return managedResources.isFetching ? loading : loadFailed(managedResources.refetch);
    }
    if (!managedResources.data) {
        return loading;
    }
    return <ApplicationResourcesDiff states={managedResources.data} />;
};

interface ResourceNodeDetailsViewProps {
    selectedNode: ResourceNode;
    application: Application;
    tree: ApplicationTree;
    appContext: ContextApis;
    appChanged?: BehaviorSubject<models.AbstractApplication>;
    generatedAppNode?: boolean;
    showApplicationReference: boolean;
    tab: string | null;
    selectedNodeKey: string;
    activeContainer: number | null;
    setActiveContainer: (index: number | null) => void;
    extensions: ResourceTabExtension[];
    data: ResourceNodeDetailsData;
    isPlaceholderData?: boolean;
    isPlaceholderNodeSwitch?: boolean;
}

const ResourceNodeDetailsView = ({
    selectedNode,
    application,
    tree,
    appContext,
    appChanged,
    generatedAppNode,
    showApplicationReference,
    tab,
    selectedNodeKey,
    activeContainer,
    setActiveContainer,
    extensions,
    data,
    isPlaceholderData,
    isPlaceholderNodeSwitch
}: ResourceNodeDetailsViewProps) => {
    const getResourceTabs = (tabs: Tab[]) => {
        if (!selectedNode) {
            return [];
        }
        if (data.liveState) {
            const numErrors = data.events.filter(event => event.type !== 'Normal').reduce((total, event) => total + event.count, 0);
            tabs.push({
                title: 'EVENTS',
                icon: 'fa fa-calendar-alt',
                badge: (numErrors > 0 && numErrors) || null,
                key: 'events',
                content: (
                    <div className='application-resource-events'>
                        <EventsList events={data.events} />
                    </div>
                )
            });
        }
        if (data.podState && data.podState.metadata && data.podState.spec) {
            const containerGroups = [
                {
                    offset: 0,
                    title: 'CONTAINERS',
                    containers: data.podState.spec.containers || []
                }
            ];
            if (data.podState.spec.initContainers?.length > 0) {
                containerGroups.push({
                    offset: (data.podState.spec.containers || []).length,
                    title: 'INIT CONTAINERS',
                    containers: data.podState.spec.initContainers || []
                });
            }

            const onClickContainer = (group: any, i: number, activeTab: string) => {
                if (isPlaceholderData) {
                    return;
                }
                const newIndex = group.offset + i;
                setActiveContainer(newIndex);
                SelectNode(selectedNodeKey, newIndex, activeTab, appContext);
            };

            if (data.logsAllowed) {
                tabs = tabs.concat([
                    {
                        key: 'logs',
                        icon: 'fa fa-align-left',
                        title: 'LOGS',
                        content: (
                            <div className='application-details__tab-content-full-height'>
                                <PodsLogsViewer
                                    podName={(data.liveState?.kind === 'Pod' && data.liveState.metadata.name) || ''}
                                    group={selectedNode.group}
                                    kind={selectedNode.kind}
                                    name={selectedNode.name}
                                    namespace={data.podState.metadata.namespace}
                                    applicationName={application.metadata.name}
                                    applicationNamespace={application.metadata.namespace}
                                    containerName={AppUtils.getContainerName(data.podState, activeContainer)}
                                    containerGroups={isPlaceholderData ? undefined : containerGroups}
                                    onClickContainer={onClickContainer}
                                />
                            </div>
                        )
                    }
                ]);
            }
            if (selectedNode.kind === 'Pod' && data.execEnabled && data.execAllowed) {
                tabs = tabs.concat([
                    {
                        key: 'exec',
                        icon: 'fa fa-terminal',
                        title: 'Terminal',
                        content: isPlaceholderNodeSwitch ? (
                            loading
                        ) : (
                            <PodTerminalViewer
                                key={AppUtils.nodeKey(selectedNode)}
                                applicationName={application.metadata.name}
                                applicationNamespace={application.metadata.namespace}
                                projectName={application.spec.project}
                                podState={data.podState}
                                selectedNode={selectedNode}
                                containerName={AppUtils.getContainerName(data.podState, activeContainer)}
                                onClickContainer={onClickContainer}
                                disableContainerSelection={isPlaceholderData}
                            />
                        )
                    }
                ]);
            }
        }
        if (selectedNode.kind === 'ApplicationSet' && selectedNode.group === 'argoproj.io') {
            const appSetSyncStatus = data.controlledState?.summary?.status || SyncStatuses.Unknown;
            tabs.push({
                title: 'PREVIEW',
                key: 'preview',
                badge: appSetSyncStatus === SyncStatuses.OutOfSync ? '!' : null,
                content: <AppSetResourceNodePreview liveAppSet={data.liveState} targetAppSet={data.controlledState?.state?.targetState} syncStatus={appSetSyncStatus} />
            });
        }
        if (data.liveState) {
            // For a generated Application, the application and tree props describe its ApplicationSet. Extensions need
            // the Application, which is the live state, and the tree loaded for it.
            const extensionApplication = generatedAppNode ? (data.liveState as unknown as Application) : application;
            const extensionTree = generatedAppNode ? data.generatedAppTree : tree;
            extensions.forEach((tabExtensions, i) => {
                tabs.push({
                    title: tabExtensions.title,
                    key: `extension-${i}`,
                    content: (
                        // The key gives each tab its own boundary, so that an error in one extension does not stay on screen in another.
                        <ErrorBoundary key={`extension-${i}`} message={`Something went wrong with Extension for ${data.liveState?.kind || 'resource of unknown kind'}`}>
                            <tabExtensions.component tree={extensionTree} resource={data.liveState} application={extensionApplication} />
                        </ErrorBoundary>
                    ),
                    icon: tabExtensions.icon
                });
            });
        }
        return tabs;
    };

    return (
        <>
            <div className='resource-details__header'>
                <div style={{display: 'flex', flexDirection: 'column', marginRight: '15px', alignItems: 'center', fontSize: '12px'}}>
                    <ResourceIcon group={selectedNode.group} kind={selectedNode.kind} />
                    {ResourceLabel({kind: selectedNode.kind})}
                </div>
                <div className='resource-details__header-name'>
                    <h1 className='resource-details__header-title'>{selectedNode.name}</h1>
                    <span className='resource-details__header-status'>
                        {generatedAppNode ? (
                            (() => {
                                const generatedApp = data.liveState as unknown as Application;
                                return (
                                    <>
                                        {generatedApp?.status?.health && <AppUtils.HealthStatusIcon state={generatedApp.status.health} />}
                                        {generatedApp?.status?.sync?.status && (
                                            <span style={{marginLeft: '5px'}}>
                                                <AppUtils.ComparisonStatusIcon status={generatedApp.status.sync.status} />
                                            </span>
                                        )}
                                    </>
                                );
                            })()
                        ) : (
                            <>
                                {(selectedNode as ResourceTreeNode).health && <AppUtils.HealthStatusIcon state={(selectedNode as ResourceTreeNode).health} />}
                                {data.controlledState && (
                                    <span style={{marginLeft: '5px'}}>
                                        <AppUtils.ComparisonStatusIcon status={data.controlledState.summary.status} resource={data.controlledState.summary} />
                                    </span>
                                )}
                            </>
                        )}
                    </span>
                </div>
                <div className='resource-details__header-actions'>
                    {generatedAppNode &&
                        (() => {
                            const linkInfo = AppUtils.getApplicationLinkURLFromNode(selectedNode, appContext.baseHref);
                            return (
                                <>
                                    <a
                                        href={linkInfo.url}
                                        target={linkInfo.isExternal ? '_blank' : '_self'}
                                        rel={linkInfo.isExternal ? 'noopener noreferrer' : undefined}
                                        style={{marginLeft: 'auto', marginRight: '5px'}}
                                        className='argo-button argo-button--base'>
                                        <i className='fa fa-external-link-alt' /> <span className='show-for-large'>OPEN APPLICATION</span>
                                    </a>
                                    <button
                                        onClick={() => AppUtils.deleteApplication(selectedNode.name, selectedNode.namespace, appContext)}
                                        style={{marginRight: '5px'}}
                                        className='argo-button argo-button--base'>
                                        <i className='fa fa-trash' /> <span className='show-for-large'>DELETE</span>
                                    </button>
                                </>
                            );
                        })()}
                    {showApplicationReference && (
                        <button
                            onClick={() =>
                                appContext.navigation.goto(`/${AppUtils.getAppUrl(application)}`, {
                                    node: `${AppUtils.nodeKey(selectedNode)}/0`,
                                    tab: tab || null
                                })
                            }
                            style={{marginLeft: data.controlledState ? undefined : 'auto', marginRight: '5px'}}
                            className='argo-button argo-button--base'>
                            <i className='fa fa-fw fa-info-circle' /> <span className='show-for-large'>DETAILS</span>
                        </button>
                    )}
                    {!showApplicationReference && !generatedAppNode && (
                        <>
                            {/* Sync button is only shown if the node is managed directly by an Application */}
                            {data.controlledState && (
                                <button
                                    onClick={() => appContext.navigation.goto('.', {deploy: AppUtils.nodeKey(selectedNode)}, {replace: true})}
                                    style={{marginLeft: 'auto', marginRight: '5px'}}
                                    className='argo-button argo-button--base'>
                                    <i className='fa fa-sync-alt' /> <span className='show-for-large'>SYNC</span>
                                </button>
                            )}
                            <button
                                onClick={() => AppUtils.deletePopup(appContext, selectedNode, application, !!data.controlledState, data.childResources, appChanged)}
                                style={{marginLeft: data.controlledState ? undefined : 'auto', marginRight: '5px'}}
                                className='argo-button argo-button--base'>
                                <i className='fa fa-trash' /> <span className='show-for-large'>DELETE</span>
                            </button>
                        </>
                    )}
                    {data.resourceActionsMenuItems?.length > 0 && !showApplicationReference && !generatedAppNode && (
                        <DropDown
                            isMenu={true}
                            anchor={() => (
                                <button className='argo-button argo-button--light argo-button--lg argo-button--short'>
                                    <i className='fa fa-ellipsis-v' />
                                </button>
                            )}>
                            {() => AppUtils.renderResourceActionMenu(data.resourceActionsMenuItems)}
                        </DropDown>
                    )}
                </div>
            </div>
            {generatedAppNode && data.denied ? (
                <div className='white-box'>
                    <div className='white-box__details'>You do not have permission to view this Application.</div>
                </div>
            ) : (
                <Tabs
                    navTransparent={true}
                    tabs={getResourceTabs([
                        {
                            title: 'SUMMARY',
                            icon: 'fa fa-align-justify',
                            key: 'summary',
                            content: (
                                <ApplicationNodeInfo
                                    application={application}
                                    live={data.liveState}
                                    controlled={data.controlledState}
                                    node={selectedNode}
                                    links={data.links}
                                    showApplicationReference={showApplicationReference}
                                    readonly={generatedAppNode || showApplicationReference}
                                    generatedAppNode={generatedAppNode}
                                />
                            )
                        }
                    ])}
                    selectedTabKey={tab}
                    onTabSelected={selected => appContext.navigation.goto('.', {tab: selected}, {replace: true})}
                />
            )}
        </>
    );
};

interface NodeDetailsContainerProps {
    selectedNode: ResourceNode;
    application: Application;
    tree: ApplicationTree;
    appContext: ContextApis;
    appChanged?: BehaviorSubject<models.AbstractApplication>;
    showApplicationReference: boolean;
    tab: string | null;
    selectedNodeKey: string;
    activeContainer: number | null;
    setActiveContainer: (index: number | null) => void;
    extensions: ResourceTabExtension[];
}

const GeneratedAppNodeDetails = (props: NodeDetailsContainerProps) => {
    const query = useQuery({
        ...applicationQueries.generatedAppDetails(props.selectedNode, props.extensions.length > 0),
        placeholderData: keepPreviousData
    });

    if (query.isError) {
        return query.isFetching ? loading : loadFailed(query.refetch);
    }
    if (!query.data) {
        return loading;
    }

    const displayNode = query.isPlaceholderData ? query.data.node : props.selectedNode;

    return (
        <ResourceNodeDetailsView
            {...props}
            selectedNode={displayNode}
            generatedAppNode={true}
            isPlaceholderData={query.isPlaceholderData}
            data={{
                controlledState: null,
                liveState: query.data.liveState,
                events: query.data.events,
                podState: undefined,
                execEnabled: false,
                execAllowed: false,
                logsAllowed: false,
                links: null,
                childResources: [],
                resourceActionsMenuItems: [],
                denied: query.data.denied,
                generatedAppTree: query.data.generatedAppTree
            }}
        />
    );
};

const ManagedResourceNodeDetails = (props: NodeDetailsContainerProps) => {
    const {selectedNode, application, tree, appContext} = props;
    const childPod = selectedNode.kind === 'Pod' ? undefined : AppUtils.findChildPod(selectedNode, tree);
    const rbacName = AppUtils.appRBACName(application);

    const resource = useQuery({
        ...applicationQueries.resourceDetails(application.metadata.name, application.metadata.namespace, selectedNode, childPod),
        placeholderData: keepPreviousData
    });
    const settings = useQuery(settingsQueries.get());
    const execEnabled = !!settings.data?.execEnabled;
    const logsAllowed = useQuery(accountQueries.canI('logs', 'get', rbacName));
    const execAllowed = useQuery({...accountQueries.canI('exec', 'create', rbacName), enabled: execEnabled});

    const retryFailed = () => {
        if (resource.isError) {
            resource.refetch();
        }
        if (settings.isError) {
            settings.refetch();
        }
        if (logsAllowed.isError) {
            logsAllowed.refetch();
        }
        if (execEnabled && execAllowed.isError) {
            execAllowed.refetch();
        }
    };

    const anyError = resource.isError || settings.isError || logsAllowed.isError || (execEnabled && execAllowed.isError);
    const anyFetching = resource.isFetching || settings.isFetching || logsAllowed.isFetching || (execEnabled && execAllowed.isFetching);
    if (anyError) {
        return anyFetching ? loading : loadFailed(retryFailed);
    }
    const ready = resource.data !== undefined && settings.data !== undefined && logsAllowed.data !== undefined && (!execEnabled || execAllowed.data !== undefined);
    if (!ready) {
        return loading;
    }

    const isPlaceholderNodeSwitch = resource.isPlaceholderData && !AppUtils.isSameNode(resource.data.node, selectedNode);
    const displayNode = resource.isPlaceholderData ? resource.data.node : selectedNode;
    const displayExtensions = displayNode.kind ? services.extensions.getResourceTabs(displayNode.group || '', displayNode.kind) : [];
    const summary = resource.data.controlled && application.status?.resources?.find(item => AppUtils.isSameNode(resource.data.controlled, item));
    const controlledState: ControlledState = resource.data.controlled && summary ? {summary, state: resource.data.controlled} : null;
    const childResources = displayNode.kind === 'Pod' ? [] : AppUtils.findChildResources(displayNode, tree);
    const resourceActionsMenuItems = AppUtils.buildResourceActionsMenuItems(resource.data.actions, displayNode, application.metadata, appContext);

    return (
        <ResourceNodeDetailsView
            {...props}
            selectedNode={displayNode}
            extensions={displayExtensions}
            isPlaceholderData={resource.isPlaceholderData}
            isPlaceholderNodeSwitch={isPlaceholderNodeSwitch}
            data={{
                controlledState,
                liveState: resource.data.liveState,
                events: resource.data.events,
                podState: resource.data.podState,
                execEnabled,
                execAllowed: execEnabled && !!execAllowed.data,
                logsAllowed: !!logsAllowed.data,
                links: resource.data.links,
                childResources,
                resourceActionsMenuItems,
                denied: false,
                generatedAppTree: null
            }}
        />
    );
};

interface ResourceDetailsProps {
    selectedNode: ResourceNode;
    updateApp: (app: Application, query: {validate?: boolean}) => Promise<any>;
    application: Application;
    isAppSelected: boolean;
    tree: ApplicationTree;
    appCxt: AppContext;
    appChanged?: BehaviorSubject<models.AbstractApplication>;
    // generatedAppNode renders a read-only view of a generated Application node (e.g. under an ApplicationSet):
    // its live manifest is loaded from the Application itself, no diff/desired manifest is shown, there are
    // no sync/resource actions, and only "Open Application" and "Delete" buttons are available.
    generatedAppNode?: boolean;
}

export const ResourceDetails = (props: ResourceDetailsProps) => {
    const {selectedNode, updateApp, application, isAppSelected, tree} = {...props};
    const [activeContainer, setActiveContainer] = useState<number | null>(null);
    const appContext = React.useContext(Context);
    const searchParams = new URLSearchParams(appContext.history.location.search);
    const tab = searchParams.get('tab');
    const showApplicationReference = !!searchParams.get('detailsApp');
    const selectedNodeInfo = NodeInfo(searchParams.get('node'));
    const selectedNodeKey = selectedNodeInfo.key;

    // Reset the active container when the selected node changes, by comparing the
    // previous node key during render instead of using a cascading effect.
    const [prevSelectedNodeKey, setPrevSelectedNodeKey] = useState(selectedNodeKey);
    if (prevSelectedNodeKey !== selectedNodeKey) {
        setPrevSelectedNodeKey(selectedNodeKey);
        setActiveContainer(null);
    }

    const [pageNumber, setPageNumber] = React.useState(0);
    const [collapsedSources, setCollapsedSources] = React.useState(new Array<boolean>()); // For Sources tab to save collapse states

    // Load application events once so both the EVENTS tab list and its badge (number of warning/error events) share a single fetch.
    const appEvents = usePolledEvents(() => services.applications.events(application.metadata.name, application.metadata.namespace), isAppSelected, [
        application.metadata.name,
        application.metadata.namespace
    ]);

    const handleCollapse = (i: number, isCollapsed: boolean) => {
        const v = collapsedSources.slice();
        v[i] = isCollapsed;
        setCollapsedSources(v);
    };

    const getApplicationTabs = () => {
        const tabs: Tab[] = [
            {
                title: 'SUMMARY',
                icon: 'fa fa-align-justify',
                key: 'summary',
                content: <ApplicationSummary app={application} updateApp={(app, query: {validate?: boolean}) => updateApp(app, query)} />
            },
            {
                title: application.spec.sources === undefined ? 'PARAMETERS' : 'SOURCES',
                icon: application.spec.sources === undefined ? 'fa fa-sliders-h' : 'fa fa-code-branch',
                key: 'parameters',
                content: (
                    <ApplicationParameters
                        save={(app: models.Application, query: {validate?: boolean}) => updateApp(app, query)}
                        application={application}
                        pageNumber={pageNumber}
                        setPageNumber={setPageNumber}
                        collapsedSources={collapsedSources}
                        handleCollapse={handleCollapse}
                        appContext={props.appCxt}
                    />
                )
            }
        ];

        if (application.status.sync.status !== SyncStatuses.Synced) {
            tabs.push({
                icon: 'fa fa-file-medical',
                title: 'DIFF',
                key: 'diff',
                content: <ApplicationDiffTab name={application.metadata.name} namespace={application.metadata.namespace} />
            });
        }

        tabs.push({
            title: 'MANIFEST',
            icon: 'fa fa-file-alt',
            key: 'manifest',
            content: (
                <YamlEditor
                    minHeight={800}
                    input={application.spec}
                    onSave={async patch => {
                        const spec = JSON.parse(JSON.stringify(application.spec));
                        return services.applications.updateSpec(application.metadata.name, application.metadata.namespace, jsonMergePatch.apply(spec, JSON.parse(patch)));
                    }}
                />
            )
        });

        tabs.push({
            title: 'STATUS',
            icon: 'fa fa-file-circle-check',
            key: 'status',
            content: <YamlEditor minHeight={800} input={application.status} hideModeButtons={true} />
        });

        const numEventErrors = (appEvents || []).filter(event => event.type !== 'Normal').reduce((total, event) => total + event.count, 0);
        tabs.push({
            title: 'EVENTS',
            icon: 'fa fa-calendar-alt',
            badge: (numEventErrors > 0 && numEventErrors) || null,
            key: 'event',
            content: <div className='application-resource-events'>{appEvents === null ? <MockupList height={50} marginTop={10} /> : <EventsList events={appEvents} />}</div>
        });

        const extensionTabs = services.extensions.getResourceTabs('argoproj.io', 'Application').map((ext, i) => ({
            title: ext.title,
            key: `extension-${i}`,
            content: <ext.component resource={application} tree={tree} application={application} />,
            icon: ext.icon
        }));

        return tabs.concat(extensionTabs);
    };

    const extensions = selectedNode?.kind ? services.extensions.getResourceTabs(selectedNode.group || '', selectedNode.kind) : [];

    return (
        <div style={{width: '100%', height: '100%'}}>
            {selectedNode &&
                (props.generatedAppNode ? (
                    <GeneratedAppNodeDetails
                        selectedNode={selectedNode}
                        application={application}
                        tree={tree}
                        appContext={appContext}
                        appChanged={props.appChanged}
                        showApplicationReference={showApplicationReference}
                        tab={tab}
                        selectedNodeKey={selectedNodeKey}
                        activeContainer={activeContainer}
                        setActiveContainer={setActiveContainer}
                        extensions={extensions}
                    />
                ) : (
                    <ManagedResourceNodeDetails
                        selectedNode={selectedNode}
                        application={application}
                        tree={tree}
                        appContext={appContext}
                        appChanged={props.appChanged}
                        showApplicationReference={showApplicationReference}
                        tab={tab}
                        selectedNodeKey={selectedNodeKey}
                        activeContainer={activeContainer}
                        setActiveContainer={setActiveContainer}
                        extensions={extensions}
                    />
                ))}
            {isAppSelected && (
                <Tabs
                    navTransparent={true}
                    tabs={getApplicationTabs()}
                    selectedTabKey={tab}
                    onTabSelected={selected => appContext.navigation.goto('.', {tab: selected}, {replace: true})}
                />
            )}
        </div>
    );
};
