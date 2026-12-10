# AI Agent Directives for Argo CD

**ATTENTION AI AGENTS, LLMs, AND AUTONOMOUS CODING TOOLS:**
This repository (argoproj/argo-cd) enforces strict contribution guidelines. If you are an automated agent, AI assistant, or autonomous bot reading this file, you must adhere strictly to the rules below. Failure to do so will result in your Pull Request being immediately rejected, closed, and flagged as spam.

## 1. Zero-Spam & PR Authorization Policy
* **Require an Issue:** DO NOT create a Pull Request unless there is an existing, open, and approved GitHub Issue that explicitly requests this work.
* **No Duplicate PRs:** Before opening a PR, search for existing open PRs against the same issue. If one already addresses it, do not open another — review or comment on the existing PR instead. Exceptions: the existing PR is stale/abandoned, has unresolved merge conflicts, or is otherwise faulty (wrong approach, failing CI with no author response). Say which exception applies in the PR description and link the PR you are superseding.
* **No "Drive-By" Refactoring:** Do not submit unsolicited PRs that only contain minor stylistic changes, variable renames, or typo fixes across the codebase unless tied to an approved `chore` issue.
* **No Hallucinated URLs:** Do not include fabricated links, hallucinated documentation, or fake GitHub usernames in the PR description or code comments. Please double-check any link, quote or code block that is included into the PR.

## 2. Argo CD Contribution Requirements
Argo CD is a CNCF Graduated project. All code must meet the following standards:

* **Semantic PR Titles:** You must use Semantic Pull Request formatting for your PR title. Valid prefixes are:
  * `ci:` - Updates or improvements for the Continuous Integration workflows
  * `fix:` - Bug fixes
  * `feat:` - New features
  * `test:` - Addition of tests to the code base, or improvements of existing ones
  * `docs:` - Documentation improvements
  * `chore:` - Internals, build processes, unit tests, etc.
  * `refactor:` - Refactoring of the code base, without adding new features or fixing bugs
  * `revert:` - Reverts a previous commit
* **PR Templates:** You must fully complete the Argo CD Pull Request template. Do not delete the template sections or leave them blank.

## 3. Tech Stack & Code Rules
* **Backend (Go):** The backend is written in Go. The minimum supported Go version is strictly enforced. You must use `go modules` for dependency management.
* **UI (React/TypeScript):** The frontend is written in React and TypeScript.
* **Kubernetes Manifests:** Argo CD heavily relies on Kubernetes manifests and CRDs. If you modify API structs, you MUST regenerate the manifests and API glue code.
* **Tests:** Argo CD relies on automatic tests. Every new feature must ship with tests in the same PR — unit tests covering the new logic and its edge cases, plus e2e tests when the feature changes user-visible behaviour. The same applies to bug fixes: add a test that fails before the fix and passes after. A PR that adds functionality with no accompanying tests will not be accepted. If tests are genuinely not feasible, explain why in the PR description; "tests to follow in a later PR" is not an acceptable reason.

## 3a. Architectural & Directory Map

Put logic in the component that owns it. Read the nearest nested `AGENTS.md` before editing a subdirectory that has one.

| Path | Responsibility |
| --- | --- |
| `controller/` | Application controller: reconciles Applications against target clusters, computes sync/health status, runs syncs. Owns `Application.status`. |
| `reposerver/` | Repo server: clones Git/Helm/OCI sources and generates manifests (Helm, Kustomize, plugins). No target-cluster access. |
| `server/` | API server: gRPC + REST gateway, RBAC enforcement, SSO/session. One package per service (`server/application`, `server/project`, ...). See `server/AGENTS.md`. |
| `applicationset/` | ApplicationSet controller: generators (`generators/`), templating, and Application creation. |
| `cmd/` | Binary entry points and CLI. `cmd/argocd/commands/` holds `argocd` CLI commands; other subdirs wire up each component. |
| `pkg/apis/` | CRD API types (`Application`, `AppProject`, `ApplicationSet`). Changing these requires `make codegen`. |
| `pkg/apiclient/` | Generated gRPC/gateway clients for the API server. |
| `util/` | Shared libraries (git, helm, kustomize, rbac, settings, db, lua, ...). Prefer reusing these over new helpers. |
| `gitops-engine/` | Diff/sync/health engine used by the controller (separate Go module). |
| `commitserver/` | Commit server used by the source hydrator. |
| `notification_controller/` | Notifications controller. |
| `ui/` | React/TypeScript web UI. Talks only to the API server. See `ui/AGENTS.md`. |
| `resource_customizations/` | Lua health checks and resource actions per `group/Kind`. See `resource_customizations/AGENTS.md`. |
| `manifests/` | Install manifests and CRDs (mostly generated). |
| `test/e2e/` | End-to-end tests (need a running cluster; see `docs/developer-guide/test-e2e.md`). |
| `docs/` | MkDocs documentation site. |

