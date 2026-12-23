import {act, render, waitFor} from '@testing-library/react';
import * as React from 'react';

import {services} from '../services';
import {MonacoEditor} from './monaco-editor';

const mockSetTheme = jest.fn();
jest.mock('monaco-editor/esm/vs/editor/editor.api', () => ({editor: {setTheme: (theme: string) => mockSetTheme(theme)}}));

jest.mock('../services', () => {
    const actual = jest.requireActual('../services/view-preferences-service');
    return {...actual, services: {viewPreferences: new actual.ViewPreferencesService()}};
});

let systemDark = false;
const systemListeners = new Set<() => void>();
beforeAll(() => {
    window.matchMedia = jest.fn().mockImplementation((query: string) => ({
        get matches() {
            return query.includes('dark') ? systemDark : !systemDark;
        },
        addEventListener: (_: string, listener: () => void) => systemListeners.add(listener),
        removeEventListener: (_: string, listener: () => void) => systemListeners.delete(listener)
    }));
    services.viewPreferences.init();
});

beforeEach(() => {
    systemDark = false;
    mockSetTheme.mockClear();
    services.viewPreferences.updatePreferences({theme: 'light'});
});

test('applies the preferred theme and follows changes to it', async () => {
    render(<MonacoEditor vScrollBar={false} />);
    await waitFor(() => expect(mockSetTheme).toHaveBeenLastCalledWith('vs'));

    act(() => services.viewPreferences.updatePreferences({theme: 'dark'}));
    expect(mockSetTheme).toHaveBeenLastCalledWith('vs-dark');
});

test('with the auto theme, follows the system theme', async () => {
    services.viewPreferences.updatePreferences({theme: 'auto'});
    render(<MonacoEditor vScrollBar={false} />);
    await waitFor(() => expect(mockSetTheme).toHaveBeenLastCalledWith('vs'));

    act(() => {
        systemDark = true;
        systemListeners.forEach(listener => listener());
    });
    expect(mockSetTheme).toHaveBeenLastCalledWith('vs-dark');
});
