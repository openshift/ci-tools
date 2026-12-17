package steps

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	fakectrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	prowv1 "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	"sigs.k8s.io/prow/pkg/pod-utils/downwardapi"

	hivev1 "github.com/openshift/hive/apis/hive/v1"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/secrets"
	"github.com/openshift/ci-tools/pkg/steps/loggingclient"
	"github.com/openshift/ci-tools/pkg/testhelper"
)

func aClusterPool() *hivev1.ClusterPool {
	return &hivev1.ClusterPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ci-ocp-4.7.0-amd64-aws-us-east-1",
			Namespace: "ci-cluster-pool",
			Labels: map[string]string{
				"product":      "ocp",
				"version":      "4.7.0",
				"architecture": "amd64",
				"cloud":        "aws",
				"owner":        "dpp",
				"region":       "us-east-1",
			},
		},
	}
}

func aClusterDeployment() *hivev1.ClusterDeployment {
	return &hivev1.ClusterDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ci-ocp-4.7.0-amd64-aws-us-east-1-ccx23",
			Namespace: "ci-ocp-4.7.0-amd64-aws-us-east-1-ccx23",
		},
		Spec: hivev1.ClusterDeploymentSpec{
			ClusterMetadata: &hivev1.ClusterMetadata{
				AdminKubeconfigSecretRef: corev1.LocalObjectReference{
					Name: "ci-openshift-46-aws-us-east-1-ccx23-0-gpjsf-admin-kubeconfig",
				},
				AdminPasswordSecretRef: &corev1.LocalObjectReference{
					Name: "ci-openshift-46-aws-us-east-1-ccx23-0-gpjsf-admin-password",
				},
			},
		},
	}
}

func aKubeconfigSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ci-openshift-46-aws-us-east-1-ccx23-0-gpjsf-admin-kubeconfig",
			Namespace: "ci-ocp-4.7.0-amd64-aws-us-east-1-ccx23",
		},
		Data: map[string][]byte{
			"kubeconfig": []byte("some-kubeconfig"),
		},
	}
}

func aPasswordSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ci-openshift-46-aws-us-east-1-ccx23-0-gpjsf-admin-password",
			Namespace: "ci-ocp-4.7.0-amd64-aws-us-east-1-ccx23",
		},
		Data: map[string][]byte{
			"password": []byte("some-kubeadmin-password"),
		},
	}
}

func init() {
	if err := hivev1.AddToScheme(scheme.Scheme); err != nil {
		panic(fmt.Sprintf("failed to add hivev1 to scheme: %v", err))
	}
}

