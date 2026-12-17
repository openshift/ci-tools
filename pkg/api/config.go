package api

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"k8s.io/utils/ptr"
	prowv1 "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
)

// SecretsStoreCSIDriverEnabled reports whether generated jobs should source their
// multi-stage credentials from Google Secret Manager via the Secrets Store CSI
// driver. An absent stanza or an unset field both mean enabled.
func (p *ProwgenOverrides) SecretsStoreCSIDriverEnabled() bool {
	if p == nil {
		return true
	}
	return ptr.Deref(p.EnableSecretsStoreCSIDriver, true)
}

// Default sets default values after loading but before validation
func (config *ReleaseBuildConfiguration) Default() {
	defLeases := func(l []StepLease) {
		for i := range l {
			if l[i].Count == 0 {
				l[i].Count = 1
			}
		}
	}
	def := func(s *LiteralTestStep) {
		defLeases(s.Leases)
	}
	defClusterClaim := func(c *ClusterClaim) {
		if c == nil {
			return
		}
		if c.Product == "" {
			c.Product = ReleaseProductOCP
		}
		if c.Architecture == "" {
			c.Architecture = ReleaseArchitectureAMD64
		}
		if c.Timeout == nil {
			c.Timeout = &prowv1.Duration{Duration: time.Hour}
		}
	}
	defTest := func(t *TestStepConfiguration) {
		defClusterClaim(t.ClusterClaim)
		if s := t.MultiStageTestConfigurationLiteral; s != nil {
			defLeases(s.Leases)
			for i := range s.Pre {
				def(&s.Pre[i])
			}
			for i := range s.Test {
				def(&s.Test[i])
			}
			for i := range s.Post {
				def(&s.Post[i])
			}
		}
	}
	for i := range config.RawSteps {
		if test := config.RawSteps[i].TestStepConfiguration; test != nil {
			defTest(test)
		}
	}
	for i := range config.Tests {
		defTest(&config.Tests[i])
	}
}

// ImageStreamFor guesses at the ImageStream that will hold a tag.
// We use this to decipher the user's intent when they provide a
// naked tag in configuration; we support such behavior in order to
// allow users a simpler workflow for the most common cases, like
// referring to `pipeline:src`. If they refer to an ambiguous image,
// however, they will get bad behavior and will need to specify an
// ImageStream as well, for instance release-initial:installer.
// We also return whether the stream is explicit or inferred.
func (config *ReleaseBuildConfiguration) ImageStreamFor(image string) (string, bool) {
	if config.IsPipelineImage(image) || config.BuildsImage(image) {
		return PipelineImageStream, true
	} else {
		return StableImageStream, false
	}
}

// DependencyParts returns the imageStream and tag name from a user-provided
// reference to an image in the test namespace. In situations where a user
// defines a cluster claim and wants to import the cluster claim's release, the
// user may provide a release name that conflicts with a release defined at the
// global config level (e.g. the `latest` release, or `stable` imagestream). To
// prevent conflicts, the name of the imagestream is modified based on the test
// name. ClaimRelease is used in this function to identify whether to override
// the imagestream provided by the user to use the cluster claim's imagestream.
func (config *ReleaseBuildConfiguration) DependencyParts(dependency StepDependency, claimRelease *ClaimRelease) (stream string, name string, explicit bool) {
	if !strings.Contains(dependency.Name, ":") {
		stream, explicit = config.ImageStreamFor(dependency.Name)
		name = dependency.Name
	} else {
		parts := strings.Split(dependency.Name, ":")
		stream = parts[0]
		name = parts[1]
		explicit = true
	}
	if claimRelease != nil {
		if stream == ReleaseImageStream && claimRelease.OverrideName == name {
			// handle release images like `release:latest`
			name = claimRelease.ReleaseName
		} else if stream == ReleaseStreamFor(claimRelease.OverrideName) {
			// handle images from release streams like `stable:cli`
			stream = ReleaseStreamFor(claimRelease.ReleaseName)
		}
	}
	return stream, name, explicit
}

