import {QueryClientProvider} from '@tanstack/react-query';
import * as React from 'react';
import {act, fireEvent, render, screen, within} from '@testing-library/react';
import {Context} from '../../../shared/context';
import {newQueryClient} from '../../../shared/query-client';
import {services} from '../../../shared/services';
import * as models from '../../../shared/models';
import {ApplicationsDetailsAppDropdown} from './application-details-app-dropdown';

jest.mock('../../../shared/services', () => ({
    services: {
        applications: {
            list: jest.fn(() =>
                Promise.resolve({
                    items: [
                        {kind: 'Application', metadata: {name: 'guestbook', namespace: 'argocd'}},
                        {kind: 'Application', metadata: {name: 'guestbook-2', namespace: 'argocd'}},
                        {kind: 'Application', metadata: {name: 'guestbook-set-a', namespace: 'argocd', ownerReferences: [{kind: 'ApplicationSet', name: 'guestbook-set'}]}},
                        {kind: 'Application', metadata: {name: 'guestbook-set-b', namespace: 'argocd', ownerReferences: [{kind: 'ApplicationSet', name: 'guestbook-set'}]}}
                    ]
                })
            )
        }
    }
}));

// DropDown repositions itself in a 0 ms timer after its content changes; let it fire before the test unmounts it.
const settle = () => act(() => new Promise(resolve => setTimeout(resolve, 10)));

const ctx = {baseHref: '/', navigation: {goto: jest.fn()}} as any;

const renderDropdown = (props: {appName: string; objectListKind: string; application?: models.Application}) =>
    render(
        <QueryClientProvider client={newQueryClient({show: jest.fn()} as any)}>
            <Context.Provider value={ctx}>
                <ApplicationsDetailsAppDropdown {...props} />
            </Context.Provider>
        </QueryClientProvider>
    );

describe('ApplicationsDetailsAppDropdown', () => {
    beforeEach(() => jest.clearAllMocks());

    it('renders each application as a link to its details page', async () => {
        renderDropdown({appName: 'guestbook', objectListKind: 'application'});
        fireEvent.click(screen.getByText('guestbook')); 
        const link = await screen.findByRole('link', {name: /guestbook-2/});
        expect(link).toHaveAttribute('href', '/applications/argocd/guestbook-2');
    });

	it('navigates in the same tab on a plain click', async () => {
    	renderDropdown({appName: 'guestbook', objectListKind: 'application'});
        fireEvent.click(screen.getByText('guestbook'));        
        const link = await screen.findByRole('link', {name: /guestbook-2/});
        fireEvent.click(link);
        expect(ctx.navigation.goto).toHaveBeenCalled();
    });
    it('leaves modifier clicks to the browser', async () => {
      	renderDropdown({appName: 'guestbook', objectListKind: 'application'});
        fireEvent.click(screen.getByText('guestbook'));        
        const link = await screen.findByRole('link', {name: /guestbook-2/});
       	fireEvent.click(link, {ctrlKey: true});
       	expect(ctx.navigation.goto).not.toHaveBeenCalled();
    });
    it('renders ApplicationSet siblings as links', async () => {
        const application = {
            metadata: {
                name: 'guestbook-set-a',
                namespace: 'argocd',
                ownerReferences: [{kind: 'ApplicationSet', name: 'guestbook-set'}]
            }
        } as unknown as models.Application;

        renderDropdown({appName: 'guestbook-set-a', objectListKind: 'application', application});
        fireEvent.click(screen.getByText('guestbook-set-a'));
        await screen.findByText('IN SET: guestbook-set');
        const link = await screen.findByRole('link', {name: /guestbook-set-b/});
        expect(link).toHaveAttribute('href', '/applications/argocd/guestbook-set-b');
    });

    const setApp = {
        metadata: {name: 'guestbook-set-a', namespace: 'argocd', ownerReferences: [{kind: 'ApplicationSet', name: 'guestbook-set'}]}
    } as unknown as models.Application;

    it('puts one divider between the siblings and the other applications, none above the siblings', async () => {
        renderDropdown({appName: 'guestbook-set-a', objectListKind: 'application', application: setApp});
        fireEvent.click(screen.getByText('guestbook-set-a'));
        await screen.findByText('IN SET: guestbook-set');
        expect(screen.getAllByRole('separator')).toHaveLength(1);
        expect(screen.getByRole('separator').previousElementSibling).toHaveTextContent('guestbook-set-b');
        await settle();
    });

    it('drops the divider below the siblings when no other application matches the filter', async () => {
        renderDropdown({appName: 'guestbook-set-a', objectListKind: 'application', application: setApp});
        fireEvent.click(screen.getByText('guestbook-set-a'));
        await screen.findByText('IN SET: guestbook-set');
        fireEvent.change(screen.getByRole('textbox'), {target: {value: 'set-'}});
        expect(screen.queryByRole('separator')).toBeNull();
        await settle();
    });

    it('keeps a divider below the filter when there are no siblings', async () => {
        renderDropdown({appName: 'guestbook', objectListKind: 'application'});
        fireEvent.click(screen.getByText('guestbook'));
        const list = (await screen.findByRole('link', {name: /guestbook-2/})).closest('ul');
        expect(within(list).getAllByRole('separator')).toHaveLength(1);
        await settle();
    });

    it('draws no divider when the filter matches nothing', async () => {
        renderDropdown({appName: 'guestbook-set-a', objectListKind: 'application', application: setApp});
        fireEvent.click(screen.getByText('guestbook-set-a'));
        await screen.findByText('IN SET: guestbook-set');
        fireEvent.change(screen.getByRole('textbox'), {target: {value: 'no-such-app'}});
        expect(screen.queryByRole('separator')).toBeNull();
        await settle();
    });

    it('loads the list on first open and reuses it when reopened', async () => {
        renderDropdown({appName: 'guestbook', objectListKind: 'application'});
        expect(services.applications.list).not.toHaveBeenCalled();
        fireEvent.click(screen.getByText('guestbook'));
        await screen.findByRole('link', {name: /guestbook-2/});
        fireEvent.click(screen.getByText('guestbook'));
        fireEvent.click(screen.getByText('guestbook'));
        await screen.findByRole('link', {name: /guestbook-2/});
        expect(services.applications.list).toHaveBeenCalledTimes(1);
    });
});