func TestClusterClaimStepAcquireCluster(t *testing.T) {
	testCases := []struct {
		name          string
		clusterClaim  *api.ClusterClaim
		jobSpec       *api.JobSpec
		hiveClient    ctrlruntimeclient.WithWatch
		client        loggingclient.LoggingClient
		waitForClaim  func(ctx context.Context, client ctrlruntimeclient.WithWatch, ns, name string, timeout time.Duration) (*hivev1.ClusterClaim, error)
		expected      *hivev1.ClusterClaim
		expectedError error
		verifyFunc    func(client ctrlruntimeclient.Client) error
	}{
		{
			name: "happy path",
			clusterClaim: &api.ClusterClaim{
				Product:      api.ReleaseProductOCP,
				Version:      "4.7.0",
				Architecture: api.ReleaseArchitectureAMD64,
				Cloud:        api.CloudAWS,
				Owner:        "dpp",
				Timeout:      &prowv1.Duration{Duration: time.Hour},
			},
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					ProwJobID: "c2a971b7-947b-11eb-9747-0a580a820213",
					BuildID:   "1378330119495487488",
					Job:       "pull-ci-openshift-console-master-images",
				},
			},
			hiveClient: bcc(fakectrlruntimeclient.NewClientBuilder().WithRuntimeObjects(aClusterPool()).Build(), func(client *clusterClaimStatusSettingClient) {
				client.namespace = "ci-ocp-4.7.0-amd64-aws-us-east-1-ccx23"
				client.conditionStatus = corev1.ConditionTrue
			}),
			client: loggingclient.New(fakectrlruntimeclient.NewClientBuilder().WithRuntimeObjects().Build(), nil),
			waitForClaim: func(ctx context.Context, client ctrlruntimeclient.WithWatch, ns, name string, timeout time.Duration) (*hivev1.ClusterClaim, error) {
				claim := &hivev1.ClusterClaim{}
				if err := client.Get(context.TODO(), ctrlruntimeclient.ObjectKey{Namespace: ns, Name: name}, claim); err != nil {
					return nil, err
				}
				return claim, nil
			},
			expected: &hivev1.ClusterClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "c2a971b7-947b-11eb-9747-0a580a820213",
					Namespace: "ci-cluster-pool",
					Labels: map[string]string{
						"prow.k8s.io/build-id": "1378330119495487488",
						"prow.k8s.io/job":      "pull-ci-openshift-console-master-images",
					},
				},
				Spec: hivev1.ClusterClaimSpec{
					ClusterPoolName: "ci-ocp-4.7.0-amd64-aws-us-east-1",
					Namespace:       "ci-ocp-4.7.0-amd64-aws-us-east-1-ccx23",
					Lifetime: &metav1.Duration{
						Duration: 4 * time.Hour,
					},
				},
				Status: hivev1.ClusterClaimStatus{
					Conditions: []hivev1.ClusterClaimCondition{
						{
							Type:   hivev1.ClusterRunningCondition,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			verifyFunc: func(client ctrlruntimeclient.Client) error {
				ctx := context.TODO()
				actualSecret := &corev1.Secret{}
				if err := client.Get(ctx, ctrlruntimeclient.ObjectKey{Name: "as-hive-admin-kubeconfig", Namespace: "ci-op-test"}, actualSecret); err != nil {
					return err
				}
				immutable := true
				expectedSecret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "as-hive-admin-kubeconfig",
						Namespace: "ci-op-test",
					},
					Data: map[string][]byte{
						"kubeconfig": []byte("some-kubeconfig"),
					},
					Immutable: &immutable,
				}
				if diff := cmp.Diff(expectedSecret, actualSecret, testhelper.RuntimeObjectIgnoreRvTypeMeta); diff != "" {
					return fmt.Errorf("actual does not match expected, diff: %s", diff)
				}
				actualSecret = &corev1.Secret{}
				if err := client.Get(ctx, ctrlruntimeclient.ObjectKey{Name: "as-hive-admin-password", Namespace: "ci-op-test"}, actualSecret); err != nil {
					return err
				}
				expectedSecret = &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "as-hive-admin-password",
						Namespace: "ci-op-test",
					},
					Data: map[string][]byte{
						"password": []byte("some-kubeadmin-password"),
					},
					Immutable: &immutable,
				}
				if diff := cmp.Diff(expectedSecret, actualSecret, testhelper.RuntimeObjectIgnoreRvTypeMeta); diff != "" {
					return fmt.Errorf("actual does not match expected, diff: %s", diff)
				}
				return nil
			},
		},
		{
			name: "no matching pools",
			clusterClaim: &api.ClusterClaim{
				Product:      api.ReleaseProductOCP,
				Version:      "4.6.0",
				Architecture: api.ReleaseArchitectureAMD64,
				Cloud:        api.CloudAWS,
				Owner:        "dpp",
				Timeout:      &prowv1.Duration{Duration: time.Hour},
			},
			hiveClient:    bcc(fakectrlruntimeclient.NewClientBuilder().WithRuntimeObjects(aClusterPool()).Build()),
			client:        loggingclient.New(fakectrlruntimeclient.NewClientBuilder().WithRuntimeObjects().Build(), nil),
			jobSpec:       &api.JobSpec{},
			expectedError: fmt.Errorf("failed to find a cluster pool providing the cluster: map[architecture:amd64 cloud:aws owner:dpp product:ocp version:4.6.0]"),
			verifyFunc: func(client ctrlruntimeclient.Client) error {
				ctx := context.TODO()
				actualSecret := &corev1.Secret{}
				if err := client.Get(ctx, ctrlruntimeclient.ObjectKey{Name: "hive-admin-kubeconfig", Namespace: "ci-op-test"}, actualSecret); !apierrors.IsNotFound(err) {
					return fmt.Errorf("expecting not found error, but it is %w", err)
				}
				if err := client.Get(ctx, ctrlruntimeclient.ObjectKey{Name: "hive-admin-password", Namespace: "ci-op-test"}, actualSecret); !apierrors.IsNotFound(err) {
					return fmt.Errorf("expecting not found error, but it is %w", err)
				}
				return nil
			},
		},
		{
			name: "timeout",
			clusterClaim: &api.ClusterClaim{
				Product:      api.ReleaseProductOCP,
				Version:      "4.7.0",
				Architecture: api.ReleaseArchitectureAMD64,
				Cloud:        api.CloudAWS,
				Owner:        "dpp",
				Timeout:      &prowv1.Duration{Duration: time.Second},
			},
			hiveClient: bcc(fakectrlruntimeclient.NewClientBuilder().WithRuntimeObjects(aClusterPool()).Build(), func(client *clusterClaimStatusSettingClient) {
				client.namespace = "ci-ocp-4.7.0-amd64-aws-us-east-1-ccx23"
				client.conditionStatus = corev1.ConditionFalse
			}),
			client: loggingclient.New(fakectrlruntimeclient.NewClientBuilder().Build(), nil),
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					ProwJobID: "c2a971b7-947b-11eb-9747-0a580a820213",
					BuildID:   "1378330119495487488",
					Job:       "pull-ci-openshift-console-master-images",
				},
			},
			waitForClaim: func(ctx context.Context, client ctrlruntimeclient.WithWatch, ns, name string, timeout time.Duration) (*hivev1.ClusterClaim, error) {
				return nil, wait.ErrWaitTimeout
			},
			expected: &hivev1.ClusterClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "c2a971b7-947b-11eb-9747-0a580a820213",
					Namespace: "ci-cluster-pool",
					Labels: map[string]string{
						"prow.k8s.io/build-id": "1378330119495487488",
						"prow.k8s.io/job":      "pull-ci-openshift-console-master-images",
					},
				},
				Spec: hivev1.ClusterClaimSpec{
					ClusterPoolName: "ci-ocp-4.7.0-amd64-aws-us-east-1",
					Namespace:       "ci-ocp-4.7.0-amd64-aws-us-east-1-ccx23",
					Lifetime: &metav1.Duration{
						Duration: 4 * time.Hour,
					},
				},
				Status: hivev1.ClusterClaimStatus{
					Conditions: []hivev1.ClusterClaimCondition{
						{
							Type:   hivev1.ClusterRunningCondition,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			expectedError: fmt.Errorf("failed to wait for the created cluster claim to become ready: %w", wait.ErrWaitTimeout),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s := clusterClaimStep{
				as:           "as",
				clusterClaim: tc.clusterClaim,
				client:       tc.client,
				hiveClient:   tc.hiveClient,
				jobSpec:      tc.jobSpec,
			}
			if tc.jobSpec != nil {
				tc.jobSpec.SetNamespace("ci-op-test")
			}
			actual, _, actualError := s.acquireCluster(context.TODO(), tc.waitForClaim)
			if diff := cmp.Diff(tc.expected, actual, testhelper.RuntimeObjectIgnoreRvTypeMeta); diff != "" {
				t.Errorf("%s: actual does not match expected, diff: %s", tc.name, diff)
			}
			if diff := cmp.Diff(tc.expectedError, actualError, testhelper.EquateErrorMessage); diff != "" {
				t.Errorf("%s: actual does not match expected, diff: %s", tc.name, diff)
			}
			if tc.verifyFunc != nil {
				if err := tc.verifyFunc(tc.client); err != nil {
					t.Errorf("%s: an unexpected error occurred: %v", tc.name, err)
				}
			}
		})
	}
}

