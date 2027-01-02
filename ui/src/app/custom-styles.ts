// argocd-server adds the ui.cssurl stylesheet to index.html with media="print", so the browser fetches it without
// blocking the page on it. waitForCustomStyles waits for it, up to timeoutMs, so the first render already has the
// custom styles, then applies it. If the stylesheet is slower than that, it applies once it loads.
export const customStylesTimeoutMs = 3000;

export function waitForCustomStyles(timeoutMs = customStylesTimeoutMs): Promise<void> {
    const link = document.getElementById('argocd-ui-css') as HTMLLinkElement | null;
    if (!link) {
        return Promise.resolve();
    }
    return new Promise(resolve => {
        const done = () => {
            clearTimeout(timer);
            link.media = 'all';
            resolve();
        };
        const timer = setTimeout(done, timeoutMs);
        // The stylesheet may have loaded, or failed, before this script ran.
        if (link.sheet || performance.getEntriesByName?.(link.href).length) {
            done();
            return;
        }
        link.addEventListener('load', done, {once: true});
        link.addEventListener('error', done, {once: true});
    });
}
