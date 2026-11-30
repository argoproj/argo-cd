import * as React from 'react';

import {RouteComponentProps} from 'react-router-dom';
import {lazyWithBoundary} from '../../../shared/components/lazy-with-boundary';
import {useSearchParams} from '../../../shared/hooks/query';
import {useDocumentTitle} from '../../../shared/hooks/use-document-title';
import './application-fullscreen-logs.scss';

const PodsLogsViewer = lazyWithBoundary(
    React.lazy(() => import(/* webpackChunkName: "pod-logs" */ '../pod-logs-viewer/pod-logs-viewer').then(m => ({default: m.PodsLogsViewer}))),
    'Failed to load logs viewer. Please reload and try again.'
);

export const ApplicationFullscreenLogs = (props: RouteComponentProps<{name: string; appnamespace: string; container: string; namespace: string}>) => {
    const query = useSearchParams();

    const podName = query.get('podName');
    const name = query.get('name');
    const group = query.get('group');
    const kind = query.get('kind');
    const title = `${podName || `${group}/${kind}/${name}`}:${props.match.params.container}`;
    const fullscreen = true;
    useDocumentTitle(`${title} - Argo CD`);
    return (
        <div className='application-fullscreen-logs'>
            <h4 style={{fontSize: '18px', textAlign: 'center'}}>{title}</h4>
            <PodsLogsViewer
                applicationName={props.match.params.name}
                applicationNamespace={props.match.params.appnamespace}
                containerName={props.match.params.container}
                namespace={props.match.params.namespace}
                group={group}
                kind={kind}
                name={name}
                podName={podName}
                fullscreen={fullscreen}
            />
        </div>
    );
};
