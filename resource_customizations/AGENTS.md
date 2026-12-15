# Resource Customizations Agent Rules (`resource_customizations/`)

These rules add to the root `AGENTS.md`. They apply to everything under `resource_customizations/`.

## Layout
Each customized resource lives in `<group>/<Kind>/` (use `_` in place of `*` in wildcard groups, e.g. `_.crossplane.io`):

```text
<group>/<Kind>/
  health.lua            # optional: returns {status=..., message=...}
  health_test.yaml      # required if health.lua exists
  testdata/*.yaml       # input objects for the tests
  actions/
    discovery.lua       # lists available actions
    action_test.yaml    # tests for discovery and each action
    <action>/action.lua # one directory per action
    testdata/*.yaml
```

## Health checks
* `health.lua` receives the resource as `obj` and must return a table with `status` (`Healthy`, `Progressing`, `Degraded`, `Suspended`, `Missing`, `Unknown`) and a human-readable `message`.
* Guard every field access: `if obj.status ~= nil and obj.status.conditions ~= nil then ... end`. Missing `status` must give `Progressing` (or the right default), never a Lua error. `TestLuaHealthScriptWithoutStatus` in `util/lua/health_test.go` checks this for every script.
* Golden example: `cert-manager.io/Certificate/health.lua` with `health_test.yaml` and `testdata/`.

## Tests
* Add one `testdata/<state>_<reason>.yaml` per branch of the script (healthy, progressing, degraded, no status, ...) and a matching entry in `health_test.yaml`:
  ```yaml
  tests:
  - healthStatus:
      status: Degraded
      message: 'expected message'
    inputPath: testdata/degraded_reason.yaml
  ```
* Tests are run by `util/lua/health_test.go` and `util/lua/custom_actions_test.go`, which walk this directory:
  ```bash
  go test ./util/lua/... -run 'TestLuaHealthScript'
  go test ./util/lua/... -run 'TestLuaResourceActionsScript'
  # Only one resource:
  go test ./util/lua/... -run 'TestLuaHealthScript/cert-manager.io/Certificate'
  ```
* New or changed actions change `docs/operator-manual/resource_actions_builtin.md`; regenerate it with `make actionsdocsgen` instead of editing it.
* Custom icons go in `ui/src/assets/images/resources/<group>/icon.svg`; run `make resourceiconsgen`.
