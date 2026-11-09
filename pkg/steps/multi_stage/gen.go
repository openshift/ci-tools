package multi_stage

import (
	"fmt"
	"path"
	"strings"

	"github.com/sirupsen/logrus"

	coreapi "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	"sigs.k8s.io/prow/pkg/entrypoint"

	"github.com/openshift/ci-tools/pkg/api"
	base_steps "github.com/openshift/ci-tools/pkg/steps"
	"github.com/openshift/ci-tools/pkg/steps/csi_secrets"
	"github.com/openshift/ci-tools/pkg/steps/utils"
	podsutils "github.com/openshift/ci-tools/pkg/util"
)

const (
	containerName              = "test"
	profileVolumeName          = "cluster-profile"
	vpnContainerName           = "vpn-client"
	leaseProxyScriptsMountPath = "/opt/scripts/lease-proxy"
	stsTokenVolumeName         = "aws-sts-token"
	stsTokenMountPath          = "/var/run/secrets/aws/sts-token"
	stsConfigVolumeName        = "aws-sts-config"
	stsConfigMountPath         = "/var/run/secrets/aws/config"
)

func (s *multiStageTestStep) generateObservers(
	observers []api.Observer,
	secretVolumes []coreapi.Volume,
	secretVolumeMounts []coreapi.VolumeMount,
	genPodOpts *generatePodOptions,
) ([]coreapi.Pod, error) {
	var adapted []api.LiteralTestStep
	for _, observer := range observers {
		// observers are just like steps, so we can adapt one to the other
		adapted = append(adapted, api.LiteralTestStep{
			As:          observer.Name,
			From:        observer.From,
			FromImage:   observer.FromImage,
			Commands:    observer.Commands,
			Resources:   observer.Resources,
			Timeout:     observer.Timeout,
			GracePeriod: observer.GracePeriod,
			Environment: observer.Environment,
		})
	}
	pods, _, err := s.generatePods(adapted, nil, secretVolumes, secretVolumeMounts, genPodOpts)
	return pods, err
}

type generatePodOptions struct {
	IsObserver                  bool
	enableSecretsStoreCSIDriver bool
}

func defaultGeneratePodOptions() *generatePodOptions {
	return &generatePodOptions{
		IsObserver: false,
	}
}

