import * as models from '../../../shared/models';
import {APP_SORT_OPTIONS} from './applications-list-sort';

const compareBy = (title: string) => APP_SORT_OPTIONS.find(o => o.title === title)!.compare;

function app(name: string, finishedAt?: string, creationTimestamp = '2026-01-01T00:00:00Z'): models.Application {
    return {
        metadata: {name, namespace: 'argocd', creationTimestamp},
        status: {operationState: finishedAt ? {finishedAt} : undefined}
    } as any;
}

const names = (apps: models.Application[]) => apps.map(a => a.metadata.name);

describe('APP_SORT_OPTIONS', () => {
    it('sorts names with numbers numerically', () => {
        const apps = ['app-10', 'app-9', 'app-1', 'web-2', 'api-100', 'api-20'].map(n => app(n));
        expect(names(apps.sort(compareBy('Name')))).toEqual(['api-20', 'api-100', 'app-1', 'app-9', 'app-10', 'web-2']);
    });

    it('orders names exactly as localeCompare with numeric collation does', () => {
        const generated = Array.from(
            {length: 500},
            (_, i) => `${['payments', 'search', 'Ops', 'data-2'][i % 4]}-svc${(i * 7) % 97}-${['dev', 'prod', 'prod-eu'][i % 3]}-${i % 13}`
        );
        const apps = generated.map(n => app(n));
        const expected = apps.slice().sort((a, b) => a.metadata.name.localeCompare(b.metadata.name, undefined, {numeric: true}));
        expect(apps.slice().sort(compareBy('Name'))).toEqual(expected);
    });

    it('compares applications that never synced consistently in both argument orders', () => {
        const compare = compareBy('Synchronized');
        const never = app('never');
        const synced = app('synced', '2026-01-02T00:00:00Z');
        expect(compare(never, synced)).not.toBe(0);
        expect(Math.sign(compare(never, synced))).toBe(-Math.sign(compare(synced, never)));
        expect(compare(app('a'), app('b'))).toBe(0);
    });

    it('lists the most recently synced first and never-synced applications last', () => {
        const apps = [app('never-1'), app('old', '2026-01-01T00:00:00Z'), app('never-2'), app('new', '2026-01-03T00:00:00Z'), app('mid', '2026-01-02T00:00:00Z')];
        const sorted = names(apps.sort(compareBy('Synchronized')));
        expect(sorted.slice(0, 3)).toEqual(['new', 'mid', 'old']);
        expect(sorted.slice(3).sort()).toEqual(['never-1', 'never-2']);
    });

    it('never returns undefined for Created At, even without a timestamp', () => {
        const compare = compareBy('Created At');
        const withTime = app('a');
        const without = app('b');
        delete without.metadata.creationTimestamp;
        expect(typeof compare(withTime, without)).toBe('number');
        expect(Math.sign(compare(without, withTime))).toBe(-Math.sign(compare(withTime, without)));
    });
});
