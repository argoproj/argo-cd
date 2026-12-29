# Git File Generator Globbing

Starting in Argo CD 4.0, the ApplicationSet Git file generator uses doublestar for both generation and previews. A single `*` matches within one path segment. Use `**` as a complete path segment to match zero or more directories.

For example, given `apps/dev.yaml` and `apps/team/prod.yaml`, the legacy Git pathspec `apps/*.yaml` matches both files. With doublestar it matches only `apps/dev.yaml`. To include both, use `apps/**/*.yaml`.

## Check before upgrading

> [!WARNING]
> A narrower include can remove a generated Application. A narrower exclusion can add one. Review both before upgrading, especially if the controller can delete Applications and their resources.

Skip the comparison if both your ApplicationSet controller and API server already use the new matcher. Otherwise, list Git file generators, including those nested in Matrix or Merge generators. The following command requires `kubectl` and `jq`. Run it against each Argo CD control plane.

```bash
kubectl get applicationsets.argoproj.io -A -o json | jq -c '
  .items[] as $appset
  | $appset.spec.generators[]
  | recurse(.matrix.generators[]?, .merge.generators[]?)
  | .git | select(.files | length > 0)
  | {namespace: $appset.metadata.namespace, name: $appset.metadata.name,
     repoURL, revision, files}'
```

For each result, use a clean, trusted checkout of the generator repository at the exact commit being compared. Resolve any templated paths first. Build the checker from the Argo CD source tree with Go and Git installed. Feed it one generator’s `files` array at a time, including exclusions.

```bash
go build -o /tmp/check-git-file-globbing ./hack/check-git-file-globbing
echo '[{"path":"apps/*.yaml"}]' | /tmp/check-git-file-globbing /path/to/checkout
```

For the example above the checker prints `removed "apps/team/prod.yaml"`. It exits with 0 for identical file sets, 1 for differences, or 2 for errors. It compares paths, not rendered Applications. A file can generate multiple Applications, and other generators or selectors can change the result. The legacy matcher uses the Git index and doublestar reads the worktree. Untracked files, sparse checkouts, submodules and symlinks can affect the comparison.

Before upgrading, compare the generated Application names and destinations in an isolated environment at the same revisions. On 3.x, enable `applicationsetcontroller.enable.new.git.file.globbing: "true"` in `argocd-cmd-params-cm` for that environment, restart both the ApplicationSet controller and API server, and use a fresh repo-server cache. Check the result with `argocd appset generate appset.yaml -o json`. Review any unexpected removals before allowing reconciliation.

During rollout, cached results from the legacy matcher can persist at the same revision. An ApplicationSet refresh alone does not bypass the Git file cache. Avoid running both matchers against a shared cache until the cache keys distinguish them.

Remove the controller flag `--enable-new-git-file-globbing`, the server flag `--appset-enable-new-git-file-globbing`, the environment variable `ARGOCD_APPLICATIONSET_CONTROLLER_ENABLE_NEW_GIT_FILE_GLOBBING` and the corresponding ConfigMap key from your 4.0 configuration.

## Usage

The new Git file generator globbing uses the [doublestar package](https://github.com/bmatcuk/doublestar).

Below is a short excerpt from its documentation.

doublestar patterns match files and directories recursively. For example, if
you had the following directory structure:

```bash
grandparent
`-- parent
    |-- child1
    `-- child2
```

You could find the children with patterns such as: `**/child*`,
`grandparent/**/child?`, `**/parent/*`, or even just `**` by itself (which will
return all files and directories recursively).

Bash's globstar is doublestar's inspiration and, as such, works similarly.
Note that the doublestar must appear as a path component by itself. A pattern
such as `/path**` is invalid and will be treated the same as `/path*`, but
`/path*/**` should achieve the desired result. Additionally, `/path/**` will
match all directories and files under the path directory, but `/path/**/` will
only match directories.