func (s *multiStageTestStep) generatePods(
	steps []api.LiteralTestStep,
	env []coreapi.EnvVar,
	secretVolumes []coreapi.Volume,
	secretVolumeMounts []coreapi.VolumeMount,
	genPodOpts *generatePodOptions,
) ([]coreapi.Pod, sets.Set[string], error) {
	if genPodOpts == nil {
		genPodOpts = defaultGeneratePodOptions()
	}
	var bestEffortSteps sets.Set[string]
	if s.flags&allowBestEffortPostSteps != 0 {
		bestEffortSteps = sets.New[string]()
	}
	var ret []coreapi.Pod
	var errs []error
	var claimRelease *api.ClaimRelease
	if s.clusterClaim != nil {
		claimRelease = s.clusterClaim.ClaimRelease(s.name)
	}
	for _, step := range steps {
		name := fmt.Sprintf("%s-%s", s.name, step.As)
		if o := step.OptionalOnSuccess; o != nil && *o && s.flags&allowSkipOnSuccess != 0 && s.flags&hasPrevErrs == 0 {
			logrus.Infof("Skipping optional step %s", name)
			continue
		}
		image := step.From
		if link, ok := step.FromImageTag(); ok {
			image = fmt.Sprintf("%s:%s", api.PipelineImageStream, link)
		} else {
			dep := api.StepDependency{Name: image}
			stream, tag, _ := s.config.DependencyParts(dep, claimRelease)
			image = fmt.Sprintf("%s:%s", stream, tag)
		}
		resources, err := base_steps.ResourcesFor(step.Resources)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		allResources := &resources
		if !resources.Requests.Name(api.ShmResource, resource.BinarySI).IsZero() {
			// If shm is in Limits it must also be in Requests
			allResources = resources.DeepCopy()
			logrus.Info("removing shm from resources for container")
			delete(resources.Requests, api.ShmResource)
			delete(resources.Limits, api.ShmResource)
		}
		if bestEffortSteps != nil && step.BestEffort != nil && *step.BestEffort {
			bestEffortSteps.Insert(name)
		}
		p := func(i int64) *int64 {
			return &i
		}
		artifactDir := fmt.Sprintf("%s/%s", s.name, step.As)
		timeout := entrypoint.DefaultTimeout
		if step.Timeout != nil {
			timeout = step.Timeout.Duration
		}
		s.jobSpec.DecorationConfig.Timeout = &prowapi.Duration{Duration: timeout}
		gracePeriod := entrypoint.DefaultGracePeriod
		if step.GracePeriod != nil {
			gracePeriod = step.GracePeriod.Duration
		}
		s.jobSpec.DecorationConfig.GracePeriod = &prowapi.Duration{Duration: gracePeriod}
		// We want upload to have some time to do what it needs to do, so set
		// the grace period for the Pod to be just larger than the grace period
		// for the process, assuming an 80/20 distribution of work.
		terminationGracePeriodSeconds := p(int64(gracePeriod.Seconds() * 5 / 4))
		var commands []string
		if step.RunAsScript != nil && *step.RunAsScript {
			commands = []string{fmt.Sprintf("%s/%s", CommandScriptMountPath, step.As)}
		} else {
			commands = []string{"/bin/bash", "-c", CommandPrefix + step.Commands}
		}

		labels := map[string]string{base_steps.LabelMetadataStep: step.As}
		pod, err := base_steps.GenerateBasePod(s.jobSpec, labels, name, s.nodeName,
			containerName, commands, image, resources, artifactDir, s.jobSpec.DecorationConfig,
			s.jobSpec.RawSpec(), secretVolumeMounts, &base_steps.GeneratePodOptions{PropagateExitCode: genPodOpts.IsObserver})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		delete(pod.Labels, base_steps.ProwJobIdLabel)
		pod.Annotations[base_steps.AnnotationSaveContainerLogs] = "true"
		pod.Labels[MultiStageTestLabel] = s.name
		needsKubeConfig := isKubeconfigNeeded(&step, genPodOpts)
		if needsKubeConfig {
			pod.Spec.ServiceAccountName = s.name
		} else {
			pod.Spec.ServiceAccountName = ""
			no := false
			pod.Spec.AutomountServiceAccountToken = &no
		}
		pod.Spec.TerminationGracePeriodSeconds = terminationGracePeriodSeconds
		if step.DNSConfig != nil {
			if pod.Spec.DNSConfig == nil {
				pod.Spec.DNSConfig = &coreapi.PodDNSConfig{}
			}
			pod.Spec.DNSConfig.Nameservers = append(pod.Spec.DNSConfig.Nameservers, step.DNSConfig.Nameservers...)
			pod.Spec.DNSConfig.Searches = append(pod.Spec.DNSConfig.Searches, step.DNSConfig.Searches...)
			if len(pod.Spec.DNSConfig.Nameservers) > 0 {
				pod.Spec.DNSPolicy = coreapi.DNSNone
			}
		}
		if step.NodeArchitecture != nil {
			if pod.Spec.NodeSelector == nil {
				pod.Spec.NodeSelector = map[string]string{}
			}
			pod.Spec.NodeSelector[coreapi.LabelArchStable] = string(*step.NodeArchitecture)
		}
		pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{Name: homeVolumeName, VolumeSource: coreapi.VolumeSource{EmptyDir: &coreapi.EmptyDirVolumeSource{}}})
		pod.Spec.Volumes = append(pod.Spec.Volumes, secretVolumes...)
		for idx := range pod.Spec.Containers {
			if c := &pod.Spec.Containers[idx]; c.Name == containerName {
				c.VolumeMounts = append(c.VolumeMounts, coreapi.VolumeMount{
					Name:      homeVolumeName,
					MountPath: "/alabama",
				})
				break
			}
		}

		addSecretWrapper(pod, s.vpnConf, !needsKubeConfig, genPodOpts)
		if s.vpnConf != nil {
			s.addVPNClient(pod)
		}
		container := &pod.Spec.Containers[0]
		container.Env = append(container.Env, []coreapi.EnvVar{
			{Name: "NAMESPACE", Value: s.jobSpec.Namespace()},
			{Name: "JOB_NAME_SAFE", Value: strings.Replace(s.name, "_", "-", -1)},
			{Name: "JOB_NAME_HASH", Value: s.jobSpec.JobNameHash()},
			{Name: "UNIQUE_HASH", Value: s.jobSpec.UniqueHash()},
		}...)
		container.Env = append(container.Env, env...)
		container.Env = append(container.Env, s.generateParams(step.Environment)...)
		dependencies, depErrs := s.resolveDependencies(step, claimRelease)
		if len(depErrs) != 0 {
			errs = append(errs, depErrs...)
			continue
		}
		container.Env = append(container.Env, dependencies.env...)
		if owner := s.jobSpec.Owner(); owner != nil {
			pod.OwnerReferences = append(pod.OwnerReferences, *owner)
		}
		if s.profile != nil && s.clusterClaim != nil {
			// should never happen
			errs = append(errs, fmt.Errorf("cannot set both cluster_profile and cluster_claim in a test"))
		}
		if s.clusterClaim != nil {
			clusterClaimEnv, clusterClaimMount, err := getClusterClaimPodParams(secretVolumeMounts, s.name)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to get cluster claim pod params: %w", err))
			} else {
				container.Env = append(container.Env, clusterClaimEnv...)
				// The volumes are there already because sidecar container uses them.
				// We mount them here to the test container.
				container.VolumeMounts = append(container.VolumeMounts, clusterClaimMount...)
			}
		} else if needsKubeConfig {
			container.Env = append(container.Env, []coreapi.EnvVar{
				{Name: "KUBECONFIG", Value: path.Join(SecretMountPath, "kubeconfig")},
				{Name: "KUBECONFIGMINIMAL", Value: path.Join(SecretMountPath, "kubeconfig-minimal")},
				{Name: "KUBEADMIN_PASSWORD_FILE", Value: path.Join(SecretMountPath, "kubeadmin-password")},
			}...)
		}
		shmSize := allResources.Requests.Name(api.ShmResource, resource.BinarySI)
		if !shmSize.IsZero() {
			addDshmVolume(shmSize, pod, container)
		}
		if s.profile != nil {
			stsEnabled := s.stsHomeRoleARN != "" && s.stsHubRoleARN != "" && s.stsTargetRoleARN != ""
			if !needsKubeConfig && stsEnabled {
				errs = append(errs, fmt.Errorf("step %s sets no_kubeconfig but the test has STS enabled (home_role_arn=%s, hub_role_arn=%s, target_role_arn=%s); STS requires kubeconfig", step.As, s.stsHomeRoleARN, s.stsHubRoleARN, s.stsTargetRoleARN))
				continue
			}
			addProfile(s.profileSecretName(), *s.profile, stsEnabled, pod)
		}
		if step.Cli != "" {
			dependency := api.StepDependency{Name: fmt.Sprintf("%s:cli", api.ReleaseStreamFor(step.Cli))}
			imagestream, _, _ := s.config.DependencyParts(dependency, claimRelease)
			addCliInjector(imagestream, pod)
		}
		addSharedDirSecret(s.name, pod)
		addCredentials(step.Credentials, pod, genPodOpts.enableSecretsStoreCSIDriver)
		if step.RunAsScript != nil && *step.RunAsScript {
			addCommandScript(commandConfigMapForTest(s.name), pod)
		}
		if s.vpnConf != nil {
			caps := coreapi.Capabilities{
				Add:  []coreapi.Capability{"NET_ADMIN"},
				Drop: []coreapi.Capability{"ALL"},
			}
			seLinuxOpts := coreapi.SELinuxOptions{
				User: "system_u",
				Role: "system_r",
				// TODO create a more restricted SELinux context
				// This one happens to be in every cluster and have the
				// permission to use /dev/net/tun and configure networking, but
				// has *many* more permissions than are required here.
				Type:  "container_runtime_t",
				Level: "s0",
			}
			setSecurityContexts(pod, vpnContainerName, s.vpnConf.namespaceUID, &caps, &seLinuxOpts)
		}

		if step.NestedPodman {
			podsutils.ConfigurePodForNestedPodman(pod, containerName, s.name)
		}

		addLeaseProxyScripts(pod, container)
		if err := addDependencyVolumes(pod, container, dependencies.mounts); err != nil {
			errs = append(errs, fmt.Errorf("step %s: %w", step.As, err))
			continue
		}

		ret = append(ret, *pod)
	}
	return ret, bestEffortSteps, utilerrors.NewAggregate(errs)
}

