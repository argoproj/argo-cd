import {useQuery} from '@tanstack/react-query';
import {DropDown} from 'argo-ui';
import * as React from 'react';

import {Context} from '../../../shared/context';
import * as models from '../../../shared/models';
import {applicationQueries} from '../../../shared/queries';
import {loadFailed, loading} from '../../../shared/query-client';
import {getApplicationSetOwnerRef, getAppListLink} from '../utils';

// The list only changes when applications are created or deleted, so keep it across reopening the dropdown.
const STALE_TIME = 30_000;
const MAX_RESULTS = 100; // cap results after filtering to avoid performance issues

function resourceIconClass(objectListKind: string): string {
    return objectListKind === 'applicationset' ? 'argo-icon-applicationset' : 'argo-icon-application';
}

export const ApplicationsDetailsAppDropdown = (props: {appName: string; objectListKind: string; application?: models.Application}) => {
    const [opened, setOpened] = React.useState(false);
    const [appFilter, setAppFilter] = React.useState('');
    const ctx = React.useContext(Context);

    const appSetRef = props.application ? getApplicationSetOwnerRef(props.application) : null;
    const apps = useQuery({...applicationQueries.switcher(props.objectListKind), enabled: opened, staleTime: STALE_TIME});
    const appSet = useQuery({
        ...applicationQueries.appSet(appSetRef?.name, props.application?.metadata.namespace),
        enabled: opened && !!appSetRef,
        staleTime: STALE_TIME
    });
    const siblings = React.useMemo(() => {
        const accessibleKeys = new Set((apps.data?.items ?? []).map(app => `${app.metadata.namespace}/${app.metadata.name}`));
        return appSet.data?.status?.resources?.filter(r => r.kind === 'Application' && accessibleKeys.has(`${r.namespace}/${r.name}`)) ?? [];
    }, [apps.data, appSet.data]);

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
                        : !apps.data || (!!appSetRef && appSet.isPending)
                          ? loading
                          : (() => {
                                const siblingKeys = new Set(siblings.map(s => `${s.namespace}/${s.name}`));
                                const filteredSiblings =
                                    appSetRef && siblings.length > 0
                                        ? siblings.filter(s => appFilter.length === 0 || s.name.toLowerCase().includes(appFilter.toLowerCase())).slice(0, MAX_RESULTS)
                                        : [];
                                return (
                                    <>
                                        {filteredSiblings.length > 0 && (
                                            <>
                                                <li className='application-details-app-dropdown__section-header'>IN SET: {appSetRef.name}</li>
                                                {filteredSiblings.map(sibling => {
                                                    const siblingApp = {kind: sibling.kind, metadata: {name: sibling.name, namespace: sibling.namespace}} as models.Application;
                                                    const siblingLink = getAppListLink(ctx, siblingApp);
                                                    return (
                                                        <li className='application-details-app-dropdown__item' key={`sibling-${sibling.name}`}>
                                                            <a href={siblingLink.href} onClick={siblingLink.onClick} className='application-details-app-dropdown__link'>
                                                                <i className='icon argo-icon-application resource-icon__font-icon application-details-app-dropdown__resource-icon' />
                                                                <span>
                                                                    {sibling.name}
                                                                    {sibling.name === props.appName && ' (current)'}
                                                                </span>
                                                            </a>
                                                        </li>
                                                    );
                                                })}
                                                <li className='application-details-app-dropdown__divider' role='separator' />
                                            </>
                                        )}
                                        {apps.data.items
                                            .filter(app => !siblingKeys.has(`${app.metadata.namespace}/${app.metadata.name}`))
                                            .filter(app => appFilter.length === 0 || app.metadata.name.toLowerCase().includes(appFilter.toLowerCase()))
                                            .slice(0, MAX_RESULTS)
                                            .map(app => {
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
