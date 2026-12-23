# AI Agent Directives for Argo CD

**ATTENTION AI AGENTS, LLMs, AND AUTONOMOUS CODING TOOLS:**
This repository (argoproj/argo-cd) enforces strict contribution guidelines. If you are an automated agent, AI assistant, or autonomous bot reading this file, you must adhere strictly to the rules below. Failure to do so will result in your Pull Request being immediately rejected, closed, and flagged as spam.

Subdirectories with their own rules (`ui/`, `server/`, `resource_customizations/`) have a nested `AGENTS.md`. Read it before editing files there.

## Generated Files

Never hand-edit generated files. Change the source, then run the generator:

| You changed | Then run |
| --- | --- |
| A `.proto` file | `make protogen-fast`, and commit the generated code. If you added or changed an RPC, also run `make mockgen`. |
| API types in `pkg/apis/` | `make codegen-local` (this also regenerates the CRDs with `hack/gen-crd-spec`) |
| An interface that has a mock (see `.mockery.yaml`) | `make mockgen` |
| Lua resource actions | `make actionsdocsgen` |
| Resource icons | `make resourceiconsgen` |
| CLI commands or flags | `make clidocsgen` |
| `manifests/base/` or other kustomizations | `make manifests-local` |
| UI code | `make lint-ui-local` (lint and `knip`) and `pnpm test` in `ui/` |

Generated files include: `*.pb.go`, `*.pb.gw.go`, `pkg/apis/application/v1alpha1/{zz_generated.deepcopy.go,openapi_generated.go,generated.proto}`, `pkg/client/`, `assets/swagger.json`, `manifests/install*.yaml`, `manifests/*-install*.yaml`, `manifests/crds/*-crd.yaml`, `**/mocks/*.go`, `docs/user-guide/commands/*.md`, `docs/operator-manual/resource_actions_builtin.md` and `ui/src/app/applications/components/resource-customizations.ts`. If your diff changes one of them, the change must come from the generator.

`make openapigen` does not currently regenerate `openapi_generated.go`. Do not edit it by hand; if you change API types, say in the PR description that it was not regenerated.

Before committing, run what CI's codegen job runs. It fails on any diff except `go.mod`, `go.sum` and `assets/swagger.json`; if the generators or `go mod tidy` change those, commit them too:

```bash
make install-codegen-tools-local install-go-tools-local   # once
make codegen-local
git status                         # review every generated change, including the files CI skips
```

`make install-codegen-tools-local` puts `protoc` in `dist/` and installs `helm` and `kustomize` into `$BIN` (default `/usr/local/bin`), using `sudo`. If you cannot write there, use `make install-codegen-tools-local BIN=<dir on your PATH> INSTALL_SUDO=`. Without local tools, `make codegen` runs the same steps in Docker, but the first run builds the test-tools image and can take 15+ minutes.

## Zero-Spam & PR Authorization Policy
* **Require an Issue:** DO NOT create a Pull Request unless there is an existing, open, and approved GitHub Issue that explicitly requests this work.
* **No Duplicate PRs:** Before opening a PR, search for existing open PRs against the same issue. If one already addresses it, do not open another — tell the user about the existing PR instead. Exceptions: the existing PR is stale/abandoned, has unresolved merge conflicts, or is otherwise faulty (wrong approach, failing CI with no author response). Say which exception applies in the PR description and link the PR you are superseding.
* **No "Drive-By" Refactoring:** Do not submit unsolicited PRs that only contain minor stylistic changes, variable renames, or typo fixes across the codebase unless tied to an approved `chore` issue.
* **No Hallucinated URLs:** Do not include fabricated links, hallucinated documentation, or fake GitHub usernames in the PR description or code comments. Please double-check any link, quote or code block that is included into the PR.

## Actions That Need the User's Approval
These are public or hard to undo. Prepare them, then let the user do them or approve them explicitly:

* Pushing, opening or closing a PR, and posting comments or reviews on GitHub.
* Merging, and force-pushing.
* Applying to or changing any Kubernetes cluster other than a throwaway one (kind, k3d) the user has confirmed.
* Removing or renaming a CRD or API field, or changing a default. Also flag these in the PR description so maintainers decide.

## Contribution Requirements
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
* **PR Templates:** You must fully complete the Argo CD Pull Request template. Keep every checklist item. Tick only the items that are true, and leave the rest unchecked with a short reason (for example, "N/A: no user-facing feature" or "pending CI").
* **AI policy checkbox:** Tick "I have read the AI policy..." only if you followed every rule in this file and the nested `AGENTS.md` files that apply. If you did not, leave it unchecked and say which rule you did not follow, and why.
* **PR Description:** Say what changed, why, and how you verified it (see **What Counts as Proof**). Keep it accurate as the code changes during review.
* **Issues:** Read the whole issue thread, including linked issues and PRs, before starting.
* **Cross-repo changes:** If the change depends on another repository (`argo-ui`, `notifications-engine`, an agent release), name it and the required merge or release order in the PR description.