func isKubeconfigNeeded(step *api.LiteralTestStep, opts *generatePodOptions) bool {
	needsKubeconfig := step.NoKubeconfig == nil || !*step.NoKubeconfig
	return needsKubeconfig || opts.IsObserver
}

func addSecretWrapper(pod *coreapi.Pod, vpnConf *vpnConf, skipKubeconfig bool, genPodOpts *generatePodOptions) {
	volume := "entrypoint-wrapper"
	dir := "/tmp/entrypoint-wrapper"
	bin := path.Join(dir, "entrypoint-wrapper")
	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: volume,
		VolumeSource: coreapi.VolumeSource{
			EmptyDir: &coreapi.EmptyDirVolumeSource{},
		},
	})
	mount := coreapi.VolumeMount{Name: volume, MountPath: dir}
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, coreapi.Container{
		Image:                    fmt.Sprintf("%s/%s/ci:ci_entrypoint-wrapper_latest", api.QCIAPPCIDomain, "openshift"),
		Name:                     "cp-entrypoint-wrapper",
		Command:                  []string{"cp"},
		Args:                     []string{"/bin/entrypoint-wrapper", bin},
		VolumeMounts:             []coreapi.VolumeMount{mount},
		TerminationMessagePolicy: coreapi.TerminationMessageFallbackToLogsOnError,
		Resources: coreapi.ResourceRequirements{
			Requests: coreapi.ResourceList{
				coreapi.ResourceCPU:    resource.MustParse("10m"),
				coreapi.ResourceMemory: resource.MustParse("32Mi"),
			},
		},
	})
	container := &pod.Spec.Containers[0]
	args := container.Args
	container.Args = make([]string, 0)
	if c := vpnConf; c != nil && c.WaitTimeout != nil {
		container.Args = append(container.Args,
			"--wait-for-file", "/tmp/vpn/up",
			"--wait-timeout", *c.WaitTimeout)
	}
	if skipKubeconfig {
		container.Args = append(container.Args, "--mode=skip-kubeconfig")
	}
	if genPodOpts.IsObserver {
		container.Args = append(container.Args, "--mode=observer")
	}
	container.Args = append(container.Args, container.Command...)
	container.Args = append(container.Args, args...)
	container.Command = []string{bin}
	container.VolumeMounts = append(container.VolumeMounts, mount)
}