// pipelineImageDependency returns the pipeline image tag a dependency name refers to,
// and whether that tag is a project image built by source (as opposed to a base image,
// a release image, or an image built by whichever config the dependency ends up in).
func pipelineImageDependency(source *ReleaseBuildConfiguration, dependency string) (PipelineImageStreamTagReference, bool) {
	name := dependency
	if idx := strings.Index(dependency, ":"); idx >= 0 {
		if dependency[:idx] != PipelineImageStream {
			return "", false
		}
		name = dependency[idx+1:]
	}
	if !source.BuildsImage(name) {
		return "", false
	}
	return PipelineImageStreamTagReference(name), true
}

// sourceRepositoryArtifact returns the well-known pipeline tag a reference names, when
// that tag is produced from the checkout of the configuration's own repository (the
// source image, its build root, and the binary/test-binary/RPM images built from it)
// rather than from an explicit image build. Those tags must be namespaced by ref just
// like project images when a test is injected from another repository, or the test
// would run in the wrong repository's checkout (or reference an image that is never
// built). Only tags the source configuration actually produces are returned, so a
// reference that merely shares a name with a built-in tag (e.g. an imported base image
// alias called "bin") is left alone.
func sourceRepositoryArtifact(source *ReleaseBuildConfiguration, reference string) (PipelineImageStreamTagReference, bool) {
	name, ok := pipelineTagName(reference)
	if !ok {
		return "", false
	}
	switch PipelineImageStreamTagReference(name) {
	case PipelineImageStreamTagReferenceSource:
		return PipelineImageStreamTagReference(name), true
	case PipelineImageStreamTagReferenceRoot:
		if sourceBuildRootForInjection(source) != nil {
			return PipelineImageStreamTagReference(name), true
		}
	case PipelineImageStreamTagReferenceBinaries:
		if sourceHasCommands(source.BinaryBuildCommands, source.BinaryBuildCommandsList) {
			return PipelineImageStreamTagReference(name), true
		}
	case PipelineImageStreamTagReferenceTestBinaries:
		if sourceHasCommands(source.TestBinaryBuildCommands, source.TestBinaryBuildCommandsList) {
			return PipelineImageStreamTagReference(name), true
		}
	case PipelineImageStreamTagReferenceRPMs:
		if sourceHasCommands(source.RpmBuildCommands, source.RpmBuildCommandsList) {
			return PipelineImageStreamTagReference(name), true
		}
	}
	return "", false
}

// pipelineTagName strips an optional "pipeline:" prefix from reference.
func pipelineTagName(reference string) (string, bool) {
	if idx := strings.Index(reference, ":"); idx >= 0 {
		if reference[:idx] != PipelineImageStream {
			return "", false
		}
		return reference[idx+1:], true
	}
	return reference, true
}

// sourceHasCommands reports whether the source configuration builds the corresponding
// artifact, either through its single-valued (primary ref) field or a list entry.
func sourceHasCommands(primary string, list []RefCommands) bool {
	return primary != "" || hasRefCommands(list, "")
}

// hasRefCommands reports whether list already has an entry for ref.
func hasRefCommands(list []RefCommands, ref string) bool {
	for _, entry := range list {
		if entry.Ref == ref {
			return true
		}
	}
	return false
}

// hasRefLocation reports whether list already has an entry for ref.
func hasRefLocation(list []RefLocation, ref string) bool {
	for _, entry := range list {
		if entry.Ref == ref {
			return true
		}
	}
	return false
}

