# CI-Tools

This repositotory contains tooling used in Openshift CI. Please refer to the
[documentation](https://docs.ci.openshift.org/) for details.

## ci-operator source image caching

When ci-operator derives the cache namespace from the build inputs, it includes
the architectures resolved for each source image (such as `pipeline:src`).
Different targets with otherwise identical inputs can share a cache when their
source architecture sets match. Implicit and explicit `amd64` share a cache,
while `amd64` only, `arm64` only, and `amd64` plus `arm64` use separate caches
so their source manifests do not overwrite each other.
