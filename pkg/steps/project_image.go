package steps

import (
	"context"
	"encoding/json"
	"fmt"
	"path"

	"github.com/sirupsen/logrus"

	coreapi "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	buildapi "github.com/openshift/api/build/v1"
	"github.com/openshift/api/image/docker10"
	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/kubernetes"
	"github.com/openshift/ci-tools/pkg/metrics"
	"github.com/openshift/ci-tools/pkg/results"
	"github.com/openshift/ci-tools/pkg/steps/utils"
)

type projectDirectoryImageBuildStep struct {
	config             api.ProjectDirectoryImageBuildStepConfiguration
	releaseBuildConfig *api.ReleaseBuildConfiguration
	resources          api.ResourceConfiguration
	client             BuildClient
	podClient          kubernetes.PodClient
	jobSpec            *api.JobSpec
	pullSecret         *coreapi.Secret
	multiArch          bool
	architectures      sets.Set[string]
	metricsAgent       *metrics.MetricsAgent
}

func (s *projectDirectoryImageBuildStep) Inputs() (api.InputDefinition, error) {
	return nil, nil
}

func (s *projectDirectoryImageBuildStep) Validate() error { return nil }

func (s *projectDirectoryImageBuildStep) Run(ctx context.Context) error {
	return results.ForReason("building_project_image").ForError(s.run(ctx))
}

func (s *projectDirectoryImageBuildStep) run(ctx context.Context) error {
	_, images, err := imagesFor(s.config, func(tag string) (string, error) {
		return getWorkingDir(s.client, tag, s.jobSpec.Namespace())
	}, s.releaseBuildConfig.IsBundleImage)
	if err != nil {
		return err
	}
	build := buildFromSource(
		s.jobSpec, s.config.From, s.config.To,
		buildapi.BuildSource{
			Type:       buildapi.BuildSourceImage,
			Dockerfile: s.config.DockerfileLiteral,
			Images:     images,
		},
		s.config.DockerfilePath,
		s.resources,
		s.pullSecret,
		s.config.BuildArgs,
		s.config.Ref,
	)

	// Bundle images are non multi-arch by design. No manifest list is needed. Here we spawn a single build.
	// The build must still run on a node whose architecture can resolve its manifest-listed inputs —
	// see pinBuildToSingleArchNode. Images restricted to a node_architecture do not break this: the
	// bundle image step resolves amd64 itself, which propagates amd64 to the pipeline:src it consumes.
	if s.config.IsBundleImage() {
		pinBuildToSingleArchNode(build)
		return handleBuild(ctx, s.client, s.podClient, *build)
	}

	// Images restricted to one node_architecture are built as a plain single-architecture image
	// written directly to the canonical pipeline tag, like bundle images, instead of a one-entry
	// manifest list. For 4.11+ releases the release assembly runs "oc adm release new
	// --keep-manifest-list", and oc then extracts release manifests from manifest lists through a
	// linux/amd64 platform filter (openshift/oc pkg/cli/admin/release/new.go), which rejects a list
	// without an amd64 entry; plain images are not filtered.
	if s.config.NodeArchitecture != "" {
		pinBuildToNodeArchitecture(build, s.config.NodeArchitecture)
		s.metricsAgent.AddNodeWorkload(ctx, build.Namespace, fmt.Sprintf("%s-build", build.Name), build.Name, s.podClient)
		err := handleBuild(ctx, s.client, s.podClient, *build)
		s.metricsAgent.RemoveNodeWorkload(build.Name)
		s.metricsAgent.Record(metrics.NewBuildEvent(build.Name, build.Namespace, build.Spec.Output.To.Name))
		return err
	}

	return handleBuilds(ctx, s.client, s.podClient, *build, s.metricsAgent, newImageBuildOptions(s.architectures.UnsortedList()))
}

type workingDir func(tag string) (string, error)
type isBundleImage func(tag string) bool

