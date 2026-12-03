package validation

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openshift/ci-tools/pkg/api"
)

// Validator holds data used across validations.
type Validator struct {
	validClusterProfiles    *api.ClusterProfiles
	validClusterClaimOwners api.ClusterClaimOwnersMap
	// hasTrapCache avoids redundant regexp searches on step commands.
	hasTrapCache map[string]bool
}

// NewValidator creates an object that optimizes bulk validations.
func NewValidator(clusterProfiles *api.ClusterProfiles, clusterClaimOwners api.ClusterClaimOwnersMap) Validator {
	v := Validator{
		hasTrapCache:         make(map[string]bool),
		validClusterProfiles: clusterProfiles,
	}

	if clusterClaimOwners != nil {
		v.validClusterClaimOwners = clusterClaimOwners
	}

	return v
}

func newSingleUseValidator() Validator {
	return Validator{}
}

// IsValidResolvedConfiguration behaves as ValidateAtRuntime and also validates that all
// test steps are fully resolved.
func (v *Validator) IsValidResolvedConfiguration(config *api.ReleaseBuildConfiguration) error {
	config.Default()
	return v.validateConfiguration(NewConfigContext(), config, "", "", true, false)
}

// IsValidConfiguration validates all the configuration's values.
func (v *Validator) IsValidConfiguration(config *api.ReleaseBuildConfiguration, org, repo string) error {
	config.Default()
	return v.validateConfiguration(NewConfigContext(), config, org, repo, false, false)
}

// configContext contains data structures used for validations across fields.
type configContext struct {
	field fieldPath
	// Shared reference to a map containing pipeline image tags seen so far.
	// All derivative contexts will point to the same map.
	pipelineImages map[api.PipelineImageStreamTagReference]string
}

// NewConfigContext creates a top-level, empty context.
func NewConfigContext() *configContext {
	return &configContext{
		pipelineImages: make(map[api.PipelineImageStreamTagReference]string),
	}
}

func (c *configContext) errorf(format string, args ...any) error {
	return c.field.errorf(format, args...)
}

func (c *configContext) AddField(name string) *configContext {
	ret := *c
	ret.field = ret.field.addField(name)
	return &ret
}

func (c *configContext) addIndex(i int) *configContext {
	ret := *c
	ret.field = ret.field.addIndex(i)
	return &ret
}

func (c *configContext) addKey(k string) *configContext {
	ret := *c
	ret.field = ret.field.addKey(k)
	return &ret
}

// addPipelineImage verifies that a pipeline image tag has not been seen.
// An error containing the name of the original field is returned if the tag has
// already been seen in the same configuration.
func (c *configContext) addPipelineImage(name api.PipelineImageStreamTagReference, ref string) error {
	nameWitRef := string(name)
	if ref != "" {
		nameWitRef = fmt.Sprintf("%s-%s", nameWitRef, ref)
	}
	fullName := api.PipelineImageStreamTagReference(nameWitRef)
	previous, seen := c.pipelineImages[fullName]
	if seen {
		return c.errorf("duplicate image name '%s' (previously defined by field '%s')", fullName, previous)
	}
	c.pipelineImages[fullName] = string(c.field)
	return nil
}

// IsValidRuntimeConfiguration validates all the configuration's values without knowledge of config
// repo structure
func IsValidRuntimeConfiguration(config *api.ReleaseBuildConfiguration) error {
	v := newSingleUseValidator()
	return v.validateConfiguration(NewConfigContext(), config, "", "", false, false)
}

// IsValidResolvedConfiguration behaves as ValidateAtRuntime and also validates that all
// test steps are fully resolved.
func IsValidResolvedConfiguration(config *api.ReleaseBuildConfiguration, mergedConfig bool) error {
	config.Default()
	v := newSingleUseValidator()
	return v.validateConfiguration(NewConfigContext(), config, "", "", true, mergedConfig)
}

// IsValidConfiguration validates all the configuration's values.
func IsValidConfiguration(config *api.ReleaseBuildConfiguration, org, repo string) error {
	config.Default()
	v := newSingleUseValidator()
	return v.validateConfiguration(NewConfigContext(), config, org, repo, false, false)
}

