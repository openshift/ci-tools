package release

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	coreapi "k8s.io/api/core/v1"
	rbacapi "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/api/configresolver"
	"github.com/openshift/ci-tools/pkg/kubernetes"
	"github.com/openshift/ci-tools/pkg/metrics"
	"github.com/openshift/ci-tools/pkg/results"
	"github.com/openshift/ci-tools/pkg/steps"
	"github.com/openshift/ci-tools/pkg/steps/utils"
	"github.com/openshift/ci-tools/pkg/util"
)

// assembleReleaseStep is responsible for creating release images from
// the stable or stable-initial image streams for use with tests that need
// to install or upgrade a cluster. It uses the `cli` image within the
// image stream to create the image and pushes it to a `release` image stream
// at the `latest` or `initial` tags. As output it provides the environment
// variables RELEASE_IMAGE_(LATEST|INITIAL) which can be used by templates
// that invoke the installer.
//
// Since release images describe a set of images, when a user provides
// RELEASE_IMAGE_INITIAL or RELEASE_IMAGE_LATEST as inputs to the ci-operator
// job we treat those as inputs we must expand into the `stable-initial` or
// `stable` image streams. This is because our test scenarios need access not
// just to the release image, but also to the images in that release image
// like installer, cli, or tests. To make it easy for a CI job to install from
// an older release image, we need to extract the 'installer' image into the
// same location that we would expect if it came from a tag_specification.
// The images inside of a release image override any images built or imported
// into the job, which allows you to have an empty tag_specification and
// inject the images from a known historic release for the purposes of building
// branches of those releases.
type assembleReleaseStep struct {
	config    *api.ReleaseTagConfiguration
	name      string
	nodeName  string
	resources api.ResourceConfiguration
	client    kubernetes.PodClient
	jobSpec   *api.JobSpec
	secret    *coreapi.Secret
}

func (s *assembleReleaseStep) Inputs() (api.InputDefinition, error) {
	return nil, nil
}

func (*assembleReleaseStep) Validate() error { return nil }

func (s *assembleReleaseStep) Run(ctx context.Context) error {
	return results.ForReason("assembling_release").ForError(s.run(ctx))
}

func setupReleaseImageStream(ctx context.Context, namespace string, client ctrlruntimeclient.Client, metricsAgent *metrics.MetricsAgent) (string, error) {
	sa := &coreapi.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ci-operator",
			Namespace: namespace,
		},
		ImagePullSecrets: []coreapi.LocalObjectReference{
			{
				Name: api.RegistryPullCredentialsSecret,
			},
		},
	}

	role := &rbacapi.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ci-operator-image",
			Namespace: namespace,
		},
		Rules: []rbacapi.PolicyRule{
			{
				APIGroups: []string{"", "image.openshift.io"},
				Resources: []string{"imagestreams/layers"},
				Verbs:     []string{"get", "update"},
			},
			{
				APIGroups: []string{"", "image.openshift.io"},
				Resources: []string{"imagestreams", "imagestreamtags"},
				Verbs:     []string{"create", "get", "list", "update", "watch"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{"configmaps"},
				Verbs:     []string{"create", "get", "list", "update", "delete"},
			},
		},
	}

	roleBindings := []rbacapi.RoleBinding{{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ci-operator-image",
			Namespace: namespace,
		},
		Subjects: []rbacapi.Subject{{Kind: "ServiceAccount", Name: "ci-operator", Namespace: namespace}},
		RoleRef: rbacapi.RoleRef{
			Kind: "Role",
			Name: "ci-operator-image",
		},
	}}
	if err := util.CreateRBACs(ctx, sa, role, roleBindings, client, 1*time.Second, 1*time.Minute); err != nil {
		return "", err
	}

	// ensure the image stream exists
	release := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      "release",
		},
		Spec: imagev1.ImageStreamSpec{
			LookupPolicy: imagev1.ImageLookupPolicy{
				Local: true,
			},
		},
	}
	if _, err := util.CreateImageStreamWithMetrics(ctx, client, release, metricsAgent); err != nil {
		return "", err
	}
	return release.Status.PublicDockerImageRepository, nil
}

