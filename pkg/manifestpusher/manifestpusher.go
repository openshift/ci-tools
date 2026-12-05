package manifestpusher

import (
	"context"
	"fmt"
	"strings"

	"github.com/estesp/manifest-tool/v2/pkg/registry"
	"github.com/estesp/manifest-tool/v2/pkg/types"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	buildv1 "github.com/openshift/api/build/v1"
	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/util"
)

const (
	nodeArchitectureLabel = "kubernetes.io/arch"
)

type ManifestPusher interface {
	PushImageWithManifest(builds []buildv1.Build, targetImageRef string) error
}

func NewManifestPusher(logger *logrus.Entry, registryURL string, dockercfgPath string, client ctrlruntimeclient.Client) ManifestPusher {
	return &manifestPusher{
		logger:        logger,
		registryURL:   registryURL,
		dockercfgPath: dockercfgPath,
		client:        client,
	}
}

type manifestPusher struct {
	logger        *logrus.Entry
	registryURL   string
	dockercfgPath string
	client        ctrlruntimeclient.Client
}

// PushImageWithManifest pushes one manifest list at targetImageRef. The list contains one
// entry per architecture that has a completed build for that tag, using the build's image digest.
func (m manifestPusher) PushImageWithManifest(builds []buildv1.Build, targetImageRef string) error {
	srcImages, err := m.manifestEntries(builds, targetImageRef)
	if err != nil {
		return err
	}
	digest, _, err := registry.PushManifestList(
		"", // username: we don't we use basic auth
		"", // password:             "
		types.YAMLInput{Image: fmt.Sprintf("%s/%s", m.registryURL, targetImageRef), Manifests: srcImages},
		false,        // --ignore-missing. We don't want to ignore missing images.
		true,         // --insecure to allow pushing to the local registry.
		false,        // --plain-http is false by default in manifest-tool. False for the OpenShift registry.
		types.Docker, // we only need docker type manifest.
		m.dockercfgPath,
	)
	if err != nil {
		return err
	}
	m.logger.WithField("digest", digest).Infof("Image %s created", targetImageRef)
	return nil
}

// manifestEntries returns the manifest list for targetImageRef. Entries come from the builds
// this process ran and from every completed per-arch build in the namespace, preferring each
// build's image digest. Architectures that have no completed build are kept from the existing
// ImageStreamTag.
func (m manifestPusher) manifestEntries(builds []buildv1.Build, targetImageRef string) ([]types.ManifestEntry, error) {
	namespace, imageStreamTagName, err := splitImageStreamTagRef(targetImageRef)
	if err != nil {
		return nil, err
	}
	ref, err := util.ParseImageStreamTagReference(imageStreamTagName)
	if err != nil {
		return nil, fmt.Errorf("invalid target image stream tag %q: %w", imageStreamTagName, err)
	}

	entriesByArch := map[string]types.ManifestEntry{}
	m.addBuildEntries(entriesByArch, namespace, ref.Name, builds)

	finished, err := m.finishedArchBuilds(namespace, ref.Name, ref.Tag)
	if err != nil {
		return nil, err
	}
	m.addBuildEntries(entriesByArch, namespace, ref.Name, finished)

	if err := m.addExistingManifestEntries(entriesByArch, namespace, imageStreamTagName, targetImageRef); err != nil {
		return nil, err
	}
	entries := make([]types.ManifestEntry, 0, len(entriesByArch))
	for _, entry := range entriesByArch {
		entries = append(entries, entry)
	}
	return entries, nil
}

// addBuildEntries records one manifest entry per build architecture. A later build for the
// same architecture replaces the earlier entry.
func (m manifestPusher) addBuildEntries(entriesByArch map[string]types.ManifestEntry, namespace, imageStream string, builds []buildv1.Build) {
	for _, build := range builds {
		if build.Spec.Output.To == nil {
			continue
		}
		arch := build.Spec.NodeSelector[nodeArchitectureLabel]
		if arch == "" {
			continue
		}
		entriesByArch[arch] = m.entryForBuild(namespace, imageStream, build)
	}
}