func (v *Validator) validateConfiguration(ctx *configContext, config *api.ReleaseBuildConfiguration, org, repo string, resolved, mergedConfig bool) error {
	var validationErrors []error
	if config.BinaryBuildCommands != "" {
		ctx.pipelineImages[api.PipelineImageStreamTagReferenceBinaries] = "binary_build_commands"
	} else {
		for _, c := range config.BinaryBuildCommandsList {
			ctx.pipelineImages[api.PipelineImageStreamTagReference(fmt.Sprintf("%s-%s", api.PipelineImageStreamTagReferenceBinaries, c.Ref))] = "binary_build_commands"
		}
	}
	if config.TestBinaryBuildCommands != "" {
		ctx.pipelineImages[api.PipelineImageStreamTagReferenceTestBinaries] = "test_binary_build_commands"
	} else {
		for _, c := range config.TestBinaryBuildCommandsList {
			ctx.pipelineImages[api.PipelineImageStreamTagReference(fmt.Sprintf("%s-%s", api.PipelineImageStreamTagReferenceTestBinaries, c.Ref))] = "test_binary_build_commands"
		}
	}
	if config.RpmBuildCommands != "" {
		ctx.pipelineImages[api.PipelineImageStreamTagReferenceRPMs] = "rpm_build_commands"
	} else {
		for _, c := range config.RpmBuildCommandsList {
			ctx.pipelineImages[api.PipelineImageStreamTagReference(fmt.Sprintf("%s-%s", api.PipelineImageStreamTagReferenceRPMs, c.Ref))] = "rpm_build_commands"
		}
	}
	validationErrors = append(validationErrors, validateReleaseBuildConfiguration(config, org, repo, mergedConfig)...)
	if config.InputConfiguration.BuildRootImage != nil {
		validationErrors = append(validationErrors, validateBuildRootImageConfiguration(ctx.AddField("build_root"), config.InputConfiguration.BuildRootImage, len(config.Images.Items) > 0, "")...)
	} else if len(config.InputConfiguration.BuildRootImages) > 0 {
		if !mergedConfig {
			validationErrors = append(validationErrors, errors.New("it is not permissible to directly set: ‘build_roots’ directly in the config"))
		}
		for ref, buildRoot := range config.InputConfiguration.BuildRootImages {
			validationErrors = append(validationErrors, validateBuildRootImageConfiguration(ctx.AddField("build_roots"), &buildRoot, len(config.Images.Items) > 0, ref)...)
		}
	}

	if config.Operator != nil {
		validationErrors = append(validationErrors, ValidateOperator(ctx.AddField("operator"), config)...)
	}
	validationErrors = append(validationErrors, ValidateBaseImages(ctx.AddField("base_images"), config.InputConfiguration.BaseImages)...)
	validationErrors = append(validationErrors, validateBaseRPMImages(ctx.AddField("base_rpm_images"), config.InputConfiguration.BaseRPMImages)...)
	validationErrors = append(validationErrors, validateExternalConfiguration(ctx.AddField("external_images"), config.ExternalImages)...)
	validationErrors = append(validationErrors, validateBaseAndExternalCollision(config.InputConfiguration.BaseImages, config.ExternalImages)...)
	// Validate tag_specification
	if config.InputConfiguration.ReleaseTagConfiguration != nil {
		validationErrors = append(validationErrors, validateReleaseTagConfiguration("tag_specification", *config.InputConfiguration.ReleaseTagConfiguration)...)
	}

	// Validate promotion
	if config.PromotionConfiguration != nil {
		validationErrors = append(validationErrors,
			validatePromotionConfiguration("promotion",
				*config.PromotionConfiguration,
				api.PromotesOfficialImages(config, api.WithOKD),
				len(api.ImageTargets(config)) > 0,
				config.ReleaseTagConfiguration,
				config.Releases)...)
	}

	validationErrors = append(validationErrors, validateReleases("releases", config.Releases, config.ReleaseTagConfiguration != nil)...)
	validationErrors = append(validationErrors, validateImageConfiguration(ctx.AddField("images"), config.Images)...)
	validationErrors = append(validationErrors, validateNodeArchitecturePayloads(ctx.AddField("images"), config)...)
	validationErrors = append(validationErrors, v.ValidateTestStepConfiguration(ctx, config, resolved)...)
	// this validation brings together a large amount of data from separate
	// parts of the configuration, so it's written as a standalone method
	validationErrors = append(validationErrors, validateTestStepDependencies(config)...)
	var lines []string
	for _, err := range validationErrors {
		if err == nil {
			continue
		}
		lines = append(lines, err.Error())
	}
	switch len(lines) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("invalid configuration: %s", lines[0])
	default:
		return fmt.Errorf("configuration has %d errors:\n\n  * %s\n", len(lines), strings.Join(lines, "\n  * "))
	}
}

func validateBaseAndExternalCollision(baseImages map[string]api.ImageStreamTagReference, externalImage map[string]api.ExternalImage) []error {
	var validationErrors []error
	for name := range externalImage {
		if _, ok := baseImages[name]; ok {
			validationErrors = append(validationErrors, fmt.Errorf("external_image %s collides with base_image %s", name, name))
		}
	}
	return validationErrors
}