func (s *multiStageTestStep) addVPNClient(pod *coreapi.Pod) {
	profileMount := "/tmp/profile"
	vpnVolMount := coreapi.VolumeMount{Name: "vpn", MountPath: "/tmp/vpn"}
	container := coreapi.Container{
		Name:       vpnContainerName,
		Image:      s.vpnConf.Image,
		Command:    []string{"bash", "-c", s.vpnConf.Commands},
		WorkingDir: profileMount,
		VolumeMounts: []coreapi.VolumeMount{
			{Name: "tun", MountPath: "/dev/net/tun"},
			vpnVolMount,
			{Name: "logs", MountPath: "/logs"},
			{Name: profileVolumeName, MountPath: profileMount},
		},
	}
	pod.Spec.Containers = append(pod.Spec.Containers, container)
	charDev := coreapi.HostPathCharDev
	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: "vpn",
		VolumeSource: coreapi.VolumeSource{
			EmptyDir: &coreapi.EmptyDirVolumeSource{},
		},
	})
	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: "tun",
		VolumeSource: coreapi.VolumeSource{
			HostPath: &coreapi.HostPathVolumeSource{
				Path: "/dev/net/tun",
				Type: &charDev,
			},
		},
	})
	pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, vpnVolMount)
}

// setSecurityContexts configures the context of all containers in a pod
// `root` specifies a container (or init container) which should be run as UID 0
// and with `capabilities` and `seLinuxOpts`.  All others are explicitly set to
// run as non-root with `uid`.  The latter is necessary since the SCC defaults
// apply to all containers.
func setSecurityContexts(
	pod *coreapi.Pod,
	root string,
	uid int64,
	capabilities *coreapi.Capabilities,
	seLinuxOpts *coreapi.SELinuxOptions,
) {
	f := func(l []coreapi.Container) {
		for i := range l {
			if l[i].Name == root {
				var uid int64
				l[i].SecurityContext = &coreapi.SecurityContext{
					RunAsUser:      &uid,
					Capabilities:   capabilities,
					SELinuxOptions: seLinuxOpts,
				}
			} else {
				nonRoot := true
				l[i].SecurityContext = &coreapi.SecurityContext{
					RunAsNonRoot: &nonRoot,
					RunAsUser:    &uid,
				}
			}
		}
	}
	f(pod.Spec.InitContainers)
	f(pod.Spec.Containers)
}

