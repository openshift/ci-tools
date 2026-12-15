package rehearse

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	prowconfig "sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/kube"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/config"
	"github.com/openshift/ci-tools/pkg/dispatcher"
	"github.com/openshift/ci-tools/pkg/jobconfig"
	"github.com/openshift/ci-tools/pkg/prowgen"
	"github.com/openshift/ci-tools/pkg/sanitizer"
)

const managedReposPath = "core-services/prow/_managed-repos.yaml"

// releaseConfigLoader tracks the managed configurations regenerated in either revision.
type releaseConfigLoader struct {
	rehearsal      RehearsalConfig
	changedConfigs sets.Set[string]
	regenerated    sets.Set[api.Metadata]
	published      map[publishedJobKey]*prowconfig.JobBase
}

// publishedJobKey distinguishes jobs from different branches and variants with overlapping names.
type publishedJobKey struct {
	source api.Metadata
	name   string
}

// indexPublishedClusters retains the assignments of jobs that may be regenerated.
func (l *releaseConfigLoader) indexPublishedClusters(jobs *prowconfig.JobConfig) {
	if len(l.changedConfigs) == 0 {
		return
	}
	l.published = make(map[publishedJobKey]*prowconfig.JobBase)
	for repo, presubmits := range jobs.PresubmitsStatic {
		for i := range presubmits {
			job := &presubmits[i]
			source := presubmitMetadata(repo, job)
			if l.changedConfigs.Has(source.Basename()) {
				l.published[publishedJobKey{source, job.Name}] = &job.JobBase
			}
		}
	}
	for i := range jobs.Periodics {
		job := &jobs.Periodics[i]
		source := periodicMetadata(job)
		if l.changedConfigs.Has(source.Basename()) {
			l.published[publishedJobKey{source, job.Name}] = &job.JobBase
		}
	}
}

// restoreCluster preserves an existing assignment unless the candidate pins a cluster or changes scheduling requirements.
func (l *releaseConfigLoader) restoreCluster(source api.Metadata, job *prowconfig.JobBase) {
	old := l.published[publishedJobKey{source, job.Name}]
	if job.Cluster != "" || old == nil || old.Cluster == kube.DefaultClusterAlias {
		return
	}
	for _, label := range []string{api.CloudLabel, api.CloudClusterProfileLabel, api.KVMDeviceLabel, api.NoBuildsLabel, jobconfig.SSHBastionLabel} {
		if job.Labels[label] != old.Labels[label] {
			return
		}
	}
	for label, value := range job.Labels {
		if strings.HasPrefix(label, "capability/") && old.Labels[label] != value {
			return
		}
	}
	job.Cluster = old.Cluster
}

// load generates managed jobs locally before comparing the two release revisions.
func (l *releaseConfigLoader) load(checkout string) (*config.ReleaseRepoConfig, error) {
	release, err := config.GetAllConfigs(checkout)
	if err != nil || l.changedConfigs.Len() == 0 {
		return release, err
	}
	managed, err := prowgen.LoadManagedReposConfig(filepath.Join(checkout, managedReposPath))
	if errors.Is(err, os.ErrNotExist) {
		return release, nil
	}
	if err != nil {
		return nil, err
	}

	var sources []config.DataWithInfo
	for _, filename := range sets.List(l.changedConfigs) {
		source, exists := release.CiOperator[filename]
		if exists && managed.IsManaged(source.Info.Org+"/"+source.Info.Repo, source.Info.Branch) {
			sources = append(sources, source)
			l.regenerated.Insert(source.Info.Metadata)
		}
	}
	if len(sources) == 0 {
		return release, nil
	}

	resolver, err := l.rehearsal.createResolver(checkout)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "pj-rehearse-generated-")
	if err != nil {
		return nil, fmt.Errorf("could not create temporary job config directory: %w", err)
	}
	defer os.RemoveAll(dir)
	for _, source := range sources {
		info := source.Info.Metadata
		jobs, err := prowgen.ResolveAndGenerateJobs(resolver, &source.Configuration, &info)
		if err != nil {
			return nil, fmt.Errorf("could not generate rehearsal jobs from %s: %w", info.Basename(), err)
		}
		jobs.PostsubmitsStatic = nil
		for _, presubmits := range jobs.PresubmitsStatic {
			for i := range presubmits {
				job := &presubmits[i].JobBase
				l.restoreCluster(info, job)
			}
		}
		for i := range jobs.Periodics {
			job := &jobs.Periodics[i].JobBase
			l.restoreCluster(info, job)
		}
		// The dispatcher uses the branch and job type in each filename for placement.
		if err := jobconfig.WriteToDir(dir, info.Org, info.Repo, jobs, prowgen.Generator, nil, jobconfig.WriteToFile, false); err != nil {
			return nil, fmt.Errorf("could not write generated rehearsal jobs for %s: %w", info.Basename(), err)
		}
	}
	if err := sanitizeGeneratedJobs(checkout, dir); err != nil {
		return nil, fmt.Errorf("could not assign clusters to generated rehearsal jobs: %w", err)
	}

	generatedConfig, err := config.LoadReleaseProwConfig(checkout, dir)
	if err != nil {
		return nil, fmt.Errorf("could not load generated rehearsal jobs: %w", err)
	}
	addFallbackJobs(&release.Prow.JobConfig, nil, &generatedConfig.JobConfig, nil)
	return release, nil
}

// sanitizeGeneratedJobs applies the checkout's build farm rules before Prow sets its default cluster.
func sanitizeGeneratedJobs(checkout, dir string) error {
	policy := filepath.Join(checkout, "core-services/sanitize-prow-jobs")
	// Small checkouts may omit the policy. Check only selected jobs for missing assignments.
	if _, err := os.Stat(policy); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	cfg, err := dispatcher.LoadConfig(filepath.Join(policy, "_config.yaml"))
	if err != nil {
		return err
	}
	clusters, blocked, err := dispatcher.LoadClusterConfig(filepath.Join(policy, "_clusters.yaml"))
	if err != nil {
		return err
	}
	if _, err := cfg.SynchronizeBuildFarm(clusters); err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	return sanitizer.DeterminizeJobs(dir, cfg, nil, blocked, clusters)
}

// validateClusters prevents a rehearsal from silently targeting Prow's default cluster.
func (l *releaseConfigLoader) validateClusters(presubmits config.Presubmits, periodics config.Periodics) error {
	if len(l.regenerated) == 0 {
		return nil
	}
	for repo, jobs := range presubmits {
		for _, job := range jobs {
			if job.Cluster == kube.DefaultClusterAlias && l.regenerated.Has(presubmitMetadata(repo, &job)) {
				return fmt.Errorf("no build cluster assigned to %s, check core-services/sanitize-prow-jobs", job.Name)
			}
		}
	}
	for _, job := range periodics {
		if job.Cluster == kube.DefaultClusterAlias && l.regenerated.Has(periodicMetadata(&job)) {
			return fmt.Errorf("no build cluster assigned to %s, check core-services/sanitize-prow-jobs", job.Name)
		}
	}
	return nil
}
