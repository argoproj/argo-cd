# Disaster Recovery

You can use `argocd admin` to import and export all Argo CD data.

Make sure you have `~/.kube/config` pointing to your Argo CD cluster.

Figure out what version of Argo CD you're running:

```bash
argocd version | grep server
# ...
export VERSION=v1.0.1
```

Export to a backup:

```bash
docker run -v ~/.kube:/home/argocd/.kube --rm quay.io/argoproj/argocd:$VERSION argocd admin export > backup.yaml
```

Import from a backup:

```bash
docker run -i -v ~/.kube:/home/argocd/.kube --rm quay.io/argoproj/argocd:$VERSION argocd admin import - < backup.yaml
```

> [!NOTE]
> If you are running Argo CD on a namespace different than default remember to pass the namespace parameter (-n <namespace>). 'argocd admin export' will not fail if you run it in the wrong namespace.

## Exporting a clean, re-creatable manifest set

By default, `argocd admin export` includes the `status` field of exported resources (e.g. `Application` sync history and health). This is useful for warm-standby/disaster-recovery setups where you want the restored resources to retain their last known status.

If instead you want a clean backup that can be applied directly with `kubectl apply` or re-created from scratch (for example, to seed a new cluster or store manifests in git), pass `--strip-status` to omit the `status` field from the export:

```bash
argocd admin export --strip-status > backup.yaml
kubectl apply -f backup.yaml
```

> [!NOTE]
`--strip-status` only affects the export. On update, `argocd admin import` only overwrites the live resource's status when the backup manifest actually contains a status field, so importing a `--strip-status`
backup will not clear the status of existing live resources. On create, the new resource simply gets whatever status (if any) was present in the backup.

## Scheduled backups to Amazon S3

To back up Argo CD on a schedule from inside the cluster, run `argocd admin export` in a CronJob and upload the result to Amazon S3. In the example below, an init container writes the export to a shared `emptyDir` volume once a day, and a second container copies it to S3 with the AWS CLI.

Create the resources in the namespace where Argo CD runs (`argocd` here). `argocd admin export` uses the pod's service account and exports the namespace the pod runs in, so the Role only grants read access to what the export reads. On Amazon EKS, the `eks.amazonaws.com/role-arn` annotation gives the pod an IAM role through [IAM roles for service accounts](https://docs.aws.amazon.com/eks/latest/userguide/iam-roles-for-service-accounts.html), and that role needs `s3:PutObject` on the backup location. Any other way of providing credentials that the AWS CLI supports also works.

> [!WARNING]
> The export contains Argo CD's secrets, including repository and cluster credentials and the `argocd-secret` Secret. Keep the bucket private and limit who can read it.

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: argocd-backup
  namespace: argocd
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::111122223333:role/argocd-backup
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: argocd-backup
  namespace: argocd
rules:
  - apiGroups:
      - ""
    resources:
      - configmaps
    verbs:
      - get
  - apiGroups:
      - ""
    resources:
      - secrets
    verbs:
      - list
  - apiGroups:
      - argoproj.io
    resources:
      - applications
      - appprojects
      - applicationsets
    verbs:
      - list
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: argocd-backup
  namespace: argocd
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: argocd-backup
subjects:
  - kind: ServiceAccount
    name: argocd-backup
    namespace: argocd
---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: argocd-backup
  namespace: argocd
spec:
  schedule: '0 2 * * *'
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      template:
        spec:
          serviceAccountName: argocd-backup
          restartPolicy: OnFailure
          initContainers:
            - name: export
              image: quay.io/argoproj/argocd:<version>
              args:
                - argocd
                - admin
                - export
                - --out
                - /backup/argocd-backup.yaml
              volumeMounts:
                - name: backup
                  mountPath: /backup
          containers:
            - name: upload
              image: amazon/aws-cli:2.44.9
              command:
                - /bin/sh
                - -c
                - aws s3 cp /backup/argocd-backup.yaml "s3://my-argocd-backups/argocd/argocd-backup-$(date -u +%Y%m%dT%H%M%SZ).yaml"
              volumeMounts:
                - name: backup
                  mountPath: /backup
          volumes:
            - name: backup
              emptyDir: {}
```

Replace `<version>` with the version of your Argo CD server, `my-argocd-backups` with your bucket name, and the role ARN with your IAM role. To stop old backups from piling up, add an S3 Lifecycle rule that expires them.

> [!NOTE]
> If you use [Applications in any namespace](app-any-namespace.md) or [ApplicationSets in any namespace](applicationset/Appset-Any-Namespace.md), `argocd admin export` lists those resources across all namespaces. Also grant `list` on `applications` and `applicationsets` through a ClusterRole and ClusterRoleBinding. Without that, the export fails when listing Applications, and leaves out ApplicationSets with only a warning in the log.

To restore, download a backup and import it:

```bash
aws s3 cp s3://my-argocd-backups/argocd/argocd-backup-20270101T020000Z.yaml backup.yaml
docker run -i -v ~/.kube:/home/argocd/.kube --rm quay.io/argoproj/argocd:$VERSION argocd admin import - < backup.yaml
```
