import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {fireEvent, render, screen, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';

import {services} from '../../../shared/services';
import {RevisionMetadataRows} from './revision-metadata-rows';

jest.mock('../../../shared/services', () => ({
    services: {applications: {revisionMetadata: jest.fn(), ociMetadata: jest.fn(), revisionChartDetails: jest.fn()}}
}));
jest.mock('../../../shared/components', () => ({
    Timestamp: () => null,
    ValidatedLink: (props: {children: React.ReactNode}) => <a>{props.children}</a>
}));

const renderRows = (source: object, client = new QueryClient({defaultOptions: {queries: {retry: false}}})) =>
    render(
        <QueryClientProvider client={client}>
            <RevisionMetadataRows applicationName='app' applicationNamespace='argocd' source={{repoURL: 'https://github.com/org/repo', ...source} as any} index={1} versionId={7} />
        </QueryClientProvider>
    );

describe('RevisionMetadataRows', () => {
    beforeEach(() => jest.clearAllMocks());

    it('shows the commit of a git source', async () => {
        jest.mocked(services.applications.revisionMetadata).mockResolvedValue({author: 'Jane', message: 'Fix things\nmore'} as any);
        renderRows({targetRevision: 'abc123'});
        expect(await screen.findByText('Jane')).toBeInTheDocument();
        expect(screen.getByText('Fix things')).toBeInTheDocument();
        expect(services.applications.revisionMetadata).toHaveBeenCalledWith('app', 'argocd', 'abc123', 1, 7);
        expect(services.applications.revisionChartDetails).not.toHaveBeenCalled();
    });

    it('shows the chart details of a helm source', async () => {
        jest.mocked(services.applications.revisionChartDetails).mockResolvedValue({description: 'A chart', maintainers: ['a', 'b']} as any);
        renderRows({chart: 'my-chart', targetRevision: '1.2.3'});
        expect(await screen.findByText('A chart')).toBeInTheDocument();
        expect(screen.getByText('a, b')).toBeInTheDocument();
        expect(services.applications.revisionChartDetails).toHaveBeenCalledWith('app', 'argocd', '1.2.3', 1, 7);
        expect(services.applications.revisionMetadata).not.toHaveBeenCalled();
    });

    it('refetches the chart details when the chart changes at the same version', async () => {
        jest.mocked(services.applications.revisionChartDetails)
            .mockResolvedValueOnce({description: 'First chart'} as any)
            .mockResolvedValue({description: 'Second chart'} as any);
        const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
        const rows = (chart: string) => (
            <QueryClientProvider client={client}>
                <RevisionMetadataRows applicationName='app' applicationNamespace='argocd' source={{repoURL: 'https://charts.example.com', chart, targetRevision: '1.0.0'}} index={1} versionId={null} />
            </QueryClientProvider>
        );
        const {rerender} = render(rows('first'));
        expect(await screen.findByText('First chart')).toBeInTheDocument();
        rerender(rows('second'));
        expect(await screen.findByText('Second chart')).toBeInTheDocument();
        expect(services.applications.revisionChartDetails).toHaveBeenCalledTimes(2);
    });

    it('shows the metadata of an OCI source', async () => {
        jest.mocked(services.applications.ociMetadata).mockResolvedValue({description: 'An image', authors: 'OCI Author'} as any);
        renderRows({repoURL: 'oci://registry/app', targetRevision: 'sha256:abc'});
        expect(await screen.findByText('An image')).toBeInTheDocument();
        expect(services.applications.ociMetadata).toHaveBeenCalledWith('app', 'argocd', 'sha256:abc', 1, 7);
    });

    it('offers a retry after a failed load', async () => {
        jest.mocked(services.applications.revisionMetadata)
            .mockRejectedValueOnce(new Error('boom'))
            .mockResolvedValue({author: 'Jane'} as any);
        renderRows({targetRevision: 'abc123'});
        fireEvent.click(await screen.findByText('try again'));
        expect(await screen.findByText('Jane')).toBeInTheDocument();
        expect(services.applications.revisionMetadata).toHaveBeenCalledTimes(2);
    });

    it('shows the cached revision at once when the history entry is opened again', async () => {
        jest.mocked(services.applications.revisionMetadata).mockResolvedValue({author: 'Jane'} as any);
        const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
        const first = renderRows({targetRevision: 'abc123'}, client);
        await screen.findByText('Jane');
        first.unmount();
        renderRows({targetRevision: 'abc123'}, client);
        expect(screen.getByText('Jane')).toBeInTheDocument();
    });

    it('keeps the cached revision when the refetch on reopening fails', async () => {
        jest.mocked(services.applications.revisionMetadata)
            .mockResolvedValueOnce({author: 'Jane'} as any)
            .mockRejectedValue(new Error('boom'));
        const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
        const first = renderRows({targetRevision: 'abc123'}, client);
        await screen.findByText('Jane');
        first.unmount();
        renderRows({targetRevision: 'abc123'}, client);
        await waitFor(() => expect(services.applications.revisionMetadata).toHaveBeenCalledTimes(2));
        await waitFor(() => expect(client.getQueryState(['applications', 'detail', 'argocd', 'app', 'revision', 'abc123', 'metadata', 1, 7])?.status).toBe('error'));
        expect(screen.getByText('Jane')).toBeInTheDocument();
        expect(screen.queryByText('try again')).toBeNull();
    });
});