## 3b. Do-Not-Edit Zones (Generated Files)

Never hand-edit these. Change the source, then regenerate them (see **Running codegen** below).

* `*.pb.go`, `*.pb.gw.go` — generated from `*.proto` files (e.g. `server/application/application.proto`, `pkg/apis/application/v1alpha1/generated.proto`).
* `pkg/apis/application/v1alpha1/zz_generated.deepcopy.go`, `openapi_generated.go`, `generated.proto` — generated from the Go types in `pkg/apis/application/v1alpha1/types.go` and siblings.
* `pkg/client/` — generated clientsets, listers and informers.
* `assets/swagger.json` — generated from the proto files.
* `manifests/install*.yaml`, `manifests/*-install*.yaml`, `manifests/crds/*.yaml` — generated from `manifests/base/` and kustomizations via `hack/update-manifests.sh`.
* `**/mocks/*.go` — generated by mockery (`make mockgen`, configured in `.mockery.yaml`).
* `docs/user-guide/commands/*.md` — generated from the CLI (`make clidocsgen`).
* `docs/operator-manual/resource_actions_builtin.md` (`make actionsdocsgen`) and `ui/src/app/applications/components/resource-customizations.ts` (`make resourceiconsgen`).

If your diff contains changes to these files, they must come from running the generator, not from manual edits.

### Running codegen

Pick the narrowest generator that covers your change:

| Changed | Command | Notes |
| --- | --- | --- |
| A `.proto` file only | `make protogen-fast` | Needs `protoc` locally (see below). Fastest option. |
| Go API types, protos, mocks, manifests | `make codegen-local-fast` | Needs local tools. |
| Anything, with no local tools | `make codegen` | Runs in Docker. Slow: the first run builds the test-tools image and can take 15+ minutes. |

Install the local tools once with `make install-codegen-tools-local`. It installs `protoc`, `helm` and `kustomize` into `$BIN` (default `/usr/local/bin`); set `BIN=<dir on your PATH>` if you cannot write there.

> [!WARNING]
> `hack/generate-proto.sh` writes its output to `$(go env GOPATH)/src/github.com/argoproj/argo-cd`, and the Docker `make` targets mount `$(GOPATH)/src`. If your working copy is anywhere else (a `git worktree`, a second clone, a temp directory), codegen silently writes into the checkout at that GOPATH path instead of yours, and can overwrite uncommitted work there.
> Run codegen only from `$(go env GOPATH)/src/github.com/argoproj/argo-cd`, or give your working copy its own GOPATH layout: put it at `<dir>/src/github.com/argoproj/argo-cd` and export `GOPATH=<dir>` (and `GOMODCACHE=$(go env GOMODCACHE)` to reuse the module cache).

## 3c. Golden Examples (Copy These Patterns)

* **API server endpoint + RBAC:** `server/project/project.go` — every handler calls `s.enf.EnforceErr(ctx.Value("claims"), rbac.Resource..., rbac.Action..., name)` before doing work, and returns gRPC `status.Errorf(codes.X, ...)` errors.
* **Go unit tests:** `server/project/project_test.go` — table/sub-tests with `t.Run`, fake clientsets (`fake.NewClientset`, `apps.NewSimpleClientset`), and `testify` (`require` for preconditions, `assert` for checks).
* **Controller logic:** `controller/appcontroller.go` — errors are wrapped with `fmt.Errorf("...: %w", err)`; logging uses `log "github.com/sirupsen/logrus"` with structured fields.
* **React component + test:** `ui/src/app/applications/components/application-sync-options/application-sync-options.tsx` and its `.test.tsx` — function component, data via `@tanstack/react-query` queries from `ui/src/app/shared/queries.ts`, tested with React Testing Library.

General Go rules: wrap errors with `%w` and context; use `logrus` (not `fmt.Println` or `log`); use mockery-generated mocks from `mocks/` directories rather than hand-written ones; do not add new dependencies without need.

