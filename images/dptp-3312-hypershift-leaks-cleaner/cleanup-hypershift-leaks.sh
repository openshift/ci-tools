#!/bin/bash
DRY_RUN=""
if [ "${1:-}" = "--dry-run" ]; then
    DRY_RUN=true
    echo "Running in dry run mode, no resources will be deleted..."
elif [ -n "${1:-}" ]; then
    echo "unknown argument: $1"
    echo "usage: cleanup-hypershift-leaks.sh [--dry-run]"
    exit 1
fi

# run executes the given command, or only prints it when running in dry run
# mode; use for every command that deletes or modifies resources
run() {
    if [ -n "$DRY_RUN" ]; then
        echo "DRY RUN: $*"
    else
        "$@"
    fi
}

NOW=$(date +%s)
echo Cleanning up resources older than $(date -u -d @$NOW +%Y-%m-%dT%H:%M:%SZ)

# regexes matched against the issuer URL of OpenID Connect Providers; a
# provider matching any of these is never deleted, e.g. the main infra
# cluster buckets
PROTECTED_ISSUER_PATTERNS=(
    '^hypershift-ci-2-oidc\.' # root-ci oidc bucket, matched on the full bucket name
)

# in this script we are assuming that the credentials are mounted according to their cluster-profile
# e.g. cluster-profile=aws, AWS_CONFIG_FILE=/cluster-profiles/aws/.awscred
# e.g. cluster-profile=aws-2, AWS_CONFIG_FILE=/cluster-profiles/aws-2/.awscred
updateCredentialsEnv() {
    cluster_profile=`echo $1 | jq -r '.annotations."cluster-profile"'`
    cluster_name=`echo $1 | jq -r '.name'`
    AWS_CONFIG_FILE="/cluster-profiles/$cluster_profile/.awscred"
    AWS_SHARED_CREDENTIALS_FILE="/cluster-profiles/$cluster_profile/.awscred"
    if [ $cluster_profile == null ]; then 
        echo "error: No cluster profile found for $cluster_name."
        echo "trying default aws-2 cluster profile"
        AWS_CONFIG_FILE="/cluster-profiles/aws-2/.awscred"
        AWS_SHARED_CREDENTIALS_FILE="/cluster-profiles/aws-2/.awscred"
        cluster_profile="aws-2"
    fi
    if ! [ -f "/cluster-profiles/$cluster_profile/.awscred" ]; then
        echo "error: Cluster profile secret: $cluster_profile not present."
        return 1
    fi
    return 0
}

deleteHostedClusterWithNS () {
    local cluster_name=$1
    local ns="clusters-$cluster_name"
    echo "Deleting hostedcluster: $cluster_name"
    run oc -n clusters patch hostedcluster $cluster_name --type='merge' -p '{"metadata":{"finalizers": []}}'
    povervs=$(oc -n $ns get ibmpowervsimage -o json | jq -r ".items[0].metadata.name")
    if [ "$povervs" != "null" ]; then
        echo "Deleting ibmpowervsimage: $povervs"
        run oc -n $ns patch ibmpowervsimage $povervs --type='merge' -p '{"metadata":{"finalizers": []}}'
    fi
    cluster=$(oc -n $ns get cluster -o json | jq -r ".items[0].metadata.name")
    if [ "$cluster" != "null" ]; then
        echo "Deleting cluster: $cluster"
        run oc -n $ns patch cluster $cluster --type='merge' -p '{"metadata":{"finalizers": []}}'
    fi
    hcp=$(oc -n $ns get hostedcontrolplanes -o json | jq -r ".items[0].metadata.name")
    if [ "$hcp" != "null" ]; then
        echo "Deleting hostedcontrolplane: $hcp"
        run oc -n $ns patch hostedcontrolplanes $hcp --type='merge' -p '{"metadata":{"finalizers": []}}'
    fi
    oc -n $ns get awsmachine -o json | jq -r ".items[].metadata.name" | while read awsmachine; do
        echo "Deleting awsmachine: $machine"
        run oc -n $ns patch awsmachine $awsmachine --type='merge' -p '{"metadata":{"finalizers": []}}'
    done
    oc -n $ns get machine -o json | jq -r ".items[].metadata.name" | while read machine; do
        echo "Deleting machine: $machine"
        run oc -n $ns patch machine $machine --type='merge' -p '{"metadata":{"finalizers": []}}'
    done
    echo "Deleting namespace: $ns"
    run oc delete ns $ns
}

