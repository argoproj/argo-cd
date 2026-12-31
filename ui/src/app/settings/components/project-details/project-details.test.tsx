import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {fireEvent, render, screen, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';
import {MemoryRouter, Route} from 'react-router';

import {Provider} from '../../../shared/context';
import {DetailedProjectsResponse, Project} from '../../../shared/models';
import {services} from '../../../shared/services';
import {ProjectDetails} from './project-details';
import {ResourceListsPanel} from './resource-lists-panel';

jest.mock('../../../shared/components', () => ({
    ...jest.requireActual('../../../shared/components'),
    Page: (props: {children?: React.ReactNode}) => props.children,
    BadgePanel: () => null
}));

jest.mock('../../../shared/components/deep-links', () => ({DeepLinks: (): null => null}));

jest.mock('../project-events/project-events', () => ({ProjectEvents: (): null => null}));

jest.mock('../../../shared/services', () => ({
    services: {
        projects: {
            getDetailed: jest.fn(),
            getLinks: jest.fn(() => Promise.resolve({items: []})),
            getSyncWindows: jest.fn(() => Promise.resolve({windows: []}))
        },
        applications: {
            list: jest.fn(() => Promise.resolve({items: [{}, {}, {}]}))
        }
    }
}));

const detailed = {
    project: {metadata: {name: 'my-proj'}, spec: {description: 'my description'}, status: {}},
    globalProjects: [],
    repositories: [],
    clusters: []
} as DetailedProjectsResponse;

const renderDetails = () =>
    render(
        <QueryClientProvider client={new QueryClient({defaultOptions: {queries: {retry: false}}})}>
            <Provider value={{notifications: {show: jest.fn()}, navigation: {goto: jest.fn()}, popup: {}} as any}>
                <MemoryRouter initialEntries={['/settings/projects/my-proj']}>
                    <Route path='/settings/projects/:name' component={ProjectDetails} />
                </MemoryRouter>
            </Provider>
        </QueryClientProvider>
    );

describe('ProjectDetails', () => {
    beforeEach(() => jest.clearAllMocks());

    it('renders the project and its application count once loaded', async () => {
        jest.mocked(services.projects.getDetailed).mockResolvedValue(detailed);
        renderDetails();

        expect(screen.getByText('Loading...')).toBeInTheDocument();
        expect(await screen.findByText('my description')).toBeInTheDocument();
        expect(await screen.findByRole('link', {name: '3'})).toHaveAttribute('href', '/applications?proj=my-proj');
        expect(services.projects.getDetailed).toHaveBeenCalledWith('my-proj');
        expect(services.applications.list).toHaveBeenCalledWith(['my-proj'], 'application');
    });

    it('edits a legacy resource list without dropping its other entries', async () => {
        const project: Project = {
            ...detailed.project,
            spec: {
                ...detailed.project.spec,
                namespaceResourceBlacklist: [
                    {group: '', kind: 'ConfigMap'},
                    {group: 'apps', kind: 'Deployment'}
                ]
            }
        };
        const saveProject = jest.fn().mockResolvedValue(undefined);
        render(
            <Provider value={{notifications: {show: jest.fn()}, navigation: {goto: jest.fn()}, popup: {}} as any}>
                <ResourceListsPanel proj={project} saveProject={saveProject} />
            </Provider>
        );

        fireEvent.click(screen.getByText('Edit'));
        fireEvent.change(screen.getByDisplayValue('ConfigMap'), {target: {value: 'Service'}});
        fireEvent.click(screen.getByText('Save'));
        await waitFor(() => expect(saveProject).toHaveBeenCalledTimes(1));
        const saved: Project = saveProject.mock.calls[0][0];
        expect(saved.spec.namespaceResourceBlacklist).toEqual([
            {group: '', kind: 'Service'},
            {group: 'apps', kind: 'Deployment'}
        ]);
        expect(saved.spec.namespaceResourceDenylist).toBeUndefined();
    });

    it('edits an alias-backed resource list and saves it using the legacy field', async () => {
        const project: Project = {
            ...detailed.project,
            spec: {
                ...detailed.project.spec,
                namespaceResourceBlacklist: [{group: '', kind: 'Service'}],
                namespaceResourceDenylist: [
                    {group: '', kind: 'ConfigMap'},
                    {group: 'apps', kind: 'Deployment'}
                ]
            }
        };
        const saveProject = jest.fn().mockResolvedValue(undefined);
        render(
            <Provider value={{notifications: {show: jest.fn()}, navigation: {goto: jest.fn()}, popup: {}} as any}>
                <ResourceListsPanel proj={project} saveProject={saveProject} />
            </Provider>
        );

        fireEvent.click(screen.getByText('Edit'));
        expect(screen.getByDisplayValue('ConfigMap')).toBeInTheDocument();
        expect(screen.queryByDisplayValue('Service')).not.toBeInTheDocument();
        fireEvent.change(screen.getByDisplayValue('ConfigMap'), {target: {value: 'Secret'}});
        fireEvent.click(screen.getByText('Save'));
        await waitFor(() => expect(saveProject).toHaveBeenCalledTimes(1));

        const saved: Project = saveProject.mock.calls[0][0];
        expect(saved.spec.namespaceResourceBlacklist).toEqual([
            {group: '', kind: 'Secret'},
            {group: 'apps', kind: 'Deployment'}
        ]);
        expect(saved.spec.namespaceResourceDenylist).toBeUndefined();
    });

    it('offers a retry when the project fails to load', async () => {
        jest.mocked(services.projects.getDetailed).mockRejectedValueOnce(new Error('boom')).mockResolvedValueOnce(detailed);
        renderDetails();

        fireEvent.click(await screen.findByText('try again'));

        expect(await screen.findByText('my description')).toBeInTheDocument();
        expect(services.projects.getDetailed).toHaveBeenCalledTimes(2);
    });
});
