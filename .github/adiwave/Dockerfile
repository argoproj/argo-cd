# Official image with only the Argo CD binary replaced. Keep the digest in step with the base branch version.
# v3.4.5, linux/amd64
FROM quay.io/argoproj/argocd@sha256:224e454cfd8c1818fec3ed17b72b2034c9a3915fa819e1dcccafc753776d446a
COPY --chown=root:root --chmod=755 argocd /usr/local/bin/argocd