echo 'Deleting broken HostedClusters...'
# Get json output from oc command
clusters_json=$(oc -n clusters get hostedclusters -o json)
echo "${clusters_json}" | jq -r '.items[] | select(.metadata.annotations.broken == "true") | " \(.metadata)"' | while read cluster; do
    cluster_name=$(echo "${cluster}" | jq -r ".name")
    echo "Deleting ${cluster_name}"
    if updateCredentialsEnv $cluster; then
        run timeout 5m hypershift destroy cluster aws --name "$cluster_name" --aws-creds "$AWS_CONFIG_FILE" --destroy-cloud-resources
    fi
    deleteHostedClusterWithNS "$cluster_name"
done

echo 'Deleting expired HostedClusters...'
# Process each cluster
echo "${clusters_json}" | jq '[.items[].metadata]' | jq -c '.[]' | while read cluster; do
    # Extract creationTimestamp and cluster name
    creation_time_str=$(echo "${cluster}" | jq -r ".creationTimestamp")
    cluster_name=$(echo "${cluster}" | jq -r ".name")

    # Convert creationTimestamp to seconds (Unix timestamp)
    creation_time=$(date --date="${creation_time_str}" +%s)

    # Calculate the time difference in hours
    time_diff_hr=$(( (NOW - creation_time) / 3600 ))

    # If creationTimestamp is older than 12 hours, delete the cluster
    if (( time_diff_hr > 12 )); then
        echo "Deleting cluster ${cluster_name} created at ${creation_time_str}..."
        if updateCredentialsEnv $cluster; then
            run timeout 5m hypershift destroy cluster aws --name "$cluster_name" --aws-creds "$AWS_CONFIG_FILE" --destroy-cloud-resources
        fi
       deleteHostedClusterWithNS "$cluster_name"
    fi
done

export AWS_SHARED_CREDENTIALS_FILE="/cluster-profiles/aws-2/.awscred"
# echo 'Patching clusters stuck at deleting'
# oc get hc -A -o json --as system:admin | jq -r '.items[] | select(.metadata.finalizers == ["openshift.io/destroy-cluster"]) | "\(.metadata.namespace) \(.metadata.name)"' | awk '{ print "oc patch -n " $1 " hostedclusters/" $2 " -p '\''{\"metadata\":{\"finalizers\":[]}, \"status\":{\"version\":{\"availableUpdates\":[]}}}'\'' --type=merge --as=system:admin"  }' | bash

echo 'Deleting expired and orphaned OpenID Connect Providers...'
# infraIDs of hosted clusters that still exist; OIDC providers without an
# expirationDate tag are only deleted if their infraID is not in this list.
# The inventory is scoped to the clusters namespace, which is the namespace
# the cleanup service account is allowed to list.
# Distinguish a successfully fetched empty inventory from a failure of either
# oc or jq: on failure skip orphan deletion entirely.
have_live_infra_ids=false
if hosted_clusters_json=$(oc -n clusters get hostedclusters -o json) && \
   live_infra_ids=$(echo "$hosted_clusters_json" | jq -r '.items[].spec.infraID // empty') && \
   live_issuer_urls=$(echo "$hosted_clusters_json" | jq -r '.items[].spec.issuerURL // empty | sub("^https?://"; "")'); then
    have_live_infra_ids=true
else
    echo "error: failed to get hosted clusters, skipping orphaned OpenID Connect Provider cleanup..."
