import {act, fireEvent, render, screen} from '@testing-library/react';
import * as React from 'react';

import {isWithinLoadedWindow, LoadMore} from './load-more';

let notifyObserver: IntersectionObserverCallback;

beforeEach(() => {
    notifyObserver = undefined;
    (global as any).IntersectionObserver = class {
        public root: Element = null;
        public rootMargin = '';
        public thresholds: number[] = [];
        constructor(callback: IntersectionObserverCallback) {
            notifyObserver = callback;
        }
        public observe = jest.fn();
        public unobserve = jest.fn();
        public disconnect = jest.fn();
        public takeRecords = (): IntersectionObserverEntry[] => [];
    };
});

const scrollIntoView = () => act(() => notifyObserver([{isIntersecting: true} as IntersectionObserverEntry], null));

const renderButton = (props: Partial<React.ComponentProps<typeof LoadMore>> = {}) => {
    const onLoadMore = jest.fn();
    const view = render(<LoadMore hasMore={true} loading={false} failed={false} onLoadMore={onLoadMore} {...props} />);
    return {onLoadMore, ...view};
};

describe('LoadMore', () => {
    test('requests the next batch once the button scrolls into view', () => {
        const {onLoadMore} = renderButton();

        expect(onLoadMore).not.toHaveBeenCalled();

        scrollIntoView();

        expect(onLoadMore).toHaveBeenCalledTimes(1);
    });

    test('does not request another batch while one is in flight', () => {
        const {onLoadMore} = renderButton({loading: true});

        scrollIntoView();

        expect(onLoadMore).not.toHaveBeenCalled();
        expect(screen.getByRole('button')).toBeDisabled();
    });

    test('stops auto-loading after a failure so a failing server is not retried in a loop', () => {
        const {onLoadMore} = renderButton({failed: true});

        scrollIntoView();

        expect(onLoadMore).not.toHaveBeenCalled();
        expect(screen.getByText('Failed to load more applications.')).toBeInTheDocument();
    });

    test('retries the failed batch when clicked', () => {
        const {onLoadMore} = renderButton({failed: true});
        scrollIntoView();

        fireEvent.click(screen.getByRole('button', {name: 'Retry'}));

        expect(onLoadMore).toHaveBeenCalledTimes(1);
    });

    test('stays out of the way once every row has been fetched', () => {
        const {container} = renderButton({hasMore: false});

        expect(container).toBeEmptyDOMElement();
    });

    test('still offers a retry when the last batch failed at the end of the list', () => {
        renderButton({hasMore: false, failed: true});

        expect(screen.getByRole('button', {name: 'Retry'})).toBeInTheDocument();
    });

    test('re-reads its position when the caller remounts it after a batch', () => {
        const onLoadMore = jest.fn();
        const props = {hasMore: true, failed: false, onLoadMore};
        const {rerender} = render(<LoadMore key={0} {...props} loading={false} />);
        scrollIntoView();
        expect(onLoadMore).toHaveBeenCalledTimes(1);

        rerender(<LoadMore key={0} {...props} loading={true} />);
        // New batch: the caller changes the key, so the old visibility is not reused.
        rerender(<LoadMore key={1} {...props} loading={false} />);

        expect(onLoadMore).toHaveBeenCalledTimes(1);

        // Once the fresh observer reports the button's new position, loading resumes.
        scrollIntoView();

        expect(onLoadMore).toHaveBeenCalledTimes(2);
    });

    test('watches the button again when it returns after everything had been loaded', () => {
        const onLoadMore = jest.fn();
        const props = {loading: false, failed: false, onLoadMore};
        const {rerender} = render(<LoadMore {...props} hasMore={false} />);

        // The button comes back after a stats refresh and has to be observed again.
        rerender(<LoadMore {...props} hasMore={true} />);
        scrollIntoView();

        expect(onLoadMore).toHaveBeenCalledTimes(1);
    });

    test('does not re-request on a re-render that changes nothing', () => {
        const {onLoadMore, rerender} = renderButton();
        scrollIntoView();
        expect(onLoadMore).toHaveBeenCalledTimes(1);

        rerender(<LoadMore hasMore={true} loading={false} failed={false} onLoadMore={onLoadMore} />);

        expect(onLoadMore).toHaveBeenCalledTimes(1);
    });
});

describe('isWithinLoadedWindow', () => {
    const byName = (a: string, b: string) => (a === b ? 0 : a < b ? -1 : 1);
    const newestFirst = (a: number, b: number) => b - a;

    test('takes rows inside the loaded prefix', () => {
        expect(isWithinLoadedWindow('bulk-05', 'bulk-10', false, byName)).toBe(true);
    });

    test('takes the row sitting exactly on the boundary', () => {
        expect(isWithinLoadedWindow('bulk-10', 'bulk-10', false, byName)).toBe(true);
    });

    test('drops rows the user has not scrolled to yet', () => {
        expect(isWithinLoadedWindow('bulk-12', 'bulk-10', false, byName)).toBe(false);
        expect(isWithinLoadedWindow('bulk-35', 'bulk-10', false, byName)).toBe(false);
    });

    test('takes everything once the whole result set has been fetched', () => {
        expect(isWithinLoadedWindow('bulk-35', 'bulk-10', true, byName)).toBe(true);
    });

    test('takes everything before the first batch has landed', () => {
        expect(isWithinLoadedWindow('bulk-01', undefined, false, byName)).toBe(true);
    });

    test('a new row inside the window shows up straight away', () => {
        expect(isWithinLoadedWindow('bulk-05a', 'bulk-10', false, byName)).toBe(true);
    });

    test('follows the sort order of the list', () => {
        expect(isWithinLoadedWindow(300, 200, false, newestFirst)).toBe(true);
        expect(isWithinLoadedWindow(100, 200, false, newestFirst)).toBe(false);
    });
});
