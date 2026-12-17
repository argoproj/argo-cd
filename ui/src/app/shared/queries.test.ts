import {newQueryClient} from './query-client';
import {accountQueries} from './queries';
import {services} from './services';

jest.mock('./services', () => ({services: {accounts: {canI: jest.fn()}}}));

describe('accountQueries.canI', () => {
    const canI = services.accounts.canI as jest.Mock;
    let notifications: {show: jest.Mock};
    let client: ReturnType<typeof newQueryClient>;

    beforeEach(() => {
        canI.mockReset().mockResolvedValue(true);
        notifications = {show: jest.fn()};
        client = newQueryClient(notifications as any);
    });

    afterEach(() => client.clear());

    it('shares one request between concurrent and later checks of the same permission', async () => {
        const results = await Promise.all([
            client.fetchQuery(accountQueries.canI('logs', 'get', 'default/app')),
            client.fetchQuery(accountQueries.canI('logs', 'get', 'default/app'))
        ]);
        expect(await client.fetchQuery(accountQueries.canI('logs', 'get', 'default/app'))).toBe(true);

        expect(results).toEqual([true, true]);
        expect(canI).toHaveBeenCalledTimes(1);
        expect(canI).toHaveBeenCalledWith('logs', 'get', 'default/app');
    });

    it('checks each permission separately', async () => {
        canI.mockImplementation((resource: string) => Promise.resolve(resource !== 'exec'));

        expect(await client.fetchQuery(accountQueries.canI('logs', 'get', 'default/app'))).toBe(true);
        expect(await client.fetchQuery(accountQueries.canI('exec', 'create', 'default/app'))).toBe(false);
        expect(await client.fetchQuery(accountQueries.canI('logs', 'get', 'default/other'))).toBe(true);

        expect(canI).toHaveBeenCalledTimes(3);
    });

    it('retries a failed check on the next call without notifying', async () => {
        canI.mockRejectedValueOnce({status: 500});

        await expect(client.fetchQuery(accountQueries.canI('logs', 'get', 'default/app'))).rejects.toEqual({status: 500});
        expect(await client.fetchQuery(accountQueries.canI('logs', 'get', 'default/app'))).toBe(true);

        expect(canI).toHaveBeenCalledTimes(2);
        expect(notifications.show).not.toHaveBeenCalled();
    });

    it('checks again after the cache is cleared on login', async () => {
        await client.fetchQuery(accountQueries.canI('logs', 'get', 'default/app'));
        client.clear();
        await client.fetchQuery(accountQueries.canI('logs', 'get', 'default/app'));

        expect(canI).toHaveBeenCalledTimes(2);
    });
});
