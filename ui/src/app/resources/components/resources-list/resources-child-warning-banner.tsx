import * as React from 'react';
import {RESOURCES_VIEW_DOCS_URL} from '../utils';

interface ResourcesChildWarningBannerProps {
    expanded: boolean;
    onToggle: () => void;
}

const RESOURCES_VIEW_SECTION_DOCS_URL = `${RESOURCES_VIEW_DOCS_URL}#resources-view`;

export const ResourcesChildWarningBanner = ({expanded, onToggle}: ResourcesChildWarningBannerProps) => {
    const detailsId = React.useId();

    return (
        <div className='resources-list__child-warning' role='note' aria-label='Children of managed resources are excluded'>
            <button type='button' className='resources-list__child-warning-toggle' aria-expanded={expanded} aria-controls={detailsId} onClick={onToggle}>
                <i className='fa fa-exclamation-triangle resources-list__child-warning-icon' aria-hidden='true' />
                <span className='resources-list__child-warning-title'>Children of managed resources are excluded</span>
                <i className={`fa ${expanded ? 'fa-chevron-up' : 'fa-chevron-down'} resources-list__child-warning-chevron`} aria-hidden='true' />
            </button>
            {expanded && (
                <div id={detailsId} className='resources-list__child-warning-details'>
                    <p>
                        The Resources view lists resources directly defined in the application and deployed by Argo CD. Dependent resources created by controllers on the cluster
                        (for example, the <code>ReplicaSet</code> and <code>Pod</code> objects generated from a <code>Deployment</code>) are not shown here, because Argo CD does
                        not deploy them directly. The application view also shows resources created on behalf of those defined resources. To inspect them, open the owning
                        application's resource tree.
                    </p>
                    <p>
                        For more information, see{' '}
                        <a href={RESOURCES_VIEW_SECTION_DOCS_URL} target='_blank' rel='noopener noreferrer'>
                            Resources view documentation
                        </a>
                        .
                    </p>
                </div>
            )}
        </div>
    );
};
