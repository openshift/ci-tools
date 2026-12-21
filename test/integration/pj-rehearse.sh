#!/bin/bash
source "$(dirname "${BASH_SOURCE}")/../../hack/lib/init.sh"

function cleanup() {
    os::test::junit::reconcile_output
    os::cleanup::processes
}
trap "cleanup" EXIT

suite_dir="${OS_ROOT}/test/integration/pj-rehearse/"
workdir="${BASETMPDIR}/pj-rehearse"
mkdir -p "${workdir}"
cp -a "${suite_dir}/"* "${workdir}"

os::test::junit::declare_suite_start "integration/pj-rehearse"
# This test sets up a temporary testing repository
# resembling `openshift/release` and tries to execute
# pj-rehearse as if run over a PR for that repo

function compare_rehearsals() {
    local repo="$1"
    local published_jobs="${2:-}"
    local published_job_file="ci-operator/jobs/super/duper/super-duper-ciop-cfg-change-presubmits.yaml"
    local base_sha candidate_sha rehearsal_args=""

    echo "[INFO] Preparing fake input repository at ${repo}..."
    mkdir -p "${repo}"
    pushd "${repo}" >/dev/null
    git init --quiet
    git config --local user.name test
    git config --local user.email test
    cp -R "${suite_dir}/master"/* .
    if [[ -n "${published_jobs}" ]]; then
        mkdir -p "${published_jobs}"
        mv "${published_job_file}" "${published_jobs}/"
        # A stale published copy of a Git job file must not hide the candidate version.
        cp ci-operator/jobs/super/duper/super-duper-master-presubmits.yaml "${published_jobs}/"
        rehearsal_args="--additional-job-config-path ${published_jobs}"
    fi
    git add ci-operator core-services
    git commit -m "Master version of openshift/release" --quiet
    base_sha="$(git rev-parse HEAD)"
    rm -rf ./ci-operator/step-registry
    cp -R "${suite_dir}/candidate"/* .
    if [[ -n "${published_jobs}" ]]; then
        rm "${published_job_file}"
    fi
    git add ci-operator core-services
    git commit -m "Candidate version of openshift/release" --quiet
    candidate_sha="$(git rev-parse HEAD)"
    popd >/dev/null

    local -x PR='{"number": 1234, "user": {"login": "username"},  "base": {"sha": "'${base_sha}'", "ref": "master", "repo": {"name": "release", "owner": {"login": "openshift"}}}, "head": {"sha": "'${candidate_sha}'"}}'
    local actual="${repo}/rehearsals.yaml"
    os::cmd::expect_success "pj-rehearse --dry-run=true --dry-run-path ${repo} --pull-request-var PR ${rehearsal_args} > ${actual}"
    os::integration::sanitize_prowjob_yaml "${actual}"
    # Substitute the SHA in the job names to a known SHA for comparison.
    sed -i -E -e "s/-${candidate_sha}-/-4de8ab7c20656998264a2593116288f5eb070b32-/g" "${actual}"
    os::integration::compare "${actual}" "${suite_dir}/expected.yaml"
}

function write_managed_config() {
    local config_path="$1"
    cat > "${config_path}" <<'EOF'
build_root:
  image_stream_tag:
    name: release
    namespace: openshift
    tag: golang-1.10
resources:
  '*':
    requests:
      cpu: 10m
zz_generated_metadata:
  branch: master
  org: managed
  repo: repo
tests:
EOF
    cat >> "${config_path}"
}

function test_managed_rehearsals() {
    local repo="${workdir}/release-with-managed-jobs"
    local published_jobs="${workdir}/managed-published-jobs"
    local config_path=ci-operator/config/managed/repo/managed-repo-master.yaml
    local base_sha candidate_sha

    mkdir -p "${repo}" "${published_jobs}"
    pushd "${repo}" >/dev/null
    git init --quiet
    git config --local user.name test
    git config --local user.email test
    cp -R "${suite_dir}/master"/* .
    mkdir -p "$(dirname "${config_path}")"
    cat > core-services/prow/_managed-repos.yaml <<'EOF'
repos:
  managed/repo:
    branches: [master]
EOF
    write_managed_config "${config_path}" <<'EOF'
- as: changed
  cluster: build01
  commands: make changed
  container:
    from: src
- as: removed
  cluster: build01
  commands: make removed
  container:
    from: src
EOF
    os::cmd::expect_success "ci-operator-prowgen --from-file ${config_path} --to-dir ${published_jobs} --registry ci-operator/step-registry"
    git add ci-operator core-services
    git commit -m "Publish base jobs in EFS" --quiet
    base_sha="$(git rev-parse HEAD)"
    write_managed_config "${config_path}" <<'EOF'
- as: added
  cluster: build01
  commands: make added
  container:
    from: src
- as: changed
  cluster: build06
  commands: make changed
  container:
    from: src
- as: unrestricted
  cluster: build01
  commands: make unrestricted
  container:
    from: src
  restrict_network_access: false
EOF
    # Make every candidate test eligible for selection, subject to the network access check.
    sed -i 's/cpu: 10m/cpu: 20m/' "${config_path}"
    git add "${config_path}"
    git commit -m "Add, update, and remove managed jobs" --quiet
    candidate_sha="$(git rev-parse HEAD)"
    popd >/dev/null

    local -x PR='{"number": 1234, "user": {"login": "username"}, "base": {"sha": "'${base_sha}'", "ref": "master", "repo": {"name": "release", "owner": {"login": "openshift"}}}, "head": {"sha": "'${candidate_sha}'"}}'
    local actual="${repo}/rehearsals.yaml"
    os::cmd::expect_success "pj-rehearse --dry-run=true --dry-run-path ${repo} --pull-request-var PR --additional-job-config-path ${published_jobs} > ${actual}"
    local expected_jobs="${repo}/expected-jobs"
    local actual_jobs="${repo}/actual-jobs"
    cat > "${expected_jobs}" <<'EOF'
rehearse-1234-pull-ci-managed-repo-master-added build01
rehearse-1234-pull-ci-managed-repo-master-changed build06
EOF
    awk '/^  spec:/{cluster=""} /^    cluster:/{cluster=$2} /^    job:/{print $2, cluster}' "${actual}" | sort > "${actual_jobs}"
    os::integration::compare "${actual_jobs}" "${expected_jobs}"
}

os::cmd::expect_success "ci-operator-checkconfig --config-dir ${suite_dir}/master/ci-operator/config --registry ${suite_dir}/master/ci-operator/step-registry --cluster-profiles-config ${suite_dir}/master/ci-operator/step-registry/cluster-profiles/cluster-profiles-config.yaml --cluster-claim-owners-config ${suite_dir}/master/core-services/cluster-pools/_config.yaml"
os::cmd::expect_success "ci-operator-checkconfig --config-dir ${suite_dir}/candidate/ci-operator/config --registry ${suite_dir}/candidate/ci-operator/step-registry --cluster-profiles-config ${suite_dir}/candidate/ci-operator/step-registry/cluster-profiles/cluster-profiles-config.yaml --cluster-claim-owners-config ${suite_dir}/candidate/core-services/cluster-pools/_config.yaml"
os::cmd::expect_success "ci-operator-prowgen --from-dir ${suite_dir}/master/ci-operator/config --to-dir ${suite_dir}/master/ci-operator/jobs --registry ${suite_dir}/master/ci-operator/step-registry"
os::cmd::expect_success '[[ -z "$(git -C '"${suite_dir}"'/master status --short -- .)" ]]'
os::cmd::expect_success "ci-operator-prowgen --from-dir ${suite_dir}/candidate/ci-operator/config --to-dir ${suite_dir}/candidate/ci-operator/jobs --registry ${suite_dir}/candidate/ci-operator/step-registry"
os::cmd::expect_success '[[ -z "$(git -C '"${suite_dir}"'/candidate status --short -- .)" ]]'

compare_rehearsals "${workdir}/release"
compare_rehearsals "${workdir}/release-with-published-jobs" "${workdir}/published-jobs"
test_managed_rehearsals
os::test::junit::declare_suite_end