func validateExternalConfiguration(ctx *configContext, externalImages map[string]api.ExternalImage) []error {
	var validationErrors []error
	istRefs := make(map[string]api.ImageStreamTagReference)
	for name, ei := range externalImages {
		if ei.PullSpec != "" {
			validationErrors = append(validationErrors, ctx.errorf("%s.pull_spec is not valid to be set directly in the config", name))
		}
		if ei.Registry == "" {
			validationErrors = append(validationErrors, ctx.errorf("%s.registry value required but not provided", name))
		} else {
			r := regexp.MustCompile("quay.io")
			if !r.MatchString(ei.Registry) {
				validationErrors = append(validationErrors, ctx.errorf("%s.registry is not quay.io/*", name))
			}
		}
		if ei.Name == "" {
			validationErrors = append(validationErrors, ctx.errorf("%s.name value required but not provided", name))
		}
		if ei.Namespace == "" {
			validationErrors = append(validationErrors, ctx.errorf("%s.namespace value required but not provided", name))
		}
		istRefs[name] = ei.ImageStreamTagReference
	}
	validationErrors = append(validationErrors, validateImageStreamTagReferenceMap("external_images", istRefs)...)
	return validationErrors
}

func (v *Validator) ValidateTestStepConfiguration(ctx *configContext, config *api.ReleaseBuildConfiguration, resolved bool) []error {
	var validationErrors []error

	releases := sets.New[string]()
	for name := range config.Releases {
		releases.Insert(name)
	}

	if tests := config.Tests; len(tests) != 0 {
		images := sets.New[string]()
		for _, i := range config.Images.Items {
			images.Insert(string(i.To))
		}
		validationErrors = append(validationErrors, v.validateTestStepConfiguration(ctx, "tests", config.Tests, config.ReleaseTagConfiguration, &config.Metadata, releases, images, resolved)...)
	}
	return validationErrors
}

func validateBuildRootImageConfiguration(ctx *configContext, input *api.BuildRootImageConfiguration, hasImages bool, ref string) (ret []error) {
	if input == nil {
		if hasImages {
			return []error{errors.New("when 'images' are specified 'build_root' is required and must have image_stream_tag, project_image or from_repository set")}
		}
		return nil
	}

	if input.ProjectImageBuild != nil && input.ImageStreamTagReference != nil {
		ret = append(ret, ctx.errorf("image_stream_tag and project_image are mutually exclusive"))
	} else if input.ProjectImageBuild != nil && input.FromRepository {
		ret = append(ret, ctx.errorf("project_image and from_repository are mutually exclusive"))
	} else if input.FromRepository && input.ImageStreamTagReference != nil {
		ret = append(ret, ctx.errorf("from_repository and image_stream_tag are mutually exclusive"))
	} else if input.ProjectImageBuild == nil && input.ImageStreamTagReference == nil && !input.FromRepository {
		ret = append(ret, ctx.errorf("you have to specify one of project_image, image_stream_tag or from_repository"))
	} else if input.ImageStreamTagReference != nil {
		ret = append(ret, validateBuildRootImageStreamTag(ctx.AddField("image_stream_tag"), *input.ImageStreamTagReference)...)
	}
	if err := ctx.addPipelineImage(api.PipelineImageStreamTagReferenceRoot, ref); err != nil {
		ret = append(ret, err)
	}
	return
}

func validateBuildRootImageStreamTag(ctx *configContext, buildRoot api.ImageStreamTagReference) []error {
	var validationErrors []error
	if len(buildRoot.Namespace) == 0 {
		validationErrors = append(validationErrors, ctx.AddField("namespace").errorf("value required but not provided"))
	}
	if len(buildRoot.Name) == 0 {
		validationErrors = append(validationErrors, ctx.AddField("name").errorf("value required but not provided"))
	}
	if len(buildRoot.Tag) == 0 {
		validationErrors = append(validationErrors, ctx.AddField("tag").errorf("value required but not provided"))
	}
	return validationErrors
}

// runIfChangedField pairs a config field's YAML name with its configured value, so that
// validateRunIfChangedExclusivity can report an error that only mentions fields that are
// actually valid for the caller.
type runIfChangedField struct {
	name  string
	value string
}

// joinFieldNamesWithAnd renders a slice of already-formatted field names as an
// Oxford-comma-separated English list, e.g. "a, b, and c" or "a and b".
func joinFieldNamesWithAnd(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	default:
		return strings.Join(names[:len(names)-1], ", ") + ", and " + names[len(names)-1]
	}
}

func validateRunIfChangedExclusivity(fields ...runIfChangedField) error {
	set := 0
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		names = append(names, fmt.Sprintf("`%s`", f.name))
		if f.value != "" {
			set++
		}
	}
	if set > 1 {
		return fmt.Errorf("%s are mutually exclusive", joinFieldNamesWithAnd(names))
	}
	return nil
}