func (s *multiStageTestStep) generateParams(env []api.StepParameter) []coreapi.EnvVar {
	var ret []coreapi.EnvVar
	for _, env := range env {
		value := ""
		if env.Default != nil {
			value = *env.Default
		}
		if v, ok := s.env[env.Name]; ok {
			value = v
		}
		ret = append(ret, coreapi.EnvVar{Name: env.Name, Value: value})
	}
	return ret
}

// dependencyResources holds the resolved environment variables and image mounts for a step.
type dependencyResources struct {
	env    []coreapi.EnvVar
	mounts []dependencyImageMount
}

// dependencyImageMount pairs a resolved image reference with its container mount path.
type dependencyImageMount struct {
	reference string
	mountPath string
}

// resolveDependencies resolves each pull spec once for both the environment and image volume.
func (s *multiStageTestStep) resolveDependencies(step api.LiteralTestStep, claimRelease *api.ClaimRelease) (dependencyResources, []error) {
	var resources dependencyResources
	var errs []error
	for _, dependency := range step.Dependencies {
		ref := dependency.PullSpec
		if ref == "" {
			imageStream, name, _ := s.config.DependencyParts(dependency, claimRelease)
			depRef, err := utils.ImageDigestFor(s.client, s.jobSpec.Namespace, imageStream, name)()
			if err != nil {
				errs = append(errs, fmt.Errorf("could not determine image pull spec for image %s on step %s: %w", dependency.Name, step.As, err))
				continue
			}
			ref = depRef
		}
		resources.env = append(resources.env, coreapi.EnvVar{
			Name: dependency.Env, Value: ref,
		})
		if dependency.MountPath != "" {
			resources.mounts = append(resources.mounts, dependencyImageMount{
				reference: ref,
				mountPath: dependency.MountPath,
			})
		}
	}
	return resources, errs
}

// serviceAccountTokenMountPath is the default mount path used by service-account admission.
const serviceAccountTokenMountPath = "/var/run/secrets/kubernetes.io/serviceaccount"