fi
# Get all OpenID Connect Providers with ARN
arns=`aws iam list-open-id-connect-providers --query 'OpenIDConnectProviderList[*].Arn' --output json | jq -r '.[]'`
for arn in $arns; do
    provider=$(aws iam get-open-id-connect-provider --open-id-connect-provider-arn $arn --query '{Tags: Tags, CreateDate: CreateDate, Url: Url}' --output json)
    # if the command failed then skip
    if [ $? -ne 0 ]; then
        echo "Skipping $arn, failed to get tags..."
        continue
    fi
    expirationDate=$(echo "$provider" | jq -r '.Tags[]? | select(.Key == "expirationDate") | .Value // empty')
    # OIDC providers created by hosted clusters are tagged with the infraID of
    # the cluster that created them
    infra_id=$(echo "$provider" | jq -r '.Tags[]? | select(.Key == "hypershift.openshift.io/infra-id") | .Value // empty')
    createDate=$(echo "$provider" | jq -r '.CreateDate // empty')
    # issuer URL of the provider, without scheme, for matching against live
    # hosted clusters that reference it via spec.issuerURL
    provider_url=$(echo "$provider" | jq -r '.Url // empty | sub("^https?://"; "")')
    # providers whose issuer matches a protected pattern, e.g. main infra
    # cluster buckets, must never be deleted by this job
    protected=false
    for pattern in "${PROTECTED_ISSUER_PATTERNS[@]}"; do
        if [[ "$provider_url" =~ $pattern ]]; then
            protected=true
            break
        fi
    done
    if [ "$protected" = true ]; then
        echo "Skipping $arn, issuer $provider_url matches a protected pattern..."
        continue
    fi
    if [ -z "$expirationDate" ] || [ "$expirationDate" == "None" ]; then
        # OpenID Connect Providers left behind by hosted clusters have no (or a
        # None) expirationDate tag. Check if the hosted cluster that the infraID
        # tag belongs to still exists and if not, clean the provider up.
        if [ -z "$infra_id" ]; then
            echo "Skipping $arn with no expirationDate and not created by a hosted cluster..."
            continue
        fi
        # HyperShift creates the OIDC provider before the HostedCluster, so
        # give young providers a grace period for their cluster to appear
        createUnix=$(date -d "$createDate" +%s 2>/dev/null)
        if [ -z "$createDate" ] || [ -z "$createUnix" ]; then
            echo "Skipping $arn, failed to determine creation date..."
            continue
        fi
        if [ $(( NOW - createUnix )) -lt 86400 ]; then
            echo "Skipping $arn, created less than one day ago..."
            continue
        fi
        if [ "$have_live_infra_ids" != true ]; then
            echo "Skipping $arn, cannot determine if infraID $infra_id is orphaned, failed to get hosted clusters..."
            continue
        fi
        grep_rc=0
        echo "$live_infra_ids" | grep -Fqx -- "$infra_id" || grep_rc=$?
        if [ $grep_rc -eq 0 ]; then
            echo "Skipping $arn, hosted cluster with infraID $infra_id still exists..."
            continue
        fi
        # only a verified absence (grep exit code 1) may lead to deletion;
        # any other grep failure must not
        if [ $grep_rc -ne 1 ]; then
            echo "Skipping $arn, failed to check whether a hosted cluster with infraID $infra_id exists..."
            continue
        fi
        # a provider can be shared between hosted clusters via spec.issuerURL,
        # so keep it whenever a live hosted cluster references its issuer, even
        # if the infraID tag belongs to a different (gone) cluster
        if [ -z "$provider_url" ]; then
            echo "Skipping $arn, no issuer URL to match against live hosted clusters..."
            continue
        fi
        issuer_rc=0
        echo "$live_issuer_urls" | grep -Fqx -- "$provider_url" || issuer_rc=$?
        if [ $issuer_rc -eq 0 ]; then
            echo "Skipping $arn, issuer is used by a live hosted cluster..."
            continue
        fi
        if [ $issuer_rc -ne 1 ]; then
            echo "Skipping $arn, failed to check whether the issuer is used by a live hosted cluster..."
            continue
        fi
        echo "Deleting OpenID connect provider $arn for infraID $infra_id, no hosted cluster with that infraID exists..."
        run aws iam delete-open-id-connect-provider --open-id-connect-provider-arn $arn
        continue
    fi

    expUnix=$(date -d $expirationDate +%s)
    if [ $? -ne 0 ] || [ -z $expUnix ]; then
        echo "Skipping $name with invalid expirationDate..."
        continue
    fi
    if [ $expUnix -lt $NOW ]; then
        echo "Deleting OpenID connect provider $arn with expirationDate $expirationDate..."
        run aws iam delete-open-id-connect-provider --open-id-connect-provider-arn $arn
    fi
done

