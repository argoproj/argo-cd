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
| [gitops-engine/go.mod](master/argocd-test.html) | 0 | 8 | 1 | 0 |
| [go.mod](master/argocd-test.html) | 0 | 9 | 9 | 0 |
| [ui/package.json](master/argocd-test.html) | 0 | 11 | 9 | 0 |
| [ui/pnpm-lock.yaml](master/argocd-test.html) | 0 | 0 | 0 | 0 |
| [dex:v2.46.1](master/ghcr.io_dexidp_dex_v2.46.1.html) | 0 | 1 | 0 | 15 |
| [haproxy:3.0.8-alpine](master/public.ecr.aws_docker_library_haproxy_3.0.8-alpine.html) | 1 | 8 | 4 | 45 |
| [redis:8.12.2-alpine](master/public.ecr.aws_docker_library_redis_8.12.2-alpine.html) | 0 | 0 | 0 | 1 |
| [argocd:latest](master/quay.io_argoproj_argocd_latest.html) | 0 | 0 | 28 | 3 |
| [install.yaml](master/argocd-iac-install.html) | - | - | - | - |
| [namespace-install.yaml](master/argocd-iac-namespace-install.html) | - | - | - | - |

### v3.6.6

|    | Critical | High | Medium | Low |
|---:|:--------:|:----:|:------:|:---:|
| [gitops-engine/go.mod](v3.6.6/argocd-test.html) | 0 | 12 | 4 | 0 |
| [go.mod](v3.6.6/argocd-test.html) | 0 | 9 | 13 | 0 |
| [ui/package.json](v3.6.6/argocd-test.html) | 0 | 13 | 9 | 0 |
| [ui/pnpm-lock.yaml](v3.6.6/argocd-test.html) | 0 | 0 | 0 | 0 |
| [dex:v2.46.0](v3.6.6/ghcr.io_dexidp_dex_v2.46.0.html) | 0 | 1 | 0 | 15 |
| [haproxy:3.0.8-alpine](v3.6.6/public.ecr.aws_docker_library_haproxy_3.0.8-alpine.html) | 1 | 8 | 4 | 45 |
| [redis:8.10.1-alpine](v3.6.6/public.ecr.aws_docker_library_redis_8.10.1-alpine.html) | 0 | 1 | 0 | 15 |
| [argocd:v3.6.6](v3.6.6/quay.io_argoproj_argocd_v3.6.6.html) | 0 | 0 | 28 | 3 |
| [install.yaml](v3.6.6/argocd-iac-install.html) | - | - | - | - |
| [namespace-install.yaml](v3.6.6/argocd-iac-namespace-install.html) | - | - | - | - |

### v3.5.12

|    | Critical | High | Medium | Low |
|---:|:--------:|:----:|:------:|:---:|
| [gitops-engine/go.mod](v3.5.12/argocd-test.html) | 1 | 4 | 1 | 0 |
| [go.mod](v3.5.12/argocd-test.html) | 0 | 5 | 13 | 0 |
| [ui/pnpm-lock.yaml](v3.5.12/argocd-test.html) | 2 | 19 | 16 | 2 |
| [dex:v2.45.1](v3.5.12/ghcr.io_dexidp_dex_v2.45.1.html) | 1 | 5 | 1 | 44 |
| [haproxy:3.0.8-alpine](v3.5.12/public.ecr.aws_docker_library_haproxy_3.0.8-alpine.html) | 1 | 8 | 4 | 45 |
| [redis:8.2.3-alpine](v3.5.12/public.ecr.aws_docker_library_redis_8.2.3-alpine.html) | 1 | 8 | 2 | 48 |
| [argocd:v3.5.12](v3.5.12/quay.io_argoproj_argocd_v3.5.12.html) | 0 | 0 | 28 | 3 |
| [install.yaml](v3.5.12/argocd-iac-install.html) | - | - | - | - |
| [namespace-install.yaml](v3.5.12/argocd-iac-namespace-install.html) | - | - | - | - |

### v3.4.18

|    | Critical | High | Medium | Low |
|---:|:--------:|:----:|:------:|:---:|
| [gitops-engine/go.mod](v3.4.18/argocd-test.html) | 1 | 7 | 8 | 0 |
| [go.mod](v3.4.18/argocd-test.html) | 0 | 9 | 15 | 0 |
| [ui-test/yarn.lock](v3.4.18/argocd-test.html) | 4 | 24 | 35 | 0 |
| [ui/pnpm-lock.yaml](v3.4.18/argocd-test.html) | 0 | 0 | 0 | 0 |
| [ui/yarn.lock](v3.4.18/argocd-test.html) | 2 | 17 | 19 | 3 |
| [dex:v2.45.0](v3.4.18/ghcr.io_dexidp_dex_v2.45.0.html) | 1 | 5 | 1 | 44 |
| [haproxy:3.0.8-alpine](v3.4.18/public.ecr.aws_docker_library_haproxy_3.0.8-alpine.html) | 1 | 8 | 4 | 45 |
| [redis:8.2.3-alpine](v3.4.18/public.ecr.aws_docker_library_redis_8.2.3-alpine.html) | 1 | 8 | 2 | 48 |
| [argocd:v3.4.18](v3.4.18/quay.io_argoproj_argocd_v3.4.18.html) | 0 | 0 | 28 | 3 |
| [install.yaml](v3.4.18/argocd-iac-install.html) | - | - | - | - |
| [namespace-install.yaml](v3.4.18/argocd-iac-namespace-install.html) | - | - | - | - |
