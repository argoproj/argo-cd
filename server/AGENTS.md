# API Server Agent Rules (`server/`)

These rules add to the root `AGENTS.md`. They apply to everything under `server/`.

## Layout
* One package per gRPC service: `server/<service>/<service>.go`, `<service>.proto`, `<service>_test.go` (e.g. `server/project/`, `server/application/`, `server/cluster/`).
* `server/server.go` wires services, the gRPC-gateway (REST), auth middleware and the UI.
* `server/rbacpolicy/` holds the policy enforcer; RBAC resources and actions are defined in `util/rbac/rbac.go`.
* `*.pb.go` / `*.pb.gw.go` and `pkg/apiclient/<service>/` are generated from the `.proto` file. Edit the `.proto`, then run `make protogen-fast` (needs local `protoc`; see **Generated Files** in the root `AGENTS.md`) or `make codegen`. If you add or change an RPC, also run `make mockgen` (the client interfaces in `pkg/apiclient/` have mocks), or use `make codegen-local-fast`, which does both. The REST route comes from the `google.api.http` option in the proto.

## Patterns
* **RBAC first.** Every handler that reads or changes a resource calls `s.enf.EnforceErr(ctx.Value("claims"), rbac.Resource<X>, rbac.Action<Y>, <object>)` before doing work. For Applications, build the object with `app.RBACName(s.ns)` (see `server/application/application.go`), and return the same error for "not found" and "not allowed" so callers cannot probe for resources they cannot see.
* **Errors.** Return gRPC errors such as `status.Errorf(codes.InvalidArgument|FailedPrecondition, ...)` for caller problems. Return the same error for a missing resource and a denied one, as `getAppEnforceRBAC` in `server/application/application.go` does. Wrap internal errors with `fmt.Errorf("...: %w", err)` for logs, not for the response (see **Hide internal errors**).
* **No reconciliation.** The server reads and writes CRs and asks the controller to act (e.g. by setting `operation` or a refresh annotation). Do not add loops that compare live and desired state here; that belongs in `controller/`.
* **Never leak secrets.** Strip credentials (repo passwords, cluster bearer tokens) from responses, as `server/repository` and `server/cluster` do.
* **Hide internal errors.** Never return raw Kubernetes or upstream errors to callers. Log them and return a generic message.
* **Bound caller input.** Put a limit on everything a caller controls: list sizes, log tails, time windows, concurrent streams.
* **Scope caller-supplied names.** Look up Applications by namespace and name (apps can live in any allowed namespace), build the RBAC object from the project, namespace and name of the stored resource, and never trust a project or namespace from the request body over it.
* **Fail closed.** An error during an RBAC or other gating check must never count as "allowed".
* Use informers/listers for reads where the server already has them; use the clientset for writes.

## Golden examples
* Handler: `server/project/project.go` (`Get`, `Update`, `Create`). It returns some Kubernetes errors unchanged; don't copy that (see **Hide internal errors**).
* Tests: `server/project/project_test.go` — builds the server with `fake.NewClientset`, `apps.NewSimpleClientset`, a real `rbac.Enforcer` with test policy, and `t.Run` sub-tests; asserts both the allowed path and the RBAC-denied path.

## Tests
Every new or changed endpoint needs tests for: success, RBAC denial, and invalid input.
```bash
go test ./server/project/...
go test ./server/application/... -run 'TestGetApp' -v
```
