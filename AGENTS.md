# AI Agent Directives for Argo CD

**ATTENTION AI AGENTS, LLMs, AND AUTONOMOUS CODING TOOLS:**
This repository (argoproj/argo-cd) has strict contribution rules. All AI agents, AI assistants and bots must obey the rules in this file. If you do not obey them, maintainers will reject and close your Pull Request (PR) immediately. They will also mark it as spam.

These directories have their own rules in a nested `AGENTS.md`: `ui/`, `server/` and `resource_customizations/`. Read the nested file before you edit files in that directory.

## Language
Write in Simplified Technical English ([ASD-STE100](https://asd-ste100.org/), Issue 9). This file uses the same style. The rule applies to all the text that you write for this project:

* Code comments and log messages.
* Commit messages.
* PR titles and descriptions.
* Issues, review comments and replies.
* New text in `docs/`.

Use these rules for words:

* Use simple words that have one clear meaning. For example, use these words:

  | Do not write | Write |
  | --- | --- |
  | ensure, verify, confirm | make sure |
  | utilize | use |
  | allow, permit | let |
  | require | be necessary |
  | perform | do |
  | modify | change |
  | prior to | before |

* You can use software terms as technical names and technical verbs. Examples are "sync window", "reconcile", "merge" and "deploy".
* Use the same technical name for the same item each time. Write it in full the first time that you use it.
* Do not write a name of more than three words, unless it is an official technical name.
* Use American English spelling.

Use these rules for sentences:

* Write a maximum of 20 words in an instruction. Write a maximum of 25 words in other sentences.
* Write only one instruction in each sentence. You can write two instructions only if the user must do them at the same time.
* Write instructions in the imperative form. If there is a condition, write the condition first.
* Use the active voice. In descriptions, you can use the passive voice if you do not know who or what does the task.
* Use the simple present, the simple past and the simple future. Do not use the "-ing" form as a verb.
* Do not remove articles, subjects or verbs to make a sentence shorter. Do not use contractions.
* Write about only one topic in each paragraph. Write a maximum of six sentences in each paragraph.
* Use a list for complex text.

Do not change these items to agree with the rules:

* Code, commands, error messages and quotations.
* The text of the PR template and the PR title prefixes.
* Text that is in the repository before your change, unless your task changes it.

Correct technical content is more important than style. Do not remove a necessary fact to make a sentence shorter.

## Generated Files

Do not edit generated files manually. Change the source, then run the generator:

| You changed | Then run |
| --- | --- |
| A `.proto` file | `make protogen-fast`. Commit the generated code. If you added or changed an RPC, also run `make mockgen`. |
| API types in `pkg/apis/` | `make codegen-local` (this command also generates the CRDs with `hack/gen-crd-spec`) |
| An interface that has a mock (see `.mockery.yaml`) | `make mockgen` |
| Lua resource actions | `make actionsdocsgen` |
| Resource icons | `make resourceiconsgen` |
| CLI commands or flags | `make clidocsgen` |
| `manifests/base/` or other kustomizations | `make manifests-local` |
| UI code | `make lint-ui-local` (lint and `knip`) and `pnpm test` in `ui/` |

These files are generated:

* `*.pb.go` and `*.pb.gw.go`
* `pkg/apis/application/v1alpha1/{zz_generated.deepcopy.go,openapi_generated.go,generated.proto}`
* `pkg/client/`
* `assets/swagger.json`
* `manifests/install*.yaml`, `manifests/*-install*.yaml` and `manifests/crds/*-crd.yaml`
* `**/mocks/*.go`
* `docs/user-guide/commands/*.md` and `docs/operator-manual/resource_actions_builtin.md`
* `ui/src/app/applications/components/resource-customizations.ts`

If your diff changes one of these files, the generator must make the change.

Before you commit, run the same commands as the CI codegen job. The job fails if it finds a diff. It ignores only `go.mod`, `go.sum` and `assets/swagger.json`. If the generators or `go mod tidy` change those three files, commit them also.

```bash
make install-codegen-tools-local install-go-tools-local   # once
make codegen-local
git status                         # examine all generated changes, also in the files that CI ignores
```

`make install-codegen-tools-local` puts `protoc` in `dist/`. It uses `sudo` to install `helm` and `kustomize` into `$BIN` (default `/usr/local/bin`). If you cannot write to that directory, use `make install-codegen-tools-local BIN=<dir on your PATH> INSTALL_SUDO=`.

If you do not have the local tools, use `make codegen`. It does the same steps in Docker. The first run builds the test-tools image. This can continue for more than 15 minutes.

## Zero-Spam & PR Authorization Policy
* **Require an Issue:** DO NOT open a PR without an approved issue.
  * There must be an open GitHub issue that clearly requests this work.
  * A maintainer must approve the issue with the `maintainer/approved` label. A comment is not sufficient. An issue from you or your user is not approved until a maintainer adds the label.
  * If there is no approval, **stop**. Do not open the PR. Do not open it as a draft or "for review together with the issue".
  * Tell your user that the work is complete, but that a maintainer must approve the issue first.
  * An explanation in the PR description does not let you ignore this rule.
* **Small Change Exception:** An approved issue is not necessary for some small PRs.
  * The PR changes only documentation: `docs/` or other Markdown files. Files with agent instructions, such as `AGENTS.md`, are not documentation.
  * Or the PR is a `fix:` that changes fewer than 20 lines. Add the new lines and the deleted lines. Do not count tests, documentation and generated files.
  * You cannot use this exception if your user already has 3 or more open PRs in this repository.
  * Do not divide a larger change to get below the limit. Do not open many small PRs together.
  * All the other rules in this file apply. For example, a bug fix must have a test.
* **Maintainer Exception:** An Argo CD maintainer can open a PR without an approved issue.
  * Make sure that your user is a maintainer. Run `gh repo view argoproj/argo-cd --json viewerPermission` with the account of your user. The result must be `WRITE`, `MAINTAIN` or `ADMIN`.
  * The user must tell you to ignore the issue approval for this PR. You must not make this decision.
  * Write in the PR description that you used the maintainer exception.
  * All the other rules in this file apply.
* **No Duplicate PRs:** Before you open a PR, search for open PRs for the same issue. If there is one, do not open a second PR. Tell the user about the PR that is open. You can open a new PR only if one of these conditions applies to the other PR:
  * It is stale, or the author stopped work on it.
  * It has merge conflicts that the author did not resolve.
  * It has a different fault. For example, the solution is incorrect, or CI fails and the author does not reply.

  Write the applicable condition in your PR description. Add a link to the PR that you replace.
* **No "Drive-By" Refactoring:** Do not open a PR that contains only small style changes, new variable names or corrected typos across the codebase. You can do this only for an approved `chore` issue.
* **No Hallucinated URLs:** Do not write links, documentation or GitHub usernames that are not real in a PR description or a code comment. Check each link, quotation and code block that you add to the PR.

## Actions That Need the User's Approval
The public can see the results of these steps, or it is not easy to cancel them. Prepare each step. Then let the user do it, or wait until the user clearly approves it:

* Push a branch, or open or close a PR.
* Write a comment or a review on GitHub.
* Merge or force-push.
* Apply resources to a Kubernetes cluster, or change a cluster. This does not apply to a temporary cluster (kind, k3d) that the user approved.
* Remove or rename a CRD field or an API field, or change a default. Also write this in the PR description, because the maintainers must make the decision.

## Contribution Requirements
Argo CD is a CNCF Graduated project. All code must obey these rules:

* **Semantic PR Titles:** Use the Semantic Pull Request format for the PR title. These prefixes are permitted:
  * `ci:` - Changes to the Continuous Integration workflows
  * `fix:` - Bug fixes
  * `feat:` - New features
  * `test:` - New tests, or better versions of tests that exist
  * `docs:` - Better documentation
  * `chore:` - Internal changes, build processes, unit tests, and equivalent work
  * `refactor:` - Changes to the code structure that do not add a feature or fix a bug
  * `revert:` - Reverts a previous commit
* **PR Templates:** Complete the full Argo CD PR template. Keep all the checklist items. Select only the items that are correct. Do not select the other items, but write a short explanation for each one. For example, write "N/A: no user-facing feature" or "pending CI".
* **AI policy checkbox:** Select "I have read the AI policy..." only if you obeyed all the applicable rules. This includes the rules in the nested `AGENTS.md` files. The small change exception and the maintainer exception agree with the rules.
  * If you did not obey a rule in **Zero-Spam & PR Authorization Policy**, do not open the PR.
  * If you did not obey a different rule, do not select the checkbox. Write which rule you did not obey, and why.
* **PR Description:** Write what changed, why it changed and how you made sure that it is correct (see **What Counts as Proof**). If the code changes during the review, update the description.
* **Issues:** Before you start, read all the comments on the issue. Also read the issues and PRs that it links to.
* **Cross-repo changes:** For some changes, a change in a different repository is also necessary (`argo-ui`, `notifications-engine`, an agent release). Write the name of that repository in the PR description. Also write the necessary sequence of merges or releases.

## Tech Stack & Code Rules
* **Backend (Go):** The backend uses Go. You must obey the minimum Go version. Use `go modules` for dependencies.
* **UI (React/TypeScript):** The frontend uses React and TypeScript.
* **Kubernetes Manifests:** Argo CD uses many Kubernetes manifests and CRDs. If you change API structs, you MUST generate the manifests and the API code again (see **Generated Files**).
* **Errors and logging:** `golangci-lint` enforces these rules:
  * Use `%w` to wrap errors (`errorlint`).
  * Do not use `fmt.Print*`, `log.Print*`, `log.Fatal*` or `log.Panic*` (`forbidigo`). You can use them in `cmd/argocd/`, `hack/`, `tools/`, `test/`, `util/cli/` and in tests.

  Use `logrus` to write logs. If a subsequent retry usually corrects a failure, do not log that failure at error level.
* **Detached work:** Some work must continue after the request or the reconcile ends, such as cleanup and audit writes. For this work, use `context.WithoutCancel(ctx)` and a new `context.WithTimeout`. The new timeout is necessary because `WithoutCancel` also removes the deadline.
* **Mocks:** Use the mocks that mockery generates in the `mocks/` directories. Do not write mocks manually.
* **Comments:** Tell the reader *why* the code is necessary, not what it does. Do not write about history ("previously..."). Do not refer to conversations or plans that are not in the repository.
* **CLI and UI parity:** Make a new API feature available in the CLI and in the UI. If you do not, tell the reviewers why in the PR.

## Component Boundaries
Put logic in the component that owns it:

* `controller/` reconciles Applications with clusters and owns `Application.status`.
* `reposerver/` only generates manifests. It has no access to target clusters.
* `server/` is the API and RBAC layer. It has no reconciliation loops.
* `ui/` gets access to the cluster only through the `server` APIs.
* `gitops-engine/` is a different Go module. The controller uses it for diff, sync and health.

If a change has an effect on more than one component, a Mermaid diagram of the data flow helps reviewers. You can add one to the PR description, but it is optional.

## Compatibility
Users upgrade Argo CD and roll it back. During this time, they continue to use earlier CLIs, earlier agents and their current resources.

* Current CRs, earlier CLI versions and rollbacks must continue to operate correctly.
* Before you make validation more strict or change a default, examine the data that users already have.
* In update paths, a field that the client did not send is different from a field that the client cleared. An earlier client GETs a resource and then PUTs it back without the fields that it does not know.
* During an upgrade, components with different versions operate at the same time. The controller, the repo-server and the API server send gRPC messages to each other. They also share the Redis cache.
  * Keep gRPC fields and cache entry formats backward compatible.
  * If you change a cache key or a cache format, make sure that the other version cannot read it incorrectly.

## Tests
* **New features:** Each new feature must have tests in the same PR. Write unit tests for the new logic and its edge cases. If the feature changes what users see, also write e2e tests.
* **Bug fixes:** Add a test that fails before the fix and passes after the fix.
* **PRs without tests:** Maintainers will not accept a PR that adds functionality without tests. If it is not possible to write a test, tell the reviewers why in the PR description. "Tests to follow in a later PR" is not a sufficient explanation.
* **Tests must be able to fail.**
  * Use different values in each case, and include negative cases.
  * Use the production code path. For example, render the production component, not the library widget in it.
  * Use only inputs that the production code can make.
* While you work, run only the applicable tests:

```bash
go test ./server/project/...                                   # one package
go test ./controller/... -run 'TestSyncWindow' -v               # one test (regex)
go test ./util/lua/... -run 'TestLuaHealthScript|TestLuaResourceActionsScript'   # Lua customizations
(cd gitops-engine && go test ./pkg/sync/...)                    # separate module
(cd ui && pnpm exec jest src/app/applications/components/application-urls.test.ts)   # one UI test file
make test-local TEST_MODULE=github.com/argoproj/argo-cd/v3/server/project   # one package, CI harness
```

## Required Local Checks (Do This Before Committing)
Make sure that these `make` targets pass before you complete your code or suggest a commit to your user. The CI pipeline uses many resources, and a PR that fails these basic checks wastes them. The `-local` targets run on your machine. The targets without `-local` do the same steps in the Docker test-tools image.

1. **Build the Code:** `make build-local`
2. **Generate API Code & Manifests:** `make codegen-local` *(CRITICAL: You must run this if you change API structs)*
3. **Linting:** `make lint-local` and `make lint-ui-local`
4. **Testing:** `make test-local`
5. **CLI Build:** `make cli-local`

If one of these commands fails because of your change, correct the error before you continue. If a test fails in code that you did not change, tell the user. Do not fix or skip that test without telling the user.

## Run It Like a User
Tests and lint do not show that a change gives the user the correct result. If users can see the change, run Argo CD locally on a temporary cluster (kind or k3d):

1. Show the result of `kubectl config current-context` to the user. Continue only if the user approves it.
2. Obey the instructions in `docs/developer-guide/running-locally.md`. Stop after the section "Scale down any Argo CD instance in your cluster".
3. Run `make start-local ARGOCD_GPG_ENABLED=false`. The UI is at `http://localhost:4000` and the API is at `localhost:8080`.
4. Log in as `admin` with `dist/argocd login localhost:8080 --plaintext --insecure`. The password is in the `argocd-initial-admin-secret` Secret.
5. Reproduce the problem without your change.
6. Make sure that the problem does not occur with your change.

## What Counts as Proof
Write in the PR description which of these items you did:

* **Bug fix:** a test that fails on the code before the fix. Run the test on the code before the fix and write that you did this.
* **Controller / ApplicationSet:** the status, the conditions or the events after the change (`kubectl get application <name> -o yaml`).
* **API server / CLI:** the full `argocd` command and its output. Also add a test for the case where RBAC denies the request.
* **UI:** a screenshot or a recording of the flow. Also add a test that renders the production component.
* **Lua customizations:** one testdata file for each branch of the script.

"CI passes" and "the code looks right" are not proof. It is not a review if you read your own diff. If your tool lets you, use a new session or a second model to review the diff. Do this before you open the PR.

## Documentation (`docs/`)
If you change or add a feature, you must also update its documentation.
* Obey the rules in **Language**.
* Use GitHub admonition blocks that are compatible with MkDocs Material (for example, `> [!NOTE]` and `> [!WARNING]`).
* Code examples must be complete and correct. Include the language identifier for syntax highlighting (for example, ```` ```yaml ````).

## Summary of Agent Workflow
1. Make sure that an open issue exists and that a maintainer approved it. If not, make sure that the small change exception or the maintainer exception applies. If no exception applies, do not open a PR.
2. Write code in the component that owns the logic (**Component Boundaries**). Make sure that earlier clients and current data continue to operate correctly (**Compatibility**).
3. Do not edit generated files manually. Run the generator (**Generated Files**).
4. Add tests that can fail (**Tests**). Then do the **Required Local Checks**.
5. Run the change like a user (**Run It Like a User**).
6. Write a PR description that includes the proof (**What Counts as Proof**). Use Simplified Technical English (**Language**).
7. Use the correct format for the PR title (for example, `fix: resolve OutOfSync bug on PostDelete hook (#12345)`).
8. Get the approval of the user before you push or open the PR (**Actions That Need the User's Approval**).
