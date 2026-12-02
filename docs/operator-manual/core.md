# Argo CD Core

## Introduction

Argo CD Core is a different installation that runs Argo CD in headless
mode. With this installation, you will have a fully functional GitOps
engine capable of getting the desired state from Git repositories and
applying it in Kubernetes.

The following groups of features won't be available in this
installation:

- Argo CD RBAC model
- Argo CD API
- Argo CD Notification Controller
- OIDC based authentication

The following features will be partially available (see the
[usage](#using) section below for more details):

- Argo CD Web UI
- Argo CD CLI
- Multi-tenancy (strictly GitOps based on git push permissions)

A few use-cases that justify running Argo CD Core are:

- As a cluster admin, I want to rely on Kubernetes RBAC only.
- As a devops engineer, I don't want to learn a new API or depend on
  another CLI to automate my deployments. I want to rely on the
  Kubernetes API only.
- As a cluster admin, I don't want to provide Argo CD UI or Argo CD
  CLI to developers.

## Architecture

Because Argo CD is designed with a component based architecture in
mind, it is possible to have a more minimalist installation. In this
case fewer components are installed and yet the main GitOps
functionality remains operational.

In the diagram below, the Core box, shows the components that will be
installed while opting for Argo CD Core:

![Argo CD Core](../assets/argocd-core-components.png)

Note that even if the Argo CD controller can run without Redis, it
isn't recommended. The Argo CD controller uses Redis as an important
caching mechanism reducing the load on Kube API and in Git. For this
reason, Redis is also included in this installation method.

## Installing

Argo CD Core can be installed by applying a single manifest file that
contains all the required resources.

Example:

```
export ARGOCD_VERSION=<desired argo cd release version (e.g. v2.7.0)>
kubectl create namespace argocd
kubectl apply -n argocd --server-side --force-conflicts -f https://raw.githubusercontent.com/argoproj/argo-cd/$ARGOCD_VERSION/manifests/core-install.yaml
```

## Using

Once Argo CD Core is installed, users will be able to interact with it
by relying on GitOps. The available Kubernetes resources will be the
`Application` and the `ApplicationSet` CRDs. By using those resources,
users will be able to deploy and manage applications in Kubernetes.

It is still possible to use Argo CD CLI even when running Argo CD
Core. In this case, the CLI will spawn a local API server process that
will be used to handle the CLI command. Once the command is concluded,
the local API Server process will also be terminated. This happens
transparently for the user with no additional command required. Note
that Argo CD Core will rely only on Kubernetes RBAC and the user (or
the process) invoking the CLI needs to have access to the Argo CD
namespace with the proper permission in the `Application` and
`ApplicationSet` resources for executing a given command.

To use [Argo CD CLI](https://argo-cd.readthedocs.io/en/stable/cli_installation) in core mode, it is required to pass the `--core`
flag with the `login` subcommand. The `--core` flag is responsible for spawning a local Argo CD API server
process that handles CLI and Web UI requests.

Example:

```bash
kubectl config set-context --current --namespace=argocd # change current kube context to argocd namespace
argocd login --core
```

### Custom Kubernetes configuration

Save a custom kubeconfig path in a named Argo CD context:

The file must already exist. The login command rejects `--kubeconfig` unless `--core` is set.

```bash
argocd login --core --name k3s --kubeconfig /etc/rancher/k3s/k3s.yaml
argocd app list
```

The path is stored in the Argo CD CLI configuration, not the kubeconfig contents.
Relative paths are saved as absolute paths so later commands can run from a different directory.
Each Argo CD context can reference a different kubeconfig. Select a saved context with
`--argocd-context`:

```bash
argocd app list --argocd-context k3s
```

An explicit `--kubeconfig` overrides the saved path for that command without changing the context:

```bash
argocd app list --argocd-context k3s --kubeconfig /path/to/another-kubeconfig
```

On API commands such as `app list`, `proj list`, and `repo list`, `--kubeconfig`
only applies in core mode, selected by `--core` or a saved core context.
To select a saved kubeconfig path, the CLI must read and resolve the Argo CD
configuration, even when `--core` is set. An unreadable configuration or an
invalid Argo CD context returns an error instead of falling back to a different
Kubernetes configuration. To select the file explicitly, provide both flags:

```bash
argocd app list --core --kubeconfig /etc/rancher/k3s/k3s.yaml
```

This skips saved-path lookup. Errors in an existing Argo CD configuration can
still be reported when the API client is initialized.

For `argocd cluster add`, `--kubeconfig` selects the cluster being registered.
The core-mode management cluster continues to use the saved Argo CD context path or the normal Kubernetes defaults.

If no path was saved, core mode uses the usual Kubernetes loading rules, including
`KUBECONFIG` and `~/.kube/config`. To return a context to those defaults, log in again
with the same name and omit `--kubeconfig`:

```bash
argocd login --core --name k3s
```

Similarly, users can also run the Web UI locally if they prefer to
interact with Argo CD using this method. The Web UI can be started
locally by running the following command:

```
argocd admin dashboard -n argocd
```

Argo CD Web UI will be available at `http://localhost:8080`
