import * as React from 'react';
import * as AppUtils from '../../applications/components/utils';
import {ContextApis} from '../../shared/context';
import * as models from '../../shared/models';
import {HealthStatuses} from '../../shared/models';

/** Resources without health status are treated as Healthy (matches application list behavior). */
export function resourceHealthStatus(resource: models.Resource): models.HealthStatusCode {
    return resource.health?.status || HealthStatuses.Healthy;
}

export function resourceHealthState(resource: models.Resource): models.HealthStatus {
    if (resource.health?.status) {
        return resource.health;
    }
    return {status: HealthStatuses.Healthy, message: ''};
}

/** URL of the owning or reporting application. */
export function getManagingApplicationUrl(appName: string, appNamespace: string): string {
    return AppUtils.getAppUrl({
        kind: 'Application',
        metadata: {name: appName, namespace: appNamespace}
    } as models.Application);
}

/** `node` query value for resource details (matches application details list view). */
export function resourceNodeUrl(resource: models.Resource): string {
    return `${AppUtils.nodeKey(resource)}/0`;
}

/** `detailsApp` query value: application namespace/name. */
export function resourceDetailsAppParam(resource: models.Resource): string {
    return `${resource.appNamespace}/${resource.appName}`;
}

export function openResourceDetails(ctx: ContextApis, resource: models.Resource) {
    ctx.navigation.goto(
        '.',
        {
            node: resourceNodeUrl(resource),
            detailsApp: resourceDetailsAppParam(resource)
        },
        {replace: true}
    );
}

/** Open resource details in the application. */
export function openResourceDetailsInApplication(ctx: ContextApis, resource: models.Resource, e?: React.MouseEvent) {
    ctx.navigation.goto(
        getManagingApplicationUrl(resource.appName, resource.appNamespace),
        {node: resourceNodeUrl(resource), ...(resource.orphaned && {orphaned: true})},
        e ? {event: e} : undefined
    );
}

/** `highlight` query value: highlight a resource in list/tree view without opening the details panel. */
export function resourceHighlightUrl(resource: models.Resource): string {
    return resourceNodeUrl(resource);
}

/** Highlight the resource in the application. */
export function navigateToManagingApplication(ctx: ContextApis, resource: models.Resource, e?: React.MouseEvent) {
    ctx.navigation.goto(
        getManagingApplicationUrl(resource.appName, resource.appNamespace),
        {highlight: resourceHighlightUrl(resource), ...(resource.orphaned && {orphaned: true})},
        e ? {event: e} : undefined
    );
}

/** A row/cell link: a real `href` for middle-click / open-in-new-tab plus an SPA `onClick`. */
export interface ResourceLink {
    href: string;
    onClick: (e: React.MouseEvent<HTMLAnchorElement>) => void;
}

/** True for clicks the browser should handle natively on the anchor (new tab / new window). */
function isModifiedClick(e: React.MouseEvent): boolean {
    return e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0;
}

/**
 * Link that opens the resource's details panel on the current Resources page (query params only,
 * same route). The `href` reproduces the current URL so middle-click opens the panel in a new tab.
 */
export function getResourceRowLink(ctx: ContextApis, resource: models.Resource): ResourceLink {
    const params = {node: resourceNodeUrl(resource), detailsApp: resourceDetailsAppParam(resource)};
    const search = new URLSearchParams(window.location.search);
    search.set('node', params.node);
    search.set('detailsApp', params.detailsApp);
    return {
        href: `${window.location.pathname}?${search.toString()}`,
        onClick: (e: React.MouseEvent<HTMLAnchorElement>) => {
            if (isModifiedClick(e)) {
                return;
            }
            e.preventDefault();
            ctx.navigation.goto('.', params, {replace: true});
        }
    };
}

/** Link to the highlighted resource in the application. */
export function getResourceAppLink(ctx: ContextApis, resource: models.Resource): ResourceLink {
    const url = getManagingApplicationUrl(resource.appName, resource.appNamespace);
    const highlight = resourceHighlightUrl(resource);
    return {
        href: `${ctx.baseHref}${url}?highlight=${encodeURIComponent(highlight)}${resource.orphaned ? '&orphaned=true' : ''}`,
        onClick: (e: React.MouseEvent<HTMLAnchorElement>) => {
            if (isModifiedClick(e)) {
                return;
            }
            e.preventDefault();
            ctx.navigation.goto(`/${url}`, {highlight, ...(resource.orphaned && {orphaned: true})});
        }
    };
}
