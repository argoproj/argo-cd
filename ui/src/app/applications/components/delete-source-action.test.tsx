import '@testing-library/jest-dom';
import {AppContext} from '../../shared/context';
import * as models from '../../shared/models';
import {services} from '../../shared/services';
import {deleteSourceAction} from './utils';

jest.mock('../../shared/services', () => ({
    services: {applications: {update: jest.fn()}}
}));

const sources = (): models.ApplicationSource[] => [
    {repoURL: 'https://example.com/a.git', path: 'a'} as models.ApplicationSource,
    {repoURL: 'https://example.com/b.git', path: 'b'} as models.ApplicationSource,
    {repoURL: 'https://example.com/c.git', path: 'c'} as models.ApplicationSource
];

// Opens the delete-source prompt and returns its submit handler and the notifications mock.
const openPrompt = (app: models.Application, source: models.ApplicationSource) => {
    const prompt = jest.fn();
    const show = jest.fn();
    deleteSourceAction(app, source, {apis: {popup: {prompt}, notifications: {show}}} as unknown as AppContext);
    const submit = prompt.mock.calls[0][2].submit as (vals: unknown, api: unknown, close: () => void) => Promise<void>;
    return {submit, show};
};

describe('deleteSourceAction', () => {
    beforeEach(() => jest.clearAllMocks());

    it('removes only the chosen source, also when retried after a failure', async () => {
        const app = {metadata: {name: 'app', namespace: 'argocd'}, spec: {sources: sources()}} as unknown as models.Application;
        const chosen = app.spec.sources[1];
        const {submit, show} = openPrompt(app, chosen);
        const close = jest.fn();

        jest.mocked(services.applications.update).mockRejectedValueOnce(new Error('conflict'));
        await submit({}, null, close);
        expect(show).toHaveBeenCalledTimes(1);
        expect(close).not.toHaveBeenCalled();
        expect(app.spec.sources.map(s => s.path)).toEqual(['a', 'b', 'c']);

        jest.mocked(services.applications.update).mockResolvedValueOnce(app);
        await submit({}, null, close);
        const sent = jest.mocked(services.applications.update).mock.calls[1][0];
        expect(sent.spec.sources.map(s => s.path)).toEqual(['a', 'c']);
        expect(close).toHaveBeenCalledTimes(1);
    });
});
