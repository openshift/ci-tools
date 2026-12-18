#!/bin/bash
# Table-driven regression test for the OpenID Connect provider cleanup in
# cleanup-hypershift-leaks.sh. The aws and oc commands are stubbed via PATH
# while jq is the real binary; the script under test is the first argument
# (default: the script next to this file).
#
# Every case exercises the OIDC provider section of the script and asserts
# whether the provider ARN ended up deleted.

set -u

TEST_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
SCRIPT_UNDER_TEST=${1:-$TEST_DIR/cleanup-hypershift-leaks.sh}

if ! command -v jq >/dev/null; then
    echo "jq is required to run this test"
    exit 1
fi

ARN_PREFIX="arn:aws:iam::123456789012:oidc-provider/oidc-bucket.s3.us-east-1.amazonaws.com"

infra_id_tag() {
    echo "{\"Key\": \"hypershift.openshift.io/infra-id\", \"Value\": \"$1\"}"
}

expiration_date_tag() {
    echo "{\"Key\": \"expirationDate\", \"Value\": \"$1\"}"
}

setupState() {
    local arn_suffix=$1 tags_json=$2 inventory_json=$3 create_date=$4 issuer_url=$5
    STATE=$(mktemp -d)
    mkdir -p "$STATE/bin" "$STATE/tags" "$STATE/create-date" "$STATE/url"
    touch "$STATE/deleted"

    arn="$ARN_PREFIX/$arn_suffix"
    echo "[\"$arn\"]" > "$STATE/oidc-arns.json"
    echo "$tags_json" > "$STATE/tags/$arn_suffix.json"
    if [ "$inventory_json" = "FAIL" ]; then
        # marker: the oc inventory call fails
        touch "$STATE/oc-fail"
    elif [ "$inventory_json" = "BAD_JSON" ]; then
        # marker: oc exits 0 but emits non-JSON, so jq fails to parse
        echo 'not-json{' > "$STATE/inventory.json"
    elif [ "$inventory_json" = "BAD_SCHEMA" ]; then
        # marker: valid JSON but items[0].spec is a string, so jq fails
        # indexing it with .infraID
        echo '{"items":[{"spec":"not-an-object"}]}' > "$STATE/inventory.json"
    elif [ "$inventory_json" = "GREP_FAIL" ]; then
        # marker: valid inventory matching the infraID, but grep is forced to
        # fail with exit code 2 when the script checks it
        touch "$STATE/grep-fail"
        echo '{"items":[{"spec":{"infraID":"infra-any"}}]}' > "$STATE/inventory.json"
    else
        echo "$inventory_json" > "$STATE/inventory.json"
    fi

    # CreateDate of the provider for the provisioning grace period; MISSING
    # omits the field entirely, the default is well past the grace period
    if [ "$create_date" != "MISSING" ]; then
        echo "${create_date:-2020-01-01T00:00:00Z}" > "$STATE/create-date/$arn_suffix"
    fi

    # issuer URL of the provider; defaults to the fake OIDC bucket, can be
    # overridden per case (e.g. to a hypershift-ci main infra bucket)
    echo "${issuer_url:-https://oidc-bucket.s3.us-east-1.amazonaws.com/$arn_suffix}" > "$STATE/url/$arn_suffix"

    cat > "$STATE/bin/aws" <<'EOF'
#!/bin/bash
state=$TEST_STATE
case "$2" in
    list-open-id-connect-providers)
        cat "$state/oidc-arns.json" ;;
    get-open-id-connect-provider)
        arn=$4
        key=${arn##*/}
        tags="[]"
        if [ -f "$state/tags/$key.json" ]; then
            tags=$(cat "$state/tags/$key.json")
        fi
        if [ -s "$state/create-date/$key" ]; then
            jq -nc --argjson t "$tags" --arg d "$(cat "$state/create-date/$key")" \
                --arg u "$(cat "$state/url/$key")" '{Tags: $t, CreateDate: $d, Url: $u}'
        else
            jq -nc --argjson t "$tags" '{Tags: $t}'
        fi ;;
    delete-open-id-connect-provider)
        echo "$4" >> "$state/deleted" ;;
    list-roles)
        echo "[]" ;;
    *)
        echo "[]" ;;
esac
if [ "$1" = "route53" ]; then
    echo "[]"
fi
EOF
    cat > "$STATE/bin/oc" <<'EOF'
#!/bin/bash
if [[ "$*" == *hostedclusters* ]]; then
    # the script fetches hosted clusters twice with the same scoped call:
    # first for the broken/expired cluster sections, then for the OIDC
    # inventory; serve the inventory file only on the second invocation
    n=$(cat "$TEST_STATE/oc-calls" 2>/dev/null || echo 0)
    echo $((n + 1)) > "$TEST_STATE/oc-calls"
    if [ "$n" -eq 0 ]; then
        echo '{"items":[]}'
        exit 0
    fi
    if [ -f "$TEST_STATE/oc-fail" ]; then
        echo "error: simulated oc failure" >&2
        exit 1
    fi
    cat "$TEST_STATE/inventory.json"
    exit 0
