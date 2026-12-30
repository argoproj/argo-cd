import {useQuery} from '@tanstack/react-query';
import {DropDownMenu, FormApi} from 'argo-ui';
import * as React from 'react';
import * as models from '../../../shared/models';
import {repoQueries} from '../../../shared/queries';
import {ApplicationParameters} from '../application-parameters/application-parameters';
import {APP_SOURCE_TYPES, getConfiguredSourceType, isRefOnlySource, normalizeTypeFieldsForSource, sourceKeyForTypeOverride} from '../shared/app-source-edit';

const DEFAULT_REPO_APP_DETAILS: models.RepoAppDetails = {
    type: 'Directory',
    path: '',
    directory: {}
};

export const CreatePanelSourceTypeParameters = (props: {formApi: FormApi; sourceIndex: number}) => {
    const [explicitPathType, setExplicitPathType] = React.useState<{sourceKey: string; type: models.AppSourceType}>(null);
    const formApp = props.formApi.getFormState().values as models.Application;
    const src = formApp.spec.sources?.[props.sourceIndex];
    const qeN = props.sourceIndex + 1;
    const refOnly = isRefOnlySource(src);
    const canDiscover = !refOnly && Boolean(src?.repoURL && src?.targetRevision && (src?.path || src?.chart));
    const discoverySource: models.ApplicationSource = {
        repoURL: src?.repoURL ?? '',
        path: src?.path,
        chart: src?.chart,
        targetRevision: src?.targetRevision
    };
    const detailsQuery = useQuery({
        ...repoQueries.appDetails(discoverySource, formApp.metadata.name, formApp.spec.project, 0, 0),
        enabled: canDiscover
    });

    if (refOnly) {
        return null;
    }

    if (canDiscover && detailsQuery.isPending) {
        return null;
    }

    const details = canDiscover ? (detailsQuery.data ?? DEFAULT_REPO_APP_DETAILS) : DEFAULT_REPO_APP_DETAILS;
    const sourceKey = sourceKeyForTypeOverride(src);
    const type = (explicitPathType && explicitPathType.sourceKey === sourceKey && explicitPathType.type) || getConfiguredSourceType(src) || details.type;
    let d = details;
    if (d.type !== type) {
        switch (type) {
            case 'Helm':
                d = {
                    type,
                    path: d.path,
                    helm: {name: '', valueFiles: [], path: '', parameters: [], fileParameters: []}
                };
                break;
            case 'Kustomize':
                d = {type, path: d.path, kustomize: {path: ''}};
                break;
            case 'Plugin':
                d = {type, path: d.path, plugin: {name: '', env: []}};
                break;
            default:
                d = {type, path: d.path, directory: {}};
                break;
        }
    }

    return (
        <React.Fragment>
            <DropDownMenu
                anchor={() => (
                    <p>
                        {type} <i className='fa fa-caret-down' />
                    </p>
                )}
                qeId={`application-create-dropdown-source-${qeN}`}
                items={APP_SOURCE_TYPES.map(item => ({
                    title: item.type,
                    action: () => {
                        setExplicitPathType({type: item.type, sourceKey});
                        normalizeTypeFieldsForSource(props.formApi, item.type, props.sourceIndex);
                    }
                }))}
            />
            <ApplicationParameters
                noReadonlyMode={true}
                application={formApp}
                details={d}
                multiSourceIndex={props.sourceIndex}
                save={async updatedApp => {
                    props.formApi.setAllValues(updatedApp);
                }}
            />
        </React.Fragment>
    );
};