// includeRefCommands carries the source configuration's build commands for the named
// built-in artifact over to result under ref, so that the namespaced artifact is
// actually produced.
func includeRefCommands(result, source *ReleaseBuildConfiguration, ref string, tag PipelineImageStreamTagReference) {
	switch tag {
	case PipelineImageStreamTagReferenceBinaries:
		if source.BinaryBuildCommands != "" && !hasRefCommands(result.BinaryBuildCommandsList, ref) {
			result.BinaryBuildCommandsList = append(result.BinaryBuildCommandsList, RefCommands{Ref: ref, Commands: source.BinaryBuildCommands})
		}
	case PipelineImageStreamTagReferenceTestBinaries:
		if source.TestBinaryBuildCommands != "" && !hasRefCommands(result.TestBinaryBuildCommandsList, ref) {
			result.TestBinaryBuildCommandsList = append(result.TestBinaryBuildCommandsList, RefCommands{Ref: ref, Commands: source.TestBinaryBuildCommands})
		}
	case PipelineImageStreamTagReferenceRPMs:
		if source.RpmBuildCommands == "" || hasRefCommands(result.RpmBuildCommandsList, ref) {
			return
		}
		result.RpmBuildCommandsList = append(result.RpmBuildCommandsList, RefCommands{Ref: ref, Commands: source.RpmBuildCommands})
		if source.RpmBuildLocation != "" && !hasRefLocation(result.RpmBuildLocationList, ref) {
			result.RpmBuildLocationList = append(result.RpmBuildLocationList, RefLocation{Ref: ref, Location: source.RpmBuildLocation})
		}
		// RPMs are built from bin when binary build commands are available, so carry
		// those over too to reproduce the source build.
		includeRefCommands(result, source, ref, PipelineImageStreamTagReferenceBinaries)
	}
}

// includeSourceAlias carries an imported image alias that a needed image depends on
// over into result. Aliases are imports, not builds of the source repository, so they
// keep their name; the configuration is namespaced by ref only for things it builds.
func includeSourceAlias(result, source *ReleaseBuildConfiguration, alias string) error {
	if baseImage, ok := source.BaseImages[alias]; ok {
		if existing, exists := result.BaseImages[alias]; exists && existing != baseImage {
			return fmt.Errorf("conflicting base_images: %s", alias)
		}
		if result.BaseImages == nil {
			result.BaseImages = map[string]ImageStreamTagReference{}
		}
		result.BaseImages[alias] = baseImage
		return nil
	}
	if externalImage, ok := source.ExternalImages[alias]; ok {
		if existing, exists := result.ExternalImages[alias]; exists && existing != externalImage {
			return fmt.Errorf("conflicting external_images: %s", alias)
		}
		if result.ExternalImages == nil {
			result.ExternalImages = map[string]ExternalImage{}
		}
		result.ExternalImages[alias] = externalImage
		return nil
	}
	if baseRPMImage, ok := source.BaseRPMImages[alias]; ok {
		if existing, exists := result.BaseRPMImages[alias]; exists && existing != baseRPMImage {
			return fmt.Errorf("conflicting base_rpm_images: %s", alias)
		}
		if result.BaseRPMImages == nil {
			result.BaseRPMImages = map[string]ImageStreamTagReference{}
		}
		result.BaseRPMImages[alias] = baseRPMImage
	}
	return nil
}

// testImageReferences collects the images referenced anywhere in a test's expanded
// (literal_steps) form: the names of its dependencies, and the `from` image each step
// or observer runs in. Callers are responsible for resolving the test's workflow,
// chains and references first: a reference declared inside a referenced step is
// invisible here otherwise, since it does not exist yet in the test's own steps.
func testImageReferences(test *TestStepConfiguration) []string {
	var refs []string
	literal := test.MultiStageTestConfigurationLiteral
	if literal == nil {
		return refs
	}
	for _, steps := range [][]LiteralTestStep{literal.Pre, literal.Test, literal.Post} {
		for _, step := range steps {
			for _, dep := range step.Dependencies {
				refs = append(refs, dep.Name)
			}
			if step.From != "" {
				refs = append(refs, step.From)
			}
		}
	}
	for _, observer := range literal.Observers {
		if observer.From != "" {
			refs = append(refs, observer.From)
		}
	}
	return refs
}

// imageParentNames returns the names of the pipeline images an image build pulls
// from: its `from` image, if set, and any `inputs` image used to populate its
// build context.
func imageParentNames(image *ProjectDirectoryImageBuildStepConfiguration) []string {
	var names []string
	if image.From != "" {
		names = append(names, string(image.From))
	}
	for name := range image.Inputs {
		names = append(names, name)
	}
	return names
}

