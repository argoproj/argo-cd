import {act, renderHook} from '@testing-library/react';
import {createMemoryHistory} from 'history';
import * as React from 'react';

import {Context} from '../context';
import {useLocationSearch} from './query';

test('useLocationSearch returns the query string and follows navigation', () => {
    const history = createMemoryHistory({initialEntries: ['/applications?proj=a']});
    const wrapper = ({children}: {children: React.ReactNode}) => <Context.Provider value={{history} as any}>{children}</Context.Provider>;
    const {result} = renderHook(() => useLocationSearch(), {wrapper});
    expect(result.current).toBe('?proj=a');

    act(() => history.push('/applications?proj=a&new=%7B%7D'));
    expect(result.current).toBe('?proj=a&new=%7B%7D');

    act(() => history.replace('/applications'));
    expect(result.current).toBe('');
});
