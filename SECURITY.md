# Security Policy for Argo CD

Version: **v1.8 (2026-12-09)**

## Preface

As a deployment tool, Argo CD needs to have production access which makes
security a very important topic. The Argoproj team takes security very
seriously and is continuously working on improving it.

## A word about security scanners

Many organisations these days employ security scanners to validate their
container images before letting them on their clusters, and that is a good
thing. However, the quality and results of these scanners vary greatly,
many of them produce false positives and require people to look at the
issues reported and validate them for correctness. A great example of that
is, that some scanners report kernel vulnerabilities for container images
just because they are derived from some distribution.

We kindly ask you to not raise issues or contact us regarding any issues
that are found by your security scanner. Many of those produce a lot of false
positives, and many of these issues don't affect Argo CD. We do have scanners
in place for our code, dependencies and container images that we publish. We
are well aware of the issues that may affect Argo CD and are constantly
working on the remediation of those that affect Argo CD and our users.

If you believe that we might have missed an issue that we should take a look
at (that can happen), then please discuss it with us. If there is a CVE
assigned to the issue, please do open an issue on our GitHub tracker instead
of writing to the security contact e-mail, since things reported by scanners
are public already and the discussion that might emerge is of benefit to the
general community. However, please validate your scanner results and its
impact on Argo CD before opening an issue at least roughly.

## Supported Versions

We currently support the last 3 minor versions of Argo CD with security and bug fixes.

We regularly perform patch releases (e.g. `1.8.5` and `1.7.12`) for the
supported versions, which will contain fixes for security vulnerabilities and
important bugs. Prior releases might receive critical security fixes on best
effort basis, however, it cannot be guaranteed that security fixes get
back-ported to these unsupported versions.

In rare cases, where a security fix needs complex re-design of a feature or is
otherwise very intrusive, and there's a workaround available, we may decide to
provide a forward-fix only, e.g. to be released the next minor release, instead
of releasing it within a patch branch for the currently supported releases.

## Dependency Upgrade Policy

Argo CD relies on certain binaries and libraries that might appear in security scanners.

Upgrading certain dependencies, such as Helm, Kustomize, and git, may have negative impacts
on users, as they may include breaking changes or changes in behavior. For this reason,
we will only upgrade to new patch versions within the same minor version series within
a supported Argo CD version. For example, if we are currently on Helm 3.12.0 and Argo CD
3.4.0, we will only upgrade to Helm 3.12.x within Argo CD 3.4.x, and not to Helm 3.13.0 
or later.

If there is a critical, _exploitable_ vulnerability in a dependency that will not be fixed
in a patch release, we will evaluate the impact of the vulnerability and the risk of not
upgrading the dependency. We ask that, if you believe a version bump is justified, please
open an issue _describing how the vulnerability is exploitable in the context of Argo CD_,
and we will evaluate it and decide whether or not to upgrade the dependency.

## Reporting a Vulnerability

