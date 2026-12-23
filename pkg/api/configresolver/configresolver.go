package configresolver

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/sirupsen/logrus"

	coreapi "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/api"
)

type IntegratedStream struct {
	Tags                        []string                           `json:"tags,omitempty"`
	TagSources                  map[string]coreapi.ObjectReference `json:"tagSources,omitempty"`
	ReleaseControllerConfigName string                             `json:"releaseControllerConfigName"`
	// BaseAnnotation is the raw com.redhat.testplatform.openshift/base value, if any.
	BaseAnnotation string `json:"baseAnnotation,omitempty"`
	// Exists is false when the imagestream was missing (treated as an empty hop).
	Exists bool `json:"exists"`
}

type releaseConfig struct {
	Name string `json:"name"`
}

// artLatestIntegrationSuffix maps arch payload namespaces to the ART
// art-latest ImageStream name suffix. Numeric streams in these namespaces
// (e.g. ocp-arm64/4.20) only carry a few ART tags such as rhel-coreos; the
// full component set that include_built_images needs lives on
// 4.20-art-latest-arm64 and is maintained by ART.
//
// ocp-multi is intentionally omitted: its art-latest stream holds assembled
// release payloads, not per-component tags.
var artLatestIntegrationSuffix = map[string]string{
	"ocp-arm64":        "arm64",
	"ocp-arm64-priv":   "arm64-priv",
	"ocp-ppc64le":      "ppc64le",
	"ocp-ppc64le-priv": "ppc64le-priv",
	"ocp-s390x":        "s390x",
	"ocp-s390x-priv":   "s390x-priv",
}

var numericReleaseStreamName = regexp.MustCompile(`^\d+\.\d+$`)

// ArtLatestStreamName returns the ART art-latest ImageStream that should back
// a numeric arch integration request such as ocp-arm64/4.20.
func ArtLatestStreamName(namespace, name string) (string, bool) {
	suffix, ok := artLatestIntegrationSuffix[namespace]
	if !ok || !numericReleaseStreamName.MatchString(name) {
		return "", false
	}
	return fmt.Sprintf("%s-art-latest-%s", name, suffix), true
}

// ReleaseControllerConfigNameToAnnotationValue converts a config name to the annotation value
func ReleaseControllerConfigNameToAnnotationValue(configName string) (string, error) {
	rc := releaseConfig{Name: configName}
	bytes, err := json.Marshal(rc)
	if err != nil {
		return "", fmt.Errorf("failed to marshal release configuration: %w", err)
	}
	return string(bytes), nil
}

// ReleaseControllerAnnotationValueToConfigName converts a annotation value to the config name
func ReleaseControllerAnnotationValueToConfigName(annotationValue string) (string, error) {
	var rc releaseConfig
	if err := json.Unmarshal([]byte(annotationValue), &rc); err != nil {
		return "", fmt.Errorf("failed to unmarshal release configuration: %w", err)
	}
	return rc.Name, nil
}

// LocalIntegratedStream return the information of the given integrated stream
func LocalIntegratedStream(ctx context.Context, client ctrlruntimeclient.Client, ns, name string) (*IntegratedStream, error) {
	logrus.WithField("namespace", ns).WithField("name", name).Debug("Getting info for integrated stream")
	if artLatest, ok := ArtLatestStreamName(ns, name); ok {
		is := &imagev1.ImageStream{}
		if err := client.Get(ctx, ctrlruntimeclient.ObjectKey{Namespace: ns, Name: artLatest}, is); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("failed to get image stream %s/%s: %w", ns, artLatest, err)
			}
			logrus.WithField("namespace", ns).WithField("requested", name).WithField("artLatest", artLatest).
				Warn("ART art-latest stream not found; falling back to numeric integration stream")
		} else {
			logrus.WithField("namespace", ns).WithField("requested", name).WithField("resolved", artLatest).
				Info("Using ART art-latest stream for arch integration")
			stream, err := integratedStreamFromImageStream(ns, artLatest, is)
			if err != nil {
				return nil, err
			}
			// Follow the existing TagSources contract used by ocp snapshots: the
			// resolver provides the DockerImage refs to import. Point them at the
			// QCI floats mirrored from art-latest (not raw art-dev digests).
			stream.TagSources = quayTagSources(ns, artLatest, stream.Tags)
			return applyFollowChain(ctx, client, ns, artLatest, stream)
		}
	}

	is := &imagev1.ImageStream{}
	if err := client.Get(ctx, ctrlruntimeclient.ObjectKey{Namespace: ns, Name: name}, is); err != nil {
		return nil, fmt.Errorf("failed to get image stream %s/%s: %w", ns, name, err)
	}
	stream, err := integratedStreamFromImageStream(ns, name, is)
	if err != nil {
		return nil, err
	}
	if _, ok := ArtLatestStreamName(ns, name); ok {
		// Numeric arch fallback: clear TagSources so snapshot keeps the existing
		// non-official behavior of importing via QuayImageReference(ns/name/tag).
		stream.TagSources = nil
	}
	return applyFollowChain(ctx, client, ns, name, stream)
}

func quayTagSources(namespace, imageStream string, tags []string) map[string]coreapi.ObjectReference {
	if len(tags) == 0 {
		return nil
	}
	sources := make(map[string]coreapi.ObjectReference, len(tags))
	for _, tag := range tags {
		sources[tag] = coreapi.ObjectReference{
			Kind: "DockerImage",
			Name: api.QuayImageReference(api.ImageStreamTagReference{
				Namespace: namespace,
				Name:      imageStream,
				Tag:       tag,
			}),
		}
	}
	return sources
}

// tagSourceWithProvidingNamespace fills empty Namespace on ImageStreamTag /
// ImageStreamImage refs so snapshot imports resolve in the providing stream's
// namespace rather than the job namespace.
func tagSourceWithProvidingNamespace(ref coreapi.ObjectReference, providingNS string) coreapi.ObjectReference {
	if ref.Namespace != "" || providingNS == "" {
		return ref
	}
	switch ref.Kind {
	case "ImageStreamTag", "ImageStreamImage":
		ref.Namespace = providingNS
	}
	return ref
}

func integratedStreamFromImageStream(ns, name string, is *imagev1.ImageStream) (*IntegratedStream, error) {
	var tags []string
	var tagSources map[string]coreapi.ObjectReference
	for _, tag := range is.Spec.Tags {
		tags = append(tags, tag.Name)
		if tag.From == nil {
			continue
		}
		// Namespace relative IST/ISI refs before the usability check so official
		// payload namespaces are rejected consistently (same as snapshot imports).
		ref := tagSourceWithProvidingNamespace(*tag.From, ns)
		if !api.UsableImageStreamTagImportSource(&ref) {
			continue
		}
		if tagSources == nil {
			tagSources = map[string]coreapi.ObjectReference{}
		}
		tagSources[tag.Name] = ref
	}
	var releaseControllerConfigName string
	if raw, ok := is.ObjectMeta.Annotations[api.ReleaseConfigAnnotation]; ok {
		configName, err := ReleaseControllerAnnotationValueToConfigName(raw)
		if err != nil {
			return nil, fmt.Errorf("could not resolve release configuration on imagestream %s/%s: %w", ns, name, err)
		}
		releaseControllerConfigName = configName
	}
	return &IntegratedStream{
		Tags:                        tags,
		TagSources:                  tagSources,
		ReleaseControllerConfigName: releaseControllerConfigName,
		BaseAnnotation:              is.ObjectMeta.Annotations[api.ImageStreamBaseAnnotation],
		Exists:                      true,
	}, nil
}
