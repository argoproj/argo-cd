# Theme bootstrap browser tests

Run from `ui/`:

```sh
pnpm exec playwright install chromium
pnpm test:browser
```

The command builds the UI and tests its emitted HTML in Chromium. The application
JavaScript stays pending during a reload so the assertions observe the canvas
before React mounts. Cases cover stored dark mode and automatic mode with a dark
OS preference.
The UI CI job runs these tests against the production bundle it already built.

To use an existing Chromium executable, set `PLAYWRIGHT_CHROMIUM_EXECUTABLE` to its
absolute path.