> [!IMPORTANT]
> Before reporting a vulnerability, please read and understand the Argo project's
> [policy on GenAI/LLM generated content](https://github.com/argoproj/argoproj/blob/main/community/genai.md).
> While we encourage everyone to use any means, including LLMs, to find security
> vulnerabilities in Argo CD, we would like to kindly ask you to not report findings
> from LLMs without having properly validated their impact on your own. We also
> appreciate short, concise reports instead of pages long LLM write-ups. 
> Maintainers' time is limited. Please also be prepared to engage with us in
> discussions about your findings without having to resort to an LLM.

If you find a security related bug in Argo CD, we kindly ask you for responsible
disclosure and for giving us appropriate time to react, analyze and develop a
fix to mitigate the found security vulnerability.

We will do our best to react quickly on your inquiry, and to coordinate a fix
and disclosure with you. Sometimes, it might take a little longer for us to
react (e.g. out of office conditions), so please bear with us in these cases.

We will publish security advisories using the
[GitHub Security Advisories](https://github.com/argoproj/argo-cd/security/advisories)
feature to keep our community well-informed, and will credit you for your
findings (unless you prefer to stay anonymous, of course).

To report a vulnerability to the Argo CD team, create a draft GitHub security advisory at: https://github.com/argoproj/argo-cd/security/advisories/new

### Low and medium severity vulnerabilities

Due to the high volume of reports, many of them LLM-assisted, vulnerabilities
that we triage as low or medium severity will be fixed in the open: we will
publish the GitHub security advisory right away, before a fix is available.
High and critical severity vulnerabilities remain under embargo until a fix
is released.

## Coordinated Security Releases

Argo CD coordinates security patch releases with vendors that distribute
Argo CD, so that vendors can ship fixes to their users at the same time
as the upstream release. The vendors that take part in this process are
selected by the Argo CD core maintainers.

### Release schedule

Argo CD security patch releases are published on **Tuesdays**.

For each GitHub Security Advisory (GHSA), a fix PR is created for **every
supported version** of Argo CD (see [Supported Versions](#supported-versions)).

The process a GHSA follows depends on its CVSS score:

* **CVSS score of 8.0 or higher:** [extended process](#extended-process-cvss-80-or-higher),
  with a one-week release branch freeze.
* **CVSS score lower than 8.0:** [short process](#short-process-cvss-lower-than-80),
  with no release branch freeze.

If a security patch release includes at least one GHSA with a CVSS score of
8.0 or higher, the whole release follows the extended process.

### Extended process (CVSS 8.0 or higher)

1. **Review deadline:** GHSA PRs must be reviewed and approved **one week
   before** the release Tuesday to be included in that security patch
   release. PRs approved after this deadline move to the next security
   patch release.
2. **Vendor communication:** At the review deadline, the GHSA PRs included in
   the security patch release are communicated to vendors in the
   `#argo-security` channel in the CNCF Slack.
3. **Release branch freeze:** From the review deadline until the security
   patch release is cut, the release branches of all supported versions are
   frozen. No changes are merged into them during this period.
4. **Vendor preparation:** During the freeze, vendors can cherry-pick the
   approved GHSA PRs and prepare their internal releases.
5. **Release and disclosure:** On the release Tuesday, the security patch
   releases are cut and all related GHSAs are published.

| Day                  | Action                                                                    |
|----------------------|---------------------------------------------------------------------------|
| Tuesday (week 1)     | Review deadline: GHSA PRs approved and communicated in `#argo-security`. Release branches frozen. |
| Tuesday to Monday    | Vendors cherry-pick GHSA PRs and prepare their internal releases.         |
| Tuesday (week 2)     | Security patch releases cut. GHSAs published. Release branches unfrozen.  |

### Short process (CVSS lower than 8.0)

1. **Finalization:** GHSA PRs must be reviewed and approved **the day
   before** the release Tuesday. PRs approved after this point move to the
   next security patch release.
2. **Vendor communication:** The same day, the GHSA PRs included in the
   security patch release are communicated to vendors in the
   `#argo-security` channel in the CNCF Slack.
3. **Vendor preparation:** Vendors can cherry-pick the approved GHSA PRs
   and prepare their internal releases. Release branches are not frozen.
4. **Release and disclosure:** On the release Tuesday, the security patch
   releases are cut and all related GHSAs are published.

| Day                  | Action                                                                          |
|----------------------|---------------------------------------------------------------------------------|
| Monday               | GHSA PRs approved and communicated in `#argo-security`.                         |
| Tuesday              | Security patch releases cut. GHSAs published.                                   |

> [!IMPORTANT]
> Vendors must keep GHSA PRs and the vulnerabilities they fix confidential
> until the GHSAs are published.

## Securing your Argo CD Instance

See the [operator manual security page](docs/operator-manual/security.md) for
additional information about Argo CD's security features and how to make your
Argo CD production ready.
