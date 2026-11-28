import {EMPTY} from 'rxjs';

import {ApplicationsService} from './applications-service';
import requests from './requests';

jest.mock('./requests', () => ({
    __esModule: true,
    default: {
        get: jest.fn(),
        loadEventSource: jest.fn()
    }
}));

function mockList() {
    const query = jest.fn(() => Promise.resolve({body: {items: []}}));
    jest.mocked(requests.get).mockReturnValue({query} as any);
    return query;
}

function watchedURL(): URL {
    const url = jest.mocked(requests.loadEventSource).mock.lastCall[0];
    return new URL(url, 'http://localhost');
}

beforeEach(() => {
    jest.mocked(requests.loadEventSource).mockReturnValue(EMPTY);
});

test('list sends the paging and filter fields', async () => {
    const query = mockList();

    await new ApplicationsService().list(['p'], 'application', {
        fields: ['items.metadata.name'],
        offset: 20,
        limit: 10,
        clusters: ['a', 'b'],
        autoSyncEnabled: false,
        names: ['x']
    });

    expect(query).toHaveBeenCalledWith(
        expect.objectContaining({
            projects: ['p'],
            fields: 'items.metadata.name',
            offset: 20,
            limit: 10,
            clusters: ['a', 'b'],
            autoSyncEnabled: false,
            names: ['x']
        })
    );
});

test('list leaves unset fields out of the query', async () => {
    const query = mockList();

    await new ApplicationsService().list(['p'], 'application', {fields: ['items.metadata.name']});

    const sent = (query.mock.lastCall as any[])[0];
    expect(sent).not.toHaveProperty('offset');
    expect(sent).not.toHaveProperty('limit');
    expect(sent).not.toHaveProperty('search');
    expect(sent).not.toHaveProperty('clusters');
});

test('watch appends array and scalar fields', () => {
    new ApplicationsService().watch('application', {projects: ['p']}, {fields: ['result.type'], minName: 'a', maxName: 'm', healthStatuses: ['Healthy', 'Degraded']});

    const params = watchedURL().searchParams;
    expect(params.getAll('projects')).toEqual(['p']);
    expect(params.get('minName')).toBe('a');
    expect(params.get('maxName')).toBe('m');
    expect(params.getAll('healthStatuses')).toEqual(['Healthy', 'Degraded']);
});

test('watch sends a false boolean rather than dropping it', () => {
    new ApplicationsService().watch('application', {}, {fields: ['result.type'], autoSyncEnabled: false});

    expect(watchedURL().searchParams.get('autoSyncEnabled')).toBe('false');
});