func bcc(upstream ctrlruntimeclient.WithWatch, opts ...func(*clusterClaimStatusSettingClient)) ctrlruntimeclient.WithWatch {
	c := &clusterClaimStatusSettingClient{
		WithWatch: upstream,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

type clusterClaimStatusSettingClient struct {
	ctrlruntimeclient.WithWatch
	namespace       string
	conditionStatus corev1.ConditionStatus
}

func (client *clusterClaimStatusSettingClient) Create(ctx context.Context, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.CreateOption) error {
	if asserted, match := obj.(*hivev1.ClusterClaim); match && client.namespace != "" {
		asserted.Spec.Namespace = client.namespace
		asserted.Status.Conditions = []hivev1.ClusterClaimCondition{
			{
				Type:   hivev1.ClusterRunningCondition,
				Status: client.conditionStatus,
			},
		}
		for _, obj := range []ctrlruntimeclient.Object{aClusterDeployment(), aKubeconfigSecret(), aPasswordSecret()} {
			if err := client.WithWatch.Create(ctx, obj); err != nil {
				return err
			}
		}
	}
	return client.WithWatch.Create(ctx, obj, opts...)
}

func TestClusterClaimStepForward(t *testing.T) {
	step := stepNeedsLease{}
	withClaim := ClusterClaimStep("test", &api.ClusterClaim{}, nil, nil, nil, &step, nil)
	t.Run("SubTests", func(t *testing.T) {
		s, l := step.SubTests(), withClaim.(SubtestReporter).SubTests()
		if diff := cmp.Diff(s, l); diff != "" {
			t.Errorf("not properly forwarded: %s", diff)
		}
	})
	t.Run("SubSteps", func(t *testing.T) {
		s, l := step.SubSteps(), withClaim.(SubStepReporter).SubSteps()
		if diff := cmp.Diff(s, l); diff != "" {
			t.Errorf("not properly forwarded: %s", diff)
		}
	})
}

func TestClusterClaimStepRun(t *testing.T) {
	cases := []struct {
		name                      string
		firstReadiness            error
		secondReadiness           error
		firstWaitTimeout          bool
		firstCreateTimeout        bool
		unseenCreate              bool
		foreignClaim              bool
		priorKubeconfig           bool
		cancelInProbe             bool
		cancelInWrapped           bool
		failPublication           bool
		unconfirmedPasswordCreate bool
		failSecretDelete          bool
		failRelease               bool
		wantErr                   []string
		wantEvents                []string
		wantPassword              string
		wantClaimRemaining        bool
	}{
		{
			name:         "healthy first claim",
			wantEvents:   []string{"create test-job", "verify candidate-1", "run", "delete test-job"},
			wantPassword: "candidate-1",
		},
		{
			name:           "reject unhealthy first claim and hand off its replacement",
			firstReadiness: errors.New("listing OpenShift Users: unexpected HTTP status 503"),
			wantEvents:     []string{"create test-job", "verify candidate-1", "delete test-job", "create test-job-retry", "verify candidate-2", "run", "delete test-job-retry"},
			wantPassword:   "candidate-2",
		},
		{
			name:             "replace claim that times out before Hive reports running",
			firstWaitTimeout: true,
			wantEvents:       []string{"create test-job", "delete test-job", "create test-job-retry", "verify candidate-2", "run", "delete test-job-retry"},
			wantPassword:     "candidate-2",
		},
		{
			name:               "timed-out Create produced our claim, which is released before replacement",
			firstCreateTimeout: true,
			wantEvents:         []string{"create test-job", "delete test-job", "create test-job-retry", "verify candidate-2", "run", "delete test-job-retry"},
			wantPassword:       "candidate-2",
		},
		{
			name:         "unconfirmed Create timeout does not start a replacement",
			unseenCreate: true,
			wantEvents:   []string{"create test-job"},
			wantErr:      []string{"cluster claim create was not confirmed before release"},
		},
		{
			name:               "timed-out Create must not release a claim from another attempt",
			firstCreateTimeout: true,
			foreignClaim:       true,
			wantEvents:         []string{"create test-job"},
			wantErr:            []string{"cannot verify ownership of cluster claim ci-cluster-pool/test-job"},
		},
		{
			name:            "two unhealthy claims report both failures and publish nothing",
			firstReadiness:  errors.New("getting OpenShift OAuth route: unexpected HTTP status 503"),
			secondReadiness: errors.New("authenticating kubeadmin: unexpected HTTP status 401"),
			wantEvents:      []string{"create test-job", "verify candidate-1", "delete test-job", "create test-job-retry", "verify candidate-2", "delete test-job-retry"},
			wantErr:         []string{"ci-cluster-pool/test-job: getting OpenShift OAuth route", "ci-cluster-pool/test-job-retry: authenticating kubeadmin"},
		},
		{
			name:          "cancellation releases the current claim without replacement",
			cancelInProbe: true,
			wantEvents:    []string{"create test-job", "verify candidate-1", "delete test-job"},
			wantErr:       []string{"context canceled"},
		},
		{
			name:            "cancellation after publish rolls back credentials and releases the claim",
			cancelInWrapped: true,
			wantEvents:      []string{"create test-job", "verify candidate-1", "run", "delete test-job"},
			wantErr:         []string{"context canceled"},
		},
		{
			name:           "unusable candidate credentials are replaced once",
			firstReadiness: errClaimReadinessConfig,
			wantEvents:     []string{"create test-job", "verify candidate-1", "delete test-job", "create test-job-retry", "verify candidate-2", "run", "delete test-job-retry"},
			wantPassword:   "candidate-2",
		},
		{
			name:            "timed-out publication rolls back both credentials and releases the claim",
			failPublication: true,
			wantEvents:      []string{"create test-job", "verify candidate-1", "delete test-job"},
			wantErr:         []string{"context deadline exceeded"},
		},
		{
			name:            "timed-out publication keeps an existing matching kubeconfig",
			failPublication: true,
			priorKubeconfig: true,
			wantEvents:      []string{"create test-job", "verify candidate-1", "delete test-job"},
			wantErr:         []string{"context deadline exceeded"},
		},
		{
			name:               "failed credential rollback retains the claim",
			failPublication:    true,
			failSecretDelete:   true,
			wantEvents:         []string{"create test-job", "verify candidate-1"},
			wantErr:            []string{"claim credential cleanup was not confirmed", "simulated secret deletion failure"},
			wantClaimRemaining: true,
		},
		{
			name:                      "unconfirmed credential Create retains the claim",
			failPublication:           true,
			unconfirmedPasswordCreate: true,
			wantEvents:                []string{"create test-job", "verify candidate-1"},
			wantErr:                   []string{"claim credential cleanup was not confirmed", "secret as-hive-admin-password create was not confirmed"},
			wantClaimRemaining:        true,
		},
		{
			name:               "release failure stops acquisition before requesting another claim",
			firstReadiness:     errors.New("checking OAuth health: unexpected HTTP status 503"),
			failRelease:        true,
			wantEvents:         []string{"create test-job", "verify candidate-1"},
			wantErr:            []string{"releasing rejected claim", "simulated claim deletion failure"},
			wantClaimRemaining: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			artifacts := t.TempDir()
			t.Setenv("ARTIFACTS", artifacts)
			// The caller has less than half of the configured hour remaining.
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			tracker := &claimAcquireTracker{
				t: t, cancel: cancel, firstWaitTimeout: tc.firstWaitTimeout, failRelease: tc.failRelease,
				failPublication: tc.failPublication, unconfirmedPasswordCreate: tc.unconfirmedPasswordCreate,
				failSecretDelete: tc.failSecretDelete, cancelInProbe: tc.cancelInProbe,
				cancelInWrapped: tc.cancelInWrapped, firstReadiness: tc.firstReadiness, secondReadiness: tc.secondReadiness,
				firstCreateTimeout: tc.firstCreateTimeout, unseenCreate: tc.unseenCreate,
				foreignClaim: tc.foreignClaim, priorKubeconfig: tc.priorKubeconfig,
			}
			tracker.deadline, _ = ctx.Deadline()
			jobBuilder := fakectrlruntimeclient.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Create: tracker.createSecret, Delete: tracker.deleteSecret})
			if tc.priorKubeconfig {
				immutable := true
				jobBuilder.WithObjects(&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name: "as-hive-admin-kubeconfig", Namespace: "ci-op-test", UID: "prior-kubeconfig",
						Annotations: map[string]string{claimAttemptAnnotation: "prior-attempt"},
					},
					Immutable: &immutable, Data: map[string][]byte{api.HiveAdminKubeconfigSecretKey: []byte("candidate-1")},
				})
			}
			tracker.jobClient = jobBuilder.Build()
			hiveClient := fakectrlruntimeclient.NewClientBuilder().WithObjects(aClusterPool()).
				WithInterceptorFuncs(interceptor.Funcs{Create: tracker.createClaim, Get: tracker.getClaim, Delete: tracker.deleteClaim}).Build()
			jobSpec := &api.JobSpec{JobSpec: downwardapi.JobSpec{ProwJobID: "test-job", Job: "test", BuildID: "123"}}
			jobSpec.SetNamespace("ci-op-test")
			censor := secrets.NewDynamicCensor()
			wrapped := &claimAcquireWrappedStep{tracker: tracker, wantPassword: tc.wantPassword}
			step := ClusterClaimStep("as", &api.ClusterClaim{
				Product: api.ReleaseProductOCP, Version: "4.7.0", Architecture: api.ReleaseArchitectureAMD64,
				Cloud: api.CloudAWS, Owner: "dpp", Timeout: &prowv1.Duration{Duration: time.Hour}, VerifyOpenShiftReadiness: true,
			}, hiveClient, loggingclient.New(tracker.jobClient, nil), jobSpec, wrapped, &censor).(*clusterClaimStep)
			step.verifyReadiness = tracker.verify
			err := step.run(ctx)
			if len(tc.wantErr) == 0 && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			for _, part := range tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("wanted error containing %q, got %v", part, err)
				}
			}
			if diff := cmp.Diff(tc.wantEvents, tracker.events); diff != "" {
				t.Errorf("unexpected claim events (-want +got):\n%s", diff)
			}
			if !tc.failSecretDelete {
				// Opted-in cleanup removes attempt-owned Secrets before releasing the claim.
				tracker.checkPublished("")
			}
			remaining := &hivev1.ClusterClaimList{}
			if err := hiveClient.List(context.Background(), remaining); err != nil {
				t.Fatal(err)
			}
			wantRemaining := 0
			if tc.foreignClaim || tc.wantClaimRemaining {
				wantRemaining = 1
			}
			if len(remaining.Items) != wantRemaining {
				t.Errorf("expected %d claims after cleanup, got %d", wantRemaining, len(remaining.Items))
			}
			if tc.wantPassword == "candidate-2" {
				if _, err := os.Stat(filepath.Join(artifacts, api.NamespaceDir, "rejected-cluster-claims", "test-job", "clusterClaim.json")); err != nil {
					t.Errorf("missing first claim artifact: %v", err)
				}
				if _, err := os.Stat(filepath.Join(artifacts, api.NamespaceDir, "clusterClaim.json")); err != nil {
					t.Errorf("missing final claim artifact: %v", err)
				}
			}
		})
	}
}

