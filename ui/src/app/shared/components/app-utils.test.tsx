import * as React from 'react';
import {renderToStaticMarkup} from 'react-dom/server.node';
import {getHealthStatusColor, SpinningIcon} from './app-utils';
import {COLORS} from './colors';
import {HealthStatuses} from '../models';

test('getHealthStatusColor maps every health status to its palette color', () => {
    expect(getHealthStatusColor(HealthStatuses.Healthy)).toBe(COLORS.health.healthy);
    expect(getHealthStatusColor(HealthStatuses.Suspended)).toBe(COLORS.health.suspended);
    expect(getHealthStatusColor(HealthStatuses.Degraded)).toBe(COLORS.health.degraded);
    expect(getHealthStatusColor(HealthStatuses.Progressing)).toBe(COLORS.health.progressing);
    expect(getHealthStatusColor(HealthStatuses.Missing)).toBe(COLORS.health.missing);
    expect(getHealthStatusColor(HealthStatuses.Unknown)).toBe(COLORS.health.unknown);
});

test('SpinningIcon sizes off its own font-size and does not depend on the .icon class', () => {
    const markup = renderToStaticMarkup(<SpinningIcon color='#0DADEA' qeId='spinner' title='Progressing' />);
    const container = document.createElement('div');
    container.innerHTML = markup;

    const wrapper = container.firstElementChild as HTMLElement;
    expect(wrapper.tagName).toBe('I');
    expect(wrapper.classList.contains('fa')).toBe(true);
    expect(wrapper.classList.contains('spinning-icon')).toBe(true);
    expect(wrapper.getAttribute('qe-id')).toBe('spinner');
    expect(container.querySelector('.icon')).toBeNull();
    expect(wrapper.querySelector('svg > title')?.textContent).toBe('Progressing');
    expect(wrapper.querySelector('svg > path')?.getAttribute('fill')).toBe('#0DADEA');
});
