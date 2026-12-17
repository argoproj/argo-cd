import {fireEvent, render, screen, waitFor} from '@testing-library/react';
import * as React from 'react';

import * as models from '../../../shared/models';
import {services} from '../../../shared/services';
import {AuthSettingsCtx} from '../../../shared/context';
import {ApplicationDeploymentHistoryDetails} from './application-deployment-history-details';

jest.mock('../../../shared/services', () => ({
    services: {
        repos: {
            appDetails: jest.fn()
        }
    }
}));

// Resolve `load(input)` and render the children, so the expanded section requests repo details without a backend.
jest.mock('argo-ui', () => {
    const actual = jest.requireActual('argo-ui');
    const react = require('react');
    const MockDataLoader = ({load, input, children}: any) => {
        const [state, setState] = react.useState<{ready: boolean; data: any}>({ready: false, data: undefined});
        react.useEffect(() => {
            let alive = true;
            Promise.resolve(load(input)).then((data: any) => alive && setState({ready: true, data}));
            return () => {
                alive = false;
            };
        }, []);
        return state.ready ? children(state.data) : null;
    };
    return {...actual, DataLoader: MockDataLoader};
});

// The rendered details and revision metadata are not under test here and depend on backend services.
jest.mock('../application-parameters/application-parameters', () => ({ApplicationParameters: (): null => null}));
jest.mock('./revision-metadata-rows', () => ({RevisionMetadataRows: (): null => null}));
jest.mock('../../../shared/components', () => ({
    Repo: ({url}: {url: string}) => <span>{url}</span>,
    Revision: ({revision}: {revision: string}) => <span>{revision}</span>
}));

const repoURL = 'https://github.com/example/repo';
const deploymentId = 5;

function application(multiSource: boolean): models.Application {
    const source = {repoURL, path: 'guestbook', targetRevision: 'HEAD'} as models.ApplicationSource;
    const history = multiSource
        ? {id: deploymentId, revisions: ['abc123'], sources: [source], deployedAt: '2026-01-01T00:00:00Z'}
        : {id: deploymentId, revision: 'abc123', source, deployedAt: '2026-01-01T00:00:00Z'};
    return {
        metadata: {name: 'guestbook', namespace: 'apps'},
        spec: {project: 'default', ...(multiSource ? {sources: [source]} : {source})},
        status: {history: [history]}
    } as unknown as models.Application;
}

describe('ApplicationDeploymentHistoryDetails', () => {
    const appDetails = services.repos.appDetails as jest.Mock;

    beforeEach(() => {
        appDetails.mockReset();
        appDetails.mockResolvedValue({type: 'Directory'});
    });

    test.each([
        [false, true, 'apps/guestbook'],
        [false, false, 'guestbook'],
        [true, true, 'apps/guestbook'],
        [true, false, 'guestbook']
    ])(
        'requests repo details of a deployment with the app name qualified per apps-in-any-namespace (multi-source: %s, enabled: %s)',
        async (multiSource, appsInAnyNamespaceEnabled, expectedName) => {
            // Apps outside the control plane namespace must be requested as <namespace>/<name>; otherwise the API server
            // cannot find the app and requires "applications, create" permissions (https://github.com/argoproj/argo-cd/issues/21200).
            const app = application(multiSource);
            render(
                <AuthSettingsCtx.Provider value={{appsInAnyNamespaceEnabled} as models.AuthSettings}>
                    <ApplicationDeploymentHistoryDetails app={app} info={app.status.history[0]} index={0} />
                </AuthSettingsCtx.Provider>
            );

            fireEvent.click(screen.getByText(multiSource ? 'Source 1 Parameters' : 'Source Parameters'));

            await waitFor(() => expect(appDetails).toHaveBeenCalledTimes(1));
            expect(appDetails).toHaveBeenCalledWith(expect.objectContaining({repoURL, targetRevision: 'abc123'}), expectedName, 'default', 0, deploymentId);
        }
    );
});