func imagesFor(config api.ProjectDirectoryImageBuildStepConfiguration, workingDir workingDir, isBundleImage isBundleImage) (api.PipelineImageStreamTagReference, []buildapi.ImageSource, error) {
	images := buildInputsFromStep(config.Inputs)
	var sourceTag string
	var contextDir string
	if isBundleImage(string(config.To)) {
		// use the operator bundle source for bundle images
		sourceTag = string(api.PipelineImageStreamTagReferenceBundleSource)
		contextDir = config.ContextDir
	} else if api.IsIndexImage(string(config.To)) {
		// use the index source for index images
		sourceTag = string(api.IndexGeneratorName(config.To))
	} else {
		// default to using the normal pipeline source image
		sourceTag = string(api.PipelineImageStreamTagReferenceSource)
		contextDir = config.ContextDir
	}
	if config.Ref != "" {
		sourceTag = fmt.Sprintf("%s-%s", sourceTag, config.Ref)
	}
	if _, overwritten := config.Inputs[sourceTag]; !overwritten {
		// if the user has not overwritten the source, we need to make sure it's mounted in
		source := fmt.Sprintf("%s:%s", api.PipelineImageStream, sourceTag)
		baseDir, err := workingDir(source)
		if err != nil {
			return "", nil, fmt.Errorf("failed to get workingDir: %w", err)
		}
		images = append(images, buildapi.ImageSource{
			From: coreapi.ObjectReference{
				Kind: "ImageStreamTag",
				Name: source,
			},
			Paths: []buildapi.ImageSourcePath{{
				SourcePath:     fmt.Sprintf("%s/.", path.Join(baseDir, contextDir)),
				DestinationDir: ".",
			}},
		})
	}
	return api.PipelineImageStreamTagReference(sourceTag), images, nil
}

func getWorkingDir(client ctrlruntimeclient.Client, source, namespace string) (string, error) {
	ist := &imagev1.ImageStreamTag{}
	if err := client.Get(context.TODO(), ctrlruntimeclient.ObjectKey{Namespace: namespace, Name: source}, ist); err != nil {
		return "", fmt.Errorf("could not fetch source ImageStreamTag: %w", err)
	}
	image := ist.Image

	// If the image contains a manifest list, the docker metadata are empty. Instead
	// we need to grab the metadata from one of the images in manifest list.
	if len(ist.Image.DockerImageManifests) > 0 {
		img := &imagev1.Image{}
		if err := client.Get(context.TODO(), ctrlruntimeclient.ObjectKey{Name: ist.Image.DockerImageManifests[0].Digest}, img); err != nil {
			return "", fmt.Errorf("could not fetch source ImageStreamTag: %w", err)
		}
		image = *img
	}

	metadata := &docker10.DockerImage{}
	if len(image.DockerImageMetadata.Raw) == 0 {
		return "", fmt.Errorf("could not fetch Docker image metadata for ImageStreamTag %s", source)
	}
	if err := json.Unmarshal(image.DockerImageMetadata.Raw, metadata); err != nil {
		return "", fmt.Errorf("malformed Docker image metadata on ImageStreamTag: %w", err)
	}
	return metadata.Config.WorkingDir, nil
}

func (s *projectDirectoryImageBuildStep) Requires() []api.StepLink {
	source := string(api.PipelineImageStreamTagReferenceSource)
	bundleSource := string(api.PipelineImageStreamTagReferenceBundleSource)
	indexOutput := string(s.config.To)
	if s.config.Ref != "" {
		source = fmt.Sprintf("%s-%s", source, s.config.Ref)
		bundleSource = fmt.Sprintf("%s-%s", bundleSource, s.config.Ref)
		indexOutput = fmt.Sprintf("%s-%s", indexOutput, s.config.Ref)
	}
	links := []api.StepLink{
		api.InternalImageLink(api.PipelineImageStreamTagReference(source)),
	}
	if len(s.config.From) > 0 {
		links = append(links, api.InternalImageLink(s.config.From))
	}
	if s.releaseBuildConfig.IsBundleImage(string(s.config.To)) {
		links = append(links, api.InternalImageLink(api.PipelineImageStreamTagReference(bundleSource)))
	}
	if api.IsIndexImage(string(s.config.To)) {
		links = append(links, api.InternalImageLink(api.IndexGeneratorName(api.PipelineImageStreamTagReference(indexOutput))))
	}
	for name := range s.config.Inputs {
		links = append(links, api.InternalImageLink(api.PipelineImageStreamTagReference(name), api.StepLinkWithUnsatisfiableErrorMessage(fmt.Sprintf("%q is neither an imported nor a built image", name))))
	}
	return links
}