func validateImageConfiguration(ctx *configContext, images api.ImageConfiguration) []error {
	var validationErrors []error
	if err := validateRunIfChangedExclusivity(
		runIfChangedField{"run_if_changed", images.RunIfChanged},
		runIfChangedField{"skip_if_only_changed", images.SkipIfOnlyChanged},
		runIfChangedField{"pipeline_run_if_changed", images.PipelineRunIfChanged},
		runIfChangedField{"pipeline_skip_if_only_changed", images.PipelineSkipIfOnlyChanged},
	); err != nil {
		validationErrors = append(validationErrors, ctx.errorf("%s", err))
	}
	validationErrors = append(validationErrors, ValidateImages(ctx, images.Items)...)
	return validationErrors
}

func ValidateImages(ctx *configContext, images []api.ProjectDirectoryImageBuildStepConfiguration) []error {
	var validationErrors []error

	for num, image := range images {
		ctxN := ctx.addIndex(num)
		if image.To == "" {
			validationErrors = append(validationErrors, ctxN.errorf("`to` must be set"))
		}
		if err := ctxN.addPipelineImage(image.To, image.Ref); err != nil {
			validationErrors = append(validationErrors, err)
		}
		if image.DockerfileLiteral != nil && (image.ContextDir != "" || image.DockerfilePath != "") {
			validationErrors = append(validationErrors, ctxN.errorf("dockerfile_literal is mutually exclusive with context_dir and dockerfile_path"))
		}
		for _, arch := range image.AdditionalArchitectures {
			if !api.ValidArchitectures.Has(arch) {
				archList := sets.List(api.ValidArchitectures)
				validationErrors = append(validationErrors, ctxN.errorf("invalid architecture: %s. Use one of %s", arch, strings.Join(archList, ", ")))
			}
		}
		for _, cap := range image.Capabilities {
			if api.ValidArchitectures.Has(cap) {
				continue
			}
			if errs := validation.IsValidLabelValue(cap); len(errs) > 0 {
				validationErrors = append(validationErrors, ctxN.errorf("invalid capability %q: %s", cap, strings.Join(errs, "; ")))
			}
		}
		validationErrors = append(validationErrors, validateImageNodeArchitecture(ctxN, image)...)
	}
	validationErrors = append(validationErrors, validateNodeArchitectureDependencies(ctx, images)...)
	return validationErrors
}

// validateImageNodeArchitecture returns errors when an image's node_architecture is not a valid
// architecture or is combined with multi_arch or with a different architecture listed in
// capabilities or additional_architectures.
func validateImageNodeArchitecture(ctx *configContext, image api.ProjectDirectoryImageBuildStepConfiguration) []error {
	if image.NodeArchitecture == "" {
		return nil
	}
	if err := image.NodeArchitecture.Validate(); err != nil {
		return []error{ctx.errorf("node_architecture: %v", err)}
	}
	var validationErrors []error
	if image.MultiArch {
		validationErrors = append(validationErrors, ctx.errorf("node_architecture and multi_arch are mutually exclusive"))
	}
	for _, arch := range image.ArchitectureCapabilities() {
		if arch != string(image.NodeArchitecture) {
			validationErrors = append(validationErrors, ctx.errorf("node_architecture %s cannot be combined with architecture %s in capabilities or additional_architectures", image.NodeArchitecture, arch))
		}
	}
	return validationErrors
}

// validateNodeArchitectureDependencies returns an error for every image whose from or inputs
// reference an image restricted to a node_architecture without declaring the same
// node_architecture, as the referenced image is not built for any other architecture.
func validateNodeArchitectureDependencies(ctx *configContext, images []api.ProjectDirectoryImageBuildStepConfiguration) []error {
	architectures := map[string]api.NodeArchitecture{}
	for _, image := range images {
		if image.NodeArchitecture != "" {
			architectures[string(image.To)] = image.NodeArchitecture
		}
	}
	if len(architectures) == 0 {
		return nil
	}
	var validationErrors []error
	for i, image := range images {
		dependencies := sets.KeySet(image.Inputs).Insert(string(image.From))
		for _, dependency := range sets.List(dependencies) {
			arch, restricted := architectures[dependency]
			if !restricted || arch == image.NodeArchitecture {
				continue
			}
			validationErrors = append(validationErrors, ctx.addIndex(i).errorf("depends on image %s, which is built only for node_architecture %s, so node_architecture must be set to %s", dependency, arch, arch))
		}
	}
	return validationErrors
}

