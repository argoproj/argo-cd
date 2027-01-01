# `argocd admin notifications` Command Reference

## argocd admin notifications

Set of CLI commands that helps manage notifications settings

```
argocd admin notifications [flags]
```

### Options

```
      --argocd-repo-server string                   Argo CD repo server address (default "argocd-repo-server:8081")
      --argocd-repo-server-plaintext[=true|false]   Use a plaintext client (non-TLS) to connect to repository server
      --as string                                   Username to impersonate for the operation
      --as-group stringArray                        Group to impersonate for the operation, this flag can be repeated to specify multiple groups.
      --as-uid string                               UID to impersonate for the operation
      --certificate-authority string                Path to a cert file for the certificate authority
      --client-certificate string                   Path to a client certificate file for TLS
      --client-key string                           Path to a client key file for TLS
      --cluster string                              The name of the kubeconfig cluster to use
      --config-map string                           argocd-notifications-cm.yaml file path
      --context string                              The name of the kubeconfig context to use
      --disable-compression[=true|false]            If true, opt-out of response compression for all requests to the server
  -h, --help[=true|false]                           help for notifications
      --insecure-skip-tls-verify[=true|false]       If true, the server's certificate will not be checked for validity. This will make your HTTPS connections insecure
      --kubeconfig string                           Path to a kube config. Only required if out-of-cluster
  -n, --namespace string                            If present, the namespace scope for this CLI request
      --password string                             Password for basic authentication to the API server
      --proxy-url string                            If provided, this URL will be used to connect via proxy
      --repo-server-ca-cert-path string             Path to the repo-server CA certificate file
      --repo-server-client-cert-key-path string     Path to the client certificate key file for mTLS. Defaults to the auto-mounted Secret path; mTLS client cert is skipped if the file does not exist. (default "/app/config/reposerver/mtls/client.key")
      --repo-server-client-cert-path string         Path to the client certificate file for mTLS. Defaults to the auto-mounted Secret path; mTLS client cert is skipped if the file does not exist. (default "/app/config/reposerver/mtls/client.crt")
      --request-timeout string                      The length of time to wait before giving up on a single server request. Non-zero values should contain a corresponding time unit (e.g. 1s, 2m, 3h). A value of zero means don't timeout requests. (default "0")
      --secret string                               argocd-notifications-secret.yaml file path. Use empty secret if provided value is ':empty'
      --server string                               The address and port of the Kubernetes API server
      --tls-server-name string                      If provided, this name will be used to validate server certificate. If this is not provided, hostname used to contact the server is used.
      --token string                                Bearer token for authentication to the API server
      --user string                                 The name of the kubeconfig user to use
      --username string                             Username for basic authentication to the API server
```

### Options inherited from parent commands

```
      --argocd-context string           The name of the Argo-CD server context to use
      --auth-refresh-timeout duration   Maximum time to wait when refreshing an expired auth token with the stored refresh token (default 30s)
      --auth-token string               Authentication token; set this or the ARGOCD_AUTH_TOKEN environment variable
      --client-crt string               Client certificate file
      --client-crt-key string           Client certificate key file
      --config string                   Path to Argo CD config (default "/home/user/.config/argocd/config")
      --controller-name string          Name of the Argo CD Application controller; set this or the ARGOCD_APPLICATION_CONTROLLER_NAME environment variable when the controller's name label differs from the default, for example when installing via the Helm chart (default "argocd-application-controller")
      --core[=true|false]               If set to true then CLI talks directly to Kubernetes instead of talking to Argo CD API server
      --core-namespace string           Namespace where Argo CD is installed, used in core mode instead of the namespace of the current kube context
      --grpc-web[=true|false]           Enables gRPC-web protocol. Useful if Argo CD server is behind proxy which does not support HTTP2.
      --grpc-web-root-path string       Enables gRPC-web protocol. Useful if Argo CD server is behind proxy which does not support HTTP2. Set web root.
  -H, --header strings                  Sets additional header to all requests made by Argo CD CLI. (Can be repeated multiple times to add multiple headers, also supports comma separated headers)
      --http-retry-max int              Maximum number of retries to establish http connection to Argo CD server
      --insecure[=true|false]           Skip server certificate and domain verification
      --kube-context string             Directs the command to the given kube-context
      --logformat string                Set the logging format. One of: json|text (default "json")
      --loglevel string                 Set the logging level. One of: debug|info|warn|error (default "info")
      --plaintext[=true|false]          Disable TLS
      --port-forward[=true|false]       Connect to a random argocd-server port using port forwarding
      --port-forward-namespace string   Namespace name which should be used for port forwarding
      --prompts-enabled[=true|false]    Force optional interactive prompts to be enabled or disabled, overriding local configuration. If not specified, the local configuration value will be used, which is false by default.
      --redis-compress string           Enable this if the application controller is configured with redis compression enabled. (possible values: gzip, none) (default "gzip")
      --redis-haproxy-name string       Name of the Redis HA Proxy; set this or the ARGOCD_REDIS_HAPROXY_NAME environment variable when the HA Proxy's name label differs from the default, for example when installing via the Helm chart (default "argocd-redis-ha-haproxy")
      --redis-name string               Name of the Redis deployment; set this or the ARGOCD_REDIS_NAME environment variable when the Redis's name label differs from the default, for example when installing via the Helm chart (default "argocd-redis")
      --repo-server-name string         Name of the Argo CD Repo server; set this or the ARGOCD_REPO_SERVER_NAME environment variable when the server's name label differs from the default, for example when installing via the Helm chart (default "argocd-repo-server")
      --server-crt string               Server certificate file
      --server-name string              Name of the Argo CD API server; set this or the ARGOCD_SERVER_NAME environment variable when the server's name label differs from the default, for example when installing via the Helm chart (default "argocd-server")
```

### SEE ALSO

* [argocd admin](argocd_admin.md)	 - Contains a set of commands useful for Argo CD administrators and requires direct Kubernetes access
* [argocd admin notifications template](argocd_admin_notifications_template.md)	 - Notification templates related commands
* [argocd admin notifications trigger](argocd_admin_notifications_trigger.md)	 - Notification triggers related commands

