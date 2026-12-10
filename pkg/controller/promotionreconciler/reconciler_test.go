package promotionreconciler

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/sirupsen/logrus"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/prow/pkg/github"

	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/config"
	"github.com/openshift/ci-tools/pkg/controller/promotionreconciler/prowjobreconciler"
	"github.com/openshift/ci-tools/pkg/load/agents"
)

type fakeQuay struct {
	image publishedImage
	err   error
}

func (q fakeQuay) read(_ context.Context, _ api.ImageStreamTagReference) (publishedImage, error) {
	return q.image, q.err
}

type fakeGitHub struct {
	ref   string
	err   error
	calls int
}

func (g *fakeGitHub) GetRef(_, _, _ string) (string, error) {
	g.calls++
	return g.ref, g.err
}

type promotionQueue struct {
	jobs []prowjobreconciler.OrgRepoBranchCommit
}

func (q *promotionQueue) enqueue(job prowjobreconciler.OrgRepoBranchCommit) {
	q.jobs = append(q.jobs, job)
}

func TestReconcile(t *testing.T) {
	const (
		publishedDigest = "sha256:7c248dd0b9d8fc536b120de2003d2e17f6f765addd814f418c796d00e1b5e140"
		currentSource   = "quay-proxy.ci.openshift.org/openshift/ci@" + publishedDigest
		oldSource       = "quay-proxy.ci.openshift.org/openshift/ci@sha256:814502c8a1c6572b539fc1a642ae05fcfc56e489587771ed74d3019e5dc0a290"
	)
	registryError := errors.New("registry unavailable")
	headError := errors.New("GitHub unavailable")
	tests := []reconcileTestCase{
		{
			name:            "Quay-only tag on current commit needs no app.ci tag",
			namespace:       "ci",
			digest:          publishedDigest,
			publishedCommit: "head",
			wantGitHubCalls: 1,
		},
		{
			name:            "payload source reference is valid without an ImageStreamTag object",
			namespace:       "ocp",
			source:          currentSource,
			digest:          publishedDigest,
			publishedCommit: "head",
			wantGitHubCalls: 1,
		},
		{
			name:            "missing Quay-only tag queues recovery",
			namespace:       "ci",
			wantGitHubCalls: 1,
			wantJob:         true,
		},
		{
			name:            "missing Quay tag queues recovery even if app.ci has a reference",
			namespace:       "ocp",
			source:          currentSource,
			wantGitHubCalls: 1,
			wantJob:         true,
		},
		{
			name:            "payload reference points at an old digest",
			namespace:       "ocp",
			source:          oldSource,
			digest:          publishedDigest,
			publishedCommit: "head",
			wantGitHubCalls: 1,
			wantJob:         true,
		},
		{
			name:            "payload stream is missing",
			namespace:       "origin",
			digest:          publishedDigest,
			publishedCommit: "head",
			wantGitHubCalls: 1,
			wantJob:         true,
		},
		{
			name:            "older published commit queues recovery",
			namespace:       "ci",
			digest:          publishedDigest,
			publishedCommit: "previous",
			wantGitHubCalls: 1,
			wantJob:         true,
		},
		{
			name:      "absent build provenance does not imply stale commit",
			namespace: "ci",
			digest:    publishedDigest,
		},
		{
			name:            "build-if-affected may keep an older published commit",
			namespace:       "ci",
			digest:          publishedDigest,
			publishedCommit: "previous",
			buildIfAffected: true,
		},
		{
			name:            "images outside the repair window are left alone",
			namespace:       "ocp",
			digest:          publishedDigest,
			publishedAt:     time.Unix(1, 0),
			publishedCommit: "previous",
		},
		{
			name:          "a registry error does not trigger a build",
			namespace:     "ci",
			registryError: registryError,
			wantError:     registryError,
		},
		{
			name:            "temporary GitHub errors remain retryable",
			namespace:       "ci",
			headError:       headError,
			wantGitHubCalls: 1,
			wantError:       headError,
		},
		{
			name:            "deleted branch does not trigger a build",
			namespace:       "ci",
			headError:       github.NewNotFound(),
			wantGitHubCalls: 1,
		},
		{
			name:      "disabled promotions do not read the registry",
			namespace: "ci",
			disabled:  true,
		},
		{
			name:      "excluded streams are ignored on the periodic scan",
			namespace: "ocp-priv",
			excluded:  []*regexp.Regexp{regexp.MustCompile(`^ocp-priv/5\.2$`)},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

type reconcileTestCase struct {
	name            string
	namespace       string
	source          string
	digest          string
	publishedCommit string
	publishedAt     time.Time
	buildIfAffected bool
	disabled        bool
	excluded        []*regexp.Regexp
	registryError   error
	headError       error
	wantGitHubCalls int
	wantJob         bool
	wantError       error
}

func (tc reconcileTestCase) run(t *testing.T) {
	target := api.ImageStreamTagReference{Namespace: tc.namespace, Name: "5.2", Tag: "telemeter"}
	cfg := api.ReleaseBuildConfiguration{
		Metadata: api.Metadata{Org: "openshift", Repo: "telemeter", Branch: "main", Variant: "edge"},
	}
	cfg.Images.BuildIfAffected = tc.buildIfAffected
	cfg.PromotionConfiguration = &api.PromotionConfiguration{Targets: []api.PromotionTarget{{
		Namespace:        tc.namespace,
		Name:             target.Name,
		AdditionalImages: map[string]string{target.Tag: "src"},
		Disabled:         tc.disabled,
	}}}
	configs := agents.NewFakeConfigAgent(config.ByOrgRepo{"openshift": {"telemeter": {cfg}}})
	if err := configs.AddIndex(configIndexName, configIndexFn); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := imagev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	client := fake.NewClientBuilder().WithScheme(scheme)
	if tc.source != "" {
		client.WithObjects(&imagev1.ImageStream{
			ObjectMeta: metav1.ObjectMeta{Namespace: target.Namespace, Name: target.Name},
			Spec: imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{
				Name:            target.Tag,
				From:            &corev1.ObjectReference{Kind: "DockerImage", Name: tc.source},
				ReferencePolicy: imagev1.TagReferencePolicy{Type: imagev1.SourceTagReferencePolicy},
			}}},
			Status: imagev1.ImageStreamStatus{Tags: []imagev1.NamedTagEventList{{
				Tag:   target.Tag,
				Items: []imagev1.TagEvent{{DockerImageReference: tc.source}},
			}}},
		})
	}

	gh := &fakeGitHub{ref: "head", err: tc.headError}
	var queue promotionQueue
	r := &reconciler{
		log:     logrus.WithField("test", tc.name),
		configs: configs,
		streams: client.Build(),
		images: fakeQuay{
			err: tc.registryError,
			image: publishedImage{
				digest:  tc.digest,
				created: tc.publishedAt,
				labels: map[string]string{
					"io.openshift.build.source-location": "https://github.com/openshift/telemeter",
					"io.openshift.build.commit.ref":      "main",
					"io.openshift.build.commit.id":       tc.publishedCommit,
				},
			},
		},
		github:  gh,
		enqueue: queue.enqueue,
		ignored: tc.excluded,
		since:   15 * 24 * time.Hour,
	}
	_, err := r.Reconcile(context.Background(), targetRequest(target.ISTagName()))
	if !errors.Is(err, tc.wantError) {
		t.Errorf("unexpected error %v, want %v", err, tc.wantError)
	}
	if gh.calls != tc.wantGitHubCalls {
		t.Errorf("got %d GitHub calls, want %d", gh.calls, tc.wantGitHubCalls)
	}
	var want []prowjobreconciler.OrgRepoBranchCommit
	if tc.wantJob {
		want = []prowjobreconciler.OrgRepoBranchCommit{{
			Org: "openshift", Repo: "telemeter", Branch: "main", Commit: "head", Variant: "edge",
		}}
	}
	if diff := cmp.Diff(want, queue.jobs); diff != "" {
		t.Errorf("unexpected queued jobs (-want +got):\n%s", diff)
	}
}

func TestConfigIndexFn(t *testing.T) {
	tests := []configIndexTestCase{
		{
			name: "indexes Quay-only and payload destinations",
			want: []string{"ci/example:latest", "ocp/stable:example"},
		},
		{
			name:             "excludes non-QCI registry overrides",
			registryOverride: "registry.example.com",
			want:             []string{},
		},
		{
			name:     "excludes disabled targets",
			disabled: true,
			want:     []string{"ci/example:latest"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

type configIndexTestCase struct {
	name             string
	registryOverride string
	disabled         bool
	want             []string
}

func (tc configIndexTestCase) run(t *testing.T) {
	cfg := api.ReleaseBuildConfiguration{}
	cfg.PromotionConfiguration = &api.PromotionConfiguration{
		RegistryOverride: tc.registryOverride,
		Targets: []api.PromotionTarget{
			{
				Namespace:        "ocp",
				Name:             "stable",
				AdditionalImages: map[string]string{"example": "src"},
				Disabled:         tc.disabled,
			},
			{
				Namespace:        "ci",
				Tag:              "latest",
				AdditionalImages: map[string]string{"example": "src"},
			},
		},
	}
	if diff := cmp.Diff(tc.want, configIndexFn(cfg), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("unexpected promotion targets (-want +got):\n%s", diff)
	}
}
