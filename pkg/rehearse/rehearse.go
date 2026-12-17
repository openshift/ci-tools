package rehearse

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	prowconfig "sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/flagutil"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/kube"

	"github.com/openshift/ci-tools/pkg/api"
	apihelper "github.com/openshift/ci-tools/pkg/api/helper"
	"github.com/openshift/ci-tools/pkg/config"
	"github.com/openshift/ci-tools/pkg/diffs"
	"github.com/openshift/ci-tools/pkg/load"
	"github.com/openshift/ci-tools/pkg/registry"
)

const (
	RehearsalsAckLabel             = "rehearsals-ack"
	NetworkAccessRehearsalsOkLabel = "network-access-rehearsals-ok"
	appCIContextName               = string(api.ClusterAPPCI)
)

type RehearsalConfig struct {
	ProwjobKubeconfig string
	KubernetesOptions flagutil.KubernetesOptions

	ProwjobNamespace string
	PodNamespace     string

	NoRegistry        bool
	PublishedJobsPath string

	NormalLimit int
	MoreLimit   int
	MaxLimit    int

	StickyLabelAuthors sets.Set[string]

	GCSBucket          string
	GCSCredentialsFile string
	GCSBrowserPrefix   string

	DryRun bool
}

type RehearsalCandidate struct {
	org      string
	repo     string
	base     ref
	head     ref
	prNumber int
	author   string
	title    string
	link     string
}

func RehearsalCandidateFromPullRequest(pullRequest *github.PullRequest, baseSHA string) RehearsalCandidate {
	repo := pullRequest.Base.Repo
	return RehearsalCandidate{
		org:  repo.Owner.Login,
		repo: repo.Name,
		base: ref{
			sha: baseSHA,
			ref: pullRequest.Base.Ref,
		},
		head: ref{
			sha: pullRequest.Head.SHA,
			ref: pullRequest.Head.Ref,
		},
		prNumber: pullRequest.Number,
		author:   pullRequest.User.Login,
		title:    pullRequest.Title,
		link:     pullRequest.HTMLURL,
	}
}

func (rc RehearsalCandidate) createRefs() *prowapi.Refs {
	return &prowapi.Refs{
		Org:     rc.org,
		Repo:    rc.repo,
		BaseRef: rc.base.ref,
		BaseSHA: rc.base.sha,
		Pulls: []prowapi.Pull{
			{
				Number: rc.prNumber,
				Author: rc.author,
				SHA:    rc.head.sha,
				Title:  rc.title,
				Link:   rc.link,
			},
		},
	}
}

type ref struct {
	sha string
	ref string
}