// renameSourceParent determines the name a project image build's parent (its `from`
// field or an `inputs` key) should carry in the copied, namespaced image, bringing in
// whatever additional source configuration that parent needs to build under that name:
//
//   - A parent that is itself one of the namespaced images is renamed to match it.
//   - A parent that is an imported image alias (base, base RPM, or external) is left
//     unchanged, and its definition is carried over into result, so the alias, not a
//     namespaced copy, is what is available to build from.
//   - A parent produced from source's binary, test-binary, or RPM build commands is
//     namespaced like the other images, and those commands are carried over under the
//     same ref so that the namespaced artifact actually gets built.
//   - Any other parent (e.g. "src", which is namespaced automatically once its
//     repository is checked out as an extra ref) is namespaced like the other images.
func renameSourceParent(result, source *ReleaseBuildConfiguration, renamed map[PipelineImageStreamTagReference]PipelineImageStreamTagReference, ref, parent string) (string, error) {
	if newName, ok := renamed[PipelineImageStreamTagReference(parent)]; ok {
		return string(newName), nil
	}
	if source.IsBaseImage(parent) {
		if err := includeSourceAlias(result, source, parent); err != nil {
			return "", err
		}
		return parent, nil
	}
	includeRefCommands(result, source, ref, PipelineImageStreamTagReference(parent))
	return fmt.Sprintf("%s-%s", parent, ref), nil
}

// sourceBuildRootForInjection returns source's own build root, in whichever form the
// configuration expresses it.
func sourceBuildRootForInjection(source *ReleaseBuildConfiguration) *BuildRootImageConfiguration {
	if source.BuildRootImage != nil {
		return source.BuildRootImage
	}
	if buildRoot, ok := source.BuildRootImages[""]; ok {
		return &buildRoot
	}
	return nil
}

// findImage returns the image in config that produces to, if any.
func findImage(config *ReleaseBuildConfiguration, to PipelineImageStreamTagReference) (ProjectDirectoryImageBuildStepConfiguration, bool) {
	for i := range config.Images.Items {
		if config.Images.Items[i].To == to {
			return config.Images.Items[i], true
		}
	}
	return ProjectDirectoryImageBuildStepConfiguration{}, false
}

// sameImageDefinition reports whether a and b describe the same build, ignoring the
// pipeline-only marker.
func sameImageDefinition(a, b ProjectDirectoryImageBuildStepConfiguration) bool {
	a.PipelineOnly = false
	b.PipelineOnly = false
	return reflect.DeepEqual(a, b)
}

