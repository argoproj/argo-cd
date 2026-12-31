import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {act, fireEvent, render, screen, waitFor, within} from '@testing-library/react';
import {FormApi} from 'argo-ui';

import {Context} from '../../../shared/context';
import * as models from '../../../shared/models';
import {services} from '../../../shared/services';
import {SourcePanel} from './source-panel';
import {ApplicationParameters} from './application-parameters';

// lodash-es ships as untransformed ESM under node_modules and is not covered by the jest
// transform config, so map the single helper this module uses to a CJS-friendly stub.
jest.mock('lodash-es', () => ({
    __esModule: true,
    cloneDeep: (value: any) => (value == null ? value : JSON.parse(JSON.stringify(value)))
}));

jest.mock('argo-ui', () => {
    const actual = jest.requireActual('argo-ui');
    const react = require('react');
    // Loads on mount and whenever the input changes, like DataLoader, without needing the app context.
    const MockDataLoader = ({load, input, children}: any) => {
        const [state, setState] = react.useState({ready: false, data: undefined as any});
        const key = JSON.stringify(input);
        react.useEffect(() => {
            let alive = true;
            Promise.resolve(load(input)).then((data: any) => alive && setState({ready: true, data}));
            return () => {
                alive = false;
            };
        }, [key]);
        return state.ready ? children(state.data) : null;
    };
    return {...actual, DataLoader: MockDataLoader};
});

jest.mock('../../../shared/services', () => ({
    services: {
        applications: {update: jest.fn().mockResolvedValue(undefined)},
        viewPreferences: {getPreferences: jest.fn().mockResolvedValue({pageSizes: {'5': 10}, sortOptions: {}})},
        repos: {
            list: jest.fn(),
            revisions: jest.fn(),
            ociTags: jest.fn(),
            apps: jest.fn(),
            charts: jest.fn(),
            appDetails: jest.fn()
        }
    }
}));

const repoURL = 'https://git.example.com/team-a/config.git';

