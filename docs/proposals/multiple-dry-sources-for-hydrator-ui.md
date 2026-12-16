---
title: "UI: Multiple DrySources for SourceHydrator"
authors:
  - "@frankkerschbaumer"
sponsors:
  - TBD
reviewers:
  - "@crenshaw-dev"
  - TBD
approvers:
  - "@crenshaw-dev"
  - TBD

creation-date: 2026-06-11
last-updated: 2026-12-16
---

# UI: Multiple DrySources for SourceHydrator

UI changes to support multiple dry sources and `DrySource` field parity with `ApplicationSource` in the Source Hydrator.

**Parent proposal**: [Multiple DrySources for SourceHydrator](multiple-dry-sources-for-hydrator.md)

## Open Questions

* How should multiple dry source revisions be displayed in the status panel — as a list, a collapsed summary ("3 sources hydrated"), or inline with source names?

## Summary

The parent proposal adds `drySources` (plural), `chart`, `ref`, and `name` fields to the hydrator API. This companion proposal covers the UI changes required to display, create, and edit applications using these new fields. The changes span TypeScript model interfaces, utility functions, display components, and create/edit forms.

## Motivation

Without UI updates, applications using `drySources` will either render incorrectly (showing only the first source or empty fields) or break utility functions that assume a singular `drySource`. Users who configure `drySources` via YAML or kubectl need the UI to accurately reflect their configuration.

### Goals

1. **Update TypeScript models** — add all new fields from the API changes so the UI can consume them.

2. **Fix utility functions** — ensure helper functions handle `drySources` (plural) with correct fallback to `drySource` (singular).

3. **Update display components** — hydration status, revision links, and operation details render correctly for multi-source applications using `dryRevisions` (always a list).

4. **Support create/edit for drySources** — the create panel and summary editor support adding, removing, and editing multiple dry source entries, with mutual exclusion against `drySource` and explicit `syncSource` / `hydrateTo` when plural is used.

5. **Preserve singular vs plural form on round-trip** — the UI must not silently convert `drySource` ↔ `drySources`. Submit the same field shape that was loaded unless the user explicitly adds a second source (promote to `drySources`). This avoids manifest flip-flop and accidental changes to defaults handling (e.g. `syncSource.repoURL` fallback applies only to singular `drySource`).

### Non-Goals

* **Backend API changes** — covered by the parent proposal.
* **Mobile or responsive layout redesign** — existing layout patterns are reused.

## Proposal

### Affected Files

| Category | File | Change |
|----------|------|--------|
| Models | `ui/src/app/shared/models.ts` | Add new fields to interfaces |
| Utilities | `ui/src/app/applications/components/utils.tsx` | Handle plural dry sources in helpers |
| Tests | `ui/src/app/applications/components/utils.test.tsx` | Add plural test cases |
| Create | `ui/src/app/applications/components/application-create-panel/hydrator-source-panel.tsx` | Multi-source form |
| Create | `ui/src/app/applications/components/application-create-panel/application-create-panel.tsx` | Toggle logic for plural |
| Edit | `ui/src/app/applications/components/application-summary/application-summary.tsx` | List rendering for plural |
| Display | `ui/src/app/applications/components/application-hydrate-operation-state/application-hydrate-operation-state.tsx` | Multiple revision links |
| Display | `ui/src/app/applications/components/application-status-panel/application-status-panel.tsx` | Status message for plural |
| Display | `ui/src/app/applications/components/application-parameters/application-parameters.tsx` | Dry source details |
| Display | `ui/src/app/applications/components/application-details/application-details.tsx` | Hydrate operation state extraction |
| No change | `ui/src/app/applications/components/applications-list/application-table-row.tsx` | Phase icon only — no change |
| No change | `ui/src/app/applications/components/applications-list/application-tile.tsx` | Phase icon only — no change |
| No change | `ui/src/app/applications/components/applications-list/applications-summary.tsx` | Phase stats — no change |

### Use Cases

#### Use case 1: Viewing a multi-source hydrated application

As a user, I want to see all dry sources listed in the application details and status panels, with individual revision links for each source, so I can understand which sources contributed to the hydrated output.

#### Use case 2: Creating an application with multiple dry sources

As a user, I want to add multiple dry source entries in the application create panel — including OCI charts and ref-only entries for shared values.

#### Use case 3: Editing dry sources on an existing application

As a user, I want to add, remove, or reorder dry source entries in the application summary editor, with the same validation the backend enforces (mutual exclusion of `drySource`/`drySources`, ref uniqueness, repoURL required, explicit `syncSource.repoURL` when plural).

### Implementation Details

#### 1. Model Changes (`models.ts`)

All TypeScript interfaces are updated to mirror the Go API changes from the parent proposal:

* `DrySource` — add optional `chart`, `ref`, and `name` fields
* `SourceHydrator` — `drySource` becomes optional (`DrySource | undefined`), add `drySources?: DrySource[]`. Users set one or the other, never both — mutual exclusion is enforced by validation (same as the parent proposal).
* `HydrateOperation` / `SuccessfulHydrateOperation` — `drySHA` is replaced by `dryRevisions: string[]` only. Even a single dry source reports a one-element list. There is no singular `dryRevision` field (the hydrator is beta; the parent proposal skips the `revision`/`revisions` duality that `SyncOperation` carries for historical reasons).
* `SourceHydratorStatus` — singular last-compared field is replaced by `lastComparedDryRevisions: string[]`.

#### 2. Utility Function Changes (`utils.tsx`)