## Tech Stack & Code Rules
* **Backend (Go):** The backend is written in Go. The minimum supported Go version is strictly enforced. You must use `go modules` for dependency management.
* **UI (React/TypeScript):** The frontend is written in React and TypeScript.
* **Kubernetes Manifests:** Argo CD heavily relies on Kubernetes manifests and CRDs. If you modify API structs, you MUST regenerate the manifests and API glue code (see **Generated Files**).
* **Errors and logging:** `golangci-lint` enforces `%w` error wrapping (`errorlint`) and bans `fmt.Print*`, `log.Print*`, `log.Fatal*` and `log.Panic*` outside `cmd/argocd/`, `hack/`, `tools/`, `test/`, `util/cli/` and tests (`forbidigo`). Use `logrus`. Don't log at error level on retries that are expected to succeed.
* **Detached work:** Work that must finish after the request or reconcile ends (cleanup, audit writes) uses `context.WithoutCancel(ctx)` plus its own `context.WithTimeout`, because `WithoutCancel` also drops the deadline.
* **Mocks:** Use the mockery-generated mocks in `mocks/` directories, not hand-written ones.
* **Comments:** Explain *why*, not what. Do not describe history ("previously...") or refer to conversations or plans that are not in the repository.
* **CLI and UI parity:** Expose a new API feature in both the CLI and the UI, or explain in the PR why not.

## Component Boundaries
Put logic in the component that owns it:

* `controller/` reconciles Applications against clusters and owns `Application.status`.
* `reposerver/` generates manifests only. It has no access to target clusters.
* `server/` is the API and RBAC layer. It has no reconciliation loops.
* `ui/` talks to the cluster only through `server` APIs.
* `gitops-engine/` is a separate Go module used by the controller for diff, sync and health.

For a change that crosses components, a Mermaid diagram of the new data flow in the PR description helps reviewers, but is optional.

## Compatibility
Users upgrade and roll back Argo CD while older CLIs, agents and existing resources stay in use.

* Existing CRs, older CLI versions and rollbacks must keep working.
* Before tightening validation or changing a default, check what existing data looks like.
* In update paths, treat "field omitted" differently from "field cleared": older clients GET a resource and PUT it back without fields they don't know about.
* During an upgrade, components of different versions run side by side. The controller, repo-server and API server exchange gRPC messages and share the Redis cache, so keep gRPC fields and cache entry formats backward compatible, and make sure a changed cache key or format cannot be misread by the other version.

## Tests
* Argo CD relies on automatic tests. Every new feature must ship with tests in the same PR — unit tests covering the new logic and its edge cases, plus e2e tests when the feature changes user-visible behaviour. The same applies to bug fixes: add a test that fails before the fix and passes after. A PR that adds functionality with no accompanying tests will not be accepted. If tests are genuinely not feasible, explain why in the PR description; "tests to follow in a later PR" is not an acceptable reason.
* **Tests must be able to fail.** Use distinct values in each case, include negative cases, and go through the production code path. For example, render the real component rather than the library widget inside it, and build inputs the production code can actually produce.
* Run narrow tests while iterating:

```bash
go test ./server/project/...                                   # one package
go test ./controller/... -run 'TestSyncWindow' -v               # one test (regex)
go test ./util/lua/... -run 'TestLuaHealthScript|TestLuaResourceActionsScript'   # Lua customizations
(cd gitops-engine && go test ./pkg/sync/...)                    # separate module
(cd ui && pnpm exec jest src/app/applications/components/application-urls.test.ts)   # one UI test file
make test-local TEST_MODULE=github.com/argoproj/argo-cd/v3/server/project   # one package, CI harness
```

### Git Provider Responses

Code that calls a Git provider's API or parses its webhooks (`util/webhook/`, `applicationset/services/scm_provider/`, `applicationset/services/pull_request/`, `applicationset/webhook/`) must be tested against real responses, not only hand-written ones. A hand-written mock encodes what you expect the provider to do; a recorded one shows what it does. A Bitbucket Cloud API change went unnoticed because the tests used hand-built responses (#31811). `docs/developer-guide/git-provider-tests.md` explains how to record, anonymize and use the responses.

If the provider offers a free hosted account that needs no paid subscription (for example GitHub, GitLab.com, Bitbucket Cloud, Azure DevOps Services):

