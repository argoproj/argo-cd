import {useQuery} from '@tanstack/react-query';
import {MockupList, Tooltip} from 'argo-ui';
import * as React from 'react';
import * as ReactDOM from 'react-dom';
import {KeybindingProvider} from 'argo-ui/v2';
import {RouteComponentProps} from 'react-router';
import {from, merge, Observable} from 'rxjs';
import {bufferTime, filter, map, mergeMap, repeat, retry} from 'rxjs/operators';
import {ClusterCtx, DataLoader, EmptyState, FlexTopBar, Page, Paginate, Query, SearchBar, useClusterList, useRefreshClusterList} from '../../../shared/components';
import {Consumer, ContextApis} from '../../../shared/context';
import {useLocationSearch} from '../../../shared/hooks/query';
import {useViewPreferences} from '../../../shared/hooks/use-view-preferences';
import * as models from '../../../shared/models';
import {applicationQueries} from '../../../shared/queries';
import {loading, loadFailed} from '../../../shared/query-client';
import {services, ResourcesListPreferences, HealthStatusBarPreferences, ResourcesListViewKey} from '../../../shared/services';
import {useSidebarTarget} from '../../../sidebar/sidebar';
import * as AppUtils from '../../../applications/components/utils';
import './resources-list.scss';
import {ResourcesSummary} from './resources-summary';
import {getFilterResults, ResourcesFilter} from './resources-filter';
import classNames from 'classnames';
import {isInvalidRegex} from '../../../shared/utils';
import {createMatcher} from './resources-list-search';
import {ResourcesTable} from './resources-table';
import {RESOURCE_SORT_OPTIONS, RESOURCES_LIST_SORT_KEY} from './resources-sort';
import {ResourcesStatusBar} from './resources-status-bar';
import {ResourcesDetailsPanel} from './resources-details-panel';
import {openResourceDetails} from '../utils';

const EVENTS_BUFFER_TIMEOUT = 500;
const WATCH_RETRY_TIMEOUT = 500;

// Register list/watch fields in appFields in pkg/apiclient/application/forwarder_overwrite.go.
const APP_FIELDS = ['metadata.name', 'metadata.namespace', 'spec.destination', 'spec.project', 'status.resources'];
const APP_LIST_FIELDS = ['metadata.resourceVersion', ...APP_FIELDS.map(field => `items.${field}`)];
const APP_WATCH_FIELDS = ['result.type', ...APP_FIELDS.map(field => `result.application.${field}`)];

function loadApplications(projects: string[], appNamespace: string): Observable<models.Application[]> {
    return from(services.applications.list(projects, 'application', {appNamespace, fields: APP_LIST_FIELDS})).pipe(
        mergeMap(applicationsList => {
            const applications = applicationsList.items as models.Application[];
            return merge(
                from([applications]),
                services.applications
                    .watch('application', {projects, appNamespace, resourceVersion: applicationsList.metadata.resourceVersion}, {fields: APP_WATCH_FIELDS})
                    .pipe(filter(change => !appNamespace || change.application.metadata.namespace === appNamespace))
                    .pipe(repeat())
                    .pipe(retry({delay: WATCH_RETRY_TIMEOUT}))
                    // batch events to avoid constant re-rendering and improve UI performance
                    .pipe(bufferTime(EVENTS_BUFFER_TIMEOUT))
                    .pipe(
                        map(appChanges => {
                            appChanges.forEach(appChange => {
                                const index = applications.findIndex(item => AppUtils.appInstanceName(item) === AppUtils.appInstanceName(appChange.application));
                                switch (appChange.type) {
                                    case 'DELETED':
                                        if (index > -1) {
                                            applications.splice(index, 1);
                                        }
                                        break;
                                    default:
                                        if (index > -1) {
                                            applications[index] = appChange.application;
                                        } else {
                                            applications.unshift(appChange.application);
                                        }
                                        break;
                                }
                            });
                            return {applications, updated: appChanges.length > 0};
                        })
                    )
                    .pipe(filter(item => item.updated))
                    .pipe(map(item => item.applications))
            );
        })
    );
}

// Reads the sidebar flag itself, so toggling the sidebar re-renders only the filter.
const SidebarFilter = (props: React.ComponentProps<typeof ResourcesFilter>) => <ResourcesFilter {...props} collapsed={useViewPreferences(pref => pref.hideSidebar)} />;