func (r RehearsalConfig) DetermineAffectedJobs(candidate RehearsalCandidate, candidatePath string, networkAccessRehearsalsAllowed bool, logger *logrus.Entry) (*config.ReleaseRepoConfig, config.Presubmits, config.Periodics, []string, error) {
	start := time.Now()
	defer func() {
		logger.Infof("determineAffectedJobs ran in %s", time.Since(start).Truncate(time.Second))
	}()

	baseSHA := candidate.base.sha
	loader := releaseConfigLoader{rehearsal: r}
	var published *prowconfig.Config
	if r.PublishedJobsPath != "" {
		files, err := config.GetChangedCIOperatorConfigFiles(candidatePath, baseSHA)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("could not determine changed ci-operator config files: %w", err)
		}
		published, err = config.LoadReleaseProwConfig(candidatePath, r.PublishedJobsPath)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("could not load published job configuration: %w", err)
		}
		loader.regenerated = sets.New[api.Metadata]()
		loader.changedConfigs = sets.New[string]()
		for _, file := range files {
			extension := filepath.Ext(file)
			if extension == ".yaml" || extension == ".yml" {
				loader.changedConfigs.Insert(strings.TrimSuffix(filepath.Base(file), extension) + ".yaml")
			}
		}
		loader.indexPublishedClusters(&published.JobConfig)
	}

	prConfig, err := loader.load(candidatePath)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("could not load configuration from candidate revision of release repo: %w", err)
	}
	masterConfig, err := config.LoadReleaseConfigFromSHA(candidatePath, baseSHA, loader.load)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("could not load configuration from base revision of release repo: %w", err)
	}

	presubmits := config.Presubmits{}
	presubmits.AddAll(diffs.GetChangedPresubmits(masterConfig.Prow, prConfig.Prow, logger), config.ChangedPresubmit)
	periodics := config.Periodics{}
	periodics.AddAll(diffs.GetChangedPeriodics(masterConfig.Prow, prConfig.Prow, logger), config.ChangedPeriodic)

	if published != nil {
		// Exclude entire regenerated configs, even when EFS predates both revisions.
		addFallbackJobs(&prConfig.Prow.JobConfig, &masterConfig.Prow.JobConfig, &published.JobConfig, loader.regenerated)
	}

	var restrictNetworkAccessFalseJobs []string

	// We can only detect changes if we managed to load both ci-operator config versions
	if masterConfig.CiOperator != nil && prConfig.CiOperator != nil {
		var changedCiopConfigData config.DataByFilename
		var affectedJobs map[string]sets.Set[string]
		changedCiopConfigData, affectedJobs, restrictNetworkAccessFalseJobs, err = diffs.GetChangedCiopConfigs(masterConfig.CiOperator, prConfig.CiOperator, logger)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("could not load compute changed ci-operator configurations: %w", err)
		}
		// If we allow network access rehearsals, we can just ignore the returned jobs that set it to 'false'
		if networkAccessRehearsalsAllowed {
			restrictNetworkAccessFalseJobs = []string{}
		}
		presubmitsForCiopConfigs, periodicsForCiopConfigs := diffs.GetJobsForCiopConfigs(prConfig.Prow, changedCiopConfigData, affectedJobs, logger)
		presubmits.AddAll(presubmitsForCiopConfigs, config.ChangedCiopConfig)
		periodics.AddAll(periodicsForCiopConfigs, config.ChangedCiopConfig)
	}

	var changedRegistrySteps []registry.Node
	if !r.NoRegistry {
		changedRegistrySteps, err = determineChangedRegistrySteps(candidatePath, baseSHA, logger)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("could not determine changed registry steps: %w", err)
		}
		presubmitsForRegistry, periodicsForRegistry := SelectJobsForChangedRegistry(changedRegistrySteps, prConfig.Prow.JobConfig.PresubmitsStatic, prConfig.Prow.JobConfig.Periodics, prConfig.CiOperator, logger)
		presubmits.AddAll(presubmitsForRegistry, config.ChangedRegistryContent)
		periodics.AddAll(periodicsForRegistry, config.ChangedRegistryContent)
	}

	presubmits = filterPresubmits(presubmits, restrictNetworkAccessFalseJobs, logger)
	periodics = filterPeriodics(periodics, restrictNetworkAccessFalseJobs, logger)
	if err := loader.validateClusters(presubmits, periodics); err != nil {
		return nil, nil, nil, nil, err
	}
	return prConfig, presubmits, periodics, restrictNetworkAccessFalseJobs, nil
}

// addFallbackJobs skips regenerated sources and names already present in either revision.
func addFallbackJobs(candidate, base, fallback *prowconfig.JobConfig, regenerated sets.Set[api.Metadata]) {
	if candidate.PresubmitsStatic == nil {
		candidate.PresubmitsStatic = make(map[string][]prowconfig.Presubmit)
	}
	for repo, jobs := range fallback.PresubmitsStatic {
		definedNames := sets.New[string]()
		if base != nil {
			for _, job := range base.PresubmitsStatic[repo] {
				definedNames.Insert(job.Name)
			}
		}
		for _, job := range candidate.PresubmitsStatic[repo] {
			definedNames.Insert(job.Name)
		}
		for _, job := range jobs {
			if !definedNames.Has(job.Name) && !regenerated.Has(presubmitMetadata(repo, &job)) {
				candidate.PresubmitsStatic[repo] = append(candidate.PresubmitsStatic[repo], job)
			}
		}
	}

	definedNames := sets.New[string]()
	if base != nil {
		for _, job := range base.Periodics {
			definedNames.Insert(job.Name)
		}
	}
	for _, job := range candidate.Periodics {
		definedNames.Insert(job.Name)
	}
	for _, job := range fallback.Periodics {
		if !definedNames.Has(job.Name) && !regenerated.Has(periodicMetadata(&job)) {
			candidate.Periodics = append(candidate.Periodics, job)
		}
	}
}