func TestRemovePublishedClaimCredentialsRetriesTransientErrors(t *testing.T) {
	cases := []struct {
		name            string
		getFailures     int
		deleteFailures  int
		permanentGet    bool
		permanentDelete bool
		wantErr         bool
	}{
		{name: "transient get then success", getFailures: 1},
		{name: "transient delete then success", deleteFailures: 1},
		{name: "permanent get retains unconfirmed", permanentGet: true, wantErr: true},
		{name: "permanent delete retains unconfirmed", permanentDelete: true, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			immutable := true
			secrets := []ctrlruntimeclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name: "as-hive-admin-kubeconfig", Namespace: "ci-op-test", UID: "uid-kubeconfig",
						Annotations: map[string]string{claimAttemptAnnotation: "attempt-1"},
					},
					Immutable: &immutable,
					Data:      map[string][]byte{api.HiveAdminKubeconfigSecretKey: []byte("kubeconfig")},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name: "as-hive-admin-password", Namespace: "ci-op-test", UID: "uid-password",
						Annotations: map[string]string{claimAttemptAnnotation: "attempt-1"},
					},
					Immutable: &immutable,
					Data:      map[string][]byte{api.HiveAdminPasswordSecretKey: []byte("password")},
				},
			}
			tracker := &claimCredentialCleanupTracker{
				t:               t,
				getFailures:     tc.getFailures,
				deleteFailures:  tc.deleteFailures,
				permanentGet:    tc.permanentGet,
				permanentDelete: tc.permanentDelete,
			}
			client := fakectrlruntimeclient.NewClientBuilder().WithObjects(secrets...).
				WithInterceptorFuncs(interceptor.Funcs{Get: tracker.get, Delete: tracker.delete}).Build()
			jobSpec := &api.JobSpec{JobSpec: downwardapi.JobSpec{Job: "test", BuildID: "123"}}
			jobSpec.SetNamespace("ci-op-test")
			step := &clusterClaimStep{
				as:      "as",
				client:  loggingclient.New(client, nil),
				jobSpec: jobSpec,
				wrapped: &stepNeedsLease{},
			}
			err := step.removePublishedClaimCredentials(context.Background(), "attempt-1")
			if tc.wantErr {
				if err == nil || !errors.Is(err, errUnconfirmedClaimCredentialCleanup) {
					t.Fatalf("expected unconfirmed cleanup error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, name := range []string{"as-hive-admin-kubeconfig", "as-hive-admin-password"} {
				secret := &corev1.Secret{}
				if getErr := client.Get(context.Background(), ctrlruntimeclient.ObjectKey{Name: name, Namespace: "ci-op-test"}, secret); !apierrors.IsNotFound(getErr) {
					t.Errorf("expected %s to be removed, got %v", name, getErr)
				}
			}
		})
	}
}

