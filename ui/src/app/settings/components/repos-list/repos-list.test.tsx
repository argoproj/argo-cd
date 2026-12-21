import {createMemoryHistory} from 'history';
import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {fireEvent, render, screen, waitFor, within} from '@testing-library/react';
import '@testing-library/jest-dom';
import {MemoryRouter, Route} from 'react-router';
import {NotificationType} from 'argo-ui';
import {of} from 'rxjs';

import {Provider} from '../../../shared/context';
import {newQueryClient} from '../../../shared/query-client';
import {services} from '../../../shared/services';
import {normalizeHTTPSRepoParams, ReposList} from './repos-list';

jest.mock('../../../shared/components', () => ({
    ...jest.requireActual('../../../shared/components'),
    Page: (props: {children?: React.ReactNode}) => props.children,
    FlexTopBar: (props: {toolbar: {actionMenu: {items: {title: string; action: () => void}[]}}}) =>
        props.toolbar.actionMenu.items.map(item => (
            <button key={item.title} onClick={item.action}>
                {item.title}
            </button>
        )),
    Paginate: (props: {data: any[]; children: (data: any[]) => React.ReactNode}) => props.children(props.data),
    ActionMenu: (props: {items: {title: string; action: () => void}[]}) =>
        props.items.map(item => (
            <button key={item.title} onClick={item.action}>
                {item.title}
            </button>
        ))
}));

jest.mock('../repo-details/repo-details', () => ({RepoDetails: (): null => null}));

const mockSidebarTarget = {current: document.createElement('div')};
jest.mock('../../../sidebar/sidebar', () => ({useSidebarTarget: () => mockSidebarTarget}));

const mockViewPreferences = {hideSidebar: false};
jest.mock('../../../shared/services', () => ({
    services: {
        authService: {settings: jest.fn()},
        repos: {list: jest.fn(), listNoCache: jest.fn(() => Promise.resolve([])), listWrite: jest.fn(), delete: jest.fn(() => Promise.resolve()), deleteWrite: jest.fn(() => Promise.resolve())},
        repocreds: {list: jest.fn(() => Promise.resolve([])), listWrite: jest.fn(() => Promise.resolve([]))},
        projects: {list: jest.fn(() => Promise.resolve([]))},
        viewPreferences: {getPreferences: () => of(mockViewPreferences), getCurrentPreferences: () => mockViewPreferences}
    }
}));

const repo = (name: string) => ({name, repo: `https://github.com/argoproj/${name}.git`, type: 'git', connectionState: {status: 'Successful'}});

const renderList = (show = jest.fn(), client = new QueryClient({defaultOptions: {queries: {retry: false}}}), search = '') =>
    render(
        <QueryClientProvider client={client}>
            <Provider
                value={{notifications: {show}, navigation: {goto: jest.fn()}, popup: {confirm: () => Promise.resolve(true)}, history: createMemoryHistory()} as any}>
                <MemoryRouter initialEntries={[`/settings/repos${search}`]}>
                    <Route path='/settings/repos' component={ReposList} />
                </MemoryRouter>
            </Provider>
        </QueryClientProvider>
    );