// includeInjectedTestSourceImages copies any project-built pipeline images, and the
// well-known artifacts of the source repository's own checkout (src, root, bin,
// test-bin, rpms), that the injected test references (in a dependency name or a
// step/observer `from`) from source into result, transitively following `from` and
// `inputs`, so that the images are actually built and the "no base image import,
// project image build, or bundle image build is configured to provide this dependency"
// error is not raised for them at validation time.
//
// The images and artifacts are namespaced with the source repository's "org.repo" ref,
// matching the convention used elsewhere (see
// registry/server.ResolveAndMergeConfigsAndInjectTest) for images that must be built
// from a repository other than the base config's own checkout. The source repository's
// build root and build commands are carried over under that ref so that its checkout
// and build outputs can actually be produced. Carried images are marked pipeline-only:
// they satisfy the injected test but are deliberately not tagged into the stable
// stream, where they would collide with output built from the base configuration. The
// injected test's references are rewritten to point at the namespaced images. Callers
// are responsible for ensuring that repository is actually checked out (as an extra
// ref) wherever this configuration is ultimately run, or the added images will fail to
// build.
func includeInjectedTestSourceImages(result, source *ReleaseBuildConfiguration, test *TestStepConfiguration) error {
	references := testImageReferences(test)
	needed := map[PipelineImageStreamTagReference]bool{}
	queue := append([]string(nil), references...)
	for len(queue) > 0 {
		dependency := queue[0]
		queue = queue[1:]
		name, ok := pipelineImageDependency(source, dependency)
		if !ok || needed[name] {
			continue
		}
		needed[name] = true
		for i := range source.Images.Items {
			if source.Images.Items[i].To == name {
				queue = append(queue, imageParentNames(&source.Images.Items[i])...)
			}
		}
	}

	sourceArtifacts := map[PipelineImageStreamTagReference]bool{}
	for _, reference := range references {
		if tag, ok := sourceRepositoryArtifact(source, reference); ok {
			sourceArtifacts[tag] = true
		}
	}
	if len(needed) == 0 && len(sourceArtifacts) == 0 {
		return nil
	}

	ref := fmt.Sprintf("%s.%s", source.Metadata.Org, source.Metadata.Repo)
	renamed := map[PipelineImageStreamTagReference]PipelineImageStreamTagReference{}
	for name := range needed {
		renamed[name] = PipelineImageStreamTagReference(fmt.Sprintf("%s-%s", name, ref))
	}

	// The source image and the images built from it are built in the source
	// repository's build root, so carry that over under the same ref.
	if buildRoot := sourceBuildRootForInjection(source); buildRoot != nil {
		if result.BuildRootImages == nil {
			result.BuildRootImages = map[string]BuildRootImageConfiguration{}
		}
		result.BuildRootImages[ref] = *buildRoot.DeepCopy()
	}
	for tag := range sourceArtifacts {
		includeRefCommands(result, source, ref, tag)
	}

	for i := range source.Images.Items {
		newTo, ok := renamed[source.Images.Items[i].To]
		if !ok {
			continue
		}
		image := source.Images.Items[i]
		image.To = newTo
		if image.From != "" {
			newFrom, err := renameSourceParent(result, source, renamed, ref, string(image.From))
			if err != nil {
				return err
			}
			image.From = PipelineImageStreamTagReference(newFrom)
		}
		if len(image.Inputs) > 0 {
			newInputs := make(map[string]ImageBuildInputs, len(image.Inputs))
			for name, input := range image.Inputs {
				newName, err := renameSourceParent(result, source, renamed, ref, name)
				if err != nil {
					return err
				}
				newInputs[newName] = input
			}
			image.Inputs = newInputs
		}
		image.Ref = ref
		image.PipelineOnly = true
		// The merged configuration may already build this namespaced image, e.g. when
		// the injected test's repository is also a ref under test. Reuse that build
		// instead of emitting a duplicate.
		if existing, found := findImage(result, newTo); found {
			if !sameImageDefinition(existing, image) {
				return fmt.Errorf("image %q is already built by the merged configuration with a different definition", newTo)
			}
			continue
		}
		result.Images.Items = append(result.Images.Items, image)
	}

	renameReference := func(reference string) string {
		if tag, ok := sourceRepositoryArtifact(source, reference); ok {
			return fmt.Sprintf("%s:%s-%s", PipelineImageStream, tag, ref)
		}
		name, ok := pipelineImageDependency(source, reference)
		if !ok {
			return reference
		}
		newName, ok := renamed[name]
		if !ok {
			return reference
		}
		return fmt.Sprintf("%s:%s", PipelineImageStream, newName)
	}
	literal := test.MultiStageTestConfigurationLiteral
	if literal == nil {
		return nil
	}
	for _, steps := range [][]LiteralTestStep{literal.Pre, literal.Test, literal.Post} {
		for i := range steps {
			if steps[i].From != "" {
				steps[i].From = renameReference(steps[i].From)
			}
			for j := range steps[i].Dependencies {
				steps[i].Dependencies[j].Name = renameReference(steps[i].Dependencies[j].Name)
			}
		}
	}
	for i := range literal.Observers {
		if literal.Observers[i].From != "" {
			literal.Observers[i].From = renameReference(literal.Observers[i].From)
		}
	}
	return nil
}

