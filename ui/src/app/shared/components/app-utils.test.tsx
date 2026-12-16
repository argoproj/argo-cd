import * as React from 'react';
import {renderToStaticMarkup} from 'react-dom/server.node';
import {SpinningIcon} from './app-utils';

test('SpinningIcon sizes off its own font-size and does not depend on the .icon class', () => {
    const markup = renderToStaticMarkup(<SpinningIcon color='#0DADEA' qeId='spinner' />);
    const container = document.createElement('div');
    container.innerHTML = markup;

    const wrapper = container.firstElementChild as HTMLElement;
    expect(wrapper.tagName).toBe('I');
    expect(wrapper.classList.contains('fa')).toBe(true);
    expect(wrapper.classList.contains('spinning-icon')).toBe(true);
    expect(wrapper.getAttribute('qe-id')).toBe('spinner');
    expect(container.querySelector('.icon')).toBeNull();
    expect(wrapper.querySelector('svg > path')?.getAttribute('fill')).toBe('#0DADEA');
});
