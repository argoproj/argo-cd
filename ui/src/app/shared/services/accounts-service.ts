import {Account} from '../models';
import requests from './requests';

export class AccountsService {
    // RBAC answers are cached for the lifetime of the page to avoid repeating the same can-i
    // request on every render. Failed requests are not cached.
    private canICache = new Map<string, Promise<boolean>>();

    public list(): Promise<Account[]> {
        return requests.get('/account').then(res => (res.body.items || []) as Account[]);
    }

    public get(name: string): Promise<Account> {
        return requests.get(`/account/${name}`).then(res => res.body as Account);
    }

    public changePassword(name: string, currentPassword: string, newPassword: string): Promise<boolean> {
        return requests
            .put('/account/password')
            .send({currentPassword, name, newPassword})
            .then(res => res.status === 200);
    }

    public createToken(name: string, tokenId: string, expiresIn: number): Promise<string> {
        return requests
            .post(`/account/${name}/token`)
            .send({expiresIn, id: tokenId})
            .then(res => res.body.token as string);
    }

    public deleteToken(name: string, id: string): Promise<any> {
        return requests.delete(`/account/${name}/token/${id}`);
    }

    public canI(resource: string, action: string, subresource: string): Promise<boolean> {
        const key = `${resource}/${action}/${subresource}`;
        let result = this.canICache.get(key);
        if (!result) {
            result = requests.get(`/account/can-i/${key}`).then(res => res.body.value === 'yes');
            result.catch(() => {
                if (this.canICache.get(key) === result) {
                    this.canICache.delete(key);
                }
            });
            this.canICache.set(key, result);
        }
        return result;
    }

    public clearCanICache() {
        this.canICache.clear();
    }
}
