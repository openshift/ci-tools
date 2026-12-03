package steps

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	buildapi "github.com/openshift/api/build/v1"

	"github.com/openshift/ci-tools/pkg/api"
)

func TestImagesFor(t *testing.T) {
	var testCases = []struct {
		name          string
		config        api.ProjectDirectoryImageBuildStepConfiguration
		workingDir    workingDir
		isBundleImage isBundleImage
		sourceTag     api.PipelineImageStreamTagReference
		images        []buildapi.ImageSource
		expectError   bool
	}{
		{
			name: "normal build",
			config: api.ProjectDirectoryImageBuildStepConfiguration{
				To: "output",
				ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
					Inputs: map[string]api.ImageBuildInputs{
						"input": {
							Paths: []api.ImageSourcePath{
								{SourcePath: "first-source", DestinationDir: "first-dest"},
								{SourcePath: "second-source", DestinationDir: "second-dest"},
							},
							As: []string{"asname", "asother"},
						},
					},
					ContextDir: "context",
				},
			},
			workingDir: func(tag string) (string, error) {
				return "dir", nil
			},
			isBundleImage: func(tag string) bool {
				return false
			},
			sourceTag: api.PipelineImageStreamTagReferenceSource,
			images: []buildapi.ImageSource{
				{
					From: corev1.ObjectReference{
						Kind: "ImageStreamTag",
						Name: "pipeline:input",
					},
					As: []string{"asname", "asother"},
					Paths: []buildapi.ImageSourcePath{
						{SourcePath: "first-source", DestinationDir: "first-dest"},
						{SourcePath: "second-source", DestinationDir: "second-dest"},
					},
				},
				{
					From: corev1.ObjectReference{
						Kind: "ImageStreamTag",
						Name: "pipeline:src",
					},
					Paths: []buildapi.ImageSourcePath{
						{SourcePath: "dir/context/.", DestinationDir: "."},
					},
				},
			},
			expectError: false,
		},
		{
			name: "user overwrites input",
			config: api.ProjectDirectoryImageBuildStepConfiguration{
				To: "output",
				ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
					Inputs: map[string]api.ImageBuildInputs{
						"input": {
							Paths: []api.ImageSourcePath{
								{SourcePath: "first-source", DestinationDir: "first-dest"},
								{SourcePath: "second-source", DestinationDir: "second-dest"},
							},
							As: []string{"asname", "asother"},
						},
						"src": {
							Paths: []api.ImageSourcePath{
								{SourcePath: "custom-source", DestinationDir: "custom-dest"},
							},
							As: []string{"assrc"},
						},
					},
					ContextDir: "context",
				},
			},
			workingDir: func(tag string) (string, error) {
				return "dir", nil
			},
			isBundleImage: func(tag string) bool {
				return false
			},
			sourceTag: api.PipelineImageStreamTagReferenceSource,
			images: []buildapi.ImageSource{
				{
					From: corev1.ObjectReference{
						Kind: "ImageStreamTag",
						Name: "pipeline:input",
					},
					As: []string{"asname", "asother"},
					Paths: []buildapi.ImageSourcePath{
						{SourcePath: "first-source", DestinationDir: "first-dest"},
						{SourcePath: "second-source", DestinationDir: "second-dest"},
					},
				},
				{
					From: corev1.ObjectReference{
						Kind: "ImageStreamTag",
						Name: "pipeline:src",
					},
					As: []string{"assrc"},
					Paths: []buildapi.ImageSourcePath{
						{SourcePath: "custom-source", DestinationDir: "custom-dest"},
					},
				},
			},
			expectError: false,
		},
		{
			name: "fails to get working dir",
			config: api.ProjectDirectoryImageBuildStepConfiguration{
				To: "output",
				ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
					Inputs: map[string]api.ImageBuildInputs{
						"input": {
							Paths: []api.ImageSourcePath{
								{SourcePath: "first-source", DestinationDir: "first-dest"},
								{SourcePath: "second-source", DestinationDir: "second-dest"},
							},
							As: []string{"asname", "asother"},
						},
					},
					ContextDir: "context",
				},
			},
			workingDir: func(tag string) (string, error) {
				return "dir", errors.New("oops")
			},
			isBundleImage: func(tag string) bool {
				return false
			},
			expectError: true,
		},
		{
			name: "bundle image build",
			config: api.ProjectDirectoryImageBuildStepConfiguration{
				To: "output",
				ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
					Inputs: map[string]api.ImageBuildInputs{
						"input": {
							Paths: []api.ImageSourcePath{
								{SourcePath: "first-source", DestinationDir: "first-dest"},
								{SourcePath: "second-source", DestinationDir: "second-dest"},
							},
							As: []string{"asname", "asother"},
						},
					},
					ContextDir: "context",
				},
			},
			workingDir: func(tag string) (string, error) {
				return "dir", nil
			},
			isBundleImage: func(tag string) bool {
				return true
			},
			sourceTag: api.PipelineImageStreamTagReferenceBundleSource,
			images: []buildapi.ImageSource{
				{
					From: corev1.ObjectReference{
						Kind: "ImageStreamTag",
						Name: "pipeline:input",
					},
					As: []string{"asname", "asother"},
					Paths: []buildapi.ImageSourcePath{
						{SourcePath: "first-source", DestinationDir: "first-dest"},
						{SourcePath: "second-source", DestinationDir: "second-dest"},
					},
				},
				{
					From: corev1.ObjectReference{
						Kind: "ImageStreamTag",
						Name: "pipeline:src-bundle",
					},
					Paths: []buildapi.ImageSourcePath{
						{SourcePath: "dir/context/.", DestinationDir: "."},
					},
				},
			},
			expectError: false,
		},
		{
			name: "index image build",
			config: api.ProjectDirectoryImageBuildStepConfiguration{
				To: "ci-index-0",
				ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
					Inputs: map[string]api.ImageBuildInputs{
						"input": {
							Paths: []api.ImageSourcePath{
								{SourcePath: "first-source", DestinationDir: "first-dest"},
								{SourcePath: "second-source", DestinationDir: "second-dest"},
							},
							As: []string{"asname", "asother"},
						},
					},
					ContextDir: "context",
				},
			},
			workingDir: func(tag string) (string, error) {
				return "dir", nil
			},
			isBundleImage: func(tag string) bool {
				return false
			},
			sourceTag: api.PipelineImageStreamTagReference("ci-index-0-gen"),
			images: []buildapi.ImageSource{
				{
					From: corev1.ObjectReference{
						Kind: "ImageStreamTag",
						Name: "pipeline:input",
					},
					As: []string{"asname", "asother"},
					Paths: []buildapi.ImageSourcePath{
						{SourcePath: "first-source", DestinationDir: "first-dest"},
						{SourcePath: "second-source", DestinationDir: "second-dest"},
					},
				},
				{
					From: corev1.ObjectReference{
						Kind: "ImageStreamTag",
						Name: "pipeline:ci-index-0-gen",
					},
					Paths: []buildapi.ImageSourcePath{
						{SourcePath: "dir/.", DestinationDir: "."},
					},
				},
			},
			expectError: false,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			sourceTag, images, err := imagesFor(testCase.config, testCase.workingDir, testCase.isBundleImage)
			if testCase.expectError && err == nil {
				t.Errorf("%s: expected an error but got none", testCase.name)
			}
			if !testCase.expectError && err != nil {
				t.Errorf("%s: expected no error but got one: %v", testCase.name, err)
			}
			if diff := cmp.Diff(testCase.sourceTag, sourceTag); diff != "" {
				t.Errorf("%s: got incorrect source tag: %v", testCase.name, diff)
			}
			if diff := cmp.Diff(testCase.images, images); diff != "" {
				t.Errorf("%s: got incorrect images: %v", testCase.name, diff)
			}
		})
	}
}