func (r RehearsalConfig) SetupJobs(candidate RehearsalCandidate, candidatePath string, prConfig *config.ReleaseRepoConfig, presubmits config.Presubmits, periodics config.Periodics, limit int, logger *logrus.Entry) (*config.ReleaseRepoConfig, *prowapi.Refs, []*prowconfig.Presubmit, error) {
	resolver, err := r.createResolver(candidatePath)
	if err != nil {
		return nil, nil, nil, err
	}
	org := candidate.org
	repo := candidate.repo
	prRefs := candidate.createRefs()

	uploader := config.NewGCSUploader(r.GCSBucket, r.GCSCredentialsFile)
	jobConfigurer := NewJobConfigurer(r.DryRun, prConfig.CiOperator, prConfig.Prow, resolver, logger, prRefs, uploader)
	imageStreamTags, presubmitsToRehearse, err := jobConfigurer.ConfigurePresubmitRehearsals(presubmits)
	if err != nil {
		return nil, nil, nil, err
	}

	periodicImageStreamTags, periodicsToRehearse, err := jobConfigurer.ConfigurePeriodicRehearsals(periodics)
	if err != nil {
		return nil, nil, nil, err
	}
	apihelper.MergeImageStreamTagMaps(imageStreamTags, periodicImageStreamTags)

	periodicPresubmits, err := jobConfigurer.ConvertPeriodicsToPresubmits(periodicsToRehearse)
	if err != nil {
		return nil, nil, nil, err
	}
	presubmitsToRehearse = append(presubmitsToRehearse, periodicPresubmits...)

	if rehearsals := len(presubmitsToRehearse); rehearsals == 0 {
		logger.Info("no jobs to rehearse have been found")
		return nil, nil, nil, nil
	} else if rehearsals > limit {
		jobCountFields := logrus.Fields{
			"rehearsal-threshold": limit,
			"rehearsal-jobs":      rehearsals,
		}
		logger.WithFields(jobCountFields).Info("Would rehearse too many jobs, selecting a subset")
		presubmitsToRehearse = determineSubsetToRehearse(presubmitsToRehearse, limit)
	}

	if prConfig.Prow.JobConfig.PresubmitsStatic == nil {
		prConfig.Prow.JobConfig.PresubmitsStatic = map[string][]prowconfig.Presubmit{}
	}
	for _, presubmit := range presubmitsToRehearse {
		prConfig.Prow.JobConfig.PresubmitsStatic[org+"/"+repo] = append(prConfig.Prow.JobConfig.PresubmitsStatic[org+"/"+repo], *presubmit)
	}

	return prConfig, prRefs, presubmitsToRehearse, nil
}

// createResolver loads registry inputs for generation and inlining independently of registry change detection.
func (r RehearsalConfig) createResolver(candidatePath string) (registry.Resolver, error) {
	path := filepath.Join(candidatePath, config.RegistryPath)
	if r.NoRegistry {
		if _, err := os.Stat(path); r.PublishedJobsPath == "" || errors.Is(err, os.ErrNotExist) {
			return registry.NewResolver(nil, nil, nil, nil, api.ClusterProfiles{}), nil
		}
	}
	refs, chains, workflows, profiles, _, _, observers, err := load.Registry(path, load.RegistryFlag(0))
	if err != nil {
		return nil, fmt.Errorf("could not load step registry: %w", err)
	}
	return registry.NewResolver(refs, chains, workflows, observers, profiles), nil
}

