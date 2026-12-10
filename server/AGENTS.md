# API Server Agent Rules (`server/`)

These rules add to the root `AGENTS.md`. They apply to everything under `server/`.

## Layout
* One package per gRPC service: `server/<service>/<service>.go`, `<service>.proto`, `<service>_test.go` (e.g. `server/project/`, `server/application/`, `server/cluster/`).
* `server/server.go` wires services, the gRPC-gateway (REST), auth middleware and the UI.
* `server/rbacpolicy/` holds the policy enforcer; RBAC resources and actions are defined in `util/rbac/rbac.go`.
* `*.pb.go` / `*.pb.gw.go` and `pkg/apiclient/<service>/` are generated from the `.proto` file. Edit the `.proto`, then run `make protogen-fast` (needs local `protoc`; see root `AGENTS.md` section 3b) or `make codegen`. The REST route comes from the `google.api.http` option in the proto.

## Patterns
* **RBAC first.** Every handler that reads or changes a resource calls `s.enf.EnforceErr(ctx.Value("claims"), rbac.Resource<X>, rbac.Action<Y>, <object>)` before doing work. For Applications, build the object with `app.RBACName(s.ns)` (see `server/application/application.go`), and return the same error for "not found" and "not allowed" so callers cannot probe for resources they cannot see.
* **Errors.** Return gRPC errors: `status.Errorf(codes.InvalidArgument|NotFound|PermissionDenied|FailedPrecondition, ...)` for caller problems; wrap internal errors with `fmt.Errorf("...: %w", err)`.
* **No reconciliation.** The server reads and writes CRs and asks the controller to act (e.g. by setting `operation` or a refresh annotation). Do not add loops that compare live and desired state here; that belongs in `controller/`.
* **Never leak secrets.** Strip credentials (repo passwords, cluster bearer tokens) from responses, as `server/repository` and `server/cluster` do.
* Use informers/listers for reads where the server already has them; use the clientset for writes.

## Golden examples
* Handler: `server/project/project.go` (`Get`, `Update`, `Create`).
* Tests: `server/project/project_test.go` — builds the server with `fake.NewClientset`, `apps.NewSimpleClientset`, a real `rbac.Enforcer` with test policy, and `t.Run` sub-tests; asserts both the allowed path and the RBAC-denied path.

## Tests
Every new or changed endpoint needs tests for: success, RBAC denial, and invalid input.
```bash
go test ./server/project/...
go test ./server/application/... -run 'TestGetApp' -v
```
