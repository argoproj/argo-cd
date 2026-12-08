# Snyk Scans

Every Sunday, Snyk scans are generated for Argo CD's `master` branch and the most recent patches of the three most
recent minor releases.

!!! note
    For the most recent scans, view the [`latest` version of the docs](https://argo-cd.readthedocs.io/en/latest/snyk/).
    You can return to your preferred version of the docs site using the dropdown selector at the top of the page.

## Scans

### master

|    | Critical | High | Medium | Low |
|---:|:--------:|:----:|:------:|:---:|
| [gitops-engine/go.mod](master/argocd-test.html) | 0 | 1 | 1 | 0 |
| [go.mod](master/argocd-test.html) | 0 | 2 | 9 | 0 |
| [ui/package.json](master/argocd-test.html) | 0 | 8 | 10 | 0 |
| [ui/pnpm-lock.yaml](master/argocd-test.html) | 0 | 0 | 0 | 0 |
| [dex:v2.46.1](master/ghcr.io_dexidp_dex_v2.46.1.html) | 0 | 1 | 0 | 15 |
| [haproxy:3.0.8-alpine](master/public.ecr.aws_docker_library_haproxy_3.0.8-alpine.html) | 1 | 8 | 4 | 45 |
| [redis:8.12.0-alpine](master/public.ecr.aws_docker_library_redis_8.12.0-alpine.html) | 0 | 0 | 0 | 13 |
| [argocd:latest](master/quay.io_argoproj_argocd_latest.html) | 0 | 0 | 28 | 3 |
| [install.yaml](master/argocd-iac-install.html) | - | - | - | - |
| [namespace-install.yaml](master/argocd-iac-namespace-install.html) | - | - | - | - |

### v3.6.4

|    | Critical | High | Medium | Low |
|---:|:--------:|:----:|:------:|:---:|
| [gitops-engine/go.mod](v3.6.4/argocd-test.html) | 0 | 1 | 4 | 0 |
| [go.mod](v3.6.4/argocd-test.html) | 0 | 2 | 13 | 0 |
| [ui/package.json](v3.6.4/argocd-test.html) | 0 | 10 | 9 | 0 |
| [ui/pnpm-lock.yaml](v3.6.4/argocd-test.html) | 0 | 0 | 0 | 0 |
| [dex:v2.46.0](v3.6.4/ghcr.io_dexidp_dex_v2.46.0.html) | 0 | 1 | 0 | 15 |
| [haproxy:3.0.8-alpine](v3.6.4/public.ecr.aws_docker_library_haproxy_3.0.8-alpine.html) | 1 | 8 | 4 | 45 |
| [redis:8.10.1-alpine](v3.6.4/public.ecr.aws_docker_library_redis_8.10.1-alpine.html) | 0 | 1 | 0 | 15 |
| [argocd:v3.6.4](v3.6.4/quay.io_argoproj_argocd_v3.6.4.html) | 0 | 0 | 28 | 3 |
| [install.yaml](v3.6.4/argocd-iac-install.html) | - | - | - | - |
| [namespace-install.yaml](v3.6.4/argocd-iac-namespace-install.html) | - | - | - | - |

### v3.5.10

|    | Critical | High | Medium | Low |
|---:|:--------:|:----:|:------:|:---:|
| [gitops-engine/go.mod](v3.5.10/argocd-test.html) | 1 | 0 | 1 | 0 |
| [go.mod](v3.5.10/argocd-test.html) | 0 | 1 | 13 | 0 |
| [ui/pnpm-lock.yaml](v3.5.10/argocd-test.html) | 3 | 16 | 16 | 1 |
| [dex:v2.45.1](v3.5.10/ghcr.io_dexidp_dex_v2.45.1.html) | 1 | 5 | 1 | 44 |
| [haproxy:3.0.8-alpine](v3.5.10/public.ecr.aws_docker_library_haproxy_3.0.8-alpine.html) | 1 | 8 | 4 | 45 |
| [redis:8.2.3-alpine](v3.5.10/public.ecr.aws_docker_library_redis_8.2.3-alpine.html) | 1 | 8 | 2 | 48 |
| [argocd:v3.5.10](v3.5.10/quay.io_argoproj_argocd_v3.5.10.html) | 0 | 0 | 28 | 3 |
| [install.yaml](v3.5.10/argocd-iac-install.html) | - | - | - | - |
| [namespace-install.yaml](v3.5.10/argocd-iac-namespace-install.html) | - | - | - | - |

### v3.4.16

|    | Critical | High | Medium | Low |
|---:|:--------:|:----:|:------:|:---:|
| [gitops-engine/go.mod](v3.4.16/argocd-test.html) | 1 | 3 | 8 | 0 |
| [go.mod](v3.4.16/argocd-test.html) | 0 | 5 | 15 | 0 |
| [ui-test/yarn.lock](v3.4.16/argocd-test.html) | 4 | 24 | 35 | 0 |
| [ui/pnpm-lock.yaml](v3.4.16/argocd-test.html) | 0 | 0 | 0 | 0 |
| [ui/yarn.lock](v3.4.16/argocd-test.html) | 2 | 14 | 19 | 2 |
| [dex:v2.45.0](v3.4.16/ghcr.io_dexidp_dex_v2.45.0.html) | 1 | 5 | 1 | 44 |
| [haproxy:3.0.8-alpine](v3.4.16/public.ecr.aws_docker_library_haproxy_3.0.8-alpine.html) | 1 | 8 | 4 | 45 |
| [redis:8.2.3-alpine](v3.4.16/public.ecr.aws_docker_library_redis_8.2.3-alpine.html) | 1 | 8 | 2 | 48 |
| [argocd:v3.4.16](v3.4.16/quay.io_argoproj_argocd_v3.4.16.html) | 0 | 0 | 28 | 3 |
| [install.yaml](v3.4.16/argocd-iac-install.html) | - | - | - | - |
| [namespace-install.yaml](v3.4.16/argocd-iac-namespace-install.html) | - | - | - | - |