describe('ReposList', () => {
    beforeEach(() => jest.clearAllMocks());

    it('disables Connect and Save as credentials template while a repository change is pending', async () => {
        jest.mocked(services.authService.settings).mockResolvedValue({hydratorEnabled: false} as any);
        jest.mocked(services.repos.list).mockResolvedValue([repo('read')] as any);
        jest.mocked(services.repos.delete).mockReturnValueOnce(new Promise(() => {}));
        renderList(jest.fn(), undefined, '?addRepo=true');

        const connect = screen.getByRole('button', {name: 'Connect'});
        const saveTemplate = screen.getByRole('button', {name: 'Save as credentials template'});
        expect(connect).toBeEnabled();

        fireEvent.click(await screen.findByText('Disconnect'));

        await waitFor(() => expect(connect).toBeDisabled());
        expect(saveTemplate).toBeDisabled();
        // The Connect spinner only tracks repository creation.
        expect(connect.querySelector('.spinning-icon')).toBeNull();
    });

    it('skips write repositories when the hydrator is disabled', async () => {
        jest.mocked(services.authService.settings).mockResolvedValue({hydratorEnabled: false} as any);
        jest.mocked(services.repos.list).mockResolvedValue([repo('read')] as any);
        renderList();

        expect(await screen.findByText('read')).toBeInTheDocument();
        expect(services.repos.listWrite).not.toHaveBeenCalled();
        expect(services.repocreds.listWrite).not.toHaveBeenCalled();
    });

    it('refetches read and write repositories after disconnecting one', async () => {
        jest.mocked(services.authService.settings).mockResolvedValue({hydratorEnabled: true} as any);
        jest.mocked(services.repos.list).mockResolvedValue([repo('read')] as any);
        jest.mocked(services.repos.listWrite)
            .mockResolvedValueOnce([repo('write')] as any)
            .mockResolvedValueOnce([]);
        renderList();

        const writeRow = (await screen.findByText('write')).closest('.argo-table-list__row') as HTMLElement;
        fireEvent.click(within(writeRow).getByText('Disconnect'));

        await waitFor(() => expect(services.repos.deleteWrite).toHaveBeenCalledWith('https://github.com/argoproj/write.git', ''));
        await waitFor(() => expect(screen.queryByText('write')).not.toBeInTheDocument());
        expect(screen.getByText('read')).toBeInTheDocument();
        expect(services.repos.list).toHaveBeenCalledTimes(2);
        expect(services.repos.listWrite).toHaveBeenCalledTimes(2);
    });

    it('keeps showing repositories when a refetch fails', async () => {
        jest.mocked(services.authService.settings).mockResolvedValue({hydratorEnabled: false} as any);
        jest.mocked(services.repos.list)
            .mockResolvedValueOnce([repo('read')] as any)
            .mockRejectedValueOnce(new Error('boom'));
        renderList();

        fireEvent.click(await screen.findByText('Disconnect'));

        await waitFor(() => expect(services.repos.list).toHaveBeenCalledTimes(2));
        expect(screen.getByText('read')).toBeInTheDocument();
        expect(screen.queryByText('try again')).not.toBeInTheDocument();
    });

    it('only reports a refresh as successful when the refetch succeeds', async () => {
        jest.mocked(services.authService.settings).mockResolvedValue({hydratorEnabled: false} as any);
        jest.mocked(services.repos.list)
            .mockResolvedValueOnce([repo('read')] as any)
            .mockResolvedValueOnce([repo('read')] as any)
            .mockRejectedValueOnce(new Error('boom'));
        const show = jest.fn();
        renderList(show, newQueryClient({show} as any));
        await screen.findByText('read');

        fireEvent.click(screen.getByText('Refresh list'));
        await waitFor(() => expect(show).toHaveBeenCalledWith(expect.objectContaining({content: 'Successfully reloaded list of repositories'})));

        show.mockClear();
        fireEvent.click(screen.getByText('Refresh list'));
        await waitFor(() => expect(services.repos.list).toHaveBeenCalledTimes(3));
        await new Promise(resolve => setTimeout(resolve, 0));
        // Only the query client's load-failure notification.
        expect(show).toHaveBeenCalledTimes(1);
        expect(show).toHaveBeenCalledWith(expect.objectContaining({type: NotificationType.Error}));
    });

    it('only offers Azure Workload Identity for git and helm HTTPS repositories', async () => {
        jest.mocked(services.authService.settings).mockResolvedValue({hydratorEnabled: false} as any);
        jest.mocked(services.repos.list).mockResolvedValue([] as any);
        renderList(jest.fn(), undefined, '?addRepo=true');

        fireEvent.click(await screen.findByText('VIA HTTP/HTTPS', {selector: 'li'}));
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
