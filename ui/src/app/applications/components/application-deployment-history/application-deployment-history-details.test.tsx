import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {fireEvent, render, screen} from '@testing-library/react';
import '@testing-library/jest-dom';

import * as models from '../../../shared/models';
import {repoQueries} from '../../../shared/queries';
import {services} from '../../../shared/services';
import {ApplicationDeploymentHistoryDetails} from './application-deployment-history-details';

jest.mock('../../../shared/services', () => ({services: {repos: {appDetails: jest.fn()}}}));
jest.mock('../../../shared/components', () => ({Repo: () => null, Revision: () => null}));
jest.mock('../application-parameters/application-parameters', () => ({
    ApplicationParameters: (props: {details: {type: string}}) => <div>parameters of {props.details.type}</div>
}));
jest.mock('./revision-metadata-rows', () => ({RevisionMetadataRows: () => null}));

const source = {repoURL: 'https://github.com/org/repo', path: 'app', targetRevision: 'main'};
const entry = {id: 3, revision: 'abc123', source, deployedAt: '2026-01-01T00:00:00Z'} as unknown as models.RevisionHistory;
const app = {metadata: {name: 'app', namespace: 'argocd'}, spec: {project: 'proj', source}, status: {history: [entry]}} as unknown as models.Application;

const renderDetails = (client = new QueryClient({defaultOptions: {queries: {retry: false}}})) =>
    render(
        <QueryClientProvider client={client}>
            <ApplicationDeploymentHistoryDetails app={app} info={entry} index={0} />
        </QueryClientProvider>
    );

describe('ApplicationDeploymentHistoryDetails', () => {
    beforeEach(() => jest.clearAllMocks());

    it('loads the parameters of the deployed revision only when expanded', async () => {
        jest.mocked(services.repos.appDetails).mockResolvedValue({type: 'Directory'} as any);
        renderDetails();
        expect(services.repos.appDetails).not.toHaveBeenCalled();

        fireEvent.click(screen.getByText('Source Parameters'));
        expect(await screen.findByText('parameters of Directory')).toBeInTheDocument();
        expect(services.repos.appDetails).toHaveBeenCalledWith({...source, targetRevision: 'abc123'}, 'app', 'proj', 0, 3);
    });

    it('is not refetched by repository invalidations', async () => {
        jest.mocked(services.repos.appDetails).mockResolvedValue({type: 'Directory'} as any);
        const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
        renderDetails(client);
        fireEvent.click(screen.getByText('Source Parameters'));
        await screen.findByText('parameters of Directory');
        await client.invalidateQueries({queryKey: repoQueries.all});
        expect(services.repos.appDetails).toHaveBeenCalledTimes(1);
    });

    it('offers a retry when the parameters fail to load', async () => {
        jest.mocked(services.repos.appDetails)
            .mockRejectedValueOnce(new Error('boom'))
            .mockResolvedValue({type: 'Helm'} as any);
        renderDetails();
        fireEvent.click(screen.getByText('Source Parameters'));
        fireEvent.click(await screen.findByText('try again'));
        expect(await screen.findByText('parameters of Helm')).toBeInTheDocument();
    });
});
