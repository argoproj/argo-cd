import {defineConfig} from '@playwright/test';

export default defineConfig({
    testDir: './tests/browser',
    use: {
        baseURL: 'http://127.0.0.1:4173',
        launchOptions: {executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE}
    },
    webServer: {
        command: 'node tests/browser/server.mjs',
        url: 'http://127.0.0.1:4173',
        reuseExistingServer: false
    }
});
