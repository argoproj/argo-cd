# Observability

Argo CD components expose Prometheus metrics and can export OpenTelemetry traces.

* [Metrics](metrics.md): the Prometheus metrics each component serves, and example dashboards.
* [Notifications monitoring](notifications/monitoring.md): metrics of the notifications controller.
* [CPU/Memory profiling](high_availability.md#cpumemory-profiling): the `pprof` endpoint on the
  metrics port.
* [OpenTelemetry tracing](#opentelemetry-tracing) and
  [pushing metrics via OTLP](#pushing-metrics-via-otlp): described on this page.

## OpenTelemetry tracing

The following components can export traces to an OpenTelemetry collector over OTLP/gRPC:

| Component                    | `service.name`       |
| ---------------------------- | -------------------- |
| API server                   | `argocd-server`      |
| Application controller       | `argocd-controller`  |
| Repo server                  | `argocd-repo-server` |
| Config Management Plugin sidecar | `argocd-cmp-server`  |

gRPC calls between components carry W3C trace context, so a reconciliation that starts in the
application controller and generates manifests in the repo server is recorded as one trace.

### Enabling tracing

Set the collector address in `argocd-cmd-params-cm`. The API server, application controller and
repo server read these keys:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cmd-params-cm
  namespace: argocd
data:
  # Collector address. Tracing is disabled when empty.
  otlp.address: "otel-collector.observability:4317"
  # Set to "false" to connect over TLS. Defaults to "true" (plaintext), which ignores the
  # OTEL_EXPORTER_OTLP_* TLS environment variables.
  otlp.insecure: "false"
  # Extra headers sent with each export, as comma-separated key=value pairs.
  otlp.headers: ""
  # Extra resource attributes, as comma-separated key:value pairs.
  otlp.attrs: "deployment.environment:production"
  # Fraction of new traces to sample, between 0.0 and 1.0. Defaults to 1.0.
  otlp.sample.ratio: "0.1"
```

Restart the components after changing these keys. Each key can also be set per component with the
`--otlp-*` flags or the `ARGOCD_<COMPONENT>_OTLP_*` environment variables, where `<COMPONENT>` is
`SERVER`, `APPLICATION_CONTROLLER`, `REPO_SERVER` or `CMP_SERVER`. For example,
`ARGOCD_REPO_SERVER_OTLP_ADDRESS`.

Config Management Plugin sidecars do not read `argocd-cmd-params-cm`. Set the
`ARGOCD_CMP_SERVER_OTLP_*` environment variables on the sidecar container instead.

### Sampling

`otlp.sample.ratio` sets the fraction of new traces that are recorded. The sampler is parent-based:
when a request already carries a sampling decision in its trace context, that decision is used. A
trace started by the application controller is therefore recorded in full or not at all across the
repo server and plugins. Set the same ratio on every component to get a consistent rate.

### Config Management Plugin commands

When the sidecar exports traces, every plugin command (`init`, `generate`, `discover.find` and the
dynamic parameters announcement) runs with the trace context of its `plugin.runCommand` span in the
`TRACEPARENT` and `TRACESTATE` environment variables, following the
[OpenTelemetry environment carrier specification](https://opentelemetry.io/docs/specs/otel/context/env-carriers/).
A plugin that extracts them, for example with
[`envcar`](https://pkg.go.dev/go.opentelemetry.io/contrib/propagators/envcar) in Go, records its
spans as children of that span, so with tracing enabled on the repo server too they are part of the
same trace as the repo server request. These variables replace any trace context the sidecar itself
inherited. A sidecar without an OTLP address (`--otlp-address` or `ARGOCD_CMP_SERVER_OTLP_ADDRESS`)
adds no trace context and leaves inherited `TRACEPARENT` and `TRACESTATE` values unchanged.

### Repo-server phase spans

Repo-server manifest-generation traces contain phase-level spans for revision resolution, manifest
cache lookup, and repository lock waiting, alongside the existing checkout and manifest-rendering
spans. Spans are emitted only for work that is attempted. Repository lock waiting includes contention
while another operation initializes the repository, but excludes the caller's own checkout and
initialization callback.

Phase attributes use bounded values:

| Attribute | Values |
| --- | --- |
| `argocd.outcome` | `success`, `error`, `cancelled`, `timeout`, or `unknown` |
| `argocd.source.kind` | `git`, `helm_repository`, `oci`, or `unknown` |
| `argocd.render.type` | `helm`, `kustomize`, `directory`, `plugin`, or `unknown` |
| `argocd.cache.outcome` | `hit`, `miss`, `bypass`, or `error` |
| `argocd.cache.stage` | `initial` or `after_lock` |

Repository URLs, revisions, manifests, credentials, raw errors, and command arguments are not
added as labels to the phase metrics. Phase error spans use bounded outcome values rather than raw
error descriptions. Existing generic repository URL and revision attributes may still appear on
pre-existing spans according to the component's configured sanitization rules.

Queueing and controller work are asynchronous. These phase spans explain work within the repo
server; they do not by themselves prove an end-to-end parent-child relationship between an external
refresh request, a coalesced reconciliation, sync, and workload readiness.

## Pushing metrics via OTLP

Every component keeps serving its metrics at `/metrics` for scraping. For environments without a
Prometheus that can reach Argo CD, the API server, application controller and repo server can
additionally push the same metrics to an OpenTelemetry collector over OTLP/gRPC.

Pushing reuses the [tracing connection settings](#enabling-tracing), including
[collector TLS and authentication](#collector-tls-and-authentication), and is off by default. Set it
in `argocd-cmd-params-cm`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cmd-params-cm
  namespace: argocd
data:
  # Collector address; required for both tracing and metrics push.
  otlp.address: "otel-collector.observability:4317"
  otlp.insecure: "true"
  otlp.metrics.enabled: "true"
  # Push interval, minimum 1s. Defaults to 30s.
  otlp.metrics.interval: "30s"
```

The equivalent flags are `--otlp-metrics-enabled` and `--otlp-metrics-interval`, alongside the
existing `--otlp-address`, `--otlp-insecure`, `--otlp-headers` and `--otlp-attrs`.

> [!NOTE]
> Setting `otlp.address` also enables trace export. To push metrics without traces, set
> `otlp.sample.ratio: "0"`.

What is pushed is exactly the set of metric families served at `/metrics`, converted by the
OpenTelemetry Prometheus bridge with names unchanged. Each push carries the resource attributes
`service.name` (`argocd-server`, `argocd-controller` or `argocd-repo-server`),
`service.instance.id` (the pod hostname) and any pairs from `otlp.attrs`. Because pushed metrics
have no scrape target, `service.instance.id` is what keeps series from different replicas apart.

> [!WARNING]
> If a collector already scrapes `/metrics`, enabling push delivers every series twice: once with
> the scrape's `instance`/`job` labels and once with the push's resource attributes. Use one or
> the other per component.

A registry that fails to gather (for example, an inconsistent label set in
`argocd_app_labels`) is omitted from that push while the other registries are still sent. The
failure is logged at error level by the component.

## Collector TLS and authentication

These settings apply to both trace export and metrics push.


With `otlp.insecure: "false"`, Argo CD always connects over TLS. The collector certificate is
verified against the first of the following that is configured:

1. The CA in `OTEL_EXPORTER_OTLP_CERTIFICATE`, or its signal-specific variant such as
   `OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE`, which takes precedence.
2. The CA configured for the collector host in `argocd-tls-certs-cm`. The port is ignored when
   matching the host.
3. The system root CAs.

For mTLS, set `OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE` and `OTEL_EXPORTER_OTLP_CLIENT_KEY`, or their
signal-specific variants. The client certificate works with any of the CAs above. The certificate
and key are read as a pair: the signal-specific pair is used if both are set, otherwise the generic
pair. Empty values are ignored.

> [!NOTE]
> A component fails to start if a configured CA file cannot be read or contains no certificates,
> or if a client certificate or key is set without a complete pair.
> `OTEL_EXPORTER_OTLP_INSECURE` and `http://` endpoints do not override `otlp.insecure: "false"`.

To trust a private CA for the collector, add it to `argocd-tls-certs-cm` the same way as for a
repository:

```bash
argocd cert add-tls otel-collector.observability --from ca.crt
```

The CA is read at startup, so restart the components after adding it.

For collectors that authenticate with a static header, such as a bearer token or a vendor API key,
use `otlp.headers`, or `OTEL_EXPORTER_OTLP_HEADERS` when `otlp.headers` is empty. Because
`argocd-cmd-params-cm` is not a Secret, set the header from a Secret instead by overriding the
component's environment variable:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: argocd-otlp-auth
  namespace: argocd
stringData:
  headers: "authorization=Bearer <token>"
---
# Strategic merge patch for the argocd-server Deployment, e.g. a Kustomize `patches` entry or
# `kubectl patch deployment argocd-server -n argocd --patch-file <file>`. Repeat for the other components.
apiVersion: apps/v1
kind: Deployment
metadata:
  name: argocd-server
spec:
  template:
    spec:
      containers:
        - name: argocd-server
          env:
            - name: ARGOCD_SERVER_OTLP_HEADERS
              valueFrom:
                secretKeyRef:
                  name: argocd-otlp-auth
                  key: headers
```

Header pairs are split on the first `=`, so values may contain `=`, but not `,`.

For mTLS, mount the client certificate from a Secret and point the standard environment variables
at it:

```yaml
# Strategic merge patch for the argocd-server Deployment, e.g. a Kustomize `patches` entry or
# `kubectl patch deployment argocd-server -n argocd --patch-file <file>`. Repeat for the other components.
apiVersion: apps/v1
kind: Deployment
metadata:
  name: argocd-server
spec:
  template:
    spec:
      containers:
        - name: argocd-server
          env:
            - name: OTEL_EXPORTER_OTLP_CERTIFICATE
              value: /app/config/otlp/ca.crt
            - name: OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE
              value: /app/config/otlp/tls.crt
            - name: OTEL_EXPORTER_OTLP_CLIENT_KEY
              value: /app/config/otlp/tls.key
          volumeMounts:
            - name: otlp-client-tls
              mountPath: /app/config/otlp
              readOnly: true
      volumes:
        - name: otlp-client-tls
          secret:
            secretName: argocd-otlp-client-tls
```

Config Management Plugin sidecars do not mount `argocd-tls-certs-cm`. To trust a private CA from a
sidecar, mount `argocd-tls-certs-cm` at `/app/config/tls` in the sidecar container, or use the
environment variables above.

For credentials that must be signed or refreshed, such as AWS SigV4 or OAuth, send traces to an
OpenTelemetry Collector running in the cluster and configure authentication to the backend there.
