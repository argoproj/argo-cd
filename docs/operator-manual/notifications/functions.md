### **time**
Time related functions.

#### Configuring the local timezone

The `time` functions can be used in both notification templates and triggers.

When converting a time value to local time using `.Local()`, Argo CD Notifications uses the local timezone configured for the `argocd-notifications-controller` container.

You can configure this timezone by setting the `TZ` environment variable on the `argocd-notifications-controller` container:


```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: argocd-notifications-controller
spec:
  template:
    spec:
      containers:
      - name: argocd-notifications-controller
        env:
        - name: TZ
          value: Asia/Tokyo
```

For example, a notification template can format an application timestamp in the configured local timezone:

```
{{ (call .time.Parse .app.status.operationState.startedAt).Local.Format "2006-01-02T15:04:05Z07:00" }}
```

<hr>
**`time.Now() Time`**

Executes function built-in Golang [time.Now](https://golang.org/pkg/time/#Now) function. Returns an instance of
Golang [Time](https://golang.org/pkg/time/#Time).

<hr>
**`time.Parse(val string) Time`**

Parses specified string using RFC3339 layout. Returns an instance of Golang [Time](https://golang.org/pkg/time/#Time).

<hr>
Time related constants.

**Durations**

```
	time.Nanosecond   = 1
	time.Microsecond  = 1000 * Nanosecond
	time.Millisecond  = 1000 * Microsecond
	time.Second       = 1000 * Millisecond
	time.Minute       = 60 * Second
	time.Hour         = 60 * Minute
```

**Timestamps**

Used when formatting time instances as strings (e.g. `time.Now().Format(time.RFC3339)`).

```
	time.Layout      = "01/02 03:04:05PM '06 -0700" // The reference time, in numerical order.
	time.ANSIC       = "Mon Jan _2 15:04:05 2006"
	time.UnixDate    = "Mon Jan _2 15:04:05 MST 2006"
	time.RubyDate    = "Mon Jan 02 15:04:05 -0700 2006"
	time.RFC822      = "02 Jan 06 15:04 MST"
	time.RFC822Z     = "02 Jan 06 15:04 -0700" // RFC822 with numeric zone
	time.RFC850      = "Monday, 02-Jan-06 15:04:05 MST"
	time.RFC1123     = "Mon, 02 Jan 2006 15:04:05 MST"
	time.RFC1123Z    = "Mon, 02 Jan 2006 15:04:05 -0700" // RFC1123 with numeric zone
	time.RFC3339     = "2006-01-02T15:04:05Z07:00"
	time.RFC3339Nano = "2006-01-02T15:04:05.999999999Z07:00"
	time.Kitchen     = "3:04PM"
	// Handy time stamps.
	time.Stamp      = "Jan _2 15:04:05"
	time.StampMilli = "Jan _2 15:04:05.000"
	time.StampMicro = "Jan _2 15:04:05.000000"
	time.StampNano  = "Jan _2 15:04:05.000000000"
```

### **strings**
String related functions.

<hr>
**`strings.ReplaceAll() string`**

Executes function built-in Golang [strings.ReplaceAll](https://pkg.go.dev/strings#ReplaceAll) function.

<hr>
**`strings.ToUpper() string`**

Executes function built-in Golang [strings.ToUpper](https://pkg.go.dev/strings#ToUpper) function.

<hr>
**`strings.ToLower() string`**

Executes function built-in Golang [strings.ToLower](https://pkg.go.dev/strings#ToLower) function.

### **sync**

<hr>
**`sync.GetInfoItem(app map, name string) string`**
Returns the `info` item value by given name stored in the Argo CD App sync operation.

### **repo**
Functions that provide additional information about Application source repository.
<hr>
**`repo.RepoURLToHTTPS(url string) string`**

Transforms given GIT URL into HTTPs format.

<hr>
**`repo.FullNameByRepoURL(url string) string`**

Returns repository URL full name `(<owner>/<repoName>)`. Currently supports only Github, GitLab and Bitbucket.

<hr>
**`repo.QueryEscape(s string) string`**

QueryEscape escapes the string, so it can be safely placed inside a URL

Example:
```
/projects/{{ call .repo.QueryEscape (call .repo.FullNameByRepoURL .app.status.RepoURL) }}/merge_requests
```

<hr>
**`repo.GetCommitMetadata(sha string) CommitMetadata`**

Returns commit metadata. The commit must belong to the application source repository. For an application that uses
the source hydrator, this is the sync source repository (`spec.sourceHydrator.syncSource.repoURL`, or
`spec.sourceHydrator.drySource.repoURL` if it is not set). For a multi-source application, it is the repository of the
first source. `CommitMetadata` fields:

* `Message string` commit message
* `Author string` - commit author
* `Date time.Time` - commit creation date
* `Tags []string` - Associated tags

<hr>
**`repo.GetOCIMetadata(revision string[, sourceIndex int]) OCIMetadata`**

Returns OCI metadata for a specific resolved digest (for example `sha256:...`) in an OCI repository. The revision must be provided by the caller, typically from `.app.status.sync.revision` or `.app.status.sync.revisions`. Do not pass a mutable tag such as `latest`: the repo-server caches metadata by the supplied revision string, so a tag can return stale metadata after it is repointed. `sourceIndex` is zero-based and defaults to `0` when omitted.

`OCIMetadata` fields:

* `CreatedAt string` – image creation timestamp (`org.opencontainers.image.created`)
* `Authors string` – image authors (`org.opencontainers.image.authors`)
* `DocsURL string` – documentation URL (`org.opencontainers.image.documentation`)
* `SourceURL string` – source URL (`org.opencontainers.image.source`)
* `Version string` – version string (`org.opencontainers.image.version`)
* `Description string` – human-readable description (`org.opencontainers.image.description`)

Single-source usage:

```
{{ $meta := call .repo.GetOCIMetadata .app.status.sync.revision }}
Image version: {{ $meta.Version }}
```

Multi-source usage (select the second source, index 1):

```
{{ $sourceIndex := 1 }}
{{ $revision := index .app.status.sync.revisions $sourceIndex }}
{{ $meta := call .repo.GetOCIMetadata $revision $sourceIndex }}
```

The revision from `.app.status.sync.revisions` or `.app.status.sync.revision` represents the revision which the Application was most recently compared against.

It is also possible to use `.app.status.operationState.syncResult.revisions` or `.app.status.operationState.syncResult.revision` to fetch the actual revision that was most recently synced.

Additionally, it is also possible to use `.app.status.history` to fetch a historical revision. For example, use `last` to fetch the most recent historical entry, and then reference either `revision` or `revisions` from that entry for single-source or multi-source Applications, respectively.  For example, for a multi-source Application:

```
{{- $deployment := last .app.status.history -}}
{{- $sourceIndex := 0 -}}
{{- $revision := index $deployment.revisions $sourceIndex -}}
{{- $source := index $deployment.sources $sourceIndex -}}
```

<hr>
**`repo.GetAppDetails() AppDetail`**

Returns application details. `AppDetail` fields:

* `Type string` - AppDetail type
* `Helm HelmAppSpec` - Helm details
  * Fields :
    * `Name string`
    * `ValueFiles []string`
    * `Parameters []*v1alpha1.HelmParameter`
    * `Values string`
    * `FileParameters []*v1alpha1.HelmFileParameter`
  * Methods :
    * `GetParameterValueByName(Name string)` Retrieve value by name in Parameters field
    * `GetFileParameterPathByName(Name string)` Retrieve path by name in FileParameters field
*
* `Kustomize *apiclient.KustomizeAppSpec` - Kustomize details
* `Directory *apiclient.DirectoryAppSpec` - Directory details