func (s *assembleReleaseStep) run(ctx context.Context) error {
	releaseImageStreamRepo, err := setupReleaseImageStream(ctx, s.jobSpec.Namespace(), s.client, s.client.MetricsAgent())
	if err != nil {
		return err
	}

	streamName := api.ReleaseStreamFor(s.name)
	stable := &imagev1.ImageStream{}
	logrus.Debugf("Waiting to import tags on imagestream (before creating release) %s/%s ...", s.jobSpec.Namespace(), streamName)
	if err := utils.WaitForImportingISTag(ctx, s.client, s.jobSpec.Namespace(), streamName, stable, sets.New("cluster-version-operator", "cli"), utils.DefaultImageImportTimeout, s.client.MetricsAgent()); err != nil {
		return fmt.Errorf("failed to wait for importing imagestreamtags [cluster-version-operator, cli] on %s/%s: %w", s.jobSpec.Namespace(), streamName, err)
	}
	logrus.Debugf("Imported tags on imagestream (before creating release) %s/%s", s.jobSpec.Namespace(), streamName)
	cvo, _, _ := util.ResolvePullSpec(stable, "cluster-version-operator", true)
	if cvo == "" {
		// should never happen
		return fmt.Errorf("failed to resolve for importing imagestreamtags on %s/%s:%s: %w", s.jobSpec.Namespace(), streamName, "cluster-version-operator", err)
	}

	// Prefer release-controller config when present; otherwise derive major.minor
	// from the stream name (tag_specification / integration) so ClusterVersion
	// stays in sync for presubmit-assembled payloads without an RC annotation.
	prefix := assembleReleaseVersionPrefix(s.config)
	if raw, ok := stable.ObjectMeta.Annotations[api.ReleaseConfigAnnotation]; ok {
		configName, err := configresolver.ReleaseControllerAnnotationValueToConfigName(raw)
		if err != nil {
			return results.ForReason("invalid_release").WithError(err).Errorf("could not resolve release configuration on imagestream %s: %v", streamName, err)
		}
		prefix = configName
	}
	version := assembleReleaseVersion(prefix, s.name, s.jobSpec.Namespace(), time.Now())

	destination := fmt.Sprintf("%s:%s", releaseImageStreamRepo, s.name)
	logrus.Infof("Creating release image %s.", destination)

	podConfig := steps.PodStepConfiguration{
		WaitFlags: util.SkipLogs,
		As:        fmt.Sprintf("release-%s", s.name),
		From: api.ImageStreamTagReference{
			Name: streamName,
			Tag:  "cli",
		},
		Secrets: []*api.Secret{{
			Name:      s.secret.Name,
			MountPath: "/pull",
		}},
		Labels:             map[string]string{Label: s.name},
		NodeName:           s.nodeName,
		ServiceAccountName: "ci-operator",
		Commands: fmt.Sprintf(`
set -xeuo pipefail
export HOME=/tmp
export XDG_RUNTIME_DIR=/tmp/run
mkdir -p "${XDG_RUNTIME_DIR}"
mkdir -p "${XDG_RUNTIME_DIR}/containers"
export DOCKER_CONFIG="${XDG_RUNTIME_DIR}/containers"
if [[ -f /pull/.dockerconfigjson ]]; then
	cp -f /pull/.dockerconfigjson "${XDG_RUNTIME_DIR}/containers/auth.json"
	chmod 600 "${XDG_RUNTIME_DIR}/containers/auth.json" || true
fi
oc registry login --to "${XDG_RUNTIME_DIR}/containers/auth.json"
exit_code="0"
for ((i=1; i<=5; i++)); do
	if %s; then
		echo "Payload creation success."
		exit_code="0"
		break
	else
		exit_code="$?" # has to be in else block to actually capture oc exit code
		echo "Payload creation failure (attempt $i/5)."
		if [[ $i < 5 ]]; then
			echo "Will be retried in 60 seconds..."
			sleep 60
		fi
	fi
done
if [[ "$exit_code" != "0" ]]; then
	exit $exit_code
fi
for ((i=1; i<=5; i++)); do
	rm -rf ${ARTIFACT_DIR}/release-payload-%s
	if oc adm release extract --from=%q --to=${ARTIFACT_DIR}/release-payload-%s; then
		echo "Release payload extraction success."
		exit_code="0"
		break
	else
		exit_code="$?" # has to be in else block to actually capture oc exit code
		echo "Release payload extraction failure (attempt $i/5)."
		if [[ $i < 5 ]]; then
			echo "Will be retried in 60 seconds..."
			sleep 60
		fi
	fi
done
if [[ "$exit_code" != "0" ]]; then
	exit $exit_code
fi
`, buildOcAdmReleaseNewCommand(s.config, s.jobSpec.Namespace(), streamName, cvo, destination, version), s.name, destination, s.name),
	}

	// set an explicit default for release-latest resources, but allow customization if necessary
	resources := s.resources
	if _, ok := resources[podConfig.As]; !ok {
		copied := make(api.ResourceConfiguration)
		maps.Copy(copied, resources)
		// max cpu observed at 0.1 core, most memory ~ 420M
		copied[podConfig.As] = api.ResourceRequirements{Requests: api.ResourceList{"cpu": "50m", "memory": "400Mi"}}
		resources = copied
	}

	step := steps.PodStep("release", podConfig, resources, s.client, s.jobSpec, nil)
	if err := step.Run(ctx); err != nil {
		return results.ForReason("creating_release").ForError(err)
	}
	logrus.Infof("Snapshot integration stream into release %s to tag %s:%s ", version, api.ReleaseImageStream, s.name)
	return nil
}

