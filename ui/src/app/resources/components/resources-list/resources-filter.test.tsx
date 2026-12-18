import {QueryClient, QueryClientProvider} from '@tanstack/react-query';
import * as React from 'react';
import {fireEvent, render, screen} from '@testing-library/react';
import '@testing-library/jest-dom';
import {FilteredResource, getFilterResults, ResourcesFilter} from './resources-filter';
import {resources} from '../../../applications/components/resources';
import {Project, Resource} from '../../../shared/models';
import {ResourcesListPreferences, services} from '../../../shared/services';

const mockFilter = jest.fn();
jest.mock('../../../applications/components/filter/filter', () => ({
    FiltersGroup: ({children}: {children: React.ReactNode}) => <div>{children}</div>,
    Filter: (props: any) => {
        mockFilter(props);
        if (props.radio) {
            const {Filter} = jest.requireActual('../../../applications/components/filter/filter');
            return <Filter {...props} />;
        }
        return <div data-testid={`filter-${props.label}`}>{props.label}</div>;
    }
}));

describe('ResourcesFilter', () => {
    const renderFilter = (apps: FilteredResource[], pref: ResourcesListPreferences, onChange = jest.fn()) =>
        render(
            <QueryClientProvider client={new QueryClient()}>
                <ResourcesFilter apps={apps} applications={[]} pref={pref} onChange={onChange} getOrphanCounts={() => ({all: 0, only: 0})} />
            </QueryClientProvider>
        );

    beforeEach(() => {
        mockFilter.mockClear();
    });

    afterEach(() => {
        jest.restoreAllMocks();
    });

    test('offers both orphan modes after KINDS for projects monitoring without warnings', async () => {
        const project = {metadata: {name: 'demo'}, spec: {orphanedResources: {warn: false, ignore: []}}} as Project;
        jest.spyOn(services.projects, 'list').mockResolvedValue([project]);
        jest.spyOn(services.clusters, 'list').mockResolvedValue([]);
        jest.spyOn(services.applications, 'orphanedResources').mockResolvedValue({});
        const pref = new ResourcesListPreferences();
        ResourcesListPreferences.clearFilters(pref);
        const onChange = jest.fn();
        renderFilter([], pref, onChange);

        const header = await screen.findByText('ORPHANED');
        expect(header).toAppearAfter(screen.getByText('KINDS'));
        expect(screen.queryByText('Include')).not.toBeInTheDocument();
        fireEvent.click(header.parentElement.querySelector('.filter__collapse'));
        const include = await screen.findByText('Include');
        expect(onChange).not.toHaveBeenCalled();
        fireEvent.click(include);
        expect(onChange).toHaveBeenCalledWith({...pref, orphanedResources: true});
        fireEvent.click(screen.getByText('Only'));
        expect(onChange).toHaveBeenLastCalledWith({...pref, orphanedResources: 'only'});
        expect(services.projects.list).toHaveBeenCalledTimes(1);
    });

    test('passes kind abbreviations to KINDS filter for shorthand matching (#31126)', () => {
        const dummyApps = [
            {
                kind: 'Pod',
                name: 'pod-1',
                namespace: 'default',
                status: 'Synced',
                health: {status: 'Healthy'}
            }
        ] as unknown as Resource[];

        const pref = {
            projectsFilter: [],
            namespacesFilter: [],
            clustersFilter: [],
            syncFilter: [],
            healthFilter: [],
            kindFilter: [],
            apiGroupFilter: [],
            hideFilters: false
        } as unknown as ResourcesListPreferences;

        const filterResults = getFilterResults(dummyApps, pref);

        renderFilter(filterResults, pref);

        const kindFilterCall = mockFilter.mock.calls.find(call => call[0].label === 'KINDS');
        expect(kindFilterCall).toBeDefined();
        expect(kindFilterCall[0].field).toBe(true);
        expect(kindFilterCall[0].abbreviations).toBe(resources);
        expect(kindFilterCall[0].abbreviations.get('Pod')).toBe('pod');
        expect(kindFilterCall[0].abbreviations.get('Service')).toBe('svc');
    });
});
