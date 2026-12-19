import {useQuery} from '@tanstack/react-query';
import {DropDown} from 'argo-ui';
import * as React from 'react';

import {Context} from '../../../shared/context';
import * as models from '../../../shared/models';
import {applicationQueries} from '../../../shared/queries';
import {loadFailed, loading} from '../../../shared/query-client';
import {getAppListLink, getSiblingApplications} from '../utils';

// The list only changes when applications are created or deleted, so keep it across reopening the dropdown.
const STALE_TIME = 30_000;
const MAX_RESULTS = 100; // cap results after filtering to avoid performance issues

function resourceIconClass(objectListKind: string): string {
    return objectListKind === 'applicationset' ? 'argo-icon-applicationset' : 'argo-icon-application';
}

export const ApplicationsDetailsAppDropdown = (props: {
    appName: string;
    objectListKind: string;
    application?: models.Application;
    appLabelKey?: string;
    trackingMethod?: string;
}) => {
    const [opened, setOpened] = React.useState(false);
    const [appFilter, setAppFilter] = React.useState('');
    const ctx = React.useContext(Context);
    const apps = useQuery({...applicationQueries.switcher(props.objectListKind), enabled: opened, staleTime: STALE_TIME});

    return (
        <DropDown
            onOpenStateChange={setOpened}
            isMenu={true}
            anchor={() => (
                <>
                    <i className='fa fa-search' /> <span>{props.appName}</span>
                </>
            )}>
            {opened && (
                <ul>
                    <li className='application-details-app-dropdown__filter'>
                        <span className='application-details-app-dropdown__filter-spacer' aria-hidden='true' />
                        <input
                            className='argo-field'
                            value={appFilter}
                            onChange={e => setAppFilter(e.target.value)}
                            ref={el => {
                                if (el) {
                                    setTimeout(() => {
                                        if (el) {
                                            el.focus();
                                        }
                                    }, 100);
                                }
                            }}
                        />
                    </li>
                    {apps.isError
                        ? loadFailed(apps.refetch)
                        : !apps.data
                          ? loading
                          : (() => {
                                const group = props.application
                                    ? getSiblingApplications(props.application, apps.data.items as models.Application[], props.appLabelKey, props.trackingMethod)
                                    : null;
                                const siblingKeys = new Set((group?.siblings ?? []).map(s => `${s.metadata.namespace}/${s.metadata.name}`));
                                const filteredSiblings = (group?.siblings ?? [])
                                    .filter(s => appFilter.length === 0 || s.metadata.name.toLowerCase().includes(appFilter.toLowerCase()))
                                    .slice(0, MAX_RESULTS);
                                const others = apps.data.items
                                    .filter(app => !siblingKeys.has(`${app.metadata.namespace}/${app.metadata.name}`))
                                    .filter(app => appFilter.length === 0 || app.metadata.name.toLowerCase().includes(appFilter.toLowerCase()))
                                    .slice(0, MAX_RESULTS);
                                return (
                                    <>
                                        {/* The filter input draws its own line, so a divider is only needed when the list starts right below it. */}
                                        {filteredSiblings.length === 0 && others.length > 0 && <li className='application-details-app-dropdown__divider' role='separator' />}
                                        {filteredSiblings.length > 0 && (
                                            <>
                                                <li className='application-details-app-dropdown__section-header'>
                                                    {group.parent.kind === 'ApplicationSet' ? 'IN SET' : 'SAME PARENT'}: {group.parent.name}
                                                </li>
                                                {filteredSiblings.map(sibling => {
                                                    const siblingLink = getAppListLink(ctx, sibling);
                                                    return (
                                                        <li
                                                            className='application-details-app-dropdown__item'
                                                            key={`sibling-${sibling.metadata.namespace}/${sibling.metadata.name}`}>
                                                            <a href={siblingLink.href} onClick={siblingLink.onClick} className='application-details-app-dropdown__link'>
                                                                <i className='icon argo-icon-application resource-icon__font-icon application-details-app-dropdown__resource-icon' />
                                                                <span>
                                                                    {sibling.metadata.name}
                                                                    {sibling.metadata.name === props.appName && ' (current)'}
                                                                </span>
                                                            </a>
                                                        </li>
                                                    );
                                                })}
                                                {others.length > 0 && <li className='application-details-app-dropdown__divider' role='separator' />}
                                            </>
                                        )}
                                        {others.map(app => {
                                            const appLink = getAppListLink(ctx, app);
                                            return (
                                                <li className='application-details-app-dropdown__item' key={app.metadata.name}>
                                                    <a className='application-details-app-dropdown__link' href={appLink.href} onClick={appLink.onClick}>
                                                        <i
                                                            className={`icon ${resourceIconClass(props.objectListKind)} resource-icon__font-icon application-details-app-dropdown__resource-icon`}
                                                        />
                                                        <span>
                                                            {app.metadata.name}
                                                            {app.metadata.name === props.appName && ' (current)'}
                                                        </span>
                                                    </a>
                                                </li>
                                            );
                                        })}
                                    </>
                                );
                            })()}
                </ul>
            )}
        </DropDown>
    );
};