fi
echo '{"items":[]}'
EOF
    chmod +x "$STATE/bin/aws" "$STATE/bin/oc"

    cat > "$STATE/bin/grep" <<'EOF'
#!/bin/bash
if [ -f "$TEST_STATE/grep-fail" ]; then
    exit 2
fi
exec "$REAL_GREP" "$@"
EOF
    chmod +x "$STATE/bin/grep"
}

# runCase runs the script under test with the stubs on PATH and asserts that
# the provider ARN was deleted (want_deleted=deleted) or not (anything else).
runCase() {
    local name=$1 arn_suffix=$2 tags_json=$3 inventory_json=$4 want_deleted=$5
    local deleted
    setupState "$arn_suffix" "$tags_json" "$inventory_json" "${6:-}" "${7:-}"

    if ! TEST_STATE="$STATE" PATH="$STATE/bin:$PATH" \
        bash "$SCRIPT_UNDER_TEST" > "$STATE/script.log" 2>&1; then
        echo "FAIL: $name: script under test exited non-zero"
        cat "$STATE/script.log"
        rm -rf "$STATE"
        FAILED=$((FAILED + 1))
        return
    fi

    arn="$ARN_PREFIX/$arn_suffix"
    if grep -qx "$arn" "$STATE/deleted"; then
        deleted=deleted
    else
        deleted=kept
    fi

    if [ "$deleted" != "$want_deleted" ]; then
        echo "FAIL: $name: provider should have been $want_deleted but was $deleted"
        cat "$STATE/script.log"
        rm -rf "$STATE"
        FAILED=$((FAILED + 1))
        return
    fi

    echo "PASS: $name"
    rm -rf "$STATE"
}

FAILED=0
# path of the real grep, captured before the stubbed PATH shims exist
REAL_GREP=$(command -v grep)
export REAL_GREP
# a CreateDate well within the one-day provisioning grace period
RECENT_DATE=$(date -u -d '2 hours ago' +%Y-%m-%dT%H:%M:%SZ)

runCase \
    "orphaned provider with no expirationDate and dead cluster is deleted" \
    "infra-orphan" \
    "[$(infra_id_tag infra-orphan)]" \
    '{"items":[{"spec":{"infraID":"infra-someoneelse"}}]}' \
    deleted

runCase \
    "provider for a live hosted cluster is kept" \
    "infra-live" \
    "[$(infra_id_tag infra-live)]" \
    '{"items":[{"spec":{"infraID":"infra-live"}}]}' \
    kept

runCase \
    "provider with missing infraID tag and no expirationDate is kept" \
    "infra-untagged" \
    "[]" \
    '{"items":[]}' \
    kept

runCase \
    "failed hosted cluster inventory skips orphan cleanup (oc fails)" \
    "infra-orphan-oc-fail" \
    "[$(infra_id_tag infra-orphan-oc-fail)]" \
    "FAIL" \
    kept

runCase \
    "failed hosted cluster inventory skips orphan cleanup (oc emits non-JSON, jq parse fails)" \
    "infra-orphan-jq-parse-fail" \
    "[$(infra_id_tag infra-orphan-jq-parse-fail)]" \
    "BAD_JSON" \
    kept

runCase \
    "failed hosted cluster inventory skips orphan cleanup (jq structural error)" \
    "infra-orphan-jq-schema-fail" \
    "[$(infra_id_tag infra-orphan-jq-schema-fail)]" \
    "BAD_SCHEMA" \
    kept

runCase \
    "grep failure on the inventory check skips deletion" \
    "infra-live-grep-fail" \
    "[$(infra_id_tag infra-any)]" \
    "GREP_FAIL" \
    kept

runCase \
    "orphaned provider with expirationDate None is deleted" \
    "infra-none-orphan" \
    "[$(expiration_date_tag None), $(infra_id_tag infra-none-orphan)]" \
    '{"items":[]}' \
    deleted

runCase \
    "orphaned provider created less than one day ago is kept" \
    "infra-young-orphan" \
    "[$(infra_id_tag infra-young-orphan)]" \
    '{"items":[]}' \
    kept \
    "$RECENT_DATE"

runCase \
    "provider with no retrievable creation date is kept" \
    "infra-no-create-date" \
    "[$(infra_id_tag infra-no-create-date)]" \
    '{"items":[]}' \
    kept \
    MISSING

