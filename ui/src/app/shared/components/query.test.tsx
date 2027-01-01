import {act, render, screen} from '@testing-library/react';
import {createMemoryHistory} from 'history';
import * as React from 'react';
import {Route, Router} from 'react-router';

import {Context} from '../context';
import {QueryRoutePage} from './__fixtures__/query-route-page';
import {Query} from './query';

// Regression test for https://github.com/argoproj/argo-cd/issues/31076:
// a query-only navigation must re-render <Query> children so panels driven by
// the query string (project roles, sync windows) open without a page reload.
describe('Query', () => {
    it('re-renders when only the query string changes', () => {
        const history = createMemoryHistory({initialEntries: ['/settings/projects/default?tab=roles']});
        render(
            <Context.Provider value={{history} as any}>
                <Query>{q => <span data-testid='role'>{q.get('editRole') || 'none'}</span>}</Query>
            </Context.Provider>
        );
        expect(screen.getByTestId('role').textContent).toBe('none');

        act(() => history.push('/settings/projects/default?tab=roles&editRole=admin'));
        expect(screen.getByTestId('role').textContent).toBe('admin');

        act(() => history.push('/settings/projects/default?tab=roles'));
        expect(screen.getByTestId('role').textContent).toBe('none');
    });

    // How pages such as ProjectDetails use <Query>: inside a route component compiled by the React Compiler.
    // Before #31196 Jest did not run the compiler, and this case passed even with the #31076 bug.
    it('re-renders inside a compiled route component on query-only navigation', () => {
        const history = createMemoryHistory({initialEntries: ['/settings/projects/default?tab=roles']});
        render(
            <Context.Provider value={{history} as any}>
                <Router history={history}>
                    <Route path='/settings/projects/:name' component={QueryRoutePage} />
                </Router>
            </Context.Provider>
        );
        expect(screen.getByTestId('role').textContent).toBe('none');

        act(() => history.push('/settings/projects/default?tab=roles&editRole=admin'));
        expect(screen.getByTestId('role').textContent).toBe('admin');
    });

    it('renders without a history in context', () => {
        render(
            <Context.Provider value={{} as any}>
                <Query>{q => <span data-testid='role'>{q.get('editRole') || 'none'}</span>}</Query>
            </Context.Provider>
        );
        expect(screen.getByTestId('role').textContent).toBe('none');
    });
});
