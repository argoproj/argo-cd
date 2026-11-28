import * as React from 'react';

export type PreloadableComponent<P> = React.FC<P> & {preload: () => Promise<React.ComponentType<P>>};

// lazyWithPreload is React.lazy plus a preload() that starts loading the chunk early. Once the chunk has
// loaded, the component renders the module directly instead of through React.lazy, so it never suspends.
// That matters for the first page the user lands on: a suspended tree is revealed only after React's
// fallback throttle (300 ms in React 19), which delays the page and every request it makes on mount.
export function lazyWithPreload<P>(factory: () => Promise<{default: React.ComponentType<P>}>): PreloadableComponent<P> {
    let loaded: React.ComponentType<P> | undefined;
    let pending: Promise<React.ComponentType<P>> | undefined;
    const preload = () => {
        if (!pending) {
            pending = factory().then(m => {
                loaded = m.default;
                return m.default;
            });
            // a failed load must stay retryable (React.lazy below reports it through the error boundary)
            pending.catch(() => {
                pending = undefined;
            });
        }
        return pending;
    };
    const Lazy = React.lazy(() => preload().then(c => ({default: c})));
    const Component = (props: P) => {
        const C = loaded || Lazy;
        return <C {...(props as any)} />;
    };
    return Object.assign(Component, {preload});
}
