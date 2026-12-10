import {normalizeHTTPSRepoParams} from './repos-list';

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