// addDependencyVolumes adds read-only image mounts to the decorated step pod.
// It rejects mount paths that overlap other mounts in the step container.
func addDependencyVolumes(pod *coreapi.Pod, container *coreapi.Container, mounts []dependencyImageMount) error {
	if len(mounts) == 0 {
		return nil
	}
	names := sets.New[string]()
	for _, volume := range pod.Spec.Volumes {
		names.Insert(volume.Name)
	}
	nextName := 0
	for _, mount := range mounts {
		// Kubernetes adds this mount after pod generation and skips it if the path is already in use.
		if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
			if podsutils.CompareMountPaths(mount.mountPath, serviceAccountTokenMountPath) != podsutils.MountPathsDisjoint {
				return fmt.Errorf("dependency mount at %q overlaps the service account token mount at %q", mount.mountPath, serviceAccountTokenMountPath)
			}
		}
		for _, existing := range container.VolumeMounts {
			if podsutils.CompareMountPaths(mount.mountPath, existing.MountPath) != podsutils.MountPathsDisjoint {
				return fmt.Errorf("dependency mount at %q overlaps volume %q mounted at %q", mount.mountPath, existing.Name, existing.MountPath)
			}
		}
		var name string
		for {
			name = fmt.Sprintf("dependency-%d", nextName)
			nextName++
			if !names.Has(name) {
				break
			}
		}
		pullPolicy := coreapi.PullAlways
		if strings.Contains(mount.reference, "@") {
			pullPolicy = coreapi.PullIfNotPresent
		}
		pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
			Name: name,
			VolumeSource: coreapi.VolumeSource{Image: &coreapi.ImageVolumeSource{
				Reference:  mount.reference,
				PullPolicy: pullPolicy,
			}},
		})
		container.VolumeMounts = append(container.VolumeMounts, coreapi.VolumeMount{
			Name:      name,
			MountPath: path.Clean(mount.mountPath),
			ReadOnly:  true,
		})
	}
	return nil
}

func getClusterClaimPodParams(secretVolumeMounts []coreapi.VolumeMount, testName string) ([]coreapi.EnvVar, []coreapi.VolumeMount, error) {
	var retEnv []coreapi.EnvVar
	var retMount []coreapi.VolumeMount
	var errs []error

	for _, secretName := range []string{api.HiveAdminKubeconfigSecret, api.HiveAdminPasswordSecret} {
		mountPath := getMountPath(base_steps.NamePerTest(secretName, testName))
		var foundMountPath bool
		for _, secretVolumeMount := range secretVolumeMounts {
			if secretVolumeMount.MountPath == mountPath {
				foundMountPath = true
				retMount = append(retMount, secretVolumeMount)
				if secretName == api.HiveAdminKubeconfigSecret {
					retEnv = append(retEnv, coreapi.EnvVar{Name: "KUBECONFIG", Value: path.Join(secretVolumeMount.MountPath, api.HiveAdminKubeconfigSecretKey)})
				}
				if secretName == api.HiveAdminPasswordSecret {
					retEnv = append(retEnv, coreapi.EnvVar{Name: "KUBEADMIN_PASSWORD_FILE", Value: path.Join(secretVolumeMount.MountPath, api.HiveAdminPasswordSecretKey)})
				}
				break
			}
		}
		if !foundMountPath {
			// should never happen
			errs = append(errs, fmt.Errorf("failed to find foundMountPath %s to create secret %s", mountPath, base_steps.NamePerTest(secretName, testName)))
		}
	}

	if len(errs) > 0 {
		return nil, nil, utilerrors.NewAggregate(errs)
	}
	return retEnv, retMount, nil
}

func addDshmVolume(shmSize *resource.Quantity, pod *coreapi.Pod, container *coreapi.Container) {
	logrus.Infof("Adding Dshm Volume to pod: %s", pod.Name)
	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: "dshm",
		VolumeSource: coreapi.VolumeSource{
			EmptyDir: &coreapi.EmptyDirVolumeSource{
				Medium:    coreapi.StorageMediumMemory,
				SizeLimit: shmSize}},
	})
	container.VolumeMounts = append(container.VolumeMounts, coreapi.VolumeMount{
		Name:      "dshm",
		MountPath: "/dev/shm",
	})
}