const ViewPref = ({
    children
}: {
    children: (pref: ResourcesListPreferences & {page: number; search: string; sortTitle: string; sortDirection: 'asc' | 'desc'}) => React.ReactNode;
}) => {
    const resourcesList = useViewPreferences(pref => pref.resourcesList);
    const showOrphaned = useViewPreferences(pref => pref.appDetails.orphanedResources);
    const sortOption = useViewPreferences(pref => pref.sortOptions?.[RESOURCES_LIST_SORT_KEY]);
    const sortDirectionPref = useViewPreferences(pref => pref.sortDirections?.[RESOURCES_LIST_SORT_KEY]);
    const search = useLocationSearch();
    const pref = React.useMemo(() => {
        const params = new URLSearchParams(search);
        const viewPref: ResourcesListPreferences = {...resourcesList};
        if (params.get('proj') != null) {
            viewPref.projectsFilter = params
                .get('proj')
                .split(',')
                .filter(item => !!item);
        }
        if (params.get('sync') != null) {
            viewPref.syncFilter = params
                .get('sync')
                .split(',')
                .filter(item => !!item);
        }
        if (params.get('health') != null) {
            viewPref.healthFilter = params
                .get('health')
                .split(',')
                .filter(item => !!item);
        }
        if (params.get('namespace') != null) {
            viewPref.namespacesFilter = params
                .get('namespace')
                .split(',')
                .filter(item => !!item);
        }
        if (params.get('cluster') != null) {
            viewPref.clustersFilter = params
                .get('cluster')
                .split(',')
                .filter(item => !!item);
        }
        if (params.get('apiGroup') != null) {
            viewPref.apiGroupFilter = params
                .get('apiGroup')
                .split(',')
                .filter(item => !!item);
        }
        if (params.get('kind') != null) {
            viewPref.kindFilter = params
                .get('kind')
                .split(',')
                .filter(item => !!item);
        }
        const orphaned = params.get('orphaned');
        viewPref.orphanedResources = orphaned === null ? (resourcesList.orphanedResources ?? showOrphaned) : orphaned === 'only' ? 'only' : orphaned === 'true';
        const viewParam = params.get('view');
        if (viewParam === ResourcesListViewKey.List || viewParam === ResourcesListViewKey.Summary) {
            viewPref.view = viewParam;
        }
        const sortTitle = sortOption || RESOURCE_SORT_OPTIONS[0].title;
        const sortDirection: 'asc' | 'desc' = sortDirectionPref === 'desc' ? 'desc' : 'asc';
        return {...viewPref, page: parseInt(params.get('page') || '0', 10), search: params.get('search') || '', sortTitle, sortDirection};
    }, [resourcesList, showOrphaned, sortOption, sortDirectionPref, search]);
    return <>{children(pref)}</>;
};

interface ResourceDataProps {
    pref: ResourcesListPreferences;
    appNamespace: string;
    children: (applications: models.Application[], trees?: models.OrphanedResourceTrees, orphanedStatus?: React.ReactNode) => React.ReactNode;
}

const ResourceData = ({applications, pref, appNamespace, children}: ResourceDataProps & {applications: models.Application[]}) => {
    // The sidebar can preview counts without re-rendering the table.
    const trees = useQuery({
        ...applicationQueries.orphanedResources(pref.projectsFilter, appNamespace, applications),
        enabled: !!pref.orphanedResources,
        subscribed: !!pref.orphanedResources
    });
    const orphanedStatus = pref.orphanedResources === 'only' && !trees.data && (trees.isError ? loadFailed(() => trees.refetch()) : loading);
    return <>{children(applications, pref.orphanedResources ? trees.data : undefined, orphanedStatus)}</>;
};

const ResourceLoader = (props: ResourceDataProps) => (
    <DataLoader
        input={`${props.appNamespace || ''}/${props.pref.projectsFilter?.join(',')}`}
        load={() => AppUtils.handlePageVisibility(() => loadApplications(props.pref.projectsFilter, props.appNamespace))}
        loadingRenderer={() => (
            <div className='argo-container'>
                <MockupList height={100} marginTop={30} />
            </div>
        )}>
        {(applications: models.Application[]) => <ResourceData {...props} applications={applications} />}
    </DataLoader>
);

function resourceSource(app: models.Application) {
    return {
        appName: app.metadata.name,
        appNamespace: app.metadata.namespace,
        clusterServer: app.spec.destination.server,
        clusterName: app.spec.destination.name,
        appProject: app.spec.project
    };
}

