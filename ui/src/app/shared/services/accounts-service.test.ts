import requests from './requests';
import {AccountsService} from './accounts-service';

jest.mock('./requests', () => ({
    __esModule: true,
    default: {get: jest.fn()}
}));

describe('AccountsService.canI', () => {
    const get = requests.get as jest.Mock;

    beforeEach(() => {
        get.mockReset().mockResolvedValue({body: {value: 'yes'}});
    });

    it('sends a single request for repeated checks of the same permission', async () => {
        const service = new AccountsService();

        const results = await Promise.all([service.canI('logs', 'get', 'default/app'), service.canI('logs', 'get', 'default/app')]);
        expect(await service.canI('logs', 'get', 'default/app')).toBe(true);

        expect(results).toEqual([true, true]);
        expect(get).toHaveBeenCalledTimes(1);
        expect(get).toHaveBeenCalledWith('/account/can-i/logs/get/default/app');
    });

    it('caches each permission separately', async () => {
        const service = new AccountsService();
        get.mockImplementation((url: string) => Promise.resolve({body: {value: url.includes('/exec/') ? 'no' : 'yes'}}));

        expect(await service.canI('logs', 'get', 'default/app')).toBe(true);
        expect(await service.canI('exec', 'create', 'default/app')).toBe(false);
        expect(await service.canI('logs', 'get', 'default/other')).toBe(true);

        expect(get).toHaveBeenCalledTimes(3);
    });

    it('does not cache failed requests', async () => {
        const service = new AccountsService();
        get.mockRejectedValueOnce(new Error('unavailable'));

        await expect(service.canI('logs', 'get', 'default/app')).rejects.toThrow('unavailable');
        expect(await service.canI('logs', 'get', 'default/app')).toBe(true);

        expect(get).toHaveBeenCalledTimes(2);
    });

    it('requests the permission again after the cache is cleared', async () => {
        const service = new AccountsService();

        await service.canI('logs', 'get', 'default/app');
        service.clearCanICache();
        await service.canI('logs', 'get', 'default/app');

        expect(get).toHaveBeenCalledTimes(2);
    });
});
