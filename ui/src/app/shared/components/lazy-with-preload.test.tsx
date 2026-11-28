import * as React from 'react';
import {act} from 'react';
import {createRoot} from 'react-dom/client';

import {lazyWithPreload} from './lazy-with-preload';

const Page = ({name}: {name: string}) => <span>hello {name}</span>;

async function render(element: React.ReactElement) {
    const container = document.createElement('div');
    const root = createRoot(container);
    await act(async () => root.render(element));
    return {container, root};
}

test('renders without suspending once preloaded', async () => {
    const factory = jest.fn(() => Promise.resolve({default: Page}));
    const C = lazyWithPreload(factory);
    await C.preload();
    const fallback = jest.fn(() => <i>loading</i>);
    const Fallback = () => fallback();
    const container = document.createElement('div');
    const root = createRoot(container);
    // a synchronous render (no awaiting inside act) must already show the page, never the fallback
    act(() =>
        root.render(
            <React.Suspense fallback={<Fallback />}>
                <C name='apps' />
            </React.Suspense>
        )
    );
    expect(container.textContent).toBe('hello apps');
    expect(fallback).not.toHaveBeenCalled();
    expect(factory).toHaveBeenCalledTimes(1);
});

test('falls back to React.lazy when not preloaded, loading the chunk once', async () => {
    const factory = jest.fn(() => Promise.resolve({default: Page}));
    const C = lazyWithPreload(factory);
    const {container} = await render(
        <React.Suspense fallback={<i>loading</i>}>
            <C name='apps' />
        </React.Suspense>
    );
    expect(container.textContent).toBe('hello apps');
    await C.preload();
    expect(factory).toHaveBeenCalledTimes(1);
});

test('a failed preload can be retried', async () => {
    const factory = jest.fn().mockRejectedValueOnce(new Error('chunk failed')).mockResolvedValue({default: Page});
    const C = lazyWithPreload(factory);
    await expect(C.preload()).rejects.toThrow('chunk failed');
    await expect(C.preload()).resolves.toBe(Page);
    expect(factory).toHaveBeenCalledTimes(2);
});