function collectManaged(applications: models.Application[]): models.Resource[] {
    const managed: models.Resource[] = [];
    for (const app of applications) {
        const source = resourceSource(app);
        for (const resource of app.status?.resources || []) {
            managed.push({...resource, ...source});
        }
    }
    return managed;
}

function collectOrphans(applications: models.Application[], managed: models.Resource[], trees: models.OrphanedResourceTrees, clusters: models.Cluster[]): models.Resource[] {
    const orphans = new Map<string, models.Resource & {uid: string}>();
    const orphanNames = new Set<string>();
    const servers = new Map(clusters.map(cluster => [cluster.name, cluster.server]));
    const key = (r: models.Resource) => `${r.clusterServer || servers.get(r.clusterName) || r.clusterName}/${AppUtils.nodeKey(r)}`;
    for (const app of applications) {
        const tree = trees[AppUtils.appQualifiedName(app, true)];
        if (!tree?.orphanedNodes?.length || !tree.destination) {
            continue;
        }
        const {server, name, namespace} = app.spec.destination;
        if (tree.destination.server !== server || tree.destination.name !== name || tree.destination.namespace !== namespace) {
            continue;
        }
        const source = resourceSource(app);
        for (const node of tree.orphanedNodes) {
            const row = {...node, ...source, health: node.health, status: 'Unknown' as const, orphaned: true};
            const id = key(row);
            if (!orphans.has(id)) {
                orphanNames.add(node.name);
                orphans.set(id, row);
            }
        }
    }
    if (!orphans.size) {
        return [];
    }
    // Managed rows win, even if another app reports the same UID via a cluster alias.
    const uids = new Set<string>();
    for (const resource of managed) {
        if (!orphanNames.has(resource.name)) {
            continue;
        }
        const id = key(resource);
        const match = orphans.get(id);
        if (match) {
            uids.add(match.uid);
            orphans.delete(id);
        }
    }
    const unique: models.Resource[] = [];
    for (const resource of orphans.values()) {
        if (!resource.uid || !uids.has(resource.uid)) {
            uids.add(resource.uid);
            unique.push(resource);
        }
    }
    return unique;
}

function filterResources(applications: models.Application[], pref: ResourcesListPreferences & {search: string}, clusters: models.Cluster[], trees?: models.OrphanedResourceTrees) {
    const matches = createMatcher(pref.search, pref.searchRegex);
    const applyFilters = (resources: models.Resource[]) => {
        const all = getFilterResults(resources, pref);
        const filtered = all.filter(resource => matches(resource.name, resource.namespace) && Object.values(resource.filterResult).every(Boolean));
        return {all, filtered};
    };
    const managed = applyFilters(collectManaged(applications));
    const filterOrphans = (data: models.OrphanedResourceTrees) => applyFilters(collectOrphans(applications, managed.all, data, clusters));
    const orphans = trees && filterOrphans(trees);
    const visible = (key: 'all' | 'filtered') => {
        if (!orphans) {
            return managed[key];
        }
        return pref.orphanedResources === 'only' ? orphans[key] : managed[key].concat(orphans[key]);
    };
    return {
        empty: !managed.all.length && !orphans?.all.length,
        filterResults: visible('all'),
        filteredResources: visible('filtered'),
        getOrphanCounts: (preview: models.OrphanedResourceTrees) => {
            const only = (orphans ?? filterOrphans(preview)).filtered.length;
            return {all: managed.filtered.length + only, only};
        }
    };
}

interface ResourcesToolbarProps {
    pref: ResourcesListPreferences & {page: number; search: string};
    ctx: ContextApis;
    healthBarPrefs: HealthStatusBarPreferences;
}

