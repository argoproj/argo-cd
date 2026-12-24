import {render, screen} from '@testing-library/react';
import '@testing-library/jest-dom';
import {ContextApis} from '../../../shared/context';
import * as models from '../../../shared/models';
import {services} from '../../../shared/services';
import {confirmDeletion} from './confirm-deletion-action';

jest.mock('../../../shared/services', () => ({
    services: {applications: {update: jest.fn()}}
}));

const makeApp = () =>
    ({
        metadata: {name: 'test-app', namespace: 'argocd', annotations: {team: 'a'}},
        spec: {}
    }) as unknown as models.Application;

const makeContext = (confirmed: boolean) =>
    ({
        popup: {confirm: jest.fn(() => Promise.resolve(confirmed))},
        notifications: {show: jest.fn()}
    }) as unknown as ContextApis;

describe('confirmDeletion', () => {
    beforeEach(() => jest.clearAllMocks());

    it('does nothing when the user cancels', async () => {
        await confirmDeletion(makeApp(), 'Confirm Deletion', 'sure?', makeContext(false));
        expect(services.applications.update).not.toHaveBeenCalled();
    });

    it('sends the confirmation annotation without changing the app it was given', async () => {
        jest.mocked(services.applications.update).mockResolvedValue({} as models.Application);
        const app = makeApp();
        await confirmDeletion(app, 'Confirm Deletion', 'sure?', makeContext(true));

        const [sent, opts] = jest.mocked(services.applications.update).mock.calls[0];
        expect(sent.metadata.annotations[models.AppDeletionConfirmedAnnotation]).toBeTruthy();
        expect(sent.metadata.annotations.team).toBe('a');
        expect(opts).toEqual({validate: false});
        expect(app.metadata.annotations).toEqual({team: 'a'});
    });

    it('shows an error when the update fails', async () => {
        jest.mocked(services.applications.update).mockRejectedValue(new Error('permission denied'));
        const ctx = makeContext(true);
        await confirmDeletion(makeApp(), 'Confirm Pruning', 'sure?', ctx);

        expect(ctx.notifications.show).toHaveBeenCalledTimes(1);
        render(jest.mocked(ctx.notifications.show).mock.calls[0][0].content as React.ReactElement);
        expect(screen.getByText(/Unable to confirm pruning/)).toBeInTheDocument();
    });
});