func (r RehearsalConfig) AbortAllRehearsalJobs(org, repo string, number int, logger *logrus.Entry) {
	prowJobConfig := r.getProwJobKubeConfig(logger)
	pjclient, err := NewProwJobClient(prowJobConfig, r.DryRun)
	if err != nil {
		logger.WithError(err).Fatal("could not create a ProwJob client")
	}

	selector := labelSelectorForRehearsalJobs(org, repo, number)
	jobs := &prowapi.ProwJobList{}
	err = pjclient.List(context.TODO(), jobs, selector, ctrlruntimeclient.InNamespace(r.ProwjobNamespace))
	if err != nil {
		logger.WithError(err).Error("failed to list prowjobs for pr")
	}
	logger.Debugf("found %d prowjob(s) to abort", len(jobs.Items))

	for _, job := range jobs.Items {
		// Do not abort jobs that already completed
		if job.Complete() {
			continue
		}
		logger.Debugf("aborting prowjob: %s", job.Name)
		job.Status.State = prowapi.AbortedState
		// We use Update and not Patch here, because we are not the authority of the .Status.State field
		// and must not overwrite changes made to it in the interim by the responsible agent.
		// The accepted trade-off for now is that this leads to failure if unrelated fields where changed
		// by another different actor.
		if err = pjclient.Update(context.TODO(), &job); err != nil && !apierrors.IsConflict(err) {
			logger.WithError(err).Errorf("failed to abort prowjob: %s", job.Name)
		} else {
			logger.Debugf("aborted prowjob: %s", job.Name)
		}
	}
}

func labelSelectorForRehearsalJobs(org, repo string, prNumber int) ctrlruntimeclient.ListOption {
	number := strconv.Itoa(prNumber)
	return ctrlruntimeclient.MatchingLabels{
		kube.OrgLabel:         org,
		kube.RepoLabel:        repo,
		kube.PullLabel:        number,
		kube.ProwJobTypeLabel: string(prowapi.PresubmitJob),
		Label:                 number,
	}
}

// RehearseJobs returns true if the jobs were triggered and succeed
func (r RehearsalConfig) RehearseJobs(
	candidatePath string,
	prRefs *prowapi.Refs,
	presubmitsToRehearse []*prowconfig.Presubmit,
	prowCfg *prowconfig.Config,
	waitForSuccess bool,
	logger *logrus.Entry,
) (bool, error) {
	prowJobConfig := r.getProwJobKubeConfig(logger)
	pjclient, err := NewProwJobClient(prowJobConfig, r.DryRun)
	if err != nil {
		logger.WithError(err).Fatal("could not create a ProwJob client")
	}
	executor := NewExecutor(presubmitsToRehearse, candidatePath, prRefs, r.DryRun, logger, pjclient, r.ProwjobNamespace, prowCfg, waitForSuccess)
	success, err := executor.ExecuteJobs()
	if err != nil {
		logger.WithError(err).Error("Failed to rehearse jobs")
		return false, err
	} else if !success {
		logger.Info("Some jobs failed their rehearsal runs")
	} else if waitForSuccess {
		logger.Info("All jobs were rehearsed successfully")
	} else {
		logger.Info("All jobs were triggered successfully")
	}

	return success, nil
}

func (r RehearsalConfig) getProwJobKubeConfig(logger *logrus.Entry) *rest.Config {
	var prowJobConfig *rest.Config
	if !r.DryRun {
		buildClusterConfigs, err := r.KubernetesOptions.LoadClusterConfigs()
		if err != nil {
			logger.WithError(err).Fatal("failed to read kubeconfigs")
		}
		defaultKubeconfig := buildClusterConfigs[appCIContextName]
		prowJobConfig, err = pjKubeconfig(r.ProwjobKubeconfig, &defaultKubeconfig)
		if err != nil {
			logger.WithError(err).Fatal("Could not load prowjob kubeconfig")
		}
	}

	return prowJobConfig
}

func determineChangedRegistrySteps(candidate, baseSHA string, logger *logrus.Entry) ([]registry.Node, error) {
	var changedRegistrySteps []registry.Node
	refs, chains, workflows, _, _, _, observers, err := load.Registry(filepath.Join(candidate, config.RegistryPath), load.RegistryFlag(0))
	if err != nil {
		return nil, fmt.Errorf("could not load step registry: %w", err)
	}
	graph, err := registry.NewGraph(refs, chains, workflows, observers)
	if err != nil {
		return nil, fmt.Errorf("could not create step registry graph: %w", err)
	}
	changedRegistrySteps, err = config.GetChangedRegistrySteps(candidate, baseSHA, graph)
	if err != nil {
		return nil, fmt.Errorf("could not get step registry differences: %w", err)
	}
	if len(changedRegistrySteps) != 0 {
		var names []string
		for _, step := range changedRegistrySteps {
			names = append(names, step.Name())
		}
		logger.Infof("Found %d changed registry steps: %s", len(changedRegistrySteps), strings.Join(names, ", "))
	}

	return changedRegistrySteps, nil
}