export const ResourcesToolbar: React.FC<ResourcesToolbarProps> = ({pref, ctx, healthBarPrefs}) => {
    const regexInvalid = pref.searchRegex && isInvalidRegex(pref.search);
    const regexToggleClass = `applications-list__regex-toggle argo-button argo-button--base${pref.searchRegex ? '' : '-o'}${
        regexInvalid ? ' applications-list__regex-toggle--invalid' : ''
    }`;

    return (
        <div className='applications-list__toolbar-controls' key='resources-list-tools'>
            <SearchBar
                value={pref.search}
                onChange={value => ctx.navigation.goto('.', {search: value || null}, {replace: true})}
                placeholder={pref.searchRegex ? 'Regex search (e.g. ^foo-.*-prod$)' : 'Search resources...'}
                regexEnabled={pref.searchRegex}
            />
            <Tooltip content={pref.searchRegex ? (regexInvalid ? 'Invalid regex pattern' : 'Regex search enabled, click to switch to plain text') : 'Click to enable regex search'}>
                <button
                    type='button'
                    aria-label='Toggle regex search'
                    aria-pressed={pref.searchRegex}
                    className={regexToggleClass}
                    onClick={() => {
                        services.viewPreferences.updatePreferences({
                            resourcesList: {...pref, searchRegex: !pref.searchRegex}
                        });
                    }}>
                    .*
                </button>
            </Tooltip>
            {pref.view !== ResourcesListViewKey.Summary && (
                <Tooltip content='Toggle Health Status Bar'>
                    <button
                        aria-label='Toggle health status bar'
                        className={`resources-list__accordion argo-button argo-button--base${healthBarPrefs.showHealthStatusBar ? '-o' : ''}`}
                        style={{border: 'none'}}
                        onClick={() => {
                            const showHealthStatusBar = !healthBarPrefs.showHealthStatusBar;
                            services.viewPreferences.updatePreferences({
                                resourcesList: {
                                    ...pref,
                                    statusBarView: {
                                        ...healthBarPrefs,
                                        showHealthStatusBar
                                    }
                                }
                            });
                        }}>
                        <i className={`fas fa-ruler-horizontal`} />
                    </button>
                </Tooltip>
            )}
        </div>
    );
};

const ResourcesViewTypeSwitcher: React.FC<{pref: ResourcesListPreferences & {page: number; search: string}; ctx: ContextApis}> = ({pref, ctx}) => (
    <div className='applications-list__view-type'>
        <i
            className={classNames('fa fa-th-list', {selected: pref.view === ResourcesListViewKey.List}, 'menu_icon')}
            title='List'
            onClick={() => {
                ctx.navigation.goto('.', {view: ResourcesListViewKey.List});
                services.viewPreferences.updatePreferences({
                    resourcesList: {...pref, view: ResourcesListViewKey.List}
                });
            }}
        />
        <i
            className={classNames('fa fa-chart-pie', {selected: pref.view === ResourcesListViewKey.Summary}, 'menu_icon')}
            title='Summary'
            onClick={() => {
                ctx.navigation.goto('.', {view: ResourcesListViewKey.Summary});
                services.viewPreferences.updatePreferences({
                    resourcesList: {...pref, view: ResourcesListViewKey.Summary}
                });
            }}
        />
    </div>
);

