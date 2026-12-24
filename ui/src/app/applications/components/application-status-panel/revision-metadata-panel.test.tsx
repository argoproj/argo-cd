import * as React from 'react';
import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import {render as rtlRender} from '@testing-library/react';
import {RevisionMetadataPanel} from './revision-metadata-panel';

jest.mock('../../../shared/services', () => ({
    services: {
        applications: {
            revisionMetadata: jest.fn(() =>
                Promise.resolve({
                    author: 'Test Author',
                    date: '2026-01-01T00:00:00Z',
                    message: 'Test commit message',
                    tags: ['v1.0.0'],
                    signatureInfo: ''
                })
            ),
            ociMetadata: jest.fn(() =>
                Promise.resolve({
                    authors: 'OCI Author',
                    createdAt: '2026-01-01T00:00:00Z',
                    description: 'Test OCI description',
                    version: '1.0.0'
                })
            )
        }
    }
}));

// A fresh cache per render, so one test's cached metadata doesn't satisfy the next.
const render = (ui: React.ReactElement) => {
    const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
    return rtlRender(ui, {wrapper: ({children}) => <QueryClientProvider client={client}>{children}</QueryClientProvider>});
};

describe('RevisionMetadataPanel', () => {
    const defaultProps = {
        appName: 'test-app',
        appNamespace: 'default',
        revision: 'abc123',
        versionId: 1
    };

    it('returns null for helm type', () => {
        const {container} = render(<RevisionMetadataPanel {...defaultProps} type='helm' />);
        expect(container.firstChild).toBeNull();
    });

    it('does NOT return null for oci type', () => {
        const {container} = render(<RevisionMetadataPanel {...defaultProps} type='oci' />);
        expect(container.firstChild).not.toBeNull();
    });

    it('does NOT return null for git type', () => {
        const {container} = render(<RevisionMetadataPanel {...defaultProps} type='git' />);
        expect(container.firstChild).not.toBeNull();
    });

    it('calls ociMetadata service for oci type', () => {
        const {services} = require('../../../shared/services');
        render(<RevisionMetadataPanel {...defaultProps} type='oci' />);
        expect(services.applications.ociMetadata).toHaveBeenCalledWith('test-app', 'default', 'abc123', 0, 1);
    });

    it('calls revisionMetadata service for git type', () => {
        const {services} = require('../../../shared/services');
        render(<RevisionMetadataPanel {...defaultProps} type='git' />);
        expect(services.applications.revisionMetadata).toHaveBeenCalledWith('test-app', 'default', 'abc123', 0, 1);
    });

    it('reloads git metadata when the history version changes for the same revision', () => {
        const {services} = require('../../../shared/services');
        const {rerender} = render(<RevisionMetadataPanel {...defaultProps} type='git' />);
        expect(services.applications.revisionMetadata).toHaveBeenCalledWith('test-app', 'default', 'abc123', 0, 1);
        rerender(<RevisionMetadataPanel {...defaultProps} versionId={2} type='git' />);
        expect(services.applications.revisionMetadata).toHaveBeenCalledWith('test-app', 'default', 'abc123', 0, 2);
    });

    it('reloads metadata when the application changes for the same revision', () => {
        const {services} = require('../../../shared/services');
        const {rerender} = render(<RevisionMetadataPanel {...defaultProps} type='git' />);
        expect(services.applications.revisionMetadata).toHaveBeenCalledWith('test-app', 'default', 'abc123', 0, 1);
        rerender(<RevisionMetadataPanel {...defaultProps} appName='other-app' type='git' />);
        expect(services.applications.revisionMetadata).toHaveBeenCalledWith('other-app', 'default', 'abc123', 0, 1);
    });

    it('reloads through the right service when the metadata source type changes', () => {
        const {services} = require('../../../shared/services');
        (services.applications.ociMetadata as jest.Mock).mockClear();
        const {rerender} = render(<RevisionMetadataPanel {...defaultProps} type='git' />);
        rerender(<RevisionMetadataPanel {...defaultProps} type='oci' />);
        expect(services.applications.ociMetadata).toHaveBeenCalledWith('test-app', 'default', 'abc123', 0, 1);
    });

    it('reloads oci metadata when the history version changes for the same revision', () => {
        const {services} = require('../../../shared/services');
        const {rerender} = render(<RevisionMetadataPanel {...defaultProps} type='oci' />);
        expect(services.applications.ociMetadata).toHaveBeenCalledWith('test-app', 'default', 'abc123', 0, 1);
        rerender(<RevisionMetadataPanel {...defaultProps} versionId={2} type='oci' />);
        expect(services.applications.ociMetadata).toHaveBeenCalledWith('test-app', 'default', 'abc123', 0, 2);
    });

    it('passes the source index to the metadata service', () => {
        const {services} = require('../../../shared/services');
        render(<RevisionMetadataPanel {...defaultProps} type='' sourceIndex={-1} />);
        expect(services.applications.revisionMetadata).toHaveBeenCalledWith('test-app', 'default', 'abc123', -1, 1);
    });
});

describe('RevisionMetadataPanel caching', () => {
    it('loads a revision once when the sync and last-operation panels show the same one', async () => {
        const {services} = require('../../../shared/services');
        (services.applications.revisionMetadata as jest.Mock).mockClear();
        const {findAllByText} = render(
            <>
                <RevisionMetadataPanel appName='test-app' appNamespace='default' type='git' revision='abc123' versionId={1} />
                <RevisionMetadataPanel appName='test-app' appNamespace='default' type='git' revision='abc123' versionId={1} />
            </>
        );
        expect(await findAllByText('Test commit message')).toHaveLength(2);
        expect(services.applications.revisionMetadata).toHaveBeenCalledTimes(1);
    });

    it('shows a cached revision at once when the panel mounts again', async () => {
        const panel = <RevisionMetadataPanel appName='test-app' appNamespace='default' type='git' revision='abc123' versionId={1} />;
        const {findByText, getByText, rerender} = render(panel);
        await findByText('Test commit message');
        rerender(<></>);
        rerender(panel);
        expect(getByText('Test commit message')).toBeTruthy();
    });
});
