package promotionreconciler

import (
	"fmt"
	"net/http"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/openshift/ci-tools/pkg/api"
)

func TestLinuxImageDigest(t *testing.T) {
	amd64 := v1.Descriptor{
		MediaType: types.OCIManifestSchema1,
		Digest:    v1.Hash{Algorithm: "sha256", Hex: "amd64"},
		Platform:  &v1.Platform{OS: "linux", Architecture: "amd64"},
	}
	arm64 := v1.Descriptor{
		MediaType: types.DockerManifestSchema2,
		Digest:    v1.Hash{Algorithm: "sha256", Hex: "arm64"},
		Platform:  &v1.Platform{OS: "linux", Architecture: "arm64"},
	}
	attestation := v1.Descriptor{
		MediaType: types.OCIManifestSchema1,
		Digest:    v1.Hash{Algorithm: "sha256", Hex: "attestation"},
		Platform:  &v1.Platform{OS: "unknown", Architecture: "unknown"},
	}
	tests := []linuxImageDigestTestCase{
		{
			name:      "uses amd64 when available",
			manifests: []v1.Descriptor{arm64, attestation, amd64},
			want:      amd64.Digest,
		},
		{
			name:      "supports arm64-only images",
			manifests: []v1.Descriptor{attestation, arm64},
			want:      arm64.Digest,
		},
		{
			name:      "attestations are not runnable images",
			manifests: []v1.Descriptor{attestation},
			wantError: "Quay manifest index contains no Linux image",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

type linuxImageDigestTestCase struct {
	name      string
	manifests []v1.Descriptor
	want      v1.Hash
	wantError string
}

func (tc linuxImageDigestTestCase) run(t *testing.T) {
	got, err := linuxImageDigest(tc.manifests)
	var message string
	if err != nil {
		message = err.Error()
	}
	if message != tc.wantError {
		t.Errorf("unexpected error %q, want %q", message, tc.wantError)
	}
	if got != tc.want {
		t.Errorf("unexpected digest %v, want %v", got, tc.want)
	}
}

func TestPublishedImageCommitFor(t *testing.T) {
	tests := []publishedCommitTestCase{
		{
			name:   "matches build provenance",
			repo:   "https://github.com/openshift/telemeter.git",
			branch: "main",
			want:   "abc123",
		},
		{
			name:   "ignores commit for a mirrored image from another repository",
			repo:   "https://github.com/openshift/other",
			branch: "main",
		},
		{
			name:   "ignores commit for an image from another branch",
			repo:   "https://github.com/openshift/telemeter",
			branch: "release-5.2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

type publishedCommitTestCase struct {
	name   string
	repo   string
	branch string
	want   string
}

func (tc publishedCommitTestCase) run(t *testing.T) {
	image := publishedImage{labels: map[string]string{
		"io.openshift.build.source-location": tc.repo,
		"io.openshift.build.commit.ref":      tc.branch,
		"io.openshift.build.commit.id":       "abc123",
	}}
	metadata := api.Metadata{Org: "openshift", Repo: "telemeter", Branch: "main"}
	if commit := image.commitFor(metadata); commit != tc.want {
		t.Errorf("unexpected commit %q, want %q", commit, tc.want)
	}
}

func TestManifestUnknown(t *testing.T) {
	tests := []manifestUnknownTestCase{
		{
			name: "confirmed missing manifest",
			err: fmt.Errorf("get manifest: %w", &transport.Error{
				StatusCode: http.StatusNotFound,
				Errors:     []transport.Diagnostic{{Code: transport.ManifestUnknownErrorCode}},
			}),
			want: true,
		},
		{
			name: "unrelated 404 is retryable",
			err:  &transport.Error{StatusCode: http.StatusNotFound},
		},
		{
			name: "404 for the repository is retryable",
			err: &transport.Error{
				StatusCode: http.StatusNotFound,
				Errors:     []transport.Diagnostic{{Code: transport.NameUnknownErrorCode}},
			},
		},
		{
			name: "authentication error is retryable",
			err: &transport.Error{
				StatusCode: http.StatusUnauthorized,
				Errors:     []transport.Diagnostic{{Code: transport.UnauthorizedErrorCode}},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

type manifestUnknownTestCase struct {
	name string
	err  error
	want bool
}

func (tc manifestUnknownTestCase) run(t *testing.T) {
	if got := manifestUnknown(tc.err); got != tc.want {
		t.Errorf("manifestUnknown(%v) = %t, want %t", tc.err, got, tc.want)
	}
}