describe('SourcePanel', () => {
    beforeEach(() => {
        jest.clearAllMocks();
        jest.mocked(services.repos.list).mockResolvedValue([{repo: repoURL, type: 'git'} as models.Repository]);
        jest.mocked(services.repos.revisions).mockResolvedValue({branches: ['main'], tags: []} as any);
        jest.mocked(services.repos.apps).mockResolvedValue([]);
        jest.mocked(services.repos.appDetails).mockResolvedValue({type: 'Directory'} as any);
    });

    it('preserves the draft on close but discards invalid YAML on Cancel', async () => {
        const app = {metadata: {name: 'guestbook'}, spec: {project: 'team-a', sources: [{repoURL, path: 'existing', targetRevision: 'HEAD'}]}} as models.Application;
        const notifications = {show: jest.fn()};
        const {container} = render(
            <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
                <Context.Provider value={{notifications} as any}>
                    <ApplicationParameters application={app} pageNumber={0} setPageNumber={jest.fn()} collapsedSources={[true]} appContext={{apis: {notifications}} as any} />
                </Context.Provider>
            </QueryClientProvider>
        );

        const open = () => fireEvent.click(screen.getByRole('button', {name: 'Add Source'}));
        const draft = () => within(container.querySelector<HTMLElement>('.sliding-panel--opened'));
        const inputFor = async (label: string) => (await draft().findByText(label, {exact: true})).closest('.argo-form-row').querySelector('input');
        const fillHelmSource = async () => {
            fireEvent.change(await inputFor('Repository URL'), {target: {value: repoURL}});
            fireEvent.change(await inputFor('Path'), {target: {value: 'charts/guestbook'}});
            fireEvent.click(await screen.findByText('Helm', {exact: true}));
            return waitFor(() => {
                const editor = container.querySelector<HTMLTextAreaElement>('.sliding-panel--opened textarea');
                expect(editor).not.toBeNull();
                return editor;
            });
        };

        open();
        const editor = await fillHelmSource();
        fireEvent.change(editor, {target: {value: 'invalid: yaml: :'}});
        await waitFor(() => expect(draft().getByRole('button', {name: 'Save'})).toBeDisabled());

        fireEvent.click(draft().getByRole('button', {name: 'Close'}));
        open();
        expect(editor).toHaveValue('invalid: yaml: :');
        expect(draft().getByRole('button', {name: 'Save'})).toBeDisabled();

        fireEvent.click(draft().getByRole('button', {name: 'Cancel'}));
        open();
        expect(await inputFor('Repository URL')).toHaveValue('');
        expect(draft().getByRole('button', {name: 'Save'})).toBeEnabled();

        const newEditor = await fillHelmSource();
        expect(newEditor).toHaveValue('');
        fireEvent.change(newEditor, {target: {value: 'replicas: 2'}});
        fireEvent.click(draft().getByRole('button', {name: 'Save'}));
        await waitFor(() => expect(services.applications.update).toHaveBeenCalledTimes(1));
        expect(jest.mocked(services.applications.update).mock.calls[0][0].spec.sources[1].helm.values).toBe('replicas: 2');
    });

    it("loads revisions of a new source with the application's project", async () => {
        let formApi: FormApi;
        const app = {metadata: {name: 'guestbook'}, spec: {project: 'team-a', sources: []}} as unknown as models.Application;
        // The parameters section's EditablePanel reads notifications off the app Context.
        render(
            <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
                <Context.Provider value={{notifications: {show: jest.fn()}} as any}>
                    <SourcePanel appCurrent={app} onSubmitFailure={jest.fn()} updateApp={jest.fn()} getFormApi={api => (formApi = api)} />
                </Context.Provider>
            </QueryClientProvider>
        );

        await waitFor(() => expect(formApi).toBeDefined());
        act(() => formApi.setValue('spec.source.repoURL', repoURL));

        await waitFor(() => expect(services.repos.revisions).toHaveBeenCalledWith(repoURL, 'team-a'));
        expect(services.repos.revisions).not.toHaveBeenCalledWith(repoURL, '');
    });

    it('blocks submission of stale Helm values until the nested YAML is corrected', async () => {
        let formApi: FormApi;
        const updateApp = jest.fn();
        const onSubmitFailure = jest.fn();
        const app = {metadata: {name: 'guestbook'}, spec: {project: 'team-a', sources: []}} as unknown as models.Application;

        function AddSourceForm() {
            const [valid, setValid] = React.useState(true);
            return (
                <>
                    <button disabled={!valid} onClick={() => formApi.submitForm(null)}>
                        Save
                    </button>
                    <SourcePanel
                        appCurrent={app}
                        onSubmitFailure={onSubmitFailure}
                        updateApp={updateApp}
                        getFormApi={api => (formApi = api)}
                        onValidationChange={setValid}
                    />
                </>
            );
        }

        const {container} = render(
            <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
                <Context.Provider value={{notifications: {show: jest.fn()}} as any}>
                    <AddSourceForm />
                </Context.Provider>
            </QueryClientProvider>
        );

        await waitFor(() => expect(formApi).toBeDefined());
        act(() => {
            formApi.setValue('spec.source.repoURL', repoURL);
            formApi.setValue('spec.source.path', 'charts/guestbook');
        });
        fireEvent.click(await screen.findByText('Helm', {exact: true}));
        const editor = await waitFor(() => {
            const textarea = container.querySelector('textarea');
            expect(textarea).not.toBeNull();
            return textarea;
        });
        const save = screen.getByRole('button', {name: 'Save'});
        const savedValues = () => formApi.getFormState().values.spec.source.helm?.values;
        fireEvent.change(editor, {target: {value: 'replicas: 1'}});
        await waitFor(() => expect(savedValues()).toBe('replicas: 1'));
        expect(save).toBeEnabled();

        fireEvent.change(editor, {target: {value: 'invalid: yaml: :'}});
        await waitFor(() => expect(save).toBeDisabled());
        expect(savedValues()).toBe('replicas: 1');
        fireEvent.click(save);
        act(() => formApi.submitForm(null));
        expect(updateApp).not.toHaveBeenCalled();
        expect(onSubmitFailure).toHaveBeenCalledWith(expect.stringContaining('Correct the source parameter errors'));

        fireEvent.change(editor, {target: {value: 'replicas: 1'}});
        await waitFor(() => expect(save).toBeEnabled());

        fireEvent.change(editor, {target: {value: 'replicas: 2'}});
        await waitFor(() => expect(savedValues()).toBe('replicas: 2'));
        fireEvent.click(save);
        expect(updateApp).toHaveBeenCalledTimes(1);
        expect(updateApp.mock.calls[0][0].spec.source.helm.values).toBe('replicas: 2');
    });
});
