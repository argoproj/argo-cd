import {Checkbox, ErrorNotification, Form, FormApi, FormField, FormFunctionProps, NotificationType, SlidingPanel} from 'argo-ui';
import * as React from 'react';
import {ARGO_WARNING_COLOR, ProgressPopup, Spinner} from '../../../shared/components';
import {Consumer} from '../../../shared/context';
import * as models from '../../../shared/models';
import {services} from '../../../shared/services';
import {ApplicationRetryOptions} from '../../../applications/components/application-retry-options/application-retry-options';
import {ApplicationManualSyncFlags, ApplicationSyncOptions, FORCE_WARNING} from '../../../applications/components/application-sync-options/application-sync-options';
import {resolveBulkSyncFlags, SyncFlagValues} from '../../../applications/components/applications-sync-panel/resolve-bulk-sync-flags';
import {ComparisonStatusIcon, HealthStatusIcon} from '../../../applications/components/utils';
import {resourceHealthState} from '../utils';
import {groupResourcesByApp, resourceRowKey} from './resources-bulk-sync';

interface Progress {
    percentage: number;
    title: string;
}

// Selected rows are tracked by key, not list index: the list is updated live while the panel is open.
const ResourceSelector = ({resources, formApi}: {resources: models.Resource[]; formApi: FormFunctionProps}) => {
    const selected = new Set<string>(formApi.values.selectedResources || []);
    const setSelected = (keys: string[]) => formApi.setValue('selectedResources', keys);
    const toggle = (key: string, checked: boolean) => {
        const current: string[] = (formApi.getFormState().values.selectedResources || []).filter((item: string) => item !== key);
        setSelected(checked ? [...current, key] : current);
    };
    return (
        <>
            <label>
                Resources (<a onClick={() => setSelected(resources.map(resourceRowKey))}>all</a>/
                <a onClick={() => setSelected(resources.filter(res => res.status === models.SyncStatuses.OutOfSync).map(resourceRowKey))}>out of sync</a>/
                <a onClick={() => setSelected([])}>none</a>
                ):
            </label>
            <div style={{marginTop: '0.4em'}}>
                {resources.map(resource => {
                    const key = resourceRowKey(resource);
                    return (
                        <label key={key} style={{marginTop: '0.5em', cursor: 'pointer'}}>
                            <Checkbox checked={selected.has(key)} onChange={checked => toggle(key, checked)} />
                            &nbsp;{resource.kind}/{resource.name}&nbsp;
                            <span style={{color: '#6d7f8b'}}>
                                ({resource.namespace ? `${resource.namespace}, ` : ''}app {resource.appName})
                            </span>
                            &nbsp;
                            <ComparisonStatusIcon status={resource.status} resource={resource} />
                            &nbsp;
                            <HealthStatusIcon state={resourceHealthState(resource)} />
                            <br />
                        </label>
                    );
                })}
            </div>
        </>
    );
};

