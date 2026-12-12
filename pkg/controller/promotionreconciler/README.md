# Promotion reconciler

CI Operator postsubmits publish promoted images to `quay.io/openshift/ci`. The
promotion reconciler checks that publication at startup, on CI Operator
configuration changes, and every 24 hours. It submits a promotion postsubmit
when a configured image is missing or its build commit is stale. It reads
manifests and image configuration using the existing app.ci
`ci/registry-pull-credentials` secret, without pulling image layers.

For the `ocp`, `ocp-priv`, and `origin` namespaces it also checks that the
ImageStream spec points at the current Quay digest. A source-reference tag
can have no corresponding ImageStreamTag API object. Quay-only promotions have
no app.ci tag requirement.

Commit freshness checks use the image's build provenance when it matches the
configured repository and branch. Builds using `build_if_affected` can retain
older images. The age cutoff applies to existing images, and the reconciliation
skips disabled targets, registry overrides, and configured ImageStream
exclusions. Registry or API errors can be retried without triggering a build.
The ProwJob creator uses the matching config variant and avoids creating a job
when the same postsubmit is already running for that commit.