func TestProjectDirectoryImageBuildStepResolveMultiArch(t *testing.T) {
	testCases := []struct {
		name              string
		config            api.ProjectDirectoryImageBuildStepConfiguration
		nodeArchitectures []string
		fromDependents    []string
		expected          []string
	}{
		{
			name:     "default builds amd64",
			expected: []string{"amd64"},
		},
		{
			name:     "additional architectures are added to amd64",
			config:   api.ProjectDirectoryImageBuildStepConfiguration{AdditionalArchitectures: []string{"arm64"}},
			expected: []string{"amd64", "arm64"},
		},
		{
			name:     "architecture capabilities are added to amd64 and other capabilities are ignored",
			config:   api.ProjectDirectoryImageBuildStepConfiguration{Capabilities: []string{"arm64", "intranet"}},
			expected: []string{"amd64", "arm64"},
		},
		{
			name:              "legacy multi_arch adds every cluster node architecture",
			config:            api.ProjectDirectoryImageBuildStepConfiguration{MultiArch: true},
			nodeArchitectures: []string{"amd64", "arm64", "s390x"},
			expected:          []string{"amd64", "arm64", "s390x"},
		},
		{
			name:           "architectures required by dependents are added to a default image",
			fromDependents: []string{"arm64"},
			expected:       []string{"amd64", "arm64"},
		},
		{
			name:     "node architecture arm64 builds only arm64",
			config:   api.ProjectDirectoryImageBuildStepConfiguration{NodeArchitecture: api.NodeArchitectureARM64},
			expected: []string{"arm64"},
		},
		{
			name:     "node architecture arm64 with a redundant arm64 capability builds only arm64",
			config:   api.ProjectDirectoryImageBuildStepConfiguration{NodeArchitecture: api.NodeArchitectureARM64, Capabilities: []string{"arm64", "intranet"}},
			expected: []string{"arm64"},
		},
		{
			name:           "node architecture arm64 ignores architectures required by dependents",
			config:         api.ProjectDirectoryImageBuildStepConfiguration{NodeArchitecture: api.NodeArchitectureARM64},
			fromDependents: []string{"amd64", "arm64"},
			expected:       []string{"arm64"},
		},
		{
			name:              "node architecture amd64 builds only amd64",
			config:            api.ProjectDirectoryImageBuildStepConfiguration{NodeArchitecture: api.NodeArchitectureAMD64},
			nodeArchitectures: []string{"amd64", "arm64"},
			fromDependents:    []string{"arm64"},
			expected:          []string{"amd64"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			step := ProjectDirectoryImageBuildStep(tc.config, &api.ReleaseBuildConfiguration{}, nil, &buildClient{nodeArchitectures: tc.nodeArchitectures}, nil, &api.JobSpec{}, nil, nil)
			multiArchStep, ok := step.(api.MultiArchStep)
			if !ok {
				t.Fatal("project image step does not implement api.MultiArchStep")
			}
			multiArchStep.AddArchitectures(tc.fromDependents)
			if diff := cmp.Diff(tc.expected, sets.List(multiArchStep.ResolveMultiArch())); diff != "" {
				t.Errorf("unexpected result (-want +got):\n%s", diff)
			}
		})
	}
}

