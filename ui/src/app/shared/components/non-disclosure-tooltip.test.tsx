import {act, cleanup, fireEvent, render, screen, waitFor} from '@testing-library/react';
import '@testing-library/jest-dom';
import * as React from 'react';
import {NonDisclosureTooltip} from './non-disclosure-tooltip';

describe('NonDisclosureTooltip', () => {
    afterEach(async () => {
        await act(async () => {
            cleanup();
        });
    });

    it('keeps the tooltip interactive while suppressing Tippy aria-expanded on the trigger', async () => {
        await act(async () => {
            render(
                <NonDisclosureTooltip content='Toggle Health Status Bar'>
                    <button type='button' aria-label='Toggle Health Status Bar' aria-pressed='false'>
                        Toggle
                    </button>
                </NonDisclosureTooltip>
            );
        });

        const button = screen.getByRole('button', {name: 'Toggle Health Status Bar'}) as HTMLElement & {_tippy?: {props: {interactive: boolean}}};
        expect(button._tippy?.props.interactive).toBe(true);
        await waitFor(() => expect(button).not.toHaveAttribute('aria-expanded'));

        await act(async () => {
            fireEvent.mouseEnter(button);
        });
        await waitFor(() => expect(button).not.toHaveAttribute('aria-expanded'));
    });
});