type claimCredentialCleanupTracker struct {
	t               *testing.T
	getFailures     int
	deleteFailures  int
	permanentGet    bool
	permanentDelete bool
}

func (f *claimCredentialCleanupTracker) get(ctx context.Context, client ctrlruntimeclient.WithWatch, key ctrlruntimeclient.ObjectKey, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.GetOption) error {
	if f.permanentGet {
		return errors.New("permanent get failure")
	}
	if f.getFailures > 0 {
		f.getFailures--
		return apierrors.NewServiceUnavailable("temporary")
	}
	return client.Get(ctx, key, obj, opts...)
}

func (f *claimCredentialCleanupTracker) delete(ctx context.Context, client ctrlruntimeclient.WithWatch, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.DeleteOption) error {
	if f.permanentDelete {
		return errors.New("permanent delete failure")
	}
	if f.deleteFailures > 0 {
		f.deleteFailures--
		return apierrors.NewServiceUnavailable("temporary")
	}
	preconditions := (&ctrlruntimeclient.DeleteOptions{}).ApplyOptions(opts).Preconditions
	if obj.GetUID() == "" || preconditions == nil || preconditions.UID == nil || *preconditions.UID != obj.GetUID() {
		f.t.Errorf("expected UID precondition when deleting %s", obj.GetName())
	}
	return client.Delete(ctx, obj, opts...)
}