// validateNodeArchitecturePayloads returns errors when an image restricted to a node_architecture
// would end up in a release payload of a different architecture: the `latest` release assembled
// with built images (implicitly with tag_specification, or with include_built_images on its
// integration stream) or an enabled promotion target in an integration namespace (ocp, origin or
// ocp-priv), whose streams feed amd64 payloads.
func validateNodeArchitecturePayloads(ctx *configContext, config *api.ReleaseBuildConfiguration) []error {
	var assembledFrom, assembledNamespace string
	if config.InputConfiguration.ReleaseTagConfiguration != nil {
		assembledFrom, assembledNamespace = "tag_specification", config.InputConfiguration.ReleaseTagConfiguration.Namespace
	}
	if latest, ok := config.Releases[api.LatestReleaseName]; ok && latest.Integration != nil && latest.Integration.IncludeBuiltImages {
		assembledFrom, assembledNamespace = fmt.Sprintf("releases.%s.integration", api.LatestReleaseName), latest.Integration.Namespace
	}

	var validationErrors []error
	for i, image := range config.Images.Items {
		if image.NodeArchitecture == "" {
			continue
		}
		ctxN := ctx.addIndex(i)
		if assembledFrom != "" {
			if payloadArch := releasePayloadArchitecture(assembledNamespace); payloadArch != api.ReleaseArchitecture(image.NodeArchitecture) {
				validationErrors = append(validationErrors, ctxN.errorf("image %s is built only for node_architecture %s, but %s assembles the %s release with built images from namespace %s, whose payload architecture is %s; assemble it from an integration stream of the same architecture or without include_built_images", image.To, image.NodeArchitecture, assembledFrom, api.LatestReleaseName, assembledNamespace, payloadArch))
			}
		}
		if image.NodeArchitecture == api.NodeArchitectureAMD64 {
			continue
		}
		for _, target := range api.PromotionTargets(config.PromotionConfiguration) {
			if !target.Disabled && api.RefersToQuayReferenceImage(target.Namespace, api.WithOKD) && promotionTargetIncludesImage(target, image) {
				validationErrors = append(validationErrors, ctxN.errorf("image %s is built only for node_architecture %s and cannot be promoted to namespace %s, which feeds amd64 release payloads; exclude it with excluded_images and do not promote it through additional_images", image.To, image.NodeArchitecture, target.Namespace))
			}
		}
	}
	return validationErrors
}

// releasePayloadArchitecture returns the architecture of release payloads assembled from
// integration streams in namespace. It follows the release controller convention of suffixing
// the namespace with the architecture for non-amd64 payloads (for example ocp-arm64 or
// ocp-multi), optionally followed by a single -priv suffix for the private counterpart (for
// example ocp-arm64-priv); any other namespace, including ocp-priv, holds amd64 payload images.
func releasePayloadArchitecture(namespace string) api.ReleaseArchitecture {
	namespace = strings.TrimSuffix(namespace, "-priv")
	separator := strings.LastIndex(namespace, "-")
	if separator == -1 {
		return api.ReleaseArchitectureAMD64
	}
	switch arch := api.ReleaseArchitecture(namespace[separator+1:]); arch {
	case api.ReleaseArchitectureARM64, api.ReleaseArchitecturePPC64le, api.ReleaseArchitectureS390x, api.ReleaseArchitectureMULTI:
		return arch
	}
	return api.ReleaseArchitectureAMD64
}

// promotionTargetIncludesImage reports whether target promotes image by default: when
// additional_images promotes it under any name, or when it is neither optional nor excluded.
func promotionTargetIncludesImage(target api.PromotionTarget, image api.ProjectDirectoryImageBuildStepConfiguration) bool {
	for _, source := range target.AdditionalImages {
		if source == string(image.To) {
			return true
		}
	}
	if image.Optional {
		return false
	}
	excluded := sets.New[string](target.ExcludedImages...)
	return !excluded.Has(string(image.To)) && !excluded.Has(api.PromotionExcludeImageWildcard)
}

func ValidateOperator(ctx *configContext, config *api.ReleaseBuildConfiguration) []error {
	// validateOperator needs a method that maps `substitute.with` values to image links
	// to validate the value is meaningful in the context of the configuration
	linkForImage := func(image string) api.StepLink {
		return LinkForImage(image, config)
	}

	return validateOperator(ctx, config.Operator, linkForImage)
}

func LinkForImage(image string, config *api.ReleaseBuildConfiguration) api.StepLink {
	imageStream, name, _ := config.DependencyParts(api.StepDependency{Name: image}, nil)
	return api.LinkForImage(imageStream, name)
}

