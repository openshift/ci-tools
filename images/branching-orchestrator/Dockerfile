FROM registry.access.redhat.com/ubi9/ubi-minimal:latest

# The branching-orchestrator coordinates the OCP release branching process
# (pre-branching, branching-day cut, post-branching bootstrap). It invokes the
# binaries below as subprocesses, so they must all live in this image.
ADD branching-orchestrator /usr/bin/branching-orchestrator
ADD config-brancher /usr/bin/config-brancher
ADD determinize-ci-operator /usr/bin/determinize-ci-operator
ADD ci-operator-prowgen /usr/bin/ci-operator-prowgen
ADD ci-operator-config-mirror /usr/bin/ci-operator-config-mirror
ADD sanitize-prow-jobs /usr/bin/sanitize-prow-jobs
ADD promoted-image-governor /usr/bin/promoted-image-governor
ADD rpm-deps-mirroring-services /usr/bin/rpm-deps-mirroring-services
ADD generated-release-gating-jobs /usr/bin/generated-release-gating-jobs
ADD release-controller-config-manager /usr/bin/release-controller-config-manager
ADD prcreator /usr/bin/prcreator

# git is required by the workspace handling and prcreator; python3 + PyYAML
# are required by the release repo generators (release-controllers,
# private-multi-jobs) that the orchestrator invokes directly.
RUN microdnf install -y git python3 python3-pyyaml && \
    microdnf clean all && \
    rm -rf /var/cache/dnf

ENTRYPOINT ["/usr/bin/branching-orchestrator"]
