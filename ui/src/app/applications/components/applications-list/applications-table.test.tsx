import {fireEvent, render, screen} from '@testing-library/react';
import {Key, KeybindingProvider, NumKey, NumPadKey} from 'argo-ui/v2';
import * as React from 'react';
import {of} from 'rxjs';
import {Context} from '../../../shared/context';
import {Application} from '../../../shared/models';
import {services} from '../../../shared/services';
import {getAppListLink} from '../utils';
import {ApplicationsTable} from './applications-table';
import {ApplicationTiles} from './applications-tiles';

jest.mock('./application-table-row', () => ({ApplicationTableRow: () => null}));
jest.mock('./application-tile', () => ({ApplicationTile: () => null}));

const app = (name: string) => ({kind: 'Application', metadata: {name, namespace: 'default'}}) as Application;
const path = '/applications/default/guestbook';
const baseHref = '/custom/prefix/';
const props = {applications: [app('guestbook'), app('second')], syncApplication: jest.fn(), refreshApplication: jest.fn(), deleteApplication: jest.fn()};

const keyDown = (keyCode: number, modifiers: KeyboardEventInit = {}, target: EventTarget = document.body) => fireEvent.keyDown(target, {keyCode, ...modifiers});

test.each(['/', '/argocd/', baseHref])('builds the list URL at %s', base => {
    const link = getAppListLink({baseHref: base} as React.ContextType<typeof Context>, app('guestbook'));
    expect(link.path).toBe(path);
    expect(link.href).toBe(base + path.slice(1));
});

describe.each([
    {name: 'table', View: ApplicationsTable, next: Key.DOWN, previous: Key.UP, OtherView: ApplicationTiles},
    {name: 'tile', View: ApplicationTiles, next: Key.RIGHT, previous: Key.LEFT, OtherView: ApplicationsTable}
])('$name keyboard navigation', ({View, next, previous, OtherView}) => {
    const setup = (applications = props.applications) => {
        jest.spyOn(services.viewPreferences, 'getPreferences').mockReturnValue(of(null));
        const goto = jest.fn();
        const open = jest.spyOn(window, 'open').mockImplementation(() => null);
        const page = (Component = View, prefix = baseHref) => (
            <React.StrictMode>
                <KeybindingProvider>
                    <Context.Provider value={{baseHref: prefix, navigation: {goto}} as React.ContextType<typeof Context>}>
                        <Component {...props} applications={applications} />
                        <div role='dialog'>
                            <input aria-label='Dialog input' />
                        </div>
                    </Context.Provider>
                </KeybindingProvider>
            </React.StrictMode>
        );
        return {goto, open, page, ...render(page())};
    };

    afterEach(() => jest.restoreAllMocks());

    test.each([
        ['plain', {}, false],
        ['Ctrl', {ctrlKey: true}, true],
        ['Cmd', {metaKey: true}, true]
    ] as const)('%s Enter navigates once to the expected URL', (_name, modifiers, newTab) => {
        const {goto, open} = setup();
        keyDown(next);
        jest.spyOn(window, 'event', 'get').mockReturnValue(undefined);
        expect(keyDown(Key.ENTER, modifiers)).toBe(false);
        expect(goto.mock.calls).toEqual(newTab ? [] : [[path]]);
        expect(open.mock.calls).toEqual(newTab ? [[baseHref + path.slice(1), '_blank']] : []);
    });

    test('honors selection changes and clears the shortcut on Escape and view switch', () => {
        const {goto, open, page, rerender, unmount} = setup();
        expect(keyDown(Key.ENTER)).toBe(true);
        keyDown(next);
        keyDown(next);
        keyDown(Key.ENTER);
        expect(goto.mock.calls).toEqual([['/applications/default/second']]);
        keyDown(previous);
        rerender(page(View, '/updated/'));
        keyDown(Key.ENTER, {ctrlKey: true});
        expect(open.mock.calls).toEqual([['/updated/applications/default/guestbook', '_blank']]);
        keyDown(Key.ESCAPE);
        expect(keyDown(Key.ENTER)).toBe(true);
        keyDown(next);
        rerender(page(OtherView));
        expect(keyDown(Key.ENTER)).toBe(true);
        keyDown(View === ApplicationsTable ? Key.RIGHT : Key.DOWN);
        unmount();
        expect(keyDown(Key.ENTER)).toBe(true);
        expect(goto).toHaveBeenCalledTimes(1);
        expect(open).toHaveBeenCalledTimes(1);
    });

    test('ignores dialog input and events stopped before the document', () => {
        const {goto, open} = setup();
        keyDown(next);
        const input = screen.getByRole('textbox', {name: 'Dialog input'});
        input.focus();
        expect(keyDown(Key.ENTER, {ctrlKey: true}, input)).toBe(true);
        input.blur();
        document.body.addEventListener('keydown', event => event.stopPropagation(), {once: true});
        expect(keyDown(Key.ENTER, {ctrlKey: true})).toBe(true);
        document.addEventListener('keydown', event => event.stopPropagation(), {capture: true, once: true});
        expect(keyDown(Key.ENTER, {ctrlKey: true})).toBe(true);
        expect(keyDown(Key.ENTER, {bubbles: false})).toBe(true);
        expect(goto).not.toHaveBeenCalled();
        expect(open).not.toHaveBeenCalled();
    });

    if (View === ApplicationTiles) {
        test.each([NumKey.NINE, NumPadKey.NINE])('keeps numeric selection for key %i', key => {
            const {goto} = setup(Array.from({length: 9}, (_, index) => app(`app-${index + 1}`)));
            keyDown(key);
            keyDown(Key.ENTER);
            expect(goto.mock.calls).toEqual([['/applications/default/app-9']]);
        });
    }
});