const ResourcesSyncPanelBody = ({
    resources,
    apps,
    getApi,
    setPending
}: {
    resources: models.Resource[];
    apps: models.Application[];
    getApi: (api: FormApi) => void;
    setPending: (pending: boolean) => void;
}) => {
    const [progress, setProgress] = React.useState<Progress>(null);
    // A selective sync never runs hooks, so hook resources cannot be selected.
    const syncableResources = resources.filter(resource => !resource.hook);
    return (
        <Consumer>
            {ctx => (
                <Form
                    defaultValues={{syncFlags: [], selectedResources: []}}
                    onSubmit={async (params: any) => {
                        setPending(true);
                        const selectedKeys = new Set<string>(params.selectedResources || []);
                        const selected = syncableResources.filter(resource => selectedKeys.has(resourceRowKey(resource)));
                        if (selected.length === 0) {
                            ctx.notifications.show({content: 'No resources selected', type: NotificationType.Error});
                            setPending(false);
                            return;
                        }

                        // One sync request per owning app. Flags the user left untouched fall back to
                        // that app's manualDefaults, as in the Sync Apps panel.
                        const syncFlags = {...params.syncFlags} as SyncFlagValues;
                        const requests = groupResourcesByApp(selected).map(group => {
                            const app = apps.find(item => item.metadata.name === group.appName && item.metadata.namespace === group.appNamespace);
                            // The app may have been deleted since the list loaded; its sync then fails and is reported below.
                            return {group, flags: resolveBulkSyncFlags(syncFlags, app || ({spec: {}} as models.Application))};
                        });

                        if (requests.some(({flags}) => flags.force)) {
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

                        setProgress({percentage: 0, title: 'Starting...'});
                        let done = 0;
                        for (const {group, flags} of requests) {
                            const syncStrategy: models.SyncStrategy = flags.applyOnly ? {apply: {force: flags.force}} : {hook: {force: flags.force}};
                            try {
                                // An empty revision makes the server sync each app to its own target revision.
                                await services.applications.sync(
                                    group.appName,
                                    group.appNamespace,
                                    '',
                                    flags.prune,
                                    flags.dryRun,
                                    syncStrategy,
                                    group.resources,
                                    params.syncOptions,
                                    params.retryStrategy
                                );
                            } catch (e) {
                                ctx.notifications.show({
                                    content: <ErrorNotification title={`Unable to sync resources of ${group.appName}`} e={e} />,
                                    type: NotificationType.Error
                                });
                            }
                            done++;
                            setProgress({percentage: done / requests.length, title: `${done} of ${requests.length} apps now syncing`});
                        }
                        setPending(false);
                        setProgress({percentage: 100, title: 'Complete'});
                    }}
                    getApi={getApi}>
                    {formApi => (
                        <div className='argo-form-row' style={{marginTop: 0}}>
                            <h4>Sync resource(s)</h4>
                            {progress !== null && <ProgressPopup onClose={() => setProgress(null)} percentage={progress.percentage} title={progress.title} />}
                            <div style={{marginBottom: '1em'}}>
                                <FormField formApi={formApi} field='syncFlags' component={ApplicationManualSyncFlags} />
                                <div style={{marginTop: '0.5em', fontSize: '12px', color: '#6d7f8b'}}>
                                    Untouched options use each app&apos;s manual sync defaults. Only the selected resources are synced, and hooks are not run.
                                </div>
                            </div>
                            <div style={{marginBottom: '1em'}}>
                                <label>Sync Options</label>
                                <ApplicationSyncOptions
                                    options={formApi.values.syncOptions}
                                    onChanged={opts => {
                                        formApi.setTouched('syncOptions', true);
                                        formApi.setValue('syncOptions', opts);
                                    }}
                                    id='resources-sync-panel'
                                />
                            </div>

                            <ApplicationRetryOptions id='resources-sync-panel' formApi={formApi} />

                            <ResourceSelector resources={syncableResources} formApi={formApi} />
                        </div>
                    )}
                </Form>
            )}
        </Consumer>
    );
};

/** Sliding panel on the Resources page that syncs the selected resources, grouped by owning app. */
export const ResourcesSyncPanel = ({show, resources, apps, hide}: {show: boolean; resources: models.Resource[]; apps: models.Application[]; hide: () => void}) => {
    const [form, setForm] = React.useState<FormApi>(null);
    const [isPending, setPending] = React.useState(false);
    return (
        <SlidingPanel
            isMiddle={true}
            isShown={show}
            onClose={() => hide()}
            header={
                <div>
                    <button className='argo-button argo-button--base' disabled={isPending || !form} onClick={() => form.submitForm(null)}>
                        <Spinner show={isPending} style={{marginRight: '5px'}} />
                        Sync
                    </button>{' '}
                    <button onClick={() => hide()} className='argo-button argo-button--base-o'>
                        Cancel
                    </button>
                </div>
            }>
            {show && <ResourcesSyncPanelBody resources={resources} apps={apps} getApi={setForm} setPending={setPending} />}
        </SlidingPanel>
    );
};