func validateOperator(ctx *configContext, input *api.OperatorStepConfiguration, linkForImage func(string) api.StepLink) []error {
	var validationErrors []error
	if err := ctx.addPipelineImage(api.PipelineImageStreamTagReferenceBundleSource, ""); err != nil {
		validationErrors = append(validationErrors, err)
	}
	for num, bundle := range input.Bundles {
		ctxN := ctx.AddField("bundles").addIndex(num)
		ctxImage := ctxN
		imageName := bundle.As
		if imageName == "" {
			imageName = api.BundleName(num)
		} else {
			ctxImage = ctxN.AddField("as")
		}
		if err := ctxImage.addPipelineImage(api.PipelineImageStreamTagReference(imageName), ""); err != nil {
			validationErrors = append(validationErrors, err)
		}
		if err := ctxImage.addPipelineImage(api.PipelineImageStreamTagReference(api.IndexName(imageName)), ""); err != nil {
			validationErrors = append(validationErrors, err)
		}
		if bundle.As == "" && bundle.BaseIndex != "" {
			validationErrors = append(validationErrors, ctxN.AddField("base_index").errorf("base_index requires 'as' to be set"))
		}
		if bundle.As == "" && bundle.SkipBuildingIndex {
			validationErrors = append(validationErrors, ctxN.AddField("skip_building_index").errorf("skip_building_index requires 'as' to be set"))
		}
		if bundle.As == "" && bundle.RunIfChanged != "" {
			validationErrors = append(validationErrors, ctxN.AddField("run_if_changed").errorf("run_if_changed requires 'as' to be set"))
		}
		if bundle.As == "" && bundle.SkipIfOnlyChanged != "" {
			validationErrors = append(validationErrors, ctxN.AddField("skip_if_only_changed").errorf("skip_if_only_changed requires 'as' to be set"))
		}
		if err := validateRunIfChangedExclusivity(
			runIfChangedField{"run_if_changed", bundle.RunIfChanged},
			runIfChangedField{"skip_if_only_changed", bundle.SkipIfOnlyChanged},
		); err != nil {
			validationErrors = append(validationErrors, ctxN.errorf("%s", err))
		}
		if bundle.UpdateGraph != "" {
			if bundle.BaseIndex == "" {
				validationErrors = append(validationErrors, ctxN.AddField("update_graph").errorf("update_graph requires base_index to be set"))
			}
			if bundle.UpdateGraph != api.IndexUpdateSemver && bundle.UpdateGraph != api.IndexUpdateSemverSkippatch && bundle.UpdateGraph != api.IndexUpdateReplaces {
				validationErrors = append(validationErrors, ctxN.AddField("update_graph").errorf("update_graph must be %s, %s, or %s", api.IndexUpdateSemver, api.IndexUpdateSemverSkippatch, api.IndexUpdateReplaces))
			}
		}
	}
	for num, sub := range input.Substitutions {
		ctxN := ctx.AddField("substitute").addIndex(num)

		if err := ValidateOperatorSubstitution(ctxN, sub, linkForImage); err != nil {
			validationErrors = append(validationErrors, err)
		}
	}
	return validationErrors
}

func ValidateOperatorSubstitution(ctx *configContext, sub api.PullSpecSubstitution, linkForImage func(string) api.StepLink) error {
	if sub.PullSpec == "" {
		return ctx.AddField("pullspec").errorf("must be set")
	}
	if sub.With == "" {
		return ctx.AddField("with").errorf("must be set")
	}

	if link := linkForImage(sub.With); link == nil {
		return ctx.AddField("with").errorf("could not resolve '%s' to an image involved in the config", sub.With)
	}

	return nil
}

func ValidateBaseImages(ctx *configContext, images map[string]api.ImageStreamTagReference) []error {
	ret := validateImageStreamTagReferenceMap("base_images", images)
	for name := range images {
		// There is no need to supply the ref here, as it will already be part of the image name when applicable
		if err := ctx.addKey(name).addPipelineImage(api.PipelineImageStreamTagReference(name), ""); err != nil {
			ret = append(ret, err)
		}
	}
	return ret
}

func validateBaseRPMImages(ctx *configContext, images map[string]api.ImageStreamTagReference) []error {
	ret := validateImageStreamTagReferenceMap("base_rpm_images", images)
	for name := range images {
		ctxN := ctx.addKey(name)
		// There is no need to supply the ref here, as it will already be part of the image name when applicable
		if err := ctxN.addPipelineImage(api.PipelineImageStreamTagReference(fmt.Sprintf("%s-without-rpms", name)), ""); err != nil {
			ret = append(ret, err)
		}
		if err := ctxN.addPipelineImage(api.PipelineImageStreamTagReference(name), ""); err != nil {
			ret = append(ret, err)
		}
	}
	return ret
}

func validateImageStreamTagReference(fieldRoot string, input api.ImageStreamTagReference) []error {
	var validationErrors []error

	if len(input.Tag) == 0 {
		validationErrors = append(validationErrors, fmt.Errorf("%s.tag: value required but not provided", fieldRoot))
	}

	return validationErrors
}

func validateImageStreamTagReferenceMap(fieldRoot string, input map[string]api.ImageStreamTagReference) []error {
	var validationErrors []error
	for k, v := range input {
		if k == "root" {
			validationErrors = append(validationErrors, fmt.Errorf("%s.%s can't be named 'root'", fieldRoot, k))
		}
		if k == string(api.PipelineImageStreamTagReferenceBundleSource) {
			validationErrors = append(validationErrors, fmt.Errorf("%s.%s: cannot be named %s", fieldRoot, k, api.PipelineImageStreamTagReferenceBundleSource))
		}
		if strings.HasPrefix(k, api.BundlePrefix) {
			validationErrors = append(validationErrors, fmt.Errorf("%s.%s: cannot begin with `%s`", fieldRoot, k, api.BundlePrefix))
		}
		if strings.HasPrefix(k, string(api.PipelineImageStreamTagReferenceIndexImage)) {
			validationErrors = append(validationErrors, fmt.Errorf("%s.%s: cannot begin with %s", fieldRoot, k, api.PipelineImageStreamTagReferenceIndexImage))
		}
		validationErrors = append(validationErrors, validateImageStreamTagReference(fmt.Sprintf("%s.%s", fieldRoot, k), v)...)
	}
	return validationErrors
}