runCase \
    "shared provider referenced by a live hosted cluster's issuerURL is kept" \
    "infra-shared" \
    "[$(infra_id_tag infra-stale)]" \
    '{"items":[{"spec":{"infraID":"infra-live","issuerURL":"https://oidc-bucket.s3.us-east-1.amazonaws.com/infra-shared"}}]}' \
    kept

runCase \
    "orphaned provider on a hypershift-ci main infra bucket is kept" \
    "infra-ci-orphan" \
    "[$(infra_id_tag infra-ci-orphan)]" \
    '{"items":[]}' \
    kept \
    "" \
    "https://hypershift-ci-2-oidc.s3.us-east-1.amazonaws.com/infra-ci-orphan"

runCase \
    "expired provider on a hypershift-ci main infra bucket is kept" \
    "infra-ci-expired" \
    "[$(expiration_date_tag 2020-01-01T00:00:00Z)]" \
    '{"items":[]}' \
    kept \
    "" \
    "https://hypershift-ci-2-oidc.s3.us-east-1.amazonaws.com/infra-ci-expired"

runCase \
    "orphaned provider on a hypershift-ci-2-oidcs bucket is deleted" \
    "infra-cis-orphan" \
    "[$(infra_id_tag infra-cis-orphan)]" \
    '{"items":[]}' \
    deleted \
    "" \
    "https://hypershift-ci-2-oidcs.s3.us-east-1.amazonaws.com/infra-cis-orphan"

runCase \
    "orphaned provider under another hypershift-ci bucket is deleted" \
    "infra-ci-e2e-orphan" \
    "[$(infra_id_tag infra-ci-e2e-orphan)]" \
    '{"items":[]}' \
    deleted \
    "" \
    "https://hypershift-ci-9-oidc.s3.us-east-1.amazonaws.com/infra-ci-e2e-orphan"

runCase \
    "shared provider no longer referenced by any live hosted cluster is deleted" \
    "infra-shared-orphan" \
    "[$(infra_id_tag infra-stale)]" \
    '{"items":[{"spec":{"infraID":"infra-live","issuerURL":"https://oidc-bucket.s3.us-east-1.amazonaws.com/infra-other"}}]}' \
    deleted

runCase \
    "live provider with expirationDate None is kept" \
    "infra-none-live" \
    "[$(expiration_date_tag None), $(infra_id_tag infra-none-live)]" \
    '{"items":[{"spec":{"infraID":"infra-none-live"}}]}' \
    kept

runCase \
    "provider with a past expirationDate is deleted" \
    "infra-expired" \
    "[$(expiration_date_tag 2020-01-01T00:00:00Z)]" \
    '{"items":[]}' \
    deleted

runCase \
    "provider with a future expirationDate is kept" \
    "infra-unexpired" \
    "[$(expiration_date_tag 2099-01-01T00:00:00Z)]" \
    '{"items":[]}' \
    kept

# dry run mode: the same orphaned provider that the table-driven case above
# deletes must only be printed, not deleted
setupState "infra-orphan-dry" "[$(infra_id_tag infra-orphan-dry)]" '{"items":[]}' "" ""
if TEST_STATE="$STATE" PATH="$STATE/bin:$PATH" \
    bash "$SCRIPT_UNDER_TEST" --dry-run > "$STATE/script.log" 2>&1; then
    if [ -s "$STATE/deleted" ]; then
        echo "FAIL: dry run mode: provider should not have been deleted"
        FAILED=$((FAILED + 1))
    elif ! grep -q "DRY RUN" "$STATE/script.log"; then
        echo "FAIL: dry run mode: no DRY RUN output"
        FAILED=$((FAILED + 1))
    else
        echo "PASS: dry run mode deletes nothing and prints what it would do"
    fi
else
    echo "FAIL: dry run mode: script under test exited non-zero"
    cat "$STATE/script.log"
    FAILED=$((FAILED + 1))
fi
rm -rf "$STATE"

# unknown arguments are rejected
setupState "infra-orphan-badarg" "[$(infra_id_tag infra-orphan-badarg)]" '{"items":[]}' "" ""
if TEST_STATE="$STATE" PATH="$STATE/bin:$PATH" \
    bash "$SCRIPT_UNDER_TEST" --bogus-argument > "$STATE/script.log" 2>&1; then
    echo "FAIL: unknown argument: script should have exited non-zero"
    FAILED=$((FAILED + 1))
else
    if [ -s "$STATE/deleted" ]; then
        echo "FAIL: unknown argument: provider should not have been deleted"
        FAILED=$((FAILED + 1))
    else
        echo "PASS: unknown arguments are rejected"
    fi
fi
rm -rf "$STATE"

if [ "$FAILED" -ne 0 ]; then
    echo "$FAILED test case(s) failed"
    exit 1
fi
echo "All test cases passed"