echo 'Deleting expired IAM Roles...'
# Get all IAM Roles with ARN
names=`aws iam list-roles --query 'Roles[*].RoleName' --output json | jq -r '.[]'`
for name in $names; do
    # if name starts with 'ci-' then skip
    if [[ $name == ci-* ]]; then
        echo "Skipping $name..."
        continue
    fi
    expirationDate=$(aws iam get-role --role-name $name --query 'Role.Tags[?Key==`expirationDate`].Value' --output text)
    # If the value of tag 'expirationDate' is less than today, delete the IAM Role
    if [ $? -ne 0 ] || [ -z "$expirationDate" ]; then
        echo "Skipping $name with no expirationDate..."
        continue
    fi
    if [ "$expirationDate" == "None" ]; then
        echo "Skipping $arn with expirationDate None... $expirationDate"
        continue
    fi

    expUnix=$(date -d $expirationDate +%s)
    if [ $? -ne 0 ] || [ -z $expUnix ]; then
        echo "Skipping $name with invalid expirationDate..."
        continue
    fi
    if [ $expUnix -lt $NOW ]; then
        # remove attached policies
        policies=`aws iam list-attached-role-policies --role-name $name --query 'AttachedPolicies[*].PolicyArn' --output json | jq -r '.[]'`
        for policy in $policies; do
            echo "Detaching policy $policy from $name..."
            run aws iam detach-role-policy --role-name $name --policy-arn $policy
        done

        # remove inline policies
        policies=`aws iam list-role-policies --role-name $name --query 'PolicyNames[*]' --output json | jq -r '.[]'`
        for policy in $policies; do
            echo "Deleting inline policy $policy from $name..."
            run aws iam delete-role-policy --role-name $name --policy-name $policy
        done

        # remove instance-profiles
        profiles=`aws iam list-instance-profiles-for-role --role-name $name --query 'InstanceProfiles[*].InstanceProfileName' --output json | jq -r '.[]'`
        for profile in $profiles; do
            echo "Removing instance profile $profile from $name..."
            run aws iam remove-role-from-instance-profile --role-name $name --instance-profile-name $profile
        done

        echo "Deleting role $name with expirationDate $expirationDate..."
        run aws iam delete-role --role-name $name
    fi
done

echo 'Deleting expired Route53 zones...'
# Get all Route53 hosted zones within ".hypershift.local" domain
zones=$(aws route53 list-hosted-zones --query 'HostedZones[?ends_with(Name, `hypershift.local.`) || ends_with(Name, `.hypershift.aws-2.ci.openshift.org.`)].{Id:Id, Name:Name}' --output json | jq -c '.[]')

for zone in $zones; do
    zone_id=$(echo $zone | jq -r '.Id' | cut -d '/' -f 3)
    zone_name=$(echo $zone | jq -r '.Name')

    # Get the creationDate value from the openshift_creationDate tag
    creationDate=$(aws route53 list-tags-for-resource --resource-type hostedzone --resource-id $zone_id --query 'ResourceTagSet.Tags[?Key==`openshift_creationDate`].Value' --output text)

    # Skip if there is no creationDate or the command failed
    if [ $? -ne 0 ] || [ -z "$creationDate" ]; then
        echo "Skipping $zone_name with no openshift_creationDate..."
        continue
    fi

    # Convert the creationDate to a Unix timestamp
    creationUnix=$(date -d $creationDate +%s)
    if [ $? -ne 0 ] || [ -z $creationUnix ]; then
        echo "Skipping $zone_name with invalid openshift_creationDate..."
        continue
    fi

    # Calculate the age of the zone in seconds
    zone_age_seconds=$((NOW - creationUnix))

    # Check if the zone is older than 12hr (43200 seconds)
    if [ $zone_age_seconds -gt 43200 ]; then
        # Get the resource record sets in the hosted zone
        record_sets=$(aws route53 list-resource-record-sets --hosted-zone-id $zone_id --query 'ResourceRecordSets[?Type != `SOA` && Type != `NS`]' --output json | jq -c '.[]')

        # Delete the resource record sets
        for record_set in $record_sets; do
            record_name=$(echo $record_set | jq -r '.Name')
            record_type=$(echo $record_set | jq -r '.Type')

            echo "Deleting resource record set $record_name ($record_type) in zone $zone_name..."
            run aws route53 change-resource-record-sets --hosted-zone-id $zone_id --change-batch "{\"Changes\": [{\"Action\": \"DELETE\", \"ResourceRecordSet\": $record_set}]}"
        done

        echo "Deleting Route53 zone $zone_name with openshift_creationDate $creationDate..."
        run aws route53 delete-hosted-zone --id $zone_id
    else
        echo "Skipping $zone_name with openshift_creationDate $creationDate..."
    fi
done
