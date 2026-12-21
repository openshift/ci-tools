# Rehearsing jobs published to EFS

Set `--additional-job-config-path` to the mounted directory of published Prow
job definitions. Without this flag, `pj-rehearse` uses the Git checkout alone.
The mount can be read-only.

For each changed CI configuration, `pj-rehearse` checks
`core-services/prow/_managed-repos.yaml` in the base and candidate revisions.
It generates managed presubmits and periodics in temporary directories using
each revision's step registry. With `--no-registry`, registry edits alone do
not trigger rehearsals. Managed jobs still resolve their workflow and step
references.

Git job definitions take precedence. For each regenerated repository, branch,
and variant, published definitions cannot bring back removed tests or old
shards. Jobs from other configurations remain available for selection.

Explicit cluster pins take precedence over published assignments. For
unpinned jobs, `pj-rehearse` reuses compatible published assignments and runs
the release checkout's cluster placement rules from
`core-services/sanitize-prow-jobs/_config.yaml` and `_clusters.yaml`.
A checkout without that directory can rehearse jobs with known assignments.
If a selected managed job still has only Prow's `default` cluster, analysis
fails with the job name.