// determineSubsetToRehearse determines in a sophisticated way which subset of jobs should be chosen to be rehearsed.
// First, it will create a list of the jobs mapped by the source type and calculates the maximum allowed jobs for each
// source type. If there are jobs from a specific source type that are under the max allowed number, it will fill the gap
// from the other not chosen jobs until it reaches the rehearsal limit.
func determineSubsetToRehearse(presubmitsToRehearse []*prowconfig.Presubmit, rehearsalLimit int) []*prowconfig.Presubmit {
	if len(presubmitsToRehearse) <= rehearsalLimit {
		return presubmitsToRehearse
	}

	presubmitsBySourceType := make(map[config.SourceType][]*prowconfig.Presubmit)
	for _, p := range presubmitsToRehearse {
		sourceType := config.GetSourceType(p.Labels)
		presubmitsBySourceType[sourceType] = append(presubmitsBySourceType[sourceType], p)
	}

	maxJobsPerSourceType := rehearsalLimit / len(presubmitsBySourceType)
	var toRehearse []*prowconfig.Presubmit
	var dropped []*prowconfig.Presubmit

	for _, jobs := range presubmitsBySourceType {
		if len(jobs) > maxJobsPerSourceType {
			dropped = append(dropped, jobs[maxJobsPerSourceType:]...)
			jobs = jobs[:maxJobsPerSourceType]
		}
		toRehearse = append(toRehearse, jobs...)
	}

	// There are two ways that we will hit this check. First, jobs from a specific resource are less than the
	// maximum allowed, we will end up having less rehearsals than the limit. Second, summary of the maximum allowed jobs
	// from each source can be lower than the rehearse limit  due to the rounding inherent in integer division.
	// In both cases, we fill up the gap from the jobs that we didn't pick earlier.
	if len(toRehearse) <= rehearsalLimit {
		sort.Slice(dropped, func(a, b int) bool { return dropped[a].Name < dropped[b].Name })
		toRehearse = append(toRehearse, dropped[:rehearsalLimit-len(toRehearse)]...)
	}

	return toRehearse
}

func pjKubeconfig(path string, defaultKubeconfig *rest.Config) (*rest.Config, error) {
	if path == "" {
		return defaultKubeconfig, nil
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: path},
		&clientcmd.ConfigOverrides{},
	).ClientConfig()
}

// FilterJobsByRequested returns only those presubmits and periodics that appear in the requested slice. It also returns a slice of all jobs not found in the original sets.
func FilterJobsByRequested(requested []string, presubmits config.Presubmits, periodics config.Periodics, logger *logrus.Entry) (config.Presubmits, config.Periodics, []string) {
	filteredPresubmits, filteredPeriodics := config.Presubmits{}, config.Periodics{}
	var unaffected []string
	for _, requestedJob := range requested {
		numChecked := 0
		logger = logger.WithField("requestedJob", requestedJob)
		logger.Debug("requested to run")

		found := false
		for repo, jobs := range presubmits {
			for _, job := range jobs {
				numChecked++
				logger.Tracef("checking against: %s", job.Name)
				if job.Name == requestedJob {
					found = true
					logger.Debug("presubmit was found to be affected")
					filteredPresubmits.Add(repo, job, config.ChangedPresubmit)
					break
				}
			}
			if found {
				break
			}
		}

		if !found {
			for _, job := range periodics {
				numChecked++
				logger.Tracef("checking against: %s", job.Name)
				if job.Name == requestedJob {
					found = true
					logger.Debug("periodic was found to be affected")
					filteredPeriodics.Add(job, config.ChangedPeriodic)
					break
				}
			}
		}

		if !found {
			logger.Debug("job wasn't found to be affected")
			unaffected = append(unaffected, requestedJob)
		}

		logger.Debugf("total number of jobs checked: %d", numChecked)
	}

	return filteredPresubmits, filteredPeriodics, unaffected
}
