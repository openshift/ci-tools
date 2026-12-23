package prow

import (
	corev1 "k8s.io/api/core/v1"
	prowconfig "sigs.k8s.io/prow/pkg/config"
)

// ConfigWithRegistryPullPreset returns a Prow config that mounts the registry pull credentials for jobs selecting the preset.
func ConfigWithRegistryPullPreset() *prowconfig.Config {
	return &prowconfig.Config{
		JobConfig: prowconfig.JobConfig{
			Presets: []prowconfig.Preset{{
				Labels: map[string]string{"presets.ci.openshift.io/registry-pull": "true"},
				Volumes: []corev1.Volume{{
					Name: "pull-secret",
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{SecretName: "registry-pull-credentials"},
					},
				}},
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "pull-secret",
					MountPath: "/etc/pull-secret",
					ReadOnly:  true,
				}},
			}},
		},
	}
}
