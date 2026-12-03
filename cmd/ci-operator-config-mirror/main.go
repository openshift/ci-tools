package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sirupsen/logrus"

	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/prow/pkg/interrupts"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/config"
	"github.com/openshift/ci-tools/pkg/privateorg"
)

const (
	privatePromotionNamespace = "ocp-priv"
	ocpNamespace              = "ocp"
)

type options struct {
	config.WhitelistOptions
	config.Options

	toOrg   string
	onlyOrg string

	flattenOrgs privateorg.ArrayFlags
	clean       bool
}

func gatherOptions() (options, error) {
	o := options{}
	fs := flag.NewFlagSet(os.Args[0], flag.ExitOnError)

	fs.StringVar(&o.toOrg, "to-org", "", "Name of the organization which the ci-operator configuration files will be mirrored")
	fs.StringVar(&o.onlyOrg, "only-org", "", "Mirror only ci-operator configuration from this organization")
	fs.Var(&o.flattenOrgs, "flatten-org", "Organizations whose repos should not have org prefix (can be specified multiple times)")

	fs.BoolVar(&o.clean, "clean", true, "If the `to-org` folder already exists, then delete all subdirectories")

	o.Options.Bind(fs)
	o.WhitelistOptions.Bind(fs)
	if err := fs.Parse(os.Args[1:]); err != nil {
		return o, fmt.Errorf("failed to parse flags: %w", err)
	}
	return o, nil
}

func (o *options) validate() error {
	if err := o.Options.Validate(); err != nil {
		return fmt.Errorf("failed to validate config options: %w", err)
	}
	if err := o.Options.Complete(); err != nil {
		return fmt.Errorf("failed to complete config options: %w", err)
	}
	if len(o.toOrg) == 0 {
		return errors.New("--to-org is not defined")
	}
	return o.WhitelistOptions.Validate()
}

type configsByRepo map[string][]config.DataWithInfo

// cleanDestinationSubdirs deletes every repository directory under
// destinationOrgPath except those named in preserved.
func cleanDestinationSubdirs(destinationOrgPath string, preserved sets.Set[string]) error {
	contents, err := os.ReadDir(destinationOrgPath)
	if err != nil {
		return fmt.Errorf("failed to read directory %s: %w", destinationOrgPath, err)
	}

	for _, info := range contents {
		if !info.IsDir() || preserved.Has(info.Name()) {
			continue
		}

		if err := os.RemoveAll(filepath.Join(destinationOrgPath, info.Name())); err != nil {
			return fmt.Errorf("couldn't delete dir: %w", err)
		}
	}

	return nil
}

// preservedConflicts returns an error naming every preserved repository that
// the mirror would also generate configuration for.
func (d configsByRepo) preservedConflicts(preserved sets.Set[string]) error {
	conflicts := sets.New[string]()
	for repo := range d {
		if preserved.Has(repo) {
			conflicts.Insert(repo)
		}
	}
	if conflicts.Len() > 0 {
		return fmt.Errorf("repositories are both mirrored and preserved: %v", sets.List(conflicts))
	}
	return nil
}

func (d configsByRepo) generateConfigs(configDir string) error {
	for _, dataWithInfos := range d {
		for _, dataWithInfo := range dataWithInfos {
			if err := dataWithInfo.CommitTo(configDir); err != nil {
				return fmt.Errorf("couldn't create the configuration file: %w", err)
			}
		}
	}
	return nil
}

func main() {
	o, err := gatherOptions()
	if err != nil {
		logrus.WithError(err).Fatal("Failed to gather options")
	}
	if err := o.validate(); err != nil {
		logrus.WithError(err).Fatal("Invalid option")
	}

	go func() {
		interrupts.WaitForGracefulShutdown()
		os.Exit(1)
	}()

	flattenedOrgs := sets.New[string](privateorg.DefaultFlattenOrgs...)
	flattenedOrgs.Insert(o.flattenOrgs...)
	if o.onlyOrg != "" {
		flattenedOrgs.Insert(o.onlyOrg)
	}

	configsByRepo := make(configsByRepo)
	callback := ciOperatorConfigsCallback(o, configsByRepo, flattenedOrgs)

	if err := o.OperateOnCIOperatorConfigDir(o.ConfigDir, callback); err != nil {
		logrus.WithError(err).Fatal("error while operating in the ci-operator configuration files")
	}

	dest := filepath.Join(o.ConfigDir, o.toOrg)
	logger := logrus.WithField("destination", dest)
	preserved := sets.New[string](o.WhitelistConfig.Preserve...)
	if err := configsByRepo.preservedConflicts(preserved); err != nil {
		logger.WithError(err).Fatal("invalid preserve configuration")
	}
	if o.clean {
		logger.WithField("preserved", sets.List(preserved)).Info("Cleaning destination's sub directories")
		if err := cleanDestinationSubdirs(dest, preserved); err != nil {
			logger.WithError(err).Fatal("couldn't cleanup destination's subdirectories")
		}
	}

	logger.Info("Generating configurations...")
	if err := configsByRepo.generateConfigs(o.ConfigDir); err != nil {
		logger.WithError(err).Fatal("couldn't generate configurations")
	}
}

func privateReleaseTagConfiguration(tagSpecification *api.ReleaseTagConfiguration) {
	if tagSpecification.Namespace == ocpNamespace {
		tagSpecification.Namespace = privatePromotionNamespace
	}
}