func addProfile(name string, profile api.ClusterProfileLiteral, stsEnabled bool, pod *coreapi.Pod) {
	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: profileVolumeName,
		VolumeSource: coreapi.VolumeSource{
			Secret: &coreapi.SecretVolumeSource{
				SecretName: name,
			},
		},
	})
	container := &pod.Spec.Containers[0]
	container.VolumeMounts = append(container.VolumeMounts, coreapi.VolumeMount{
		Name:      profileVolumeName,
		MountPath: ClusterProfileMountPath,
	})
	container.Env = append(container.Env, []coreapi.EnvVar{{
		Name:  "CLUSTER_PROFILE_NAME",
		Value: profile.Name,
	}, {
		Name:  "CLUSTER_TYPE",
		Value: profile.ClusterType,
	}, {
		Name:  ClusterProfileMountEnv,
		Value: ClusterProfileMountPath,
	}}...)

	if stsEnabled {
		addSTSVolumes(pod)
	}
}

func addSTSVolumes(pod *coreapi.Pod) {
	expirationSeconds := int64(86400)

	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: stsTokenVolumeName,
		VolumeSource: coreapi.VolumeSource{
			Projected: &coreapi.ProjectedVolumeSource{
				Sources: []coreapi.VolumeProjection{{
					ServiceAccountToken: &coreapi.ServiceAccountTokenProjection{
						Audience:          "sts.amazonaws.com",
						ExpirationSeconds: &expirationSeconds,
						Path:              "token",
					},
				}},
			},
		},
	})

	stsConfigCMName := stsConfigMapName(pod.Labels[MultiStageTestLabel])
	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: stsConfigVolumeName,
		VolumeSource: coreapi.VolumeSource{
			ConfigMap: &coreapi.ConfigMapVolumeSource{
				LocalObjectReference: coreapi.LocalObjectReference{
					Name: stsConfigCMName,
				},
			},
		},
	})

	container := &pod.Spec.Containers[0]
	container.VolumeMounts = append(container.VolumeMounts,
		coreapi.VolumeMount{
			Name:      stsTokenVolumeName,
			MountPath: stsTokenMountPath,
			ReadOnly:  true,
		},
		coreapi.VolumeMount{
			Name:      stsConfigVolumeName,
			MountPath: stsConfigMountPath,
			ReadOnly:  true,
		},
	)
}

func addCliInjector(imagestream string, pod *coreapi.Pod) {
	volumeName := "cli"
	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: volumeName,
		VolumeSource: coreapi.VolumeSource{
			EmptyDir: &coreapi.EmptyDirVolumeSource{},
		},
	})
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, coreapi.Container{
		Name:    "inject-cli",
		Image:   fmt.Sprintf("%s:cli-artifacts", imagestream),
		Command: []string{"/bin/sh"},
		// to allow the oc team to freely upgrade RHEL version shipped in the release,
		// We will explicitly request rhel8 version used in CI and
		// if we decide to update to newer rhel in CI, you'll need to update
		// this line to pick appropriate oc version (i.e. oc.rhel9).
		// Additionally, we need to check the existence of path because releases < 4.15 does not have oc.rhel8,
		// and we fall back to old path due to backwards compatibility.
		Args: []string{"-c", fmt.Sprintf("ARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/'); if [[ -e /usr/share/openshift/linux_${ARCH}/oc.rhel8 ]]; then /bin/cp /usr/share/openshift/linux_${ARCH}/oc.rhel8 %s; else /bin/cp /usr/share/openshift/linux_${ARCH}/oc %s; fi", path.Join(CliMountPath, "oc"), CliMountPath)},
		VolumeMounts: []coreapi.VolumeMount{{
			Name:      volumeName,
			MountPath: CliMountPath,
		}},
	})
	container := &pod.Spec.Containers[0]
	container.VolumeMounts = append(container.VolumeMounts, coreapi.VolumeMount{
		Name:      volumeName,
		MountPath: CliMountPath,
	})
	container.Env = append(container.Env, coreapi.EnvVar{
		Name:  api.CliEnv,
		Value: CliMountPath,
	})
}

