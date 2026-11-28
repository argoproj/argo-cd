import {Application} from '../../../shared/models';
import {getAppsListSortOption} from './applications-list-sort';

const app = (name: string, namespace: string, creationTimestamp?: string, finishedAt?: string) =>
    ({metadata: {name, namespace, creationTimestamp}, status: {operationState: finishedAt ? {finishedAt} : undefined}}) as unknown as Application;

const sorted = (title: string, apps: Application[]) => apps.slice().sort(getAppsListSortOption(title).compare).map(item => `${item.metadata.namespace}/${item.metadata.name}`);

test('sorts by name the way the server does, then by namespace', () => {
    expect(sorted('Name', [app('app-2', 'b'), app('app-10', 'a'), app('app-2', 'a')])).toEqual(['a/app-10', 'a/app-2', 'b/app-2']);
});

test('sorts the newest application first', () => {
    expect(sorted('Created At', [app('a', 'x', '2026-01-01T00:00:00Z'), app('b', 'x', '2026-02-01T00:00:00Z'), app('c', 'x', '2026-01-01T00:00:00Z')])).toEqual(['x/b', 'x/a', 'x/c']);
});

test('sorts the most recently synced application first and never synced ones last', () => {
    expect(sorted('Synchronized', [app('a', 'x'), app('b', 'x', undefined, '2026-01-01T00:00:00Z'), app('c', 'x', undefined, '2026-02-01T00:00:00Z')])).toEqual([
        'x/c',
        'x/b',
        'x/a'
    ]);
});

test('falls back to the name order for an unknown sort option', () => {
    expect(getAppsListSortOption('Unknown').sortBy).toBe('name');
    expect(getAppsListSortOption(undefined).sortBy).toBe('name');
});