var (
	openshiftWebhookForbiddingNamespaces = regexp.MustCompile("^kube|^openshift|^default$|^redhat")
	// openshift is on every cluster we do not need to create
	exceptions = sets.New[string]("openshift")
)

func validatePromotionConfiguration(fieldRoot string, input api.PromotionConfiguration, promotesOfficialImages, imageTargets bool, releaseTagConfiguration *api.ReleaseTagConfiguration, releases map[string]api.UnresolvedRelease) []error {
	var validationErrors []error

	thisFieldRoot := func(i int) string {
		return fmt.Sprintf("%s.to[%d]", fieldRoot, i)
	}
	targets := api.PromotionTargets(&input)
	for i, target := range targets {

		if len(target.Namespace) == 0 {
			validationErrors = append(validationErrors, fmt.Errorf("%s: no namespace defined", thisFieldRoot(i)))
		}

		if openshiftWebhookForbiddingNamespaces.MatchString(target.Namespace) && !exceptions.Has(target.Namespace) {
			validationErrors = append(validationErrors, fmt.Errorf("%s: cannot promote to namespace %s matching this regular expression: (^kube.*|^openshift.*|^default$|^redhat.*)", thisFieldRoot(i), target.Namespace))
		}

		if len(target.Name) == 0 && len(target.Tag) == 0 {
			validationErrors = append(validationErrors, fmt.Errorf("%s: no name or tag defined", thisFieldRoot(i)))
		}

		if len(target.Name) != 0 && len(target.Tag) != 0 {
			validationErrors = append(validationErrors, fmt.Errorf("%s: both name and tag defined", thisFieldRoot(i)))
		}

		if promotesOfficialImages && imageTargets {
			if _, ok := releases["latest"]; !ok && releaseTagConfiguration == nil {
				validationErrors = append(validationErrors, fmt.Errorf("importing the release stream is required to ensure the promoted images to the namespace %s can be integrated properly. Although it can be achieved by tag_specification or releases[\"latest\"], adding an e2e test is strongly suggested", target.Namespace))
			}
		}

		for j, other := range targets {
			if i == j {
				continue
			}

			if target.Namespace == other.Namespace {
				if target.Tag == other.Tag && target.Name == other.Name {

					validationErrors = append(validationErrors, fmt.Errorf("%s: promotes to the same target as %s", thisFieldRoot(i), thisFieldRoot(j)))
				}
			}
		}
	}
	return validationErrors
}

func validateReleaseTagConfiguration(fieldRoot string, input api.ReleaseTagConfiguration) []error {
	var validationErrors []error

	if len(input.Namespace) == 0 {
		validationErrors = append(validationErrors, fmt.Errorf("%s: no namespace defined", fieldRoot))
	}

	if len(input.Name) == 0 {
		validationErrors = append(validationErrors, fmt.Errorf("%s: no name defined", fieldRoot))
	}

	return validationErrors
}

func validateReleaseBuildConfiguration(input *api.ReleaseBuildConfiguration, org, repo string, mergedConfig bool) []error {
	var validationErrors []error

	// Third conjunct is a corner case, the config can e.g. promote its `src`
	if len(input.Tests) == 0 && len(input.Images.Items) == 0 && (input.PromotionConfiguration == nil || len(input.PromotionConfiguration.Targets) == 0) {
		validationErrors = append(validationErrors, errors.New("you must define at least one test or image build in 'tests' or 'images'"))
	}

	if len(input.RpmBuildLocation) != 0 && len(input.RpmBuildCommands) == 0 {
		validationErrors = append(validationErrors, errors.New("'rpm_build_location' defined but no 'rpm_build_commands' found"))
	}
	if len(input.RpmBuildLocationList) != 0 && len(input.RpmBuildCommandsList) == 0 {
		validationErrors = append(validationErrors, errors.New("'rpm_build_location_list' defined but no 'rpm_build_commands_list' found"))
	}

	if input.BaseRPMImages != nil && (len(input.RpmBuildCommands) == 0 && len(input.RpmBuildCommandsList) == 0) {
		validationErrors = append(validationErrors, errors.New("'base_rpm_images' defined but no 'rpm_build_commands' or 'rpm_build_commands_list' found"))
	}

	if org != "" && repo != "" {
		if input.CanonicalGoRepository != nil && *input.CanonicalGoRepository == fmt.Sprintf("github.com/%s/%s", org, repo) {
			validationErrors = append(validationErrors, errors.New("'canonical_go_repository' provides the default location, so is unnecessary"))
		}
	}

	// These fields are only to be set by ci-operator-configresolver when merging configs
	if !mergedConfig &&
		(len(input.BinaryBuildCommandsList) > 0 || len(input.TestBinaryBuildCommandsList) > 0 ||
			len(input.RpmBuildCommandsList) > 0 || len(input.RpmBuildLocationList) > 0) {
		validationErrors = append(validationErrors, errors.New("it is not permissible to directly set: ‘binary_build_commands_list’, ‘test_binary_build_commands_list’, ‘rpm_build_commands_list’, or ‘rpm_build_location_list’"))
	}

	validationErrors = append(validationErrors, validateResources("resources", input.Resources)...)
	return validationErrors
}

