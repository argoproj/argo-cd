import {useQuery} from '@tanstack/react-query';
import {useData} from 'argo-ui/v2';
import {minimatch} from 'minimatch';
import * as React from 'react';
import {COLORS} from '../../../shared/components/colors';
import {Application, HealthStatusCode, HealthStatuses, OrphanedResourceTrees, Resource, SyncStatusCode, SyncStatuses} from '../../../shared/models';
import {applicationQueries} from '../../../shared/queries';
import {ResourcesListPreferences, services} from '../../../shared/services';
import {getResourceClusterLabel} from '../../../shared/utils';
import {resourceHealthStatus} from '../utils';
import {Filter, FiltersGroup} from '../../../applications/components/filter/filter';
import {ComparisonStatusIcon, HealthStatusIcon} from '../../../applications/components/utils';
import {resources} from '../../../applications/components/resources';

/** Sentinel namespace filter value for resources without a namespace (cluster-scoped). */
export const CLUSTER_SCOPED_NAMESPACE_FILTER = '<cluster-scoped>';

function isClusterScopedResource(namespace: string | undefined): boolean {
    return !namespace;
}

function matchesNamespaceFilter(namespace: string | undefined, namespacesFilter: string[]): boolean {
    return namespacesFilter.some(ns => {
        if (ns === CLUSTER_SCOPED_NAMESPACE_FILTER) {
            return isClusterScopedResource(namespace);
        }
        return !!namespace && minimatch(namespace, ns);
    });
}

/** Sentinel API group filter value for resources in the core API group (empty group). */
export const CORE_API_GROUP_FILTER = '<core>';

function isCoreApiGroupResource(group: string | undefined): boolean {
    return !group;
}

function matchesApiGroupFilter(group: string | undefined, apiGroupFilter: string[]): boolean {
    return apiGroupFilter.some(g => (g === CORE_API_GROUP_FILTER ? isCoreApiGroupResource(group) : g === group));
}

export interface FilterResult {
    sync: boolean;
    health: boolean;
    namespaces: boolean;
    clusters: boolean;
    apiGroup: boolean;
    kind: boolean;
}

export interface FilteredResource extends Resource {
    filterResult: FilterResult;
}

export function getFilterResults(resources: Resource[], pref: ResourcesListPreferences): FilteredResource[] {
    return resources.map(app => ({
        ...app,
        filterResult: {
            sync: pref.syncFilter.length === 0 || pref.syncFilter.includes(app.status),
            health: pref.healthFilter.length === 0 || pref.healthFilter.includes(resourceHealthStatus(app)),
            namespaces: pref.namespacesFilter.length === 0 || matchesNamespaceFilter(app.namespace, pref.namespacesFilter),
            clusters:
                pref.clustersFilter.length === 0 ||
                pref.clustersFilter.some(filterString => {
                    const match = filterString.match('^(.*) [(](http.*)[)]$');
                    if (match?.length === 3) {
                        const [, name, url] = match;
                        return url === app.clusterServer || name === app.clusterName;
                    } else {
                        const inputMatch = filterString.match('^http.*$');
                        return (inputMatch && inputMatch[0] === app.clusterServer) || (app.clusterName && minimatch(app.clusterName, filterString));
                    }
                }),
            apiGroup: pref.apiGroupFilter.length === 0 || matchesApiGroupFilter(app.group, pref.apiGroupFilter),
            kind: pref.kindFilter.length === 0 || pref.kindFilter.includes(app.kind)
        }
    }));
}

const optionsFrom = (options: string[], filter: string[]) => {
    return options
        .filter(s => filter.indexOf(s) === -1)
        .map(item => {
            return {label: item};
        });
};

interface ResourcesFilterProps {
    apps: FilteredResource[];
    applications: Application[];
    appNamespace?: string;
    getOrphanCounts: (trees: OrphanedResourceTrees) => {all: number; only: number};
    pref: ResourcesListPreferences;
    onChange: (newPrefs: ResourcesListPreferences) => void;
    children?: React.ReactNode;
    collapsed?: boolean;
}

const getCounts = (apps: FilteredResource[], filterType: keyof FilterResult, filter: (app: Resource) => string, init?: string[]) => {
    const map = new Map<string, number>();
    if (init) {
        init.forEach(key => map.set(key, 0));
    }
    // filter out all apps that does not match other filters and ignore this filter result
    apps.filter(app => filter(app) && Object.keys(app.filterResult).every((key: keyof FilterResult) => key === filterType || app.filterResult[key])).forEach(app =>
        map.set(filter(app), (map.get(filter(app)) || 0) + 1)
    );
    return map;
};