// WithPresubmitFrom returns a new configuration, where a selected test from the source
// configuration is injected into the base configuration, together with all elements from
// the source configuration that are potentially necessary to allow that test to function
// in the context of the base configuration. The intended use case is to inject the test
// definition of a "release job" (informing/blocking) into a component ci-operator config
// to allow dynamically executing any such job on any component PR, without the need to
// clutter each individual component ci-operator config.
//
// WARNING: This code is currently experimental and should not be used outside of the
// "release jobs on PRs" effort
// TODO: handle the presubmit/periodic better, extract code etc.
//
// resolve is used to expand the selected test's workflow, chains and references before
// its dependencies are examined: a dependency declared inside a referenced step is not
// visible otherwise, since it does not exist yet in the test's own (unresolved) steps.
func (config *ReleaseBuildConfiguration) WithPresubmitFrom(source *ReleaseBuildConfiguration, test string, resolve func(ReleaseBuildConfiguration) (ReleaseBuildConfiguration, error)) (*ReleaseBuildConfiguration, error) {
	var result ReleaseBuildConfiguration
	config.DeepCopyInto(&result)

	for name, isTagRef := range source.BaseImages {
		// TODO: handle conflicts better
		if destIsTagRef, ok := result.BaseImages[name]; ok && isTagRef != destIsTagRef {
			return nil, fmt.Errorf("conflicting base_images: %s", name)
		}
		if result.BaseImages == nil {
			result.BaseImages = map[string]ImageStreamTagReference{}
		}
		result.BaseImages[name] = isTagRef
	}

	var hasLatestRelease bool
	if result.Releases != nil {
		_, hasLatestRelease = result.Releases[LatestReleaseName]
	}

	for name, release := range source.Releases {
		if name == LatestReleaseName && (result.ReleaseTagConfiguration != nil || hasLatestRelease) {
			continue
		}
		if result.Releases == nil {
			result.Releases = map[string]UnresolvedRelease{}
		}
		result.Releases[name] = release
	}

	// TODO: handle resources, likely needs to be union, with max(config, source) on conflicts

	// The source configuration governs how the injected test runs, so carry over the
	// prowgen options that affect the generated pod spec. Configs assembled by the
	// resolver's merge endpoint start from an empty base, and would otherwise lose the
	// stanza entirely and be generated without GSM/CSI support.
	if source.Prowgen != nil && source.Prowgen.EnableSecretsStoreCSIDriver != nil {
		if result.Prowgen == nil {
			result.Prowgen = &ProwgenOverrides{}
		}
		result.Prowgen.EnableSecretsStoreCSIDriver = source.Prowgen.EnableSecretsStoreCSIDriver
	}

	var found bool
	for i := range source.Tests {
		if source.Tests[i].As == test {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("test '%s' not found in source configuration", test)
	}

	// Resolve a deep copy restricted to the selected test. The resolver takes the
	// configuration by value, but its nested tests are still shared with source, and the
	// real resolver (registry.ResolveConfig) mutates them (e.g. propagating a test's
	// architecture onto its MultiStageTestConfiguration); source may be a shared/cached
	// config (see configAgent.GetMatchingConfig) read concurrently by other requests.
	// Restricting to the selected test also keeps an unrelated, unresolvable test in
	// source from breaking the injection.
	toResolve := *source.DeepCopy()
	for i := range toResolve.Tests {
		if toResolve.Tests[i].As == test {
			toResolve.Tests = []TestStepConfiguration{toResolve.Tests[i]}
			break
		}
	}
	resolvedSource, err := resolve(toResolve)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve source configuration to determine test %q's dependencies: %w", test, err)
	}
	for i := range resolvedSource.Tests {
		if resolvedSource.Tests[i].As == test {
			// Deep-copy: MultiStageTestConfigurationLiteral holds slices that
			// includeInjectedTestSourceImages rewrites in place below. A shallow copy would
			// alias that state with source, which may be a shared/cached config (see
			// configAgent.GetMatchingConfig) read concurrently by other requests.
			test := *resolvedSource.Tests[i].DeepCopy()
			test.Interval = nil
			test.Cron = nil
			test.MinimumInterval = nil
			test.Postsubmit = false
			if err := includeInjectedTestSourceImages(&result, source, &test); err != nil {
				return nil, fmt.Errorf("failed to inject test %q: %w", test.As, err)
			}
			result.Tests = []TestStepConfiguration{test}

			return &result, nil
		}
	}
	return nil, fmt.Errorf("test '%s' not found in resolved source configuration", test)
}
