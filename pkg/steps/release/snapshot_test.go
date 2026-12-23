package release

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	coreapi "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/api"
)

func TestSnapshotImportSource(t *testing.T) {
	specPull := "quay-proxy.ci.openshift.org/openshift/ci@sha256:abc"
	base := api.ImageStreamTagReference{Namespace: "ocp", Name: "4.18", Tag: "cluster-version-operator"}
	artLatestCLI := api.QuayImageReference(api.ImageStreamTagReference{
		Namespace: "ocp-arm64",
		Name:      "4.20-art-latest-arm64",
		Tag:       "cli",
	})
	tests := []struct {
		name       string
		namespace  string
		stream     string
		tag        string
		source     *imagev1.ImageStream
		tagSources map[string]coreapi.ObjectReference
		wantOK     bool
		wantFrom   *coreapi.ObjectReference
	}{
		{
			name:   "ocp spec first",
			stream: "4.18",
			tag:    base.Tag,
			source: &imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ocp", Name: "4.18"},
				Spec: imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{
					Name: base.Tag,
					From: &coreapi.ObjectReference{Kind: "DockerImage", Name: specPull},
				}}},
			},
			wantOK:   true,
			wantFrom: &coreapi.ObjectReference{Kind: "DockerImage", Name: specPull},
		},
		{
			name:     "consolidated quay fallback",
			stream:   "4.18",
			tag:      base.Tag,
			source:   &imagev1.ImageStream{ObjectMeta: metav1.ObjectMeta{Namespace: "ocp", Name: "4.18"}},
			wantOK:   true,
			wantFrom: &coreapi.ObjectReference{Kind: "DockerImage", Name: api.QuayImageReference(base)},
		},
		{
			name:     "ocp missing source imagestream without tag sources",
			stream:   "4.22",
			tag:      base.Tag,
			wantOK:   true,
			wantFrom: &coreapi.ObjectReference{Kind: "DockerImage", Name: api.QuayImageReference(api.ImageStreamTagReference{Namespace: "ocp", Name: "4.22", Tag: base.Tag})},
		},
		{
			name:   "uses tag sources when resolver provides them",
			stream: "5.1",
			tag:    "cli",
			tagSources: map[string]coreapi.ObjectReference{
				"cli":                {Kind: "DockerImage", Name: specPull},
				"karpenter-operator": {Kind: "DockerImage", Name: api.ServiceDomainAPPCIRegistry + "/origin/4.23:cli"},
			},
			wantOK:   true,
			wantFrom: &coreapi.ObjectReference{Kind: "DockerImage", Name: specPull},
		},
		{
			name:   "ocp uses integrated stream spec when source missing",
			stream: "5.1",
			tag:    "karpenter-operator",
			tagSources: map[string]coreapi.ObjectReference{
				"karpenter-operator": {Kind: "DockerImage", Name: specPull},
			},
			wantOK:   true,
			wantFrom: &coreapi.ObjectReference{Kind: "DockerImage", Name: specPull},
		},
		{
			name:   "rejects internal registry tag source",
			stream: "5.1",
			tag:    "cli",
			tagSources: map[string]coreapi.ObjectReference{
				"cli": {Kind: "DockerImage", Name: api.ServiceDomainAPPCIRegistry + "/origin/4.23:cli"},
			},
			wantOK: false,
		},
		{
			name:   "rejects unsupported tag source kind",
			stream: "5.1",
			tag:    "cli",
			tagSources: map[string]coreapi.ObjectReference{
				"cli": {Kind: "ConfigMap", Name: "pull-secret"},
			},
			wantOK: false,
		},
		{
			name:   "ocp spec docker 4.23",
			stream: "4.23",
			tag:    "cli",
			source: &imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ocp", Name: "4.23"},
				Spec: imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{
					Name: "cli",
					From: &coreapi.ObjectReference{Kind: "DockerImage", Name: specPull},
				}}},
			},
			wantOK:   true,
			wantFrom: &coreapi.ObjectReference{Kind: "DockerImage", Name: specPull},
		},
		{
			name:     "default quay float",
			stream:   "4.23",
			tag:      "cli",
			source:   &imagev1.ImageStream{ObjectMeta: metav1.ObjectMeta{Namespace: "ocp", Name: "4.23"}},
			wantOK:   true,
			wantFrom: &coreapi.ObjectReference{Kind: "DockerImage", Name: api.QuayImageReference(api.ImageStreamTagReference{Namespace: "ocp", Name: "4.23", Tag: "cli"})},
		},
		{
			name:      "okd scos spec first",
			namespace: "origin",
			stream:    "scos-5.1",
			tag:       "tools",
			source: &imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Namespace: "origin", Name: "scos-5.1"},
				Spec: imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{
					Name: "tools",
					From: &coreapi.ObjectReference{Kind: "DockerImage", Name: specPull},
				}}},
			},
			wantOK:   true,
			wantFrom: &coreapi.ObjectReference{Kind: "DockerImage", Name: specPull},
		},
		{
			name:      "okd scos quay fallback",
			namespace: "origin",
			stream:    "scos-5.1",
			tag:       "tools",
			source:    &imagev1.ImageStream{ObjectMeta: metav1.ObjectMeta{Namespace: "origin", Name: "scos-5.1"}},
			wantOK:    true,
			wantFrom:  &coreapi.ObjectReference{Kind: "DockerImage", Name: api.QuayImageReference(api.ImageStreamTagReference{Namespace: "origin", Name: "scos-5.1", Tag: "tools"})},
		},
		{
			name:      "ocp-arm64 prefers resolver TagSources from art-latest",
			namespace: "ocp-arm64",
			stream:    "4.20",
			tag:       "cli",
			source: &imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ocp-arm64", Name: "4.20"},
			},
			tagSources: map[string]coreapi.ObjectReference{
				"cli": {Kind: "DockerImage", Name: artLatestCLI},
			},
			wantOK:   true,
			wantFrom: &coreapi.ObjectReference{Kind: "DockerImage", Name: artLatestCLI},
		},
		{
			name:      "fills empty namespace on relative ImageStreamTag TagSources",
			namespace: "ocp-priv",
			stream:    "5.0",
			tag:       "cli",
			tagSources: map[string]coreapi.ObjectReference{
				"cli": {Kind: "ImageStreamTag", Name: "shared:cli"},
			},
			wantOK: true,
			wantFrom: &coreapi.ObjectReference{
				Kind:      "ImageStreamTag",
				Namespace: "ocp-priv",
				Name:      "shared:cli",
			},
		},
		{
			name:      "ocp-arm64 numeric fallback uses QuayImageReference when TagSources cleared",
			namespace: "ocp-arm64",
			stream:    "4.20",
			tag:       "rhel-coreos",
			source: &imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ocp-arm64", Name: "4.20"},
			},
			wantOK: true,
			wantFrom: &coreapi.ObjectReference{Kind: "DockerImage", Name: api.QuayImageReference(api.ImageStreamTagReference{
				Namespace: "ocp-arm64",
				Name:      "4.20",
				Tag:       "rhel-coreos",
			})},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			namespace := tt.namespace
			if namespace == "" {
				namespace = "ocp"
			}
			from, ok := snapshotImportSource(namespace, tt.stream, tt.tag, tt.source, tt.tagSources)
			if diff := cmp.Diff(tt.wantOK, ok); diff != "" {
				t.Fatalf("ok mismatch (-want +got):\n%s", diff)
			}
			if !ok {
				return
			}
			if diff := cmp.Diff(tt.wantFrom, from); diff != "" {
				t.Fatalf("from mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