func TestReleaseClusterDetachedFromAcquisitionDeadline(t *testing.T) {
	artifacts := t.TempDir()
	t.Setenv("ARTIFACTS", artifacts)

	claim := &hivev1.ClusterClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-job", Namespace: "ci-cluster-pool", UID: "uid-test-job",
			Annotations: map[string]string{claimAttemptAnnotation: "attempt-1"},
		},
		Spec: hivev1.ClusterClaimSpec{Namespace: "candidate-1"},
	}
	deployment := aClusterDeployment()
	deployment.Name, deployment.Namespace = "candidate-1", "candidate-1"

	var deletedWithLiveContext bool
	hiveClient := fakectrlruntimeclient.NewClientBuilder().WithObjects(claim.DeepCopy(), deployment).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, client ctrlruntimeclient.WithWatch, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.DeleteOption) error {
				if ctx.Err() != nil {
					t.Errorf("delete used an expired acquisition context: %v", ctx.Err())
				} else {
					deletedWithLiveContext = true
				}
				return client.Delete(ctx, obj, opts...)
			},
		}).Build()

	censor := secrets.NewDynamicCensor()
	step := &clusterClaimStep{
		as:           "as",
		clusterClaim: &api.ClusterClaim{VerifyOpenShiftReadiness: true},
		hiveClient:   hiveClient,
		wrapped:      &stepNeedsLease{},
		censor:       &censor,
	}

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := step.releaseCluster(expired, claim, true); err != nil {
		t.Fatalf("expected release to succeed with an expired acquisition context, got %v", err)
	}
	if !deletedWithLiveContext {
		t.Fatal("expected delete to run with a live release context")
	}
	remaining := &hivev1.ClusterClaimList{}
	if err := hiveClient.List(context.Background(), remaining); err != nil {
		t.Fatal(err)
	}
	if len(remaining.Items) != 0 {
		t.Fatalf("expected claim to be deleted, still have %d", len(remaining.Items))
	}
	if _, err := os.Stat(filepath.Join(artifacts, api.NamespaceDir, "rejected-cluster-claims", "test-job", "clusterClaim.json")); err != nil {
		t.Errorf("missing rejected claim artifact: %v", err)
	}
}