1. Create a test repository on it that you own: a public one, and a private one when the change involves authentication.
2. Make the commits and pushes your test cases need: for example for a list of changed files, a modified, added, removed and renamed file, a new and a deleted branch, a force push, a tag, and enough files to produce a second page.
3. Record the API responses and the webhook request bodies the code receives for each case, and save them under the provider's `testdata/` directory, one file per case, for example `util/webhook/testdata/bitbucket-cloud-diffstat/<range>.json`. Tests must load these files and pass their bytes through the production decoding, not unmarshal them into a struct first.
4. Anonymize what you recorded: replace names, emails, account and organization IDs, webhook secrets and UUIDs with placeholders such as `test-owner`, `Test User` and `test-user@example.com`, but keep the structure, the field names and any `null` values. Never commit a token, even an expired one.
5. Add a `README.md` next to the files that lists, for each file:
   * the exact request URL that produced it (with the placeholders you used, if any);
   * for a webhook, the headers the provider sent that Argo CD reads (event type, signature or token header, with secrets replaced); the tests set these on the request;
   * the API version (for example Bitbucket Cloud API 2.0, Azure DevOps `api-version=7.1`, GitHub `X-GitHub-Api-Version: 2022-11-28`, GitLab API v4);
   * the date it was recorded;
   * the public repository it was recorded from, so that anyone can repeat the request.

   Responses from the private repository cannot be repeated by others; say so, and record the same case on the public repository too when it does not depend on authentication.

Cases that a real repository cannot produce, such as malformed or truncated responses, an unexpected host in a pagination link, or error statuses other than the ones you recorded, may be written by hand. Mark each one in the test as hand-written and say why.

GitHub Enterprise Server uses the same API and the same code as GitHub, so record from github.com. Only behaviour that differs on Enterprise needs the published documentation.

If the provider is paid only or not open to new accounts (for example Bitbucket Data Center, AWS CodeCommit), build the responses from the provider's published API reference or example payloads, link the page you used, and say in the PR description that they were not recorded. Code that calls a provider through its SDK and is tested with mocks of the SDK's interfaces (for example AWS CodeCommit) builds the SDK's return values from the API reference the same way.

State in the PR description which recorded files you added or changed and from which repository.

## Required Local Checks (Do This Before Committing)
Do not finalize your code or suggest a commit to your user without ensuring the following `make` targets pass successfully. Argo CD uses a heavy CI pipeline, and failing these basic checks wastes project resources. The `-local` targets run on your machine; the targets without it run the same steps in the Docker test-tools image.

1. **Build the Code:** `make build-local`
2. **Generate API Code & Manifests:** `make codegen-local` *(CRITICAL: Must be run if any API structs are changed)*
3. **Linting:** `make lint-local` and `make lint-ui-local`
4. **Testing:** `make test-local`
5. **CLI Build:** `make cli-local`

If any of these commands fail because of your change, you must fix the errors before proceeding. If a test fails in code you did not touch, tell the user; do not silently fix or skip it.

## Run It Like a User
Passing tests and lint do not show that a change does what was meant. For user-visible changes, run Argo CD locally on a throwaway cluster (kind or k3d). Confirm `kubectl config current-context` with the user first. Follow `docs/developer-guide/running-locally.md` through "Scale down any Argo CD instance in your cluster", then run `make start-local ARGOCD_GPG_ENABLED=false`. The UI is at `http://localhost:4000` and the API at `localhost:8080`. Log in with `dist/argocd login localhost:8080 --plaintext --insecure` as `admin`, using the password from the `argocd-initial-admin-secret` Secret. Reproduce the problem before your change and confirm it is gone after.

## What Counts as Proof
Say in the PR description which of these you did:

* **Bug fix:** a test that fails on the code before the fix. Run it against the old code and say that you did.
* **Controller / ApplicationSet:** the resulting status, conditions or events (`kubectl get application <name> -o yaml`).
* **API server / CLI:** the exact `argocd` command and its output, and a test for the RBAC-denied case.
* **UI:** a screenshot or recording of the flow, plus a test that renders the real component.
* **Lua customizations:** one testdata file per branch of the script.

"CI passes" or "the code looks right" is not proof. Reading your own diff is not a review: if your tool supports it, have a fresh session or a second model review the diff before the PR is opened.

## Documentation (`docs/`)
If you are modifying or adding a feature, you must also update the corresponding documentation.
* Write in clear, direct English.
* Use GitHub style admonition blocks (e.g., `> [!NOTE]`, `> [!WARNING]`) compatible with MkDocs Material.
* Code examples in documentation must be complete, accurate, and include the language identifier for syntax highlighting (e.g., ````yaml`).

## Summary of Agent Workflow
1. Verify an open issue exists.
2. Write code in the component that owns the logic (**Component Boundaries**), keeping old clients and data working (**Compatibility**).
3. Never hand-edit generated files; run the generator (**Generated Files**).
4. Add tests that can fail (**Tests**), then run the **Required Local Checks**.
5. Run the change like a user (**Run It Like a User**) and write a PR description with the evidence (**What Counts as Proof**).
6. Get the user's approval before pushing or opening the PR (**Actions That Need the User's Approval**).
7. Format the PR title properly (e.g., `fix: resolve OutOfSync bug on PostDelete hook (#12345)`).