func addSharedDirSecret(secret string, pod *coreapi.Pod) {
	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: secret,
		VolumeSource: coreapi.VolumeSource{
			Secret: &coreapi.SecretVolumeSource{SecretName: secret},
		},
	})
	pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, coreapi.VolumeMount{
		Name:      secret,
		MountPath: SecretMountPath,
	})
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, coreapi.EnvVar{
		Name:  SecretMountEnv,
		Value: SecretMountPath,
	})
}

func addCredentials(credentials []api.CredentialReference, pod *coreapi.Pod, useCSI bool) {
	addK8sSecretVolumes := func(creds []api.CredentialReference) {
		for _, credential := range creds {
			name := csi_secrets.SourceSecretName(credential.Namespace, credential.Name)
			volumeName := csi_secrets.K8sSecretVolumeName(credential.Namespace, credential.Name)
			pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
				Name: volumeName,
				VolumeSource: coreapi.VolumeSource{
					Secret: &coreapi.SecretVolumeSource{SecretName: name},
				},
			})
			pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, coreapi.VolumeMount{
				Name:      volumeName,
				MountPath: credential.MountPath,
			})
		}
	}

	if useCSI {
		var k8sSecretCreds []api.CredentialReference
		var gsmCreds []api.CredentialReference
		for _, cred := range credentials {
			if csi_secrets.IsK8sSecretReference(cred) {
				k8sSecretCreds = append(k8sSecretCreds, cred)
			} else if csi_secrets.IsGSMReference(cred) {
				gsmCreds = append(gsmCreds, cred)
			}
		}

		addK8sSecretVolumes(k8sSecretCreds)

		// Add GSM credentials as CSI volumes
		collectionMountGroups := csi_secrets.GroupCredentialsByMountPath(gsmCreds)
		for _, credentials := range collectionMountGroups {
			mountPath := credentials[0].MountPath

			csiVolumeName := csi_secrets.GetCSIVolumeName(pod.Namespace, credentials)
			csiVolume := csi_secrets.BuildCSIVolume(csiVolumeName, csi_secrets.GetSPCName(pod.Namespace, credentials))
			pod.Spec.Volumes = append(pod.Spec.Volumes, csiVolume)
			pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, coreapi.VolumeMount{
				Name:      csiVolumeName,
				MountPath: mountPath,
			})
		}
	} else {
		//TODO: this is the old way, delete after we have enabled CSI Secrets for all repos
		addK8sSecretVolumes(credentials)
	}
}

func commandConfigMapForTest(testName string) string {
	return fmt.Sprintf("%s-commands", testName)
}

func addCommandScript(name string, pod *coreapi.Pod) {
	volumeName := "commands-script"
	mode := int32(0o777)
	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: volumeName,
		VolumeSource: coreapi.VolumeSource{
			ConfigMap: &coreapi.ConfigMapVolumeSource{
				LocalObjectReference: coreapi.LocalObjectReference{
					Name: name,
				},
				DefaultMode: &mode,
			},
		},
	})
	container := &pod.Spec.Containers[0]
	container.VolumeMounts = append(container.VolumeMounts, coreapi.VolumeMount{
		Name:      volumeName,
		MountPath: CommandScriptMountPath,
	})
}

func addLeaseProxyScripts(pod *coreapi.Pod, c *coreapi.Container) {
	pod.Spec.Volumes = append(pod.Spec.Volumes, coreapi.Volume{
		Name: "lease-proxy",
		VolumeSource: coreapi.VolumeSource{
			ConfigMap: &coreapi.ConfigMapVolumeSource{
				LocalObjectReference: coreapi.LocalObjectReference{
					Name: api.LeaseProxyConfigMapName,
				},
			},
		},
	})
	c.VolumeMounts = append(c.VolumeMounts, coreapi.VolumeMount{
		Name:      "lease-proxy",
		MountPath: leaseProxyScriptsMountPath,
		ReadOnly:  true,
	})
	c.Env = append(c.Env, coreapi.EnvVar{
		Name:  "LEASE_PROXY_CLIENT_SH",
		Value: leaseProxyScriptsMountPath + "/client.sh",
	})
}