func (s *projectDirectoryImageBuildStep) Creates() []api.StepLink {
	return []api.StepLink{api.InternalImageLink(s.config.To)}
}

func (s *projectDirectoryImageBuildStep) Provides() api.ParameterMap {
	if len(s.config.To) == 0 {
		return nil
	}
	return api.ParameterMap{
		utils.PipelineImageEnvFor(s.config.To): func() (any, error) {
			return utils.ImageDigestFor(s.client, s.jobSpec.Namespace, api.PipelineImageStream, string(s.config.To))()
		},
	}
}

func (s *projectDirectoryImageBuildStep) Name() string { return s.config.TargetName() }

func (s *projectDirectoryImageBuildStep) Description() string {
	return fmt.Sprintf("Build image %s from the repository", s.config.To)
}

func (s *projectDirectoryImageBuildStep) Objects() []ctrlruntimeclient.Object {
	return s.client.Objects()
}

// ResolveMultiArch returns the architectures the image is built for. An image with a
// node_architecture is built only for that architecture; otherwise amd64 is always included and
// architecture capabilities, the legacy multi_arch field and architectures added by dependent
// steps are additive.
func (s *projectDirectoryImageBuildStep) ResolveMultiArch() sets.Set[string] {
	if s.config.NodeArchitecture != "" {
		return sets.New[string](string(s.config.NodeArchitecture))
	}
	s.architectures.Insert(string(api.NodeArchitectureAMD64))
	s.architectures.Insert(s.config.ArchitectureCapabilities()...)

	// TODO: deprecated when the multi_arch field is removed from the configuration
	if s.multiArch {
		s.architectures.Insert(s.client.NodeArchitectures()...)
	}
	return s.architectures
}

// AddArchitectures adds architectures required by dependent steps. It ignores them for an image
// with a node_architecture, which is only ever built for that architecture, and logs each other
// architecture requested at debug level: dependent steps commonly only pass the image to a
// cluster of its architecture rather than run it themselves.
func (s *projectDirectoryImageBuildStep) AddArchitectures(archs []string) {
	if s.config.NodeArchitecture == "" {
		s.architectures.Insert(archs...)
		return
	}
	for _, arch := range archs {
		if arch != string(s.config.NodeArchitecture) {
			logrus.WithFields(logrus.Fields{"image": s.config.To, "node_architecture": s.config.NodeArchitecture, "requested": arch}).
				Debug("Not adding an architecture requested by dependent steps to an image restricted to its node_architecture")
		}
	}
}

func ProjectDirectoryImageBuildStep(
	config api.ProjectDirectoryImageBuildStepConfiguration,
	releaseBuildConfig *api.ReleaseBuildConfiguration,
	resources api.ResourceConfiguration,
	buildClient BuildClient,
	podClient kubernetes.PodClient,
	jobSpec *api.JobSpec,
	pullSecret *coreapi.Secret,
	metricsAgent *metrics.MetricsAgent,
) api.Step {
	return &projectDirectoryImageBuildStep{
		config:             config,
		releaseBuildConfig: releaseBuildConfig,
		resources:          resources,
		client:             buildClient,
		podClient:          podClient,
		jobSpec:            jobSpec,
		pullSecret:         pullSecret,
		multiArch:          config.MultiArch,
		architectures:      sets.New[string](),
		metricsAgent:       metricsAgent,
	}
}