// submittedBuild is the part of a build created by projectDirectoryImageBuildStep.Run that
// determines where it runs and which pipeline tag it writes.
type submittedBuild struct {
	Name         string
	Architecture string
	Output       string
}

func TestProjectDirectoryImageBuildStepRun(t *testing.T) {
	const namespace = "target-namespace"
	testCases := []struct {
		name          string
		config        api.ProjectDirectoryImageBuildStepConfiguration
		architectures []string
		expected      []submittedBuild
	}{
		{
			name:          "default image is built per architecture for a manifest list",
			config:        api.ProjectDirectoryImageBuildStepConfiguration{To: "tool"},
			architectures: []string{"amd64"},
			expected:      []submittedBuild{{Name: "tool-amd64", Architecture: "amd64", Output: "pipeline:tool-amd64"}},
		},
		{
			name:          "arm64 node architecture builds one arm64 image into the canonical tag",
			config:        api.ProjectDirectoryImageBuildStepConfiguration{To: "tool", NodeArchitecture: api.NodeArchitectureARM64},
			architectures: []string{"amd64", "arm64"},
			expected:      []submittedBuild{{Name: "tool", Architecture: "arm64", Output: "pipeline:tool"}},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client, podClient := newPendingBuildClients(t, namespace)
			s := &projectDirectoryImageBuildStep{
				config:             tc.config,
				releaseBuildConfig: &api.ReleaseBuildConfiguration{},
				client:             client,
				podClient:          podClient,
				jobSpec:            &api.JobSpec{},
				architectures:      sets.New[string](tc.architectures...),
			}
			s.jobSpec.SetNamespace(namespace)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := s.Run(ctx); err == nil || !strings.Contains(err.Error(), "didn't start running") {
				t.Fatalf("expected a pending-timeout error proving the builds were created and watched, got: %v", err)
			}

			builds := &buildapi.BuildList{}
			if err := client.List(context.Background(), builds, ctrlruntimeclient.InNamespace(namespace)); err != nil {
				t.Fatalf("failed to list builds: %v", err)
			}
			var actual []submittedBuild
			for _, b := range builds.Items {
				actual = append(actual, submittedBuild{Name: b.Name, Architecture: b.Spec.NodeSelector[corev1.LabelArchStable], Output: b.Spec.Output.To.Name})
			}
			if diff := cmp.Diff(tc.expected, actual); diff != "" {
				t.Errorf("unexpected builds (-want +got):\n%s", diff)
			}
		})
	}
}
