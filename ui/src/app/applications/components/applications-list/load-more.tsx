import * as React from 'react';

import {VIRTUAL_THRESHOLD} from './virtual-scroll';

import './load-more.scss';

// Batch size of the "all" page size. It is above VIRTUAL_THRESHOLD so that the list is virtualized from the first
// batch: switching to virtual scrolling later remounts the list and loses the scroll position.
export const INFINITE_PAGE_SIZE = VIRTUAL_THRESHOLD + 1;

export interface LoadMoreProps {
    hasMore: boolean;
    loading: boolean;
    failed: boolean;
    onLoadMore: () => void;
}

// Loads the next batch when it scrolls into view. Key it on the number of loaded rows: right after a batch is added
// the button is still visible at its old position, and without remounting it would load the next batch at once.
export const LoadMore: React.FC<LoadMoreProps> = ({hasMore, loading, failed, onLoadMore}) => {
    const buttonRef = React.useRef<HTMLButtonElement>(null);
    const [visible, setVisible] = React.useState(false);

    // The button is removed when there is nothing to load and may come back later, so observe it again then.
    const showButton = hasMore || failed;

    React.useEffect(() => {
        const buttonNode = buttonRef.current;
        // No IntersectionObserver in jsdom and older browsers: the button works on click only.
        if (!buttonNode || typeof IntersectionObserver === 'undefined') {
            return undefined;
        }

        const observer = new IntersectionObserver(entries => setVisible(entries.some(entry => entry.isIntersecting)));
        observer.observe(buttonNode);

        return () => {
            observer.disconnect();
            setVisible(false);
        };
    }, [showButton]);

    React.useEffect(() => {
        // No automatic retry after a failure; the user retries with the button.
        if (visible && hasMore && !loading && !failed) {
            onLoadMore();
        }
    }, [visible, hasMore, loading, failed, onLoadMore]);

    if (!showButton) {
        return null;
    }

    return (
        <div className='load-more'>
            {failed && <div className='load-more__error'>Failed to load more applications.</div>}
            <button ref={buttonRef} type='button' className='argo-button argo-button--base-o' disabled={loading} onClick={onLoadMore}>
                {loading ? (
                    <>
                        <i className='fa fa-circle-notch fa-spin' /> Loading...
                    </>
                ) : failed ? (
                    'Retry'
                ) : (
                    'Load more'
                )}
            </button>
        </div>
    );
};

// Whether an app reported by the watch belongs to the rows loaded so far. Apps sorted after the last loaded row
// arrive with their batch.
export function isWithinLoadedWindow<T>(item: T, lastLoaded: T | undefined, complete: boolean, compare: (a: T, b: T) => number): boolean {
    return complete || lastLoaded === undefined || compare(item, lastLoaded) <= 0;
}