type claimAcquireTracker struct {
	t                         *testing.T
	cancel                    context.CancelFunc
	jobClient                 ctrlruntimeclient.WithWatch
	deadline                  time.Time
	firstDeadline             time.Time
	events                    []string
	firstReadiness            error
	secondReadiness           error
	firstWaitTimeout          bool
	firstCreateTimeout        bool
	unseenCreate              bool
	foreignClaim              bool
	priorKubeconfig           bool
	failPublication           bool
	unconfirmedPasswordCreate bool
	failSecretDelete          bool
	failRelease               bool
	cancelInProbe             bool
	cancelInWrapped           bool
}

func (f *claimAcquireTracker) createClaim(ctx context.Context, client ctrlruntimeclient.WithWatch, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.CreateOption) error {
	claim := obj.(*hivev1.ClusterClaim)
	f.events = append(f.events, "create "+claim.Name)
	f.checkPublished("")
	namespace := "candidate-1"
	if claim.Name != "test-job" {
		namespace = "candidate-2"
	}
	deadline, ok := ctx.Deadline()
	if claim.Name == "test-job" {
		f.firstDeadline = deadline
	}
	if !ok || deadline.After(f.deadline) || (claim.Name == "test-job" && !deadline.Before(f.deadline)) || ctx.Err() != nil {
		f.t.Errorf("claim %s received invalid acquisition deadline %s, context error %v", claim.Name, deadline, ctx.Err())
	}
	if f.unseenCreate && claim.Name == "test-job" {
		return context.DeadlineExceeded
	}
	claim.Spec.Namespace = namespace
	claim.Status.Conditions = []hivev1.ClusterClaimCondition{{Type: hivev1.ClusterRunningCondition, Status: corev1.ConditionTrue}}
	deployment := aClusterDeployment()
	deployment.Name, deployment.Namespace = namespace, namespace
	kubeconfig, password := aKubeconfigSecret(), aPasswordSecret()
	kubeconfig.Namespace, password.Namespace = namespace, namespace
	kubeconfig.Data[api.HiveAdminKubeconfigSecretKey] = []byte(namespace)
	password.Data[api.HiveAdminPasswordSecretKey] = []byte(namespace)
	for _, fixture := range []ctrlruntimeclient.Object{deployment, kubeconfig, password} {
		if err := client.Create(ctx, fixture); err != nil {
			return err
		}
	}
	persisted := claim.DeepCopy()
	persisted.UID = types.UID("uid-" + claim.Name)
	if f.foreignClaim {
		persisted.Annotations[claimAttemptAnnotation] = "other-attempt"
	}
	if err := client.Create(ctx, persisted, opts...); err != nil {
		return err
	}
	if f.firstCreateTimeout && claim.Name == "test-job" {
		return context.DeadlineExceeded
	}
	*claim = *persisted
	return nil
}