* **New: `getAppDrySources(app)`** — primary helper. Returns all dry sources as `ApplicationSource[]`. When `drySources` is set, converts each entry; otherwise wraps the singular `drySource` in a single-element array. Matches the parent proposal's `GetDrySources()`.
* **`getAppDrySource(app)`** — removed in favor of iterating over `getAppDrySources(app)`.
* **`getHydratorSyncSourceRepoURL(sourceHydrator)`** — returns `syncSource.repoURL` when set. For singular `drySource`, may fall back to `drySource.repoURL` (existing behavior). When `drySources` is set, do **not** fall back to `drySources[0].repoURL` — `syncSource.repoURL` is required (parent proposal: reordering dry sources must not change where hydrated manifests are pushed or synced from).
* **`hydrationStatusMessage(app)`** — always reads `dryRevisions` (a list). Shows per-source revisions with source name or repo URL next to each entry. Handles heterogeneous revision types (git SHA, chart version, OCI digest). A single-source app shows a one-element list.

#### 3. Display Component Changes

**`application-hydrate-operation-state.tsx`** — updated to iterate over `dryRevisions`, rendering a revision link per source with the source name or repo URL as label.

**`application-status-panel.tsx`** — the `hydrationStatusMessage()` utility fix handles this. No direct component changes needed.

#### 4. Create/Edit Panel Changes

**`hydrator-source-panel.tsx`** — the most significant UI change. Currently renders three static sections (Dry Source, Sync Source, Hydrate To) with hardcoded field paths. Updated to:

* Enforce mutual exclusion: the form uses either `drySource` or `drySources`, never both.
* **Form preservation (critical):** track which field shape the Application was loaded with and submit that shape unless the user explicitly expands to multiple sources:
  * Loaded as `drySource` → keep writing `drySource` while there is one entry. Do not rewrite as `drySources: [one]`.
  * Loaded as `drySources` (even with a single element) → keep writing `drySources`. Do not collapse to `drySource`.
  * New apps default to `drySource` (singular).
  * **Promote only when needed:** adding a second source converts `drySource` → `drySources` (clear singular, set plural). Removing sources back down to one does **not** demote `drySources` → `drySource`.
* Render a dynamic list of dry source entries with add/remove buttons when plural is in use (or when the user chooses to add a second source)
* Each entry renders the same field set (repoURL, targetRevision, path, chart, ref, name) plus tool-specific config (helm, kustomize, directory, plugin)
* Follow the same list pattern used by `sources` in the regular create panel
* When `drySources` is in use, require `syncSource.repoURL` (no implicit first-source fallback). If Hydrate To is enabled, its target must be fully specified as well. Singular `drySource` keeps today's optional `syncSource.repoURL` fallback.

The Sync Source and Hydrate To sections remain singular regardless of how many dry sources exist, but their validation tightens when plural dry sources are used.

**`application-create-panel.tsx`** — toggle logic updated:

* On enable: if `spec.sources` exists, convert to `spec.sourceHydrator.drySources`; if `spec.source` exists, convert to `spec.sourceHydrator.drySource`
* On disable: reverse conversion, preserving the singular/plural form that was in use
* Never leave both `drySource` and `drySources` set after a conversion
* Do not normalize a one-element `drySources` into `drySource` (or the reverse) during enable/disable or save

**`application-summary.tsx`** — edit view updated to render dry sources as a list with inline editing, matching the pattern used for `sources` editing in the non-hydrator path, and applying the same mutual-exclusion, form-preservation, and explicit-sync-target rules.

### Security Considerations

No new security concerns. The UI changes are purely presentational and use existing Argo CD RBAC for any write operations. All validation occurs server-side.

### Risks and Mitigations

| Risk | Mitigation |
|------|------------|
| Complex multi-source form is confusing for users | Reuse the existing `sources` create panel UX patterns. Show `drySource` (singular) by default; "Add source" promotes to `drySources`. |
| Rendering many dry sources clutters the status panel | Show a collapsed summary ("3 dry sources hydrated") with expand-on-click for individual revision details. |
| Backward compatibility with apps created before the API change | Utility functions fall back to wrapping `drySource` (singular) when `drySources` is absent. Status always uses `dryRevisions` (one-element list for single-source apps). |
| Missing `syncSource.repoURL` with plural dry sources | Client-side validation mirrors the backend: require an explicit sync (and hydrate-to) target when `drySources` is set. |
| Silent `drySource` ↔ `drySources` rewrite on save | Preserve the loaded field shape. Promote to plural only when a second source is added; never demote a one-element `drySources` back to `drySource`. Cover with round-trip tests. |

### Upgrade / Downgrade Strategy

**Upgrade**: The UI gracefully handles both configuration forms. When the backend returns `drySources`, the UI renders the list. When it returns `drySource`, the UI renders the single-source view. Status always uses `dryRevisions` (a list). No user action required for single-source apps.

**Downgrade**: The hydrator is beta. If the UI is downgraded before the backend, the old UI will not recognize `drySources` or `dryRevisions` and will fail to render hydrator status for multi-source apps. Single-source `drySource` apps may also need a re-hydration once `drySHA` is gone from status.

## Drawbacks

* **Increased form complexity** — the create/edit panel for hydrator becomes significantly more complex with dynamic source list management. This is mitigated by reusing established patterns from the `sources` create panel.

* **Testing surface** — files across models, utilities, display, and form components need changes. Automated tests for utility functions and snapshot tests for display components help manage regression risk.

## Alternatives

1. **YAML-only for drySources** — support `drySources` only via YAML/kubectl, with no create/edit form. The UI would display but not edit multiple dry sources. Simpler to implement but creates a second-class experience for multi-source hydrator users.

2. **Embed in existing sources UI** — reuse the existing multi-source form components instead of building hydrator-specific ones. Rejected because the hydrator source panel has different fields (syncSource, hydrateTo) that don't map to the regular source panel structure.