func (s *assembleReleaseStep) Requires() []api.StepLink {
	if s.config.IncludeBuiltImages {
		return []api.StepLink{api.ImagesReadyLink()}
	}
	return []api.StepLink{api.ReleaseImagesLink(s.name)}
}

func (s *assembleReleaseStep) Creates() []api.StepLink {
	return []api.StepLink{api.ReleasePayloadImageLink(s.name)}
}

func (s *assembleReleaseStep) Provides() api.ParameterMap {
	return api.ParameterMap{
		utils.ReleaseImageEnv(s.name): func() (any, error) {
			return utils.ImageDigestFor(s.client, s.jobSpec.Namespace, api.ReleaseImageStream, s.name)()
		},
	}
}

func (s *assembleReleaseStep) Name() string { return s.config.TargetName(s.name) }

func (s *assembleReleaseStep) Description() string {
	return fmt.Sprintf("Create the release image %q containing all images built by this job", s.name)
}

func (s *assembleReleaseStep) Objects() []ctrlruntimeclient.Object {
	return s.client.Objects()
}

// AssembleReleaseStep builds a new update payload image based on the cluster version operator
// and the operators defined in the release configuration.
func AssembleReleaseStep(name, nodeName string, config *api.ReleaseTagConfiguration, resources api.ResourceConfiguration,
	client kubernetes.PodClient, jobSpec *api.JobSpec, pullSecret *coreapi.Secret) api.Step {
	return &assembleReleaseStep{
		config:    config,
		name:      name,
		nodeName:  nodeName,
		resources: resources,
		client:    client,
		jobSpec:   jobSpec,
		secret:    pullSecret,
	}
}

// assembleReleaseVersion returns the version baked into a payload assembled by ci-operator.
func assembleReleaseVersion(prefix, name, namespace string, now time.Time) string {
	timestamp := now.UTC().Format("2006-01-02-150405")
	// Separate the timestamp so SemVer compares the entire release name first.
	return fmt.Sprintf("%s-%s.%s-test-%s", prefix, name, timestamp, namespace)
}

func assembleReleaseVersionPrefix(config *api.ReleaseTagConfiguration) string {
	if config == nil {
		return "0.0.1-0"
	}
	// Legacy ocp-private streams were named like "5.0-priv"; ocp-priv streams use "5.0".
	name := strings.TrimSuffix(config.Name, "-priv")
	parts := strings.Split(name, ".")
	if len(parts) != 2 {
		return "0.0.1-0"
	}
	major, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return "0.0.1-0"
	}
	minor, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return "0.0.1-0"
	}
	return fmt.Sprintf("%d.%d.0-0", major, minor)
}

func hasMinimumVersion(config *api.ReleaseTagConfiguration, majorVersion, minorVersion int) bool {
	var major, minor int
	n, err := fmt.Sscanf(config.Name, "%d.%d", &major, &minor)
	if err != nil || n != 2 {
		logrus.Warnf("Could not parse release version from release tag configuration name=%q: %v", config.Name, err)
		return false
	}
	if majorVersion == 0 && minorVersion == 0 {
		majorVersion, minorVersion = 4, 11
	}
	return major > majorVersion || (major == majorVersion && minor >= minorVersion)
}

func joinOcAdmReleaseNewCommand(config *api.ReleaseTagConfiguration, namespace, cvo, destination, version, fromFlag, fromValue string) string {
	cmd := []string{"oc", "adm", "release", "new",
		"--max-per-registry=32",
		"-n", namespace,
		fromFlag, fromValue,
		"--to-image-base", cvo,
		"--to-image", destination,
		"--name", version,
	}

	if config.ReferencePolicy != nil && hasMinimumVersion(config, 4, 13) {
		if *config.ReferencePolicy == imagev1.SourceTagReferencePolicy {
			cmd = append(cmd, "--reference-mode=source")
		}

	}

	if hasMinimumVersion(config, 4, 11) {
		cmd = append(cmd, "--keep-manifest-list")
	}
	return strings.Join(cmd, " ")
}

func buildOcAdmReleaseNewCommand(config *api.ReleaseTagConfiguration, namespace, streamName, cvo, destination, version string) string {
	filePathVar := "${_CI_RELEASE_IS_FILE}"
	fromStream := joinOcAdmReleaseNewCommand(config, namespace, cvo, destination, version, "--from-image-stream", streamName)
	fromFile := joinOcAdmReleaseNewCommand(config, namespace, cvo, destination, version, "--from-image-stream-file", filePathVar)
	safeTag := strings.ReplaceAll(strings.ReplaceAll(streamName, "/", "_"), ":", "_")
	return fmt.Sprintf(`_CI_RELEASE_IS_FILE="/tmp/ci-operator-release-is-%s.yaml"
if oc get imagestream %q -n %q -o yaml > "${_CI_RELEASE_IS_FILE}" 2>/dev/null; then
  %s || %s
else
  %s
fi`, safeTag, streamName, namespace, fromFile, fromStream, fromStream)
}