func privateIntegrationRelease(release *api.Integration) {
	if release.Namespace == ocpNamespace {
		release.Namespace = privatePromotionNamespace
	}
}

func privateBuildRoot(buildRoot *api.BuildRootImageConfiguration) {
	if buildRoot.ImageStreamTagReference.Namespace == ocpNamespace {
		buildRoot.ImageStreamTagReference.Namespace = privatePromotionNamespace
	}
}

func privateBaseImages(baseImages map[string]api.ImageStreamTagReference) {
	for name, reference := range baseImages {
		if reference.Namespace == ocpNamespace && api.IsValidOCPVersion(reference.Name) {
			reference.Namespace = privatePromotionNamespace
			baseImages[name] = reference
		}
	}
}

func privatePromotionConfiguration(promotion *api.PromotionConfiguration) {
	for i := range promotion.Targets {
		if promotion.Targets[i].Namespace == ocpNamespace {
			promotion.Targets[i].TagByCommit = false // Never use tag_by_commit for mirrored repos
			promotion.Targets[i].Namespace = privatePromotionNamespace
		} else {
			// Disable this target or it will conflict with its public counterpart
			promotion.Targets[i].Disabled = true
		}
	}
}

func ciOperatorConfigsCallback(o options, configsByRepo configsByRepo, flattenedOrgs sets.Set[string]) func(rbc *api.ReleaseBuildConfiguration, repoInfo *config.Info) error {
	return func(rbc *api.ReleaseBuildConfiguration, repoInfo *config.Info) error {
		logger := logrus.WithFields(logrus.Fields{"org": repoInfo.Org, "repo": repoInfo.Repo, "branch": repoInfo.Branch})

		if repoInfo.Org == o.toOrg {
			return nil
		}

		if len(o.onlyOrg) > 0 && repoInfo.Org != o.onlyOrg {
			if !o.WhitelistConfig.IsWhitelisted(repoInfo) {
				logger.Warnf("Skipping... This repo doesn't belong to %s organization and is not whitelisted", o.onlyOrg)
				return nil
			}
			logger.Warnf("Repository %s doesn't belong to the %s organization but it is whitelisted", repoInfo.Repo, o.onlyOrg)
		}

		if !api.BuildsAnyOfficialImages(rbc, api.WithoutOKD) && !o.WhitelistConfig.IsWhitelisted(repoInfo) {
			logger.Warn("Skipping...")
			return nil
		}

		logger.Info("Processing...")

		if rbc.CanonicalGoRepository == nil {
			rbc.CanonicalGoRepository = new(fmt.Sprintf("github.com/%s/%s", repoInfo.Org, repoInfo.Repo))
		}

		if rbc.ReleaseTagConfiguration != nil {
			privateReleaseTagConfiguration(rbc.ReleaseTagConfiguration)
		}

		for name, release := range rbc.Releases {
			if release.Integration != nil {
				updated := *release.Integration
				privateIntegrationRelease(&updated)
				rbc.Releases[name] = api.UnresolvedRelease{Integration: &updated}
			}
		}

		if rbc.BuildRootImage != nil && rbc.BuildRootImage.ImageStreamTagReference != nil {
			privateBuildRoot(rbc.BuildRootImage)
		}

		if len(rbc.BaseImages) > 0 {
			privateBaseImages(rbc.BaseImages)
		}

		if len(rbc.BaseRPMImages) > 0 {
			privateBaseImages(rbc.BaseRPMImages)
		}

		if rbc.PromotionConfiguration != nil {
			rbc.PromotionConfiguration = &api.PromotionConfiguration{
				Targets:          api.PromotionTargets(rbc.PromotionConfiguration),
				RegistryOverride: rbc.PromotionConfiguration.RegistryOverride,
				// All other fields are left out intentionally as they would
				// be already there in Targets
			}
			if !api.BuildsAnyOfficialImages(rbc, api.WithoutOKD) && o.WhitelistConfig.IsWhitelisted(repoInfo) {
				logger.Warn("Repo is whitelisted. Disable promotion...")
				for i := range rbc.PromotionConfiguration.Targets {
					if !api.BuildsOfficialImages(rbc.PromotionConfiguration.Targets[i], api.WithoutOKD) {
						rbc.PromotionConfiguration.Targets[i].Disabled = true
					}
				}
			}
			privatePromotionConfiguration(rbc.PromotionConfiguration)
		}
		// don't copy periodics and postsubmits
		var tests []api.TestStepConfiguration
		for _, test := range rbc.Tests {
			if !test.IsPeriodic() && !test.Postsubmit {
				tests = append(tests, test)
			}
		}
		rbc.Tests = tests

		sourceOrg := repoInfo.Org
		repoInfo.Org = o.toOrg
		repoInfo.Repo = privateorg.MirroredRepoName(sourceOrg, repoInfo.Repo, flattenedOrgs)
		rbc.Metadata.Org = o.toOrg
		rbc.Metadata.Repo = repoInfo.Repo

		if o.toOrg == "openshift-priv" {
			if rbc.Prowgen == nil {
				rbc.Prowgen = &api.ProwgenOverrides{}
			}
			rbc.Prowgen.Private = true
		}

		if len(rbc.Tests) > 0 || len(rbc.Images.Items) > 0 {
			configsByRepo[repoInfo.Repo] = append(configsByRepo[repoInfo.Repo], config.DataWithInfo{
				Configuration: *rbc,
				Info:          *repoInfo,
			})
		}

		return nil
	}
}
