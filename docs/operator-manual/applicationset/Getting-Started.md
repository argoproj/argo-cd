# Getting Started

This guide assumes you are familiar with Argo CD and its basic concepts. See the [Argo CD documentation](../../core_concepts.md) for more information.
    
## Requirements

* Installed [kubectl](https://kubernetes.io/docs/tasks/tools/install-kubectl/) command-line tool
* Have a [kubeconfig](https://kubernetes.io/docs/tasks/access-application-cluster/configure-access-multiple-clusters/) file (default location is `~/.kube/config`).

## Installation

There are a few options for installing the ApplicationSet controller.


### A) Install ApplicationSet as part of Argo CD

Starting with Argo CD v2.3, the ApplicationSet controller is bundled with Argo CD. It is no longer necessary to install the ApplicationSet controller separately from Argo CD.

Follow the [Argo CD Getting Started](../../getting_started.md) instructions for more information.



### B) Install ApplicationSet into an existing Argo CD install (pre-Argo CD v2.3)

**Note**: These instructions only apply to versions of Argo CD before v2.3.0.

The ApplicationSet controller *must* be installed into the same namespace as the Argo CD it is targeting.

Presuming that Argo CD is installed into the `argocd` namespace, run the following command:

```bash
kubectl apply -n argocd --server-side --force-conflicts -f https://raw.githubusercontent.com/argoproj/applicationset/v0.4.0/manifests/install.yaml
```

Once installed, the ApplicationSet controller requires no additional setup.

The `manifests/install.yaml` file contains the Kubernetes manifests required to install the ApplicationSet controller:

- CustomResourceDefinition for `ApplicationSet` resource
- Deployment for `argocd-applicationset-controller`
- ServiceAccount for use by ApplicationSet controller, to access Argo CD resources
- Role granting RBAC access to needed resources, for ServiceAccount
- RoleBinding to bind the ServiceAccount and Role


<!-- ### C) Install development builds of ApplicationSet controller for access to the latest features

Development builds of the ApplicationSet controller can be installed by running the following command:
```bash
kubectl apply -n argocd --server-side --force-conflicts -f https://raw.githubusercontent.com/argoproj/applicationset/master/manifests/install.yaml
```

With this option you will need to ensure that Argo CD is already installed into the `argocd` namespace.

How it works:

- After each successful commit to *argoproj/applicationset* `master` branch, a GitHub action will run that performs a container build/push to [`argoproj/argocd-applicationset:latest`](https://quay.io/repository/argoproj/argocd-applicationset?tab=tags )
- [Documentation for the `master`-branch-based developer builds](https://argocd-applicationset.readthedocs.io/en/master/)  is available from Read the Docs.

> [!WARNING]
> Development builds contain newer features and bug fixes, but are more likely to be unstable, as compared to release builds.

See the `master` branch [Read the Docs](https://argocd-applicationset.readthedocs.io/en/master/) page for documentation on post-release features. -->


<!-- ## Upgrading to a Newer Release

To upgrade from an older release (eg 0.1.0, 0.2.0) to a newer release (eg 0.3.0), you only need to `kubectl apply` the `install.yaml` for the new release, as described under *Installation* above.

There are no manual upgrade steps required between any release of ApplicationSet controller, (including 0.1.0, 0.2.0, and 0.3.0) as of this writing, however, see the behaviour changes in ApplicationSet controller v0.3.0, below.

### Behaviour changes in ApplicationSet controller v0.3.0

There are no breaking changes, however, a couple of behaviours have changed from v0.2.0 to v0.3.0. See the [v0.3.0 upgrade page](upgrading/v0.2.0-to-v0.3.0.md) for details. -->
## Enabling high availability mode

Only the elected leader reconciles ApplicationSets; the other replicas take over if it becomes unavailable.

> [!NOTE]
> If you installed the standalone ApplicationSet controller into an Argo CD version earlier than v2.3 (option B above), the steps below do not apply. Its manifests do not read `argocd-cmd-params-cm`, and its Role does not grant the ConfigMap and Lease permissions that leader election needs. First grant those permissions:
>
> ```yaml
> apiVersion: rbac.authorization.k8s.io/v1
> kind: Role
> metadata:
>   name: argocd-applicationset-controller-leader-election
>   namespace: argocd
> rules:
> - apiGroups: [""]
>   resources: ["configmaps"]
>   verbs: ["get", "create", "update"]
> - apiGroups: ["coordination.k8s.io"]
>   resources: ["leases"]
>   verbs: ["get", "create", "update"]
> ---
> apiVersion: rbac.authorization.k8s.io/v1
> kind: RoleBinding
> metadata:
>   name: argocd-applicationset-controller-leader-election
>   namespace: argocd
> roleRef:
>   apiGroup: rbac.authorization.k8s.io
>   kind: Role
>   name: argocd-applicationset-controller-leader-election
> subjects:
> - kind: ServiceAccount
>   name: argocd-applicationset-controller
>   namespace: argocd
> ```
>
> Then add `--enable-leader-election=true` to the `argocd-applicationset-controller` container command and increase the replicas.

1. Set `applicationsetcontroller.enable.leader.election` to `"true"` in `argocd-cmd-params-cm`:

    ```bash
    kubectl patch configmap argocd-cmd-params-cm -n argocd --type merge \
      -p '{"data":{"applicationsetcontroller.enable.leader.election":"true"}}'
    ```

2. Restart the controller and wait for the rollout to finish before scaling up:

    ```bash
    kubectl rollout restart deployment argocd-applicationset-controller -n argocd
    kubectl rollout status deployment argocd-applicationset-controller -n argocd
    ```

3. Increase the number of replicas of the `argocd-applicationset-controller` Deployment:

    ```bash
    kubectl scale deployment argocd-applicationset-controller -n argocd --replicas=2
    ```

    If you manage your Argo CD installation with Kustomize, you can keep both settings in your manifests instead, so that they are version-controlled alongside the rest of your installation. Apply the ConfigMap patch first and restart the controller as in step 2 before you add the replica patch, because changing `argocd-cmd-params-cm` does not restart the existing pod:

    ```yaml
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: argocd-cmd-params-cm
    data:
      applicationsetcontroller.enable.leader.election: "true"
    ---
    apiVersion: apps/v1
    kind: Deployment
    metadata:
      name: argocd-applicationset-controller
    spec:
      replicas: 2
    ```

> [!NOTE]
> The ConfigMap setting is passed to the controller as the `ARGOCD_APPLICATIONSET_CONTROLLER_ENABLE_LEADER_ELECTION` environment variable, which is equivalent to the `--enable-leader-election=true` command-line flag.

### Optional: Additional Post-Upgrade Safeguards

See the [Controlling Resource Modification](Controlling-Resource-Modification.md) page for information on additional parameters you may wish to add to the ApplicationSet Resource in `install.yaml`, to provide extra security against any initial, unexpected post-upgrade behaviour. 

For instance, to temporarily prevent the upgraded ApplicationSet controller from making any changes, you could:

- Enable dry-run
- Use a create-only policy
- Enable `preserveResourcesOnDeletion` on your ApplicationSets
- Temporarily disable automated sync in your ApplicationSets' template

These parameters would allow you to observe/control the behaviour of the new version of the ApplicationSet controller in your environment, to ensure you are happy with the result (see the ApplicationSet log file for details). Just don't forget to remove any temporary changes when you are done testing!

However, as mentioned above, these steps are not strictly necessary: upgrading the ApplicationSet controller should be a minimally invasive process, and these are only suggested as an optional precaution for extra safety.

## Next Steps

Once your ApplicationSet controller is up and running, proceed to [Use Cases](Use-Cases.md) to learn more about the supported scenarios, or proceed directly to [Generators](Generators.md) to see example `ApplicationSet` resources. 