const getOptions = (apps: FilteredResource[], filterType: keyof FilterResult, filter: (app: Resource) => string, keys: string[], getIcon?: (k: string) => React.ReactNode) => {
    const counts = getCounts(apps, filterType, filter, keys);
    return keys.map(k => {
        return {
            label: k,
            icon: getIcon && getIcon(k),
            count: counts.get(k)
        };
    });
};

const SyncFilter = (props: ResourcesFilterProps) => (
    <Filter
        label='SYNC STATUS'
        selected={props.pref.syncFilter}
        setSelected={s => props.onChange({...props.pref, syncFilter: s})}
        options={getOptions(
            props.apps,
            'sync',
            app => app.status,
            Object.keys(SyncStatuses),
            s => (
                <ComparisonStatusIcon status={s as SyncStatusCode} noSpin={true} />
            )
        )}
    />
);

const HealthFilter = (props: ResourcesFilterProps) => (
    <Filter
        label='HEALTH STATUS'
        selected={props.pref.healthFilter}
        setSelected={s => props.onChange({...props.pref, healthFilter: s})}
        options={getOptions(
            props.apps,
            'health',
            app => resourceHealthStatus(app),
            Object.keys(HealthStatuses),
            s => (
                <HealthStatusIcon state={{status: s as HealthStatusCode, message: ''}} noSpin={true} />
            )
        )}
    />
);

const INCLUDE_ORPHANED = 'Include';
const ORPHANED_ONLY = 'Only';
const orphanCount = (count?: number) => (count >= 100_000 ? <small>{count}</small> : count);

const OrphanedFilter = ({pref, onChange, appNamespace, applications, getOrphanCounts}: ResourcesFilterProps) => {
    const mode = pref.orphanedResources ?? false;
    const [collapsed, setCollapsed] = React.useState(!mode);
    if (mode && collapsed) {
        setCollapsed(false);
    }
    const trees = useQuery({...applicationQueries.orphanedResources(pref.projectsFilter, appNamespace, applications), enabled: !collapsed && !mode});
    const counts = !collapsed && trees.data ? getOrphanCounts(trees.data) : undefined;
    return (
        <Filter
            key={String(mode)}
            label='ORPHANED'
            collapsed={collapsed}
            onCollapsedChange={setCollapsed}
            loading={trees.isPending}
            error={trees.isError && !trees.data}
            retry={() => trees.refetch()}
            radio={true}
            selected={mode === 'only' ? [ORPHANED_ONLY] : mode ? [INCLUDE_ORPHANED] : []}
            setSelected={([option]) => {
                const orphanedResources = option === ORPHANED_ONLY ? 'only' : option === INCLUDE_ORPHANED;
                if (orphanedResources !== mode) {
                    onChange({...pref, orphanedResources});
                }
            }}
            options={[
                {
                    label: INCLUDE_ORPHANED,
                    tooltip: 'Show managed and orphaned resources',
                    icon: <i className='fa fa-layer-group' style={{color: COLORS.sync.synced}} />,
                    count: orphanCount(counts?.all)
                },
                {
                    label: ORPHANED_ONLY,
                    tooltip: 'Show only orphaned resources',
                    icon: <i className='fa fa-link-slash' style={{color: COLORS.sync.out_of_sync}} />,
                    count: orphanCount(counts?.only)
                }
            ]}
        />
    );
};

const ProjectScopedFilters = (props: ResourcesFilterProps) => {
    const [projects, loading, error] = useData(
        () => services.projects.list('items.metadata.name', 'items.spec.orphanedResources'),
        null,
        () => null
    );
    const projectOptions = (projects || []).map(proj => {
        return {label: proj.metadata.name};
    });
    const monitored = projects?.some(
        project => project.spec?.orphanedResources != null && (!props.pref.projectsFilter.length || props.pref.projectsFilter.includes(project.metadata.name))
    );
    // Project metadata may be unavailable even for readable applications without managed rows.
    const knownProjects = new Set(projectOptions.map(option => option.label));
    const unknownProject = !loading && props.applications.some(app => !knownProjects.has(app.spec.project || 'default'));
    return (
        <>
            <Filter
                label='PROJECTS'
                selected={props.pref.projectsFilter}
                setSelected={s => props.onChange({...props.pref, projectsFilter: s})}
                field={true}
                options={projectOptions}
                error={error.state}
                retry={error.retry}
                loading={loading}
            />
            {props.children}
            {(monitored || unknownProject || props.pref.orphanedResources) && <OrphanedFilter {...props} />}
        </>
    );
};

