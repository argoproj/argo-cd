import * as React from 'react';
import {act, render, screen} from '@testing-library/react';
import '@testing-library/jest-dom';
import {createMemoryHistory} from 'history';
import {MemoryRouter, Route, Router} from 'react-router';

import {SettingsContainer} from './settings-container';

jest.mock('argo-ui/v2', () => ({
    KeybindingProvider: (props: {children?: React.ReactNode}) => props.children
}));

jest.mock('./settings-overview/settings-overview', () => {
    const ReactLib = require('react');
    return {SettingsOverview: () => ReactLib.createElement('div', null, 'settings overview panel')};
});

jest.mock('./repos-list/repos-list', () => {
    const ReactLib = require('react');
    return {ReposList: () => ReactLib.createElement('div', null, 'repos list panel')};
});

jest.mock('./advanced-settings/advanced-settings', () => ({
    AdvancedSettings: () => {
        throw new Error('Advanced settings failed');
    }
}));

const renderAt = (path: string) =>
    render(
        <MemoryRouter initialEntries={[path]}>
            <Route path='/settings' component={SettingsContainer} />
        </MemoryRouter>
    );

describe('SettingsContainer', () => {
    it('renders the settings overview panel', () => {
        renderAt('/settings');

        expect(screen.getByText('settings overview panel')).toBeInTheDocument();
    });

    it('recovers from a failed settings page when navigating to another settings page', () => {
        const history = createMemoryHistory({initialEntries: ['/settings/advanced']});
        render(
            <Router history={history}>
                <Route path='/settings' component={SettingsContainer} />
            </Router>,
            {onCaughtError: () => {}}
        );
        expect(screen.getByRole('heading', {name: /failed to load this page/i})).toBeInTheDocument();
        act(() => history.push('/settings'));
        expect(screen.getByText('settings overview panel')).toBeInTheDocument();
    });

    it('renders the repos list panel', () => {
        renderAt('/settings/repos');

        expect(screen.getByText('repos list panel')).toBeInTheDocument();
    });
});
