import requests from './requests';
import {ApplicationsService} from './applications-service';
import {HealthStatuses} from '../models';

jest.mock('./requests', () => ({
    __esModule: true,
    default: {get: jest.fn()}
}));

describe('ApplicationsService resourceTree', () => {
    it('keeps the health the server returns for generated Applications of an ApplicationSet', async () => {
        const node = {kind: 'Application', group: 'argoproj.io', name: 'app1', health: {status: HealthStatuses.Degraded}};
        const query = jest.fn().mockReturnValue(Promise.resolve({body: {nodes: [node]}}));
        (requests.get as jest.Mock).mockReset().mockReturnValue({query});

        const tree = await new ApplicationsService().resourceTree('appset1', 'argocd', 'applicationset');

        expect(requests.get).toHaveBeenCalledWith('/applicationsets/appset1/resource-tree');
        expect(tree.nodes[0].health).toEqual(node.health);
    });
});