func validateResources(fieldRoot string, resources api.ResourceConfiguration) []error {
	var validationErrors []error
	if len(resources) == 0 {
		validationErrors = append(validationErrors, fmt.Errorf("'%s' should be specified to provide resource requests", fieldRoot))
	} else {
		if _, exists := resources["*"]; !exists {
			validationErrors = append(validationErrors, fmt.Errorf("'%s' must specify a blanket policy for '*'", fieldRoot))
		}
		for key := range resources {
			validationErrors = append(validationErrors, validateResourceRequirements(fmt.Sprintf("%s.%s", fieldRoot, key), resources[key])...)
		}
	}

	return validationErrors
}

func validateResourceRequirements(fieldRoot string, requirements api.ResourceRequirements) []error {
	var validationErrors []error

	validationErrors = append(validationErrors, validateResourceList(fmt.Sprintf("%s.limits", fieldRoot), requirements.Limits)...)
	validationErrors = append(validationErrors, validateResourceList(fmt.Sprintf("%s.requests", fieldRoot), requirements.Requests)...)

	if len(requirements.Requests) == 0 && len(requirements.Limits) == 0 {
		validationErrors = append(validationErrors, fmt.Errorf("'%s' should have at least one request or limit", fieldRoot))
	}

	return validationErrors
}

func validateResourceList(fieldRoot string, list api.ResourceList) []error {
	var validationErrors []error

	var numInvalid int
	for key := range list {
		switch key {
		case "cpu", "memory", "ephemeral-storage", api.ShmResource, api.NvidiaGPUResource:
			quantity, err := resource.ParseQuantity(list[key])
			if err != nil {
				validationErrors = append(validationErrors, fmt.Errorf("%s.%s: invalid quantity: %w", fieldRoot, key, err))
			} else {
				if quantity.IsZero() {
					validationErrors = append(validationErrors, fmt.Errorf("%s.%s: quantity cannot be zero", fieldRoot, key))
				}
				if quantity.Sign() == -1 {
					validationErrors = append(validationErrors, fmt.Errorf("%s.%s: quantity cannot be negative", fieldRoot, key))
				}
			}
			if key == api.ShmResource {
				maxSize := resource.MustParse("2G")
				if quantity.Cmp(maxSize) > 0 {
					validationErrors = append(validationErrors, fmt.Errorf("%s.%s: quantity cannot be greater than %v", fieldRoot, key, maxSize))
				}
			}
		case "devices.kubevirt.io/kvm":
			v := list[key]
			if v != "1" {
				validationErrors = append(validationErrors, fmt.Errorf("%s.%s: must be 1", fieldRoot, key))
			}
		default:
			numInvalid++
			validationErrors = append(validationErrors, fmt.Errorf("'%s' specifies an invalid key %s", fieldRoot, key))
		}
	}

	return validationErrors
}

func partOfImageStreamName(name string) error {
	// https://issues.redhat.com/browse/DPTP-2858
	if strings.Contains(name, ".") {
		return fmt.Errorf("must not contain '.'")
	}
	return nil
}

func Observer(observer api.Observer) []error {
	var errs []error
	fieldRoot := fmt.Sprintf("observer %q: ", observer.Name)
	if len(validation.IsDNS1123Subdomain(observer.Name)) != 0 {
		errs = append(errs, fmt.Errorf("%s.name is not a valid Kubernetes object identifier", fieldRoot))
	}
	if observer.Commands == "" {
		errs = append(errs, fmt.Errorf("%s.commands cannot be empty", fieldRoot))
	}
	errs = append(errs, validateResourceRequirements(fieldRoot+".resources", observer.Resources)...)
	// we're validating unresolved configuration outside of a full test config, so
	// we cannot know the releases that may or may not be contained in a config using
	// this observer in the future. This technically disallows users from using `from:`
	// to refer to an image from a release payload for an observer, but this should be
	// not of any real issue and will at least be obvious to the user on presubmit.
	errs = append(errs, validateFromAndFromImage(newContext("", nil, nil, nil), observer.From, observer.FromImage, nil, nil)...)
	return errs
}
