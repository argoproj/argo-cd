import {useQuery} from '@tanstack/react-query';
import {Page as ArgoPage, Toolbar} from 'argo-ui';
import * as React from 'react';
import {Observable} from 'rxjs';

import {useViewPreferences} from '../../hooks/use-view-preferences';
import {userQueries} from '../../queries';
import requests from '../../services/requests';
import {pauseAutoLogin} from '../../sso-auto-login';

import './page.scss';

export function getLoginURL(returnURL: string): string {
    return `${requests.toAbsURL('/login')}?return_url=${encodeURIComponent(returnURL)}`;
}

export const AuthOption: React.FC = () => {
    // The User Info page mounts its toolbar after loading this same query.
    const userInfo = useQuery({...userQueries.info(), refetchOnMount: false});
    if (!userInfo.data) {
        return null;
    }
    return userInfo.data.loggedIn ? (
        <button
            className='login-logout-button'
            onClick={() => {
                pauseAutoLogin();
                window.location.href = requests.toAbsURL('/auth/logout');
            }}>
            Log out
        </button>
    ) : (
        <button className='login-logout-button' onClick={() => (window.location.href = getLoginURL(location.href))}>
            Log in
        </button>
    );
};

interface PageProps {
    title: string;
    toolbar?: Toolbar | Observable<Toolbar>;
    topBarTitle?: string;
    useTitleOnly?: boolean;
    children?: React.ReactNode;
}

// Check if toolbar has content (tools or actionMenu)
const hasToolbarContent = (toolbar: Toolbar | Observable<Toolbar> | undefined): boolean => {
    if (!toolbar) {
        return false;
    }

    // If it's an Observable, we can't check synchronously, so assume it has content
    if (toolbar instanceof Observable) {
        return true;
    }

    // Check if toolbar has tools or actionMenu with items
    return !!(toolbar.tools || (toolbar.actionMenu && toolbar.actionMenu.items && toolbar.actionMenu.items.length > 0));
};

export const Page = (props: PageProps) => {
    const hideSidebar = useViewPreferences(pref => pref.hideSidebar);
    const applyPageWrapper = !hasToolbarContent(props.toolbar);

    return (
        <div className={`${applyPageWrapper ? 'page-wrapper' : ''} ${hideSidebar ? 'sb-page-wrapper__sidebar-collapsed' : 'sb-page-wrapper'}`}>
            <ArgoPage title={props.title} children={props.children} topBarTitle={props.topBarTitle} useTitleOnly={props.useTitleOnly} toolbar={props.toolbar} />
        </div>
    );
};
