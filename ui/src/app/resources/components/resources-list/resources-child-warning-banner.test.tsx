import * as React from 'react';
import {fireEvent, render, screen} from '@testing-library/react';
import '@testing-library/jest-dom';

import {ResourcesChildWarningBanner} from './resources-child-warning-banner';

const StatefulBanner = ({initialExpanded = false}: {initialExpanded?: boolean}) => {
    const [expanded, setExpanded] = React.useState(initialExpanded);
    return <ResourcesChildWarningBanner expanded={expanded} onToggle={() => setExpanded(prev => !prev)} />;
};

describe('ResourcesChildWarningBanner', () => {
    it('is collapsed by default and toggles the warning details on click', () => {
        render(<StatefulBanner />);

        const banner = screen.getByRole('note', {name: 'Children of managed resources are excluded'});
        expect(banner).toBeInTheDocument();

        const toggle = screen.getByRole('button', {name: /Children of managed resources are excluded/i});
        expect(toggle).toHaveAttribute('aria-expanded', 'false');
        expect(screen.queryByText(/The Resources view lists resources/i)).not.toBeInTheDocument();
        expect(screen.queryByRole('link', {name: 'Resources view documentation'})).not.toBeInTheDocument();

        fireEvent.click(toggle);

        expect(toggle).toHaveAttribute('aria-expanded', 'true');
        const detailsId = toggle.getAttribute('aria-controls');
        expect(detailsId).toBeTruthy();
        const details = document.getElementById(detailsId as string);
        expect(details).toBeInTheDocument();
        expect(details).toHaveTextContent(/resources directly defined in the application/i);
        expect(details).toHaveTextContent(/ReplicaSet/i);
        expect(details).toHaveTextContent(/Pod/i);
        expect(details).toHaveTextContent(/Deployment/i);
        expect(details).toHaveTextContent(/The application view also shows resources created on behalf of those defined resources/i);
        expect(details).toHaveTextContent(/open the owning application's resource tree/i);

        const docsLink = screen.getByRole('link', {name: 'Resources view documentation'});
        expect(docsLink).toHaveAttribute('href', 'https://argo-cd.readthedocs.io/en/stable/user-guide/resources-view/#resources-view');
        expect(docsLink).toHaveAttribute('target', '_blank');
        expect(docsLink).toHaveAttribute('rel', 'noopener noreferrer');
        expect(screen.queryByRole('listitem')).not.toBeInTheDocument();

        fireEvent.click(toggle);

        expect(toggle).toHaveAttribute('aria-expanded', 'false');
        expect(screen.queryByText(/The Resources view lists resources/i)).not.toBeInTheDocument();
    });
});