export const ResourcesList = (props: RouteComponentProps<{}>) => {
    const query = new URLSearchParams(props.location.search);
    useRefreshClusterList();
    const {data: clusters = []} = useClusterList();

    function onFilterPrefChanged(ctx: ContextApis, newPref: ResourcesListPreferences) {
        services.viewPreferences.updatePreferences({resourcesList: newPref});
        const params = {
            proj: newPref.projectsFilter.join(','),
            sync: newPref.syncFilter.join(','),
            health: newPref.healthFilter.join(','),
            namespace: newPref.namespacesFilter.join(','),
            cluster: newPref.clustersFilter.join(','),
            apiGroup: newPref.apiGroupFilter.join(','),
            kind: newPref.kindFilter.join(','),
            orphaned: newPref.orphanedResources ? String(newPref.orphanedResources) : null
        };
        // Every filter in the sidebar reports its state up when it mounts, so a remount produces one
        // call per filter with nothing changed. Browsers rate limit history updates and Safari throws
        // once the cap is hit, so only navigate when the query string actually changes.
        ctx.navigation.goto('.', params, {replace: true, skipIfUnchanged: true});
    }

    function getPageTitle(view: string) {
        switch (view) {
            case ResourcesListViewKey.List:
                return 'Resources List';
            case ResourcesListViewKey.Summary:
                return 'Resources Summary';
        }
        return '';
    }
    const sidebarTarget = useSidebarTarget();

    return (
        <ClusterCtx.Provider value={true}>
            <KeybindingProvider>
                <Consumer>
                    {ctx => (
                        <ViewPref>
                            {pref => (
                                <Page title={getPageTitle(pref.view)} useTitleOnly={true} toolbar={{breadcrumbs: [{title: 'Resources', path: '/resources'}]}}>
                                    <ResourceLoader pref={pref} appNamespace={query.get('appNamespace')}>
                                        {(applications, trees, orphanedStatus) => {
                                            const healthBarPrefs = pref.statusBarView || ({} as HealthStatusBarPreferences);
                                            const {filteredResources, filterResults, getOrphanCounts, empty} = filterResources(applications, pref, clusters, trees);
                                            // Sorting is driven by the sortable table headers (persisted in view preferences);
                                            // apply it here so the data is already ordered before pagination.
                                            const selectedSort = RESOURCE_SORT_OPTIONS.find(option => option.title === pref.sortTitle) || RESOURCE_SORT_OPTIONS[0];
                                            const sortedResources = [...filteredResources].sort((a, b) => {
                                                const result = selectedSort.compare(a, b);
                                                return pref.sortDirection === 'asc' ? result : -result;
                                            });
                                            return (
                                                <React.Fragment>
                                                    <FlexTopBar
                                                        toolbar={{
                                                            tools: <ResourcesToolbar pref={pref} ctx={ctx} healthBarPrefs={healthBarPrefs} />,
                                                            options: <ResourcesViewTypeSwitcher pref={pref} ctx={ctx} />,
                                                            addAuth: true
                                                        }}
                                                    />
                                                    <div className='resources-list'>
                                                        {(applications.length > 0 || pref.projectsFilter?.length > 0 || pref.orphanedResources) &&
                                                            ReactDOM.createPortal(
                                                                <SidebarFilter
                                                                    apps={filterResults}
                                                                    applications={applications}
                                                                    appNamespace={query.get('appNamespace')}
                                                                    getOrphanCounts={getOrphanCounts}
                                                                    onChange={newPrefs => onFilterPrefChanged(ctx, newPrefs)}
                                                                    pref={pref}
                                                                />,
                                                                sidebarTarget?.current
                                                            )}
                                                        {orphanedStatus ? (
                                                            orphanedStatus
                                                        ) : empty && pref.projectsFilter?.length === 0 ? (
                                                            <EmptyState icon='argo-icon-application'>
                                                                <h4>No resources available to you just yet</h4>
                                                                <h5>Resources from your applications will appear here once they are available</h5>
                                                            </EmptyState>
                                                        ) : (
                                                            <>
                                                                {(pref.view === ResourcesListViewKey.Summary && <ResourcesSummary resources={filteredResources} />) || (
                                                                    <Paginate
                                                                        header={filteredResources.length > 1 && <ResourcesStatusBar resources={filteredResources} />}
                                                                        showHeader={healthBarPrefs.showHealthStatusBar}
                                                                        preferencesKey='resources-list'
                                                                        page={pref.page}
                                                                        emptyState={() => (
                                                                            <EmptyState icon='fa fa-search'>
                                                                                <h4>
                                                                                    {pref.searchRegex && isInvalidRegex(pref.search)
                                                                                        ? 'Invalid regex search pattern'
                                                                                        : 'No matching resources found'}
                                                                                </h4>
                                                                                <h5>
                                                                                    {pref.searchRegex && isInvalidRegex(pref.search) ? (
                                                                                        'Fix the regular expression in the search box to see matching resources'
                                                                                    ) : (
                                                                                        <>
                                                                                            Change filter criteria or&nbsp;
                                                                                            <a
                                                                                                onClick={() => {
                                                                                                    // On a copy: pref is memoized and shared with this render's children.
                                                                                                    const cleared = {...pref};
                                                                                                    ResourcesListPreferences.clearFilters(cleared);
                                                                                                    onFilterPrefChanged(ctx, cleared);
                                                                                                }}>
                                                                                                clear filters
                                                                                            </a>
                                                                                        </>
                                                                                    )}
                                                                                </h5>
                                                                            </EmptyState>
                                                                        )}
                                                                        data={sortedResources}
                                                                        onPageChange={page => ctx.navigation.goto('.', {page})}>
                                                                        {(data, useVirtualScrolling) => (
                                                                            <ResourcesTable
                                                                                resources={data}
                                                                                onOpenDetails={resource => openResourceDetails(ctx, resource)}
                                                                                useVirtualScrolling={useVirtualScrolling}
                                                                                statusBarVisible={healthBarPrefs.showHealthStatusBar}
                                                                            />
                                                                        )}
                                                                    </Paginate>
                                                                )}
                                                            </>
                                                        )}
                                                    </div>
                                                    <Query>{q => <ResourcesDetailsPanel node={q.get('node')} detailsApp={q.get('detailsApp')} />}</Query>
                                                </React.Fragment>
                                            );
                                        }}
                                    </ResourceLoader>
                                </Page>
                            )}
                        </ViewPref>
                    )}
                </Consumer>
            </KeybindingProvider>
        </ClusterCtx.Provider>
    );
};
