import {Application} from '../../../shared/models';
import {collectMetadataValues} from './applications-list-stats';

const app = (name: string, opts: {labels?: {[k: string]: string}} = {}) => ({metadata: {name, namespace: 'argocd', labels: opts.labels}}) as unknown as Application;

test('collectMetadataValues groups values by key in first-seen order', () => {
    const items = [app('a', {labels: {team: 'x', env: 'prod'}}), app('b', {labels: {team: 'y'}}), app('c', {labels: {team: 'x'}}), app('d')];
    expect(collectMetadataValues(items, 'labels')).toEqual([
        {key: 'team', values: ['x', 'y']},
        {key: 'env', values: ['prod']}
    ]);
});