const ClusterFilter = (props: ResourcesFilterProps) => {
    const [clusters, loading, error] = useData(() => services.clusters.list());
    const clusterOptions = optionsFrom(Array.from(new Set(props.apps.map(app => getResourceClusterLabel(app, clusters)).filter(item => !!item))), props.pref.clustersFilter);

    return (
        <Filter
            label='CLUSTERS'
            selected={props.pref.clustersFilter}
            setSelected={s => props.onChange({...props.pref, clustersFilter: s})}
            field={true}
            options={clusterOptions}
            error={error.state}
            retry={error.retry}
            loading={loading}
        />
    );
};

const NamespaceFilter = (props: ResourcesFilterProps) => {
    const hasClusterScoped = props.apps.some(app => isClusterScopedResource(app.namespace));
    const namespaces = Array.from(new Set(props.apps.map(app => app.namespace).filter(item => !!item)));
    const namespaceOptions = [
        ...(hasClusterScoped && props.pref.namespacesFilter.indexOf(CLUSTER_SCOPED_NAMESPACE_FILTER) === -1 ? [{label: CLUSTER_SCOPED_NAMESPACE_FILTER}] : []),
        ...namespaces.filter(ns => props.pref.namespacesFilter.indexOf(ns) === -1).map(item => ({label: item}))
    ];
    return (
        <Filter
            label='NAMESPACES'
            selected={props.pref.namespacesFilter}
            setSelected={s => props.onChange({...props.pref, namespacesFilter: s})}
            field={true}
            options={namespaceOptions}
        />
    );
};

const ApiGroupFilter = (props: ResourcesFilterProps) => {
    const hasCoreGroup = props.apps.some(app => isCoreApiGroupResource(app.group));
    const apiGroupOptions = [
        ...(hasCoreGroup && props.pref.apiGroupFilter.indexOf(CORE_API_GROUP_FILTER) === -1 ? [{label: CORE_API_GROUP_FILTER}] : []),
        ...optionsFrom(Array.from(new Set(props.apps.map(app => app.group).filter(item => !!item))), props.pref.apiGroupFilter)
    ];
    return (
        <Filter
            label='API GROUPS'
            selected={props.pref.apiGroupFilter}
            setSelected={s => props.onChange({...props.pref, apiGroupFilter: s})}
            field={true}
            options={apiGroupOptions}
        />
    );
};

const KindFilter = (props: ResourcesFilterProps) => {
    const kindOptions = optionsFrom(Array.from(new Set(props.apps.map(app => app.kind).filter(item => !!item))), props.pref.kindFilter);
    return (
        <Filter
            label='KINDS'
            selected={props.pref.kindFilter}
            setSelected={s => props.onChange({...props.pref, kindFilter: s})}
            field={true}
            options={kindOptions}
            abbreviations={resources}
        />
    );
};

export const ResourcesFilter = (props: ResourcesFilterProps) => {
    const appliedFilter = [
        ...(props.pref.syncFilter || []),
        ...(props.pref.healthFilter || []),
        ...(props.pref.projectsFilter || []),
        ...(props.pref.clustersFilter || []),
        ...(props.pref.namespacesFilter || []),
        ...(props.pref.apiGroupFilter || []),
        ...(props.pref.kindFilter || []),
        ...(props.pref.orphanedResources ? ['orphaned'] : [])
    ];

    const onClearFilter = () => {
        const newPref: ResourcesListPreferences = {...props.pref};
        ResourcesListPreferences.clearFilters(newPref);
        props.onChange(newPref);
    };

    return (
        <FiltersGroup title='Resources filters' content={props.children} appliedFilter={appliedFilter} onClearFilter={onClearFilter} collapsed={props.collapsed}>
            <HealthFilter {...props} />
            <SyncFilter {...props} />
            <ProjectScopedFilters {...props}>
                <ClusterFilter {...props} />
                <NamespaceFilter {...props} />
                <ApiGroupFilter {...props} />
                <KindFilter {...props} />
            </ProjectScopedFilters>
        </FiltersGroup>
    );
};