// entryForBuild returns a manifest entry for build. The image reference is the output
// digest recorded on the build when that digest is set.
func (m manifestPusher) entryForBuild(namespace, imageStream string, build buildv1.Build) types.ManifestEntry {
	outputNamespace := namespace
	outputName := ""
	if build.Spec.Output.To != nil {
		if build.Spec.Output.To.Namespace != "" {
			outputNamespace = build.Spec.Output.To.Namespace
		}
		outputName = build.Spec.Output.To.Name
	}
	digest := ""
	if build.Status.Output.To != nil {
		digest = build.Status.Output.To.ImageDigest
	}
	return types.ManifestEntry{
		Image: imageReference(m.registryURL, outputNamespace, imageStream, outputName, digest),
		Platform: ocispec.Platform{
			OS:           "linux",
			Architecture: build.Spec.NodeSelector[nodeArchitectureLabel],
		},
	}
}

// finishedArchBuilds returns completed builds in namespace whose output tag is
// imageStream:tag-arch and whose node architecture is that same arch.
func (m manifestPusher) finishedArchBuilds(namespace, imageStream, tag string) ([]buildv1.Build, error) {
	listed := &buildv1.BuildList{}
	if err := m.client.List(context.Background(), listed, ctrlruntimeclient.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list builds in namespace %s: %w", namespace, err)
	}
	finished := make([]buildv1.Build, 0, len(listed.Items))
	for _, build := range listed.Items {
		if !finishedBuildForTag(build, imageStream, tag) {
			continue
		}
		finished = append(finished, build)
	}
	return finished, nil
}

// finishedBuildForTag reports whether build completed and published imageStream:tag for its node architecture.
func finishedBuildForTag(build buildv1.Build, imageStream, tag string) bool {
	if build.Status.Phase != buildv1.BuildPhaseComplete || build.Spec.Output.To == nil {
		return false
	}
	arch := build.Spec.NodeSelector[nodeArchitectureLabel]
	if arch == "" {
		return false
	}
	return build.Spec.Output.To.Name == fmt.Sprintf("%s:%s-%s", imageStream, tag, arch)
}

// addExistingManifestEntries keeps manifest-list entries for architectures that have no completed build.
func (m manifestPusher) addExistingManifestEntries(entriesByArch map[string]types.ManifestEntry, namespace, imageStreamTagName, targetImageRef string) error {
	ist := &imagev1.ImageStreamTag{}
	if err := m.client.Get(context.Background(), ctrlruntimeclient.ObjectKey{Namespace: namespace, Name: imageStreamTagName}, ist); err != nil {
		if kerrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get ImageStreamTag %s/%s: %w", namespace, imageStreamTagName, err)
	}

	targetImage := fmt.Sprintf("%s/%s", m.registryURL, targetImageRef)
	for _, manifest := range ist.Image.DockerImageManifests {
		if manifest.OS == "" || manifest.Architecture == "" || manifest.Digest == "" {
			continue
		}
		if _, exists := entriesByArch[manifest.Architecture]; exists {
			continue
		}
		entriesByArch[manifest.Architecture] = types.ManifestEntry{
			Image: fmt.Sprintf("%s@%s", targetImage, manifest.Digest),
			Platform: ocispec.Platform{
				OS:           manifest.OS,
				Architecture: manifest.Architecture,
				Variant:      manifest.Variant,
			},
		}
	}
	return nil
}

// imageReference returns the registry reference for an image. digest selects the image by
// digest; otherwise outputName is used as an image stream tag, such as pipeline:src-amd64.
func imageReference(registryURL, namespace, imageStream, outputName, digest string) string {
	if digest != "" {
		return fmt.Sprintf("%s/%s/%s@%s", registryURL, namespace, imageStream, digest)
	}
	return fmt.Sprintf("%s/%s/%s", registryURL, namespace, outputName)
}

func splitImageStreamTagRef(targetImageRef string) (string, string, error) {
	parts := strings.SplitN(targetImageRef, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid target image reference %q, expected <namespace>/<name>:<tag>", targetImageRef)
	}

	ref, err := util.ParseImageStreamTagReference(parts[1])
	if err != nil {
		return "", "", fmt.Errorf("invalid target image stream tag %q: %w", parts[1], err)
	}
	return parts[0], fmt.Sprintf("%s:%s", ref.Name, ref.Tag), nil
}
