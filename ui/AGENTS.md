# UI Agent Rules (`ui/`)

These rules add to the root `AGENTS.md`. They apply to everything under `ui/`.

## Layout
* `src/app/<area>/components/` — feature components (`applications`, `applicationsets`, `settings`, `login`, ...).
* `src/app/shared/services/` — thin REST clients for the API server (`/api/v1/...`). The UI never talks to anything but the API server.
* `src/app/shared/queries.ts` / `mutations.ts` — `@tanstack/react-query` query and mutation definitions built on the services.
* `src/app/shared/models.ts` — TypeScript mirrors of the Go API types in `pkg/apis/`. Update them when the API changes.
* `src/app/applications/components/resource-customizations.ts` is generated (`make resourceiconsgen`); do not hand-edit.

## Patterns
* Write function components with hooks. ESLint already rejects new class components (`react-x/no-class-component`).
* Fetch data with `useQuery(...)` using an entry from `shared/queries.ts`; add a new entry there rather than calling a service inside a component. Handle loading and error states with `loading` / `loadFailed` from `shared/query-client`. Older code uses `DataLoader`; ESLint rejects new imports of it.
* Reuse `argo-ui` components (`Checkbox`, `Select`, `Tooltip`, `DropDownMenu`, ...) and existing styles before writing new ones. Co-locate component styles in a `.scss` file next to the component.
* Failed queries already show a notification (the `QueryCache` `onError` in `shared/query-client.tsx`, unless the query sets `meta.silent`). Don't add another for a query. Mutations have no global handler, so report their errors yourself.
* A modal that submits awaits the mutation before closing, shows that it is in progress, and disables the submit button while the mutation is pending.
* Keep permissions and validation on the server. The UI may hide controls, but must not be the only enforcement.

## Golden example
`src/app/applications/components/application-sync-options/application-sync-options.tsx` with `application-sync-options.test.tsx`: function component, `useQuery(settingsQueries...)`, loading state, and a React Testing Library test that mocks `shared/services` and asserts on visible text and user events.

## Tests
* Jest + React Testing Library, files named `*.test.ts(x)` next to the code.
* Test behaviour the user sees (`screen.getByText`, `fireEvent`, `findBy...`), not implementation details. Mock `shared/services` (and `argo-ui` where a widget needs it), never the component under test.

## Commands (run from `ui/`)
```bash
pnpm install --frozen-lockfile          # once
pnpm exec jest src/app/path/to/file.test.tsx   # single test file
pnpm exec jest -t 'name of test'               # single test by name
pnpm test                                       # all UI tests
pnpm run lint                                   # tsc --noEmit + eslint
pnpm run lint:fix                               # auto-fix formatting
```
From the repository root (there is no Makefile in `ui/`), `make lint-ui` (or `make lint-ui-local`) must pass before committing.
