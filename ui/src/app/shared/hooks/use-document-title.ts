import * as React from 'react';

// Sets the browser tab title while the calling component is mounted, the way react-helmet's
// <Helmet title> did: it writes document.title and leaves it as is on unmount. argo-ui's Page
// writes document.title the same way, so the two don't compete over a <title> element.
export function useDocumentTitle(title: string) {
    React.useEffect(() => {
        document.title = title;
    }, [title]);
}
