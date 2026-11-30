import {render} from '@testing-library/react';
import * as React from 'react';

import {useDocumentTitle} from './use-document-title';

const Titled = ({title}: {title: string}) => {
    useDocumentTitle(title);
    return null;
};

beforeEach(() => {
    document.title = 'Argo CD';
});

test('sets the tab title and follows changes to it', () => {
    const {rerender} = render(<Titled title='pod-1:main - Argo CD' />);
    expect(document.title).toBe('pod-1:main - Argo CD');

    rerender(<Titled title='pod-2:main - Argo CD' />);
    expect(document.title).toBe('pod-2:main - Argo CD');
});

test('leaves the title as it is on unmount, like react-helmet', () => {
    const {unmount} = render(<Titled title='Extension - Argo CD' />);
    unmount();
    expect(document.title).toBe('Extension - Argo CD');
});
