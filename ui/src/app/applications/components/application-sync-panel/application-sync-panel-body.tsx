import {Checkbox, ErrorNotification, FormField, NotificationType, Tooltip} from 'argo-ui';
import * as React from 'react';
import {Form, FormApi, Text} from 'argo-ui';

import {ARGO_WARNING_COLOR} from '../../../shared/components';
import {Consumer} from '../../../shared/context';
import * as models from '../../../shared/models';
import {services} from '../../../shared/services';
import {ApplicationRetryOptions} from '../application-retry-options/application-retry-options';
import {
    ApplicationManualSyncFlags,
    ApplicationSyncOptions,
    FORCE_WARNING,
    SyncFlags,
    REPLACE_WARNING,
    PRUNE_ALL_WARNING,
    PRUNE_SOME_WARNING
} from '../application-sync-options/application-sync-options';
import {ComparisonStatusIcon, getAppDefaultSource, nodeKey} from '../utils';
import {ApplicationSyncPanelKindFilter} from './application-sync-panel-kind-filter';
import {getKindCounts, isVisible, selectionForLink} from './application-sync-panel-utils';

export const ApplicationSyncPanelBody = ({
    application,
    selectedResource,
    hide,
    getApi,
    setPending
}: {
    application: models.Application;
    selectedResource: string;
    hide: () => any;
    getApi: (api: FormApi) => void;
    setPending: (pending: boolean) => void;
}) => {
    const appResources = ((application && selectedResource && application.status && application.status.resources) || [])
        .filter(item => !item.hook)
        .sort((first, second) => nodeKey(first).localeCompare(nodeKey(second), undefined, {numeric: true}));
    const resourceKeys = appResources.map(nodeKey);
    const selectAll = !resourceKeys.includes(selectedResource);
    // Keep form values tied to resource identities across application refreshes.
    const keyedSelection = (selection: boolean[]) => Object.fromEntries(resourceKeys.map((key, i) => [key, selection[i]]));
    const syncStrategy = {} as models.SyncStrategy;
    const source = getAppDefaultSource(application);
    const [kindFilter, setKindFilter] = React.useState<string[]>([]);
    const kindCounts = getKindCounts(appResources);
    // Ignore kinds that left the app while the panel was open (for example after a prune), so a stale choice cannot hide every row.
    const activeKinds = kindFilter.filter(kind => kindCounts.some(count => count.kind === kind));

    return (
        <Consumer>
            {ctx => (
                <Form
                    defaultValues={{
                        revision: new URLSearchParams(ctx.history.location.search).get('revision') || source.targetRevision || 'HEAD',
                        resources: keyedSelection(resourceKeys.map(key => selectAll || key === selectedResource)),
                        syncOptions: application.spec.syncPolicy ? application.spec.syncPolicy.syncOptions : [],
                        message: '',
                        // Only pre-fill from manualDefaults when that field is set; otherwise keep
                        // legacy unchecked defaults so behavior matches apps without the field.
                        ...(application.spec.syncPolicy?.manualDefaults
                            ? {
                                  syncFlags: {
                                      Prune: application.spec.syncPolicy.manualDefaults.prune ?? true,
                                      DryRun: !!application.spec.syncPolicy.manualDefaults.dryRun,
                                      ApplyOnly: !!application.spec.syncPolicy.manualDefaults.applyOnly,
                                      Force: !!application.spec.syncPolicy.manualDefaults.force
                                  }
                              }
                            : {})
                    }}
                    validateError={values => ({
                        resources: !resourceKeys.some(key => values.resources[key]) && 'Select at least one resource'
                    })}
                    onSubmit={async (params: any) => {
                        setPending(true);
                        let selectedResources = appResources.filter(resource => params.resources[nodeKey(resource)]);
                        const allResourcesAreSelected = selectedResources.length === appResources.length;
                        const syncFlags = {...params.syncFlags} as SyncFlags;

                        const resourcesToPrune = selectedResources.filter(resource => resource?.requiresPruning);
                        const allRequirePruning = resourcesToPrune.length === selectedResources.length;
                        const anyRequirePruning = resourcesToPrune.length > 0;
                        const warnAgainstPruneAll = allRequirePruning && allResourcesAreSelected;

                        if (syncFlags.Prune) {
                            if (warnAgainstPruneAll) {
                                const confirmed = await ctx.popup.prompt(
                                    'Prune all resources?',
                                    api => (
                                        <div>
                                            <p>{PRUNE_ALL_WARNING}</p>
                                            <p>
                                                <strong>Resources to be deleted ({resourcesToPrune.length}):</strong>
                                            </p>
                                            <ul style={{maxHeight: '200px', overflowY: 'auto', marginBottom: '1em'}}>
                                                {resourcesToPrune.map(resource => (
                                                    <li key={nodeKey(resource)}>
                                                        {resource.kind}/{resource.name}
                                                        {resource.namespace && ` (${resource.namespace})`}
                                                    </li>
                                                ))}
                                            </ul>
                                            <div className='argo-form-row'>
                                                <FormField
                                                    label="Please type 'prune' to confirm this action"
                                                    formApi={api}
                                                    field='confirmText'
                                                    qeId='prune-all-field-confirmation'
                                                    component={Text}
                                                />
                                            </div>
                                        </div>
                                    ),
                                    {
                                        validate: vals => ({
                                            confirmText: vals.confirmText !== 'prune' && "Type 'prune' to confirm"
                                        }),
                                        submit: async (vals, _, close) => {
                                            close();
                                        }
                                    },
                                    {name: 'argo-icon-warning', color: 'warning'},
                                    'yellow'
                                );
                                if (!confirmed) {
                                    setPending(false);
                                    return;
                                }
                            } else if (anyRequirePruning && !warnAgainstPruneAll) {
                                const confirmed = await ctx.popup.prompt(
                                    'Prune resources?',
                                    api => (
                                        <div>
                                            <p>{PRUNE_SOME_WARNING}</p>
                                            <p>
                                                <strong>Resources to be deleted ({resourcesToPrune.length}):</strong>
                                            </p>
                                            <ul style={{maxHeight: '200px', overflowY: 'auto', marginBottom: '1em'}}>
                                                {resourcesToPrune.map(resource => (
                                                    <li key={nodeKey(resource)}>
                                                        {resource.kind}/{resource.name}
                                                        {resource.namespace && ` (${resource.namespace})`}
                                                    </li>
                                                ))}
                                            </ul>
                                            <div className='argo-form-row'>
                                                <FormField
                                                    label="Please type 'prune' to confirm this action"
                                                    formApi={api}
                                                    field='confirmText'
                                                    qeId='prune-some-field-confirmation'
                                                    component={Text}
                                                />
                                            </div>
                                        </div>
                                    ),
                                    {
                                        validate: vals => ({
                                            confirmText: vals.confirmText !== 'prune' && "Type 'prune' to confirm"
                                        }),
                                        submit: async (vals, _, close) => {
                                            close();
                                        }
                                    },
                                    {name: 'argo-icon-warning', color: 'warning'},
                                    'yellow'
                                );
                                if (!confirmed) {
                                    setPending(false);
                                    return;
                                }
                            }
                        }
                        const replace = params.syncOptions?.findIndex((opt: string) => opt === 'Replace=true') > -1;
                        if (replace) {
                            const confirmed = await ctx.popup.prompt(
                                'Synchronize using replace?',
                                api => (
                                    <div>
                                        <div>{REPLACE_WARNING}</div>
                                        <p>
                                            Are you sure you want to <strong>delete and recreate {selectedResources?.length || 0} resources</strong>?
                                        </p>
                                        <div className='argo-form-row'>
                                            <FormField
                                                label="Please type 'replace' to confirm this action"
                                                formApi={api}
                                                field='confirmText'
                                                qeId='replace-field-confirmation'
                                                component={Text}
                                            />
                                        </div>
                                    </div>
                                ),
                                {
                                    validate: vals => ({
                                        confirmText: vals.confirmText !== 'replace' && "Type 'replace' to confirm"
                                    }),
                                    submit: async (vals, _, close) => {
                                        close();
                                    }
                                },
                                {name: 'argo-icon-warning', color: 'warning'},
                                'yellow'
                            );
                            if (!confirmed) {
                                setPending(false);
                                return;
                            }
                        }
                        if (allResourcesAreSelected) {
                            selectedResources = null;
                        }

                        const force = syncFlags.Force || false;

                        if (syncFlags.ApplyOnly) {
                            syncStrategy.apply = {force};
                        } else {
                            syncStrategy.hook = {force};
                        }
                        if (force) {
                            const confirmed = await ctx.popup.confirm('Synchronize with force?', () => (
                                <div>
                                    <i className='fa fa-exclamation-triangle' style={{color: ARGO_WARNING_COLOR}} /> {FORCE_WARNING} Are you sure you want to continue?
                                </div>
                            ));
                            if (!confirmed) {
                                setPending(false);
                                return;
                            }
                        }

                        try {
                            await services.applications.sync(
                                application.metadata.name,
                                application.metadata.namespace,
                                params.revision,
                                syncFlags.Prune || false,
                                syncFlags.DryRun || false,
                                syncStrategy,
                                selectedResources,
                                params.syncOptions,
                                params.retryStrategy,
                                params.message
                            );
                            hide();
                        } catch (e) {
                            ctx.notifications.show({
                                content: <ErrorNotification title='Unable to sync' e={e} />,
                                type: NotificationType.Error
                            });
                        } finally {
                            setPending(false);
                        }
                    }}
                    getApi={getApi}>
                    {formApi => {
                        const selection = resourceKeys.map(key => !!formApi.values.resources[key]);
                        const setSelection = (next: boolean[]) => formApi.setValue('resources', keyedSelection(next));
                        return (
                            <form role='form' className='width-control' onSubmit={formApi.submitForm}>
                                <h6>
                                    Synchronizing application manifests from <a href={source.repoURL}>{source.repoURL}</a>
                                </h6>
                                <div className='argo-form-row'>
                                    <FormField formApi={formApi} label='Revision' field='revision' component={Text} />
                                </div>

                                <div className='argo-form-row'>
                                    <FormField formApi={formApi} label='Sync description (optional)' field='message' component={Text} />
                                </div>

                                <div className='argo-form-row'>
                                    <div style={{marginBottom: '1em'}}>
                                        <FormField formApi={formApi} field='syncFlags' component={ApplicationManualSyncFlags} />
                                    </div>
                                    <div style={{marginBottom: '1em'}}>
                                        <label>Sync Options</label>
                                        <ApplicationSyncOptions
                                            options={formApi.values.syncOptions}
                                            onChanged={opts => {
                                                formApi.setTouched('syncOptions', true);
                                                formApi.setValue('syncOptions', opts);
                                            }}
                                            id='application-sync-panel'
                                        />
                                    </div>

                                    <ApplicationRetryOptions
                                        id='application-sync-panel'
                                        formApi={formApi}
                                        initValues={application.spec.syncPolicy ? application.spec.syncPolicy.retry : null}
                                    />

                                    <label>Synchronize resources:</label>
                                    <div style={{float: 'right'}}>
                                        <a onClick={() => setSelection(selectionForLink(appResources, selection, activeKinds, 'all'))}>all</a> /{' '}
                                        <a onClick={() => setSelection(selectionForLink(appResources, selection, activeKinds, 'outOfSync'))}>out of sync</a> /{' '}
                                        <a onClick={() => setSelection(selectionForLink(appResources, selection, activeKinds, 'none'))}>none</a>
                                    </div>
                                    <ApplicationSyncPanelKindFilter
                                        resources={appResources}
                                        selection={selection}
                                        kindCounts={kindCounts}
                                        kinds={activeKinds}
                                        onKindsChange={setKindFilter}
                                        onSelectionChange={setSelection}
                                    />
                                    <div className='application-details__warning'>
                                        {!selection.every(Boolean) && <div>WARNING: partial synchronization is not recorded in history</div>}
                                    </div>
                                    <div>
                                        {appResources.map((item, i) => {
                                            if (!isVisible(item, activeKinds)) {
                                                return null;
                                            }
                                            const resKey = resourceKeys[i];
                                            const contentStart = resKey.substr(0, Math.floor(resKey.length / 2));
                                            let contentEnd = resKey.substr(-Math.floor(resKey.length / 2));
                                            // We want the ellipsis to be in the middle of our text, so we use RTL layout to put it there.
                                            // Unfortunately, strong LTR characters get jumbled around, so make sure that the last character isn't strong.
                                            const firstLetter = /[a-z]/i.exec(contentEnd);
                                            if (firstLetter) {
                                                contentEnd = contentEnd.slice(firstLetter.index);
                                            }
                                            const isLongLabel = resKey.length > 68;
                                            return (
                                                <div key={resKey} className='application-sync-panel__resource'>
                                                    <Checkbox
                                                        id={resKey}
                                                        checked={selection[i]}
                                                        onChange={checked => formApi.setValue('resources', {...formApi.values.resources, [resKey]: checked})}
                                                    />
                                                    <Tooltip content={<div style={{wordBreak: 'break-all'}}>{resKey}</div>}>
                                                        <div className='container'>
                                                            {isLongLabel ? (
                                                                <label htmlFor={resKey} content-start={contentStart} content-end={contentEnd} />
                                                            ) : (
                                                                <label htmlFor={resKey}>{resKey}</label>
                                                            )}
                                                        </div>
                                                    </Tooltip>
                                                    <ComparisonStatusIcon status={item.status} resource={item} />
                                                </div>
                                            );
                                        })}
                                        {formApi.errors.resources && <div className='argo-form-row__error-msg'>{formApi.errors.resources}</div>}
                                    </div>
                                </div>
                            </form>
                        );
                    }}
                </Form>
            )}
        </Consumer>
    );
};