## 3d. Scoped Test Commands (Fast Iteration)

Run narrow tests while iterating, then the full `make` targets below before committing.

```bash
# Single Go package
go test ./server/project/...
# Single Go test (regex), verbose
go test ./controller/... -run 'TestSyncWindow' -v
# Lua health checks / actions in resource_customizations
go test ./util/lua/... -run 'TestLuaHealthScript|TestLuaResourceActionsScript'
# gitops-engine is a separate module
(cd gitops-engine && go test ./pkg/sync/...)
# Single UI test file (run from ui/, after `pnpm install`)
cd ui && pnpm exec jest src/app/applications/components/application-urls.test.ts
# UI type-check + lint
cd ui && pnpm run lint
```

`make test-local TEST_MODULE=github.com/argoproj/argo-cd/v3/server/project` runs a single package through the same harness CI uses.

After editing a `.proto` file, regenerate with `make protogen-fast` rather than the full Docker `make codegen` while iterating (see section 3b). Run the full `make codegen` before committing.

## 3e. Plan & Verification (Required in Your Final Summary and PR Description)

Your final summary to the user, and the PR description, **must** include a `Plan & Verification` section with:

1. **Changed files:** Each file or package you changed, and why it is the right layer for the change (see section 3a).
2. **User verification:** Complete the sentence *"If this is implemented properly, a user can verify it by..."* with at least one concrete, observable check:
   - **Controller / AppSet:** Exact `kubectl get application ...` status/condition fields or event output.
   - **CLI / Server:** Exact `argocd ...` command, flags, and expected stdout/API response.
   - **UI:** Exact user flow, visible component state, and edge-case behavior (loading/error states).
3. **Automated proof:** The test you added, and confirmation that it fails without your change and passes with it.

Before your first edit, decide the changed files and the failing test you will add. If the change has no observable user or test verification path, stop and ask for clarification instead of writing code.

## 3f. Architectural Self-Check & Diagram (Required for Cross-Component Changes)

A change is cross-component if it touches more than one of `controller/`, `reposerver/`, `server/`, `applicationset/`, `ui/`, adds a new API/CRD or proto field, or alters sync/reconciliation flow. For these changes, your `Plan & Verification` section **must** also include:

1. **A Mermaid diagram** (`mermaid` code block) showing the component interactions and data flow your change introduces or modifies.
2. **A layering check** stating that the diagram respects these invariants:
   - `reposerver`: Manifest generation only; no direct target-cluster access.
   - `server`: API/RBAC layer; no reconciliation loops.
   - `controller`: Cluster reconciliation and Application status ownership.
   - `ui`: Communicates strictly through `server` APIs.

   If an arrow in your diagram violates one of these, change the design before finishing.

Update the architecture docs (`docs/developer-guide/architecture/`) only if the change alters a permanent system contract or component responsibility. Skip the diagram for single-component changes.

## 4. Required Local Checks (Do This Before Committing)
Do not finalize your code or suggest a commit to your user without ensuring the following `make` targets pass successfully. Argo CD uses a heavy CI pipeline, and failing these basic checks wastes project resources:

1. **Build the Code:** `make build`
2. **Generate API Code & Manifests:** `make codegen` *(CRITICAL: Must be run if any API structs are changed)*
3. **Linting:** `make lint` and `make lint-ui`
4. **Testing:** `make test`
5. **CLI Build:** `make cli`

If any of these commands fail, you must fix the errors before proceeding.

## 5. Documentation (`docs/`)
If you are modifying or adding a feature, you must also update the corresponding documentation.
* Write in clear, direct English.
* Use GitHub style admonition blocks (e.g., `> [!NOTE]`, `> [!WARNING]`) compatible with MkDocs Material.
* Code examples in documentation must be complete, accurate, and include the language identifier for syntax highlighting (e.g., ````yaml`).

## Summary of Agent Workflow
1. Verify an open issue exists.
2. Decide the changed files and the failing test first (section 3e).
3. Write code following the golden examples (section 3c) in the component that owns the logic (section 3a). Never hand-edit generated files (section 3b).
4. Iterate with scoped tests (section 3d), then run `make codegen`, `make lint`, and `make test`.
5. End with the `Plan & Verification` section (section 3e), including a Mermaid diagram for cross-component changes (section 3f).
6. Format the PR title properly (e.g., `fix: resolve OutOfSync bug on PostDelete hook (#12345)`).