func (f *claimAcquireTracker) getClaim(ctx context.Context, client ctrlruntimeclient.WithWatch, key ctrlruntimeclient.ObjectKey, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.GetOption) error {
	// Distinguish the first wait from the later cleanup read.
	deadline, ok := ctx.Deadline()
	if f.firstWaitTimeout && key.Name == "test-job" && ok && deadline.Equal(f.firstDeadline) {
		return context.DeadlineExceeded
	}
	return client.Get(ctx, key, obj, opts...)
}

func (f *claimAcquireTracker) deleteClaim(ctx context.Context, client ctrlruntimeclient.WithWatch, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.DeleteOption) error {
	if f.failRelease {
		return errors.New("simulated claim deletion failure")
	}
	if ctx.Err() != nil {
		f.t.Errorf("cleanup used a canceled context: %v", ctx.Err())
	}
	f.events = append(f.events, "delete "+obj.GetName())
	f.checkDeleteUID(obj, opts)
	return client.Delete(ctx, obj, opts...)
}

func (f *claimAcquireTracker) createSecret(ctx context.Context, client ctrlruntimeclient.WithWatch, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.CreateOption) error {
	obj.SetUID(types.UID("uid-" + obj.GetName()))
	if f.failPublication && f.unconfirmedPasswordCreate && obj.GetName() == "as-hive-admin-password" {
		// Mimic a Create that timed out before the caller observed the object.
		return context.DeadlineExceeded
	}
	if err := client.Create(ctx, obj, opts...); err != nil {
		return err
	}
	if f.failPublication && obj.GetName() == "as-hive-admin-password" {
		return context.DeadlineExceeded
	}
	return nil
}

func (f *claimAcquireTracker) deleteSecret(ctx context.Context, client ctrlruntimeclient.WithWatch, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.DeleteOption) error {
	f.checkDeleteUID(obj, opts)
	if f.failSecretDelete {
		return errors.New("simulated secret deletion failure")
	}
	return client.Delete(ctx, obj, opts...)
}

func (f *claimAcquireTracker) checkDeleteUID(obj ctrlruntimeclient.Object, opts []ctrlruntimeclient.DeleteOption) {
	preconditions := (&ctrlruntimeclient.DeleteOptions{}).ApplyOptions(opts).Preconditions
	if obj.GetUID() == "" || preconditions == nil || preconditions.UID == nil || *preconditions.UID != obj.GetUID() {
		f.t.Errorf("expected UID precondition when deleting %s", obj.GetName())
	}
}

func (f *claimAcquireTracker) verify(ctx context.Context, kubeconfig, password []byte) error {
	f.events = append(f.events, "verify "+string(kubeconfig))
	f.checkPublished("")
	if string(kubeconfig) != string(password) {
		f.t.Errorf("received credentials from different candidates")
	}
	if f.cancelInProbe {
		f.cancel()
		return ctx.Err()
	}
	if string(kubeconfig) == "candidate-1" {
		return f.firstReadiness
	}
	return f.secondReadiness
}

func (f *claimAcquireTracker) checkPublished(candidate string) {
	for name, key := range map[string]string{api.HiveAdminKubeconfigSecret: api.HiveAdminKubeconfigSecretKey, api.HiveAdminPasswordSecret: api.HiveAdminPasswordSecretKey} {
		secret := &corev1.Secret{}
		err := f.jobClient.Get(context.Background(), ctrlruntimeclient.ObjectKey{Name: "as-" + name, Namespace: "ci-op-test"}, secret)
		expected := candidate
		if f.priorKubeconfig && name == api.HiveAdminKubeconfigSecret {
			expected = "candidate-1"
			if secret.Annotations[claimAttemptAnnotation] != "prior-attempt" {
				f.t.Error("pre-existing kubeconfig was changed or deleted")
			}
		}
		if expected == "" {
			if !apierrors.IsNotFound(err) {
				f.t.Errorf("expected no %s secret, got %v", name, err)
			}
			continue
		}
		if err != nil || string(secret.Data[key]) != expected || secret.Immutable == nil || !*secret.Immutable {
			f.t.Errorf("expected immutable %s credentials from %s, error %v", name, expected, err)
		}
	}
}

type claimAcquireWrappedStep struct {
	stepNeedsLease
	tracker      *claimAcquireTracker
	wantPassword string
}

func (s *claimAcquireWrappedStep) Run(ctx context.Context) error {
	s.tracker.events = append(s.tracker.events, "run")
	expected := s.wantPassword
	if s.tracker.cancelInWrapped {
		expected = "candidate-1"
	}
	s.tracker.checkPublished(expected)
	if s.tracker.cancelInWrapped {
		s.tracker.cancel()
		return ctx.Err()
	}
	return nil
}
