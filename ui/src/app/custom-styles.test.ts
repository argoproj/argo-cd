import {waitForCustomStyles} from './custom-styles';

const addLink = () => {
    const link = document.createElement('link');
    link.id = 'argocd-ui-css';
    link.rel = 'stylesheet';
    link.media = 'print';
    link.setAttribute('href', 'custom/styles.css');
    document.body.appendChild(link);
    return link;
};

const settled = (promise: Promise<void>) => {
    let done = false;
    promise.then(() => (done = true));
    return () => done;
};

beforeEach(() => {
    jest.useFakeTimers();
});

afterEach(() => {
    document.getElementById('argocd-ui-css')?.remove();
    jest.useRealTimers();
});

describe('waitForCustomStyles', () => {
    it('resolves right away without a ui.cssurl link', async () => {
        await expect(waitForCustomStyles(1000)).resolves.toBeUndefined();
    });

    it('applies the stylesheet once it loads', async () => {
        const link = addLink();
        const isDone = settled(waitForCustomStyles(1000));

        await Promise.resolve();
        expect(isDone()).toBe(false);
        expect(link.media).toBe('print');

        link.dispatchEvent(new Event('load'));
        await Promise.resolve();
        expect(isDone()).toBe(true);
        expect(link.media).toBe('all');
    });

    it('stops waiting when the stylesheet fails to load', async () => {
        const link = addLink();
        const wait = waitForCustomStyles(1000);

        link.dispatchEvent(new Event('error'));

        await expect(wait).resolves.toBeUndefined();
    });

    it('stops waiting after the timeout and still applies the stylesheet', async () => {
        const link = addLink();
        const isDone = settled(waitForCustomStyles(1000));

        jest.advanceTimersByTime(999);
        await Promise.resolve();
        expect(isDone()).toBe(false);

        jest.advanceTimersByTime(1);
        await Promise.resolve();
        expect(isDone()).toBe(true);
        expect(link.media).toBe('all');
    });
});
