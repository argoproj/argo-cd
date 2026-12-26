import {expect, test} from '@playwright/test';

for (const theme of ['dark', 'auto']) {
    test(`keeps the canvas dark before mount on reload with ${theme} preference`, async ({page}) => {
        await page.emulateMedia({colorScheme: theme === 'auto' ? 'dark' : 'light'});
        // Keep the emitted application bundle pending to expose the pre-mount canvas.
        await page.route('**/*.js', () => {});
        await page.goto('/', {waitUntil: 'commit'});
        await page.evaluate(theme => localStorage.setItem('view_preferences', JSON.stringify({version: 5, theme})), theme);

        await page.reload({waitUntil: 'commit'});
        await page.waitForSelector('#app', {state: 'attached'});
        await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));

        await expect(page.locator('#app')).toBeEmpty();
        await expect(page.locator('html')).toHaveCSS('background-color', 'rgb(16, 15, 15)');
        await expect(page.locator('html')).toHaveCSS('color-scheme', 'dark');
        await expect(page.locator('body')).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
        await test.info().attach('before-mount', {body: await page.screenshot(), contentType: 'image/png'});
    });
}
