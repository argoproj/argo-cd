import * as React from 'react';
import {fireEvent, render, screen} from '@testing-library/react';
import '@testing-library/jest-dom';
import {MemoryRouter, Route} from 'react-router';
import {of} from 'rxjs';

import {Provider} from '../../../shared/context';
import {normalizeHTTPSRepoParams, ReposList} from './repos-list';

jest.mock('../../../shared/components', () => ({
    ...jest.requireActual('../../../shared/components'),
    Page: (props: {children?: React.ReactNode}) => props.children,
    FlexTopBar: (): null => null
}));

jest.mock('../repo-details/repo-details', () => ({RepoDetails: (): null => null}));

const mockSidebarTarget = {current: document.createElement('div')};
jest.mock('../../../sidebar/sidebar', () => ({useSidebarTarget: () => mockSidebarTarget}));

const mockViewPreferences = {hideSidebar: false};
jest.mock('../../../shared/services', () => ({
    services: {
        authService: {settings: jest.fn(() => Promise.resolve({hydratorEnabled: false}))},
        repos: {list: jest.fn(() => Promise.resolve([])), listNoCache: jest.fn(() => Promise.resolve([])), listWrite: jest.fn(() => Promise.resolve([]))},
        repocreds: {list: jest.fn(() => Promise.resolve([])), listWrite: jest.fn(() => Promise.resolve([]))},
        projects: {list: jest.fn(() => Promise.resolve([]))},
        viewPreferences: {getPreferences: () => of(mockViewPreferences), getCurrentPreferences: () => mockViewPreferences}
    }
}));

describe('ReposList', () => {
    it('only offers Azure Workload Identity for git and helm HTTPS repositories', async () => {
        render(
            <Provider
                value={
                    {
                        notifications: {show: jest.fn()},
                        navigation: {goto: jest.fn()},
                        popup: {confirm: () => Promise.resolve(true)},
                        history: {location: {search: ''}, listen: () => () => {}}
                    } as any
                }
            >
                <MemoryRouter initialEntries={['/settings/repos?addRepo=true']}>
                    <Route path='/settings/repos' component={ReposList} />
                </MemoryRouter>
            </Provider>
        );

        // Wait for the form to load before switching the connection method.
        await screen.findByText('CONNECT REPO USING SSH');
        fireEvent.click(screen.getByText('VIA HTTP/HTTPS', {selector: 'li'}));
        expect(await screen.findByText('Use Azure Workload Identity')).toBeInTheDocument();

        const selectType = (type: string) => fireEvent.click(screen.getByText(type, {selector: '.select__option span'}));

        selectType('helm');
        expect(await screen.findByText('Enable OCI')).toBeInTheDocument();
        expect(screen.getByText('Use Azure Workload Identity')).toBeInTheDocument();

        selectType('oci');
        expect(await screen.findByText('Insecure HTTP Only')).toBeInTheDocument();
        expect(screen.queryByText('Use Azure Workload Identity')).not.toBeInTheDocument();
    });
});

describe('normalizeHTTPSRepoParams', () => {
    const params = (type: string) => ({type, url: 'https://example.com/repo', useAzureWorkloadIdentity: true}) as any;

    it('never enables Azure Workload Identity for OCI repositories', () => {
        expect(normalizeHTTPSRepoParams(params('oci')).useAzureWorkloadIdentity).toBe(false);
    });

    it('keeps Azure Workload Identity for git and helm repositories', () => {
        expect(normalizeHTTPSRepoParams(params('git')).useAzureWorkloadIdentity).toBe(true);
        expect(normalizeHTTPSRepoParams(params('helm')).useAzureWorkloadIdentity).toBe(true);
    });
});
