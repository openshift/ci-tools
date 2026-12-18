package steps

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	coreapi "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakectrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	"sigs.k8s.io/prow/pkg/pod-utils/downwardapi"

	buildapi "github.com/openshift/api/build/v1"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/metrics"
	"github.com/openshift/ci-tools/pkg/steps/loggingclient"
	"github.com/openshift/ci-tools/pkg/testhelper"
	testhelper_kube "github.com/openshift/ci-tools/pkg/testhelper/kubernetes"
)

func TestCreateBuild(t *testing.T) {
	t.Parallel()
	var testCases = []struct {
		name            string
		jobSpec         *api.JobSpec
		resources       api.ResourceConfiguration
		cloneAuthConfig *CloneAuthConfig
		pullSecret      *coreapi.Secret
	}{
		{
			name: "basic options for a presubmit",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					Refs: &prowapi.Refs{
						Org:     "org",
						Repo:    "repo",
						BaseRef: "master",
						BaseSHA: "masterSHA",
						Pulls: []prowapi.Pull{{
							Number: 1,
							SHA:    "pullSHA",
						}},
					},
				},
			},
		},
		{
			name: "title in pull gets squashed",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					Refs: &prowapi.Refs{
						Org:     "org",
						Repo:    "repo",
						BaseRef: "master",
						BaseSHA: "masterSHA",
						Pulls: []prowapi.Pull{{
							Number: 1,
							SHA:    "pullSHA",
							Title:  "Revert \"something bad!\"",
						}},
					},
				},
			},
		},
		{
			name: "with a pull secret",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					Refs: &prowapi.Refs{
						Org:     "org",
						Repo:    "repo",
						BaseRef: "master",
						BaseSHA: "masterSHA",
						Pulls: []prowapi.Pull{{
							Number: 1,
							SHA:    "pullSHA",
						}},
					},
				},
			},
			pullSecret: &coreapi.Secret{
				Data:       map[string][]byte{coreapi.DockerConfigJsonKey: []byte("secret")},
				ObjectMeta: meta.ObjectMeta{Name: api.RegistryPullCredentialsSecret},
				Type:       coreapi.SecretTypeDockerConfigJson,
			},
		},
		{
			name: "with a path alias",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					Refs: &prowapi.Refs{
						Org:       "org",
						Repo:      "repo",
						BaseRef:   "master",
						BaseSHA:   "masterSHA",
						PathAlias: "somewhere/else",
						Pulls: []prowapi.Pull{{
							Number: 1,
							SHA:    "pullSHA",
						}},
					},
				},
			},
		},
		{
			name: "with extra refs",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					Refs: &prowapi.Refs{
						Org:     "org",
						Repo:    "repo",
						BaseRef: "master",
						BaseSHA: "masterSHA",
						Pulls: []prowapi.Pull{{
							Number: 1,
							SHA:    "pullSHA",
						}},
					},
					ExtraRefs: []prowapi.Refs{{
						Org:     "org",
						Repo:    "other",
						BaseRef: "master",
						BaseSHA: "masterSHA",
					}},
				},
			},
		},
		{
			name: "with extra refs setting workdir and path alias",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					Refs: &prowapi.Refs{
						Org:     "org",
						Repo:    "repo",
						BaseRef: "master",
						BaseSHA: "masterSHA",
						Pulls: []prowapi.Pull{{
							Number: 1,
							SHA:    "pullSHA",
						}},
					},
					ExtraRefs: []prowapi.Refs{{
						Org:       "org",
						Repo:      "other",
						BaseRef:   "master",
						BaseSHA:   "masterSHA",
						WorkDir:   true,
						PathAlias: "this/is/nuts",
					}},
				},
			},
		},
		{
			name: "with ssh key",
			cloneAuthConfig: &CloneAuthConfig{
				Secret: &coreapi.Secret{
					ObjectMeta: meta.ObjectMeta{Name: "ssh-nykd6bfg"},
				},
				Type: CloneAuthTypeSSH,
			},
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					Refs: &prowapi.Refs{
						Org:     "org",
						Repo:    "repo",
						BaseRef: "master",
						BaseSHA: "masterSHA",
						Pulls: []prowapi.Pull{{
							Number: 1,
							SHA:    "pullSHA",
						}},
					},
				},
			},
		},

		{

			name: "with OAuth token",
			cloneAuthConfig: &CloneAuthConfig{
				Secret: &coreapi.Secret{
					ObjectMeta: meta.ObjectMeta{Name: "oauth-nykd6bfg"},
				},
				Type: CloneAuthTypeOAuth,
			},
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					Refs: &prowapi.Refs{
						Org:     "org",
						Repo:    "repo",
						BaseRef: "master",
						BaseSHA: "masterSHA",
						Pulls: []prowapi.Pull{{
							Number: 1,
							SHA:    "pullSHA",
						}},
					},
				},
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			testCase.jobSpec.SetNamespace("namespace")
			config := api.SourceStepConfiguration{
				From:              api.PipelineImageStreamTagReferenceRoot,
				To:                api.PipelineImageStreamTagReferenceSource,
				ClonerefsPullSpec: api.ClonerefsPullSpec,
				ClonerefsPath:     api.ClonerefsPath,
			}
			clonerefsRef := coreapi.ObjectReference{Kind: "DockerImage", Name: config.ClonerefsPullSpec}
			resources := map[string]api.ResourceRequirements{"*": {Requests: map[string]string{"cpu": "200m"}}}
			actual := createBuild(config, testCase.jobSpec, clonerefsRef, resources, testCase.cloneAuthConfig, testCase.pullSecret)
			testhelper.CompareWithFixture(t, actual)
		})
	}
}

func TestBuildFromSource(t *testing.T) {
	var testCases = []struct {
		name           string
		jobSpec        *api.JobSpec
		fromTag, toTag api.PipelineImageStreamTagReference
		source         buildapi.BuildSource
		dockerfilePath string
		resources      api.ResourceConfiguration
		pullSecret     *coreapi.Secret
		buildArgs      []api.BuildArg
		ref            string
	}{
		{
			name: "pod scaler opt-out",
			jobSpec: &api.JobSpec{
				DisablePodScaler: true,
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
				},
			},
		},
		{
			name: "build args",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					Refs: &prowapi.Refs{
						Org:     "org",
						Repo:    "repo",
						BaseRef: "master",
						BaseSHA: "masterSHA",
						Pulls: []prowapi.Pull{{
							Number: 1,
							SHA:    "pullSHA",
						}},
					},
				},
			},
			buildArgs: []api.BuildArg{{Name: "TAGS", Value: "release"}},
		},
		{
			name: "ref specified",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					ExtraRefs: []prowapi.Refs{
						{
							Org:     "org",
							Repo:    "repo",
							BaseRef: "master",
							BaseSHA: "masterSHA",
							Pulls: []prowapi.Pull{{
								Number: 1,
								SHA:    "pullSHA",
							}},
						},
						{
							Org:     "org",
							Repo:    "other-repo",
							BaseRef: "master",
							BaseSHA: "masterSHA",
							Pulls: []prowapi.Pull{{
								Number: 10,
								SHA:    "pullSHA",
							}},
						},
					},
				},
			},
			buildArgs: []api.BuildArg{{Name: "TAGS", Value: "release"}},
			toTag:     "src-org.other-repo",
			ref:       "org.other-repo",
		},
		{
			name: "ref containing underscore specified",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Job:       "job",
					BuildID:   "buildId",
					ProwJobID: "prowJobId",
					ExtraRefs: []prowapi.Refs{
						{
							Org:     "org",
							Repo:    "repo",
							BaseRef: "master",
							BaseSHA: "masterSHA",
							Pulls: []prowapi.Pull{{
								Number: 1,
								SHA:    "pullSHA",
							}},
						},
						{
							Org:     "org",
							Repo:    "other_repo",
							BaseRef: "master",
							BaseSHA: "masterSHA",
							Pulls: []prowapi.Pull{{
								Number: 10,
								SHA:    "pullSHA",
							}},
						},
					},
				},
			},
			buildArgs: []api.BuildArg{{Name: "TAGS", Value: "release"}},
			toTag:     "src-org.other_repo",
			ref:       "org.other_repo",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			testCase.jobSpec.SetNamespace("test-namespace")
			actual := buildFromSource(testCase.jobSpec, testCase.fromTag, testCase.toTag, testCase.source, testCase.dockerfilePath, testCase.resources, testCase.pullSecret, testCase.buildArgs, testCase.ref)
			testhelper.CompareWithFixture(t, actual)
		})
	}
}

func init() {
	if err := buildapi.AddToScheme(scheme.Scheme); err != nil {
		panic(fmt.Sprintf("failed to add buildapi to scheme: %v", err))
	}
}

func TestHandleBuild(t *testing.T) {
	start := time.Date(2026, time.January, 1, 12, 0, 0, 500_000_000, time.UTC)
	cached := meta.NewTime(start.Add(-time.Minute))
	thisSecond := meta.NewTime(start.Truncate(time.Second))
	fresh := meta.NewTime(start.Add(time.Second))
	key := client.ObjectKey{Namespace: "target-namespace", Name: "image-amd64"}
	for _, tc := range []struct {
		name            string
		optIn           bool
		phase           buildapi.BuildPhase
		completed       *meta.Time
		freshPhase      buildapi.BuildPhase
		finishRunning   bool
		concurrent      bool
		secondDeleteErr error
		rvConflictOnce  bool
		wantFailure     string
		wantCreates     int32
		wantDeletes     int32
		wantCachedLog   bool
	}{
		{
			name: "opt in replaces a failed cached build and archives its log", optIn: true,
			phase: buildapi.BuildPhaseFailed, completed: &cached, freshPhase: buildapi.BuildPhaseComplete,
			wantCreates: 1, wantDeletes: 1, wantCachedLog: true,
		},
		{
			name:  "default reuses the failed build",
			phase: buildapi.BuildPhaseFailed, completed: &cached, wantFailure: "cached failure",
		},
		{
			name: "opt in reuses a successful build", optIn: true,
			phase: buildapi.BuildPhaseComplete, completed: &cached,
		},
		{
			name: "opt in follows a running build through failure", optIn: true,
			phase: buildapi.BuildPhaseRunning, finishRunning: true, wantFailure: "cached failure",
		},
		{
			name: "failure after invocation start is reused", optIn: true,
			phase: buildapi.BuildPhaseFailed, completed: &fresh, wantFailure: "cached failure",
		},
		{
			name: "failure in the starting second is reused", optIn: true,
			phase: buildapi.BuildPhaseFailed, completed: &thisSecond, wantFailure: "cached failure",
		},
		{
			name: "failure without a completion timestamp is reused", optIn: true,
			phase: buildapi.BuildPhaseFailed, wantFailure: "cached failure",
		},
		{
			name: "failure of a newly created build is final", optIn: true,
			freshPhase: buildapi.BuildPhaseFailed, wantCreates: 1, wantFailure: "fresh failure",
		},
		{
			name: "failure of the replacement is final", optIn: true,
			phase: buildapi.BuildPhaseError, completed: &cached, freshPhase: buildapi.BuildPhaseFailed,
			wantCreates: 1, wantDeletes: 1, wantFailure: "fresh failure",
		},
		{
			name: "concurrent reruns share a replacement after a delete conflict", optIn: true,
			phase: buildapi.BuildPhaseFailed, completed: &cached, freshPhase: buildapi.BuildPhaseFailed,
			concurrent: true, wantCreates: 1, wantDeletes: 2, wantFailure: "fresh failure",
		},
		{
			name: "concurrent reruns share a replacement after delete reports not found", optIn: true,
			phase: buildapi.BuildPhaseFailed, completed: &cached, freshPhase: buildapi.BuildPhaseComplete,
			concurrent: true, secondDeleteErr: kerrors.NewNotFound(buildapi.Resource("builds"), key.Name),
			wantCreates: 1, wantDeletes: 2,
		},
		{
			name: "opt in retries delete after a resource version conflict", optIn: true,
			phase: buildapi.BuildPhaseFailed, completed: &cached, freshPhase: buildapi.BuildPhaseComplete,
			rvConflictOnce: true, wantCreates: 1, wantDeletes: 2, wantCachedLog: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			artifacts := t.TempDir()
			t.Setenv("ARTIFACTS", artifacts)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			desired := buildapi.Build{ObjectMeta: meta.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
			builder := fakectrlruntimeclient.NewClientBuilder().WithStatusSubresource(&buildapi.Build{})
			if tc.phase != "" {
				existing := desired.DeepCopy()
				existing.UID = "cached"
				existing.CreationTimestamp = meta.NewTime(start.Add(-2 * time.Minute))
				existing.Status = buildapi.BuildStatus{Phase: tc.phase, CompletionTimestamp: tc.completed, Message: "cached failure"}
				builder.WithObjects(existing)
			}
			buildClient := &cachedBuildTestClient{
				BuildClient:     NewFakeBuildClient(loggingclient.New(builder.Build(), nil), ""),
				freshPhase:      tc.freshPhase,
				freshTime:       fresh,
				finishRunning:   tc.finishRunning,
				secondDeleteErr: tc.secondDeleteErr,
				rvConflictOnce:  tc.rvConflictOnce,
			}
			if tc.optIn {
				buildClient.before = start
			}

			reruns := 1
			if tc.concurrent {
				reruns = 2
				buildClient.bothDeleting = make(chan struct{})
				buildClient.replacementCreated = make(chan struct{})
			}
			podClient := &testhelper_kube.FakePodClient{
				FakePodExecutor: &testhelper_kube.FakePodExecutor{LoggingClient: buildClient},
				PendingTimeout:  time.Hour,
			}
			results := make(chan error, reruns)
			for range reruns {
				go buildClient.run(ctx, podClient, desired, results)
			}
			for range reruns {
				err := <-results
				if tc.wantFailure == "" {
					if err != nil {
						t.Errorf("handleBuild returned %v", err)
					}
					continue
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantFailure) {
					t.Errorf("handleBuild returned %v, want error containing %q", err, tc.wantFailure)
				}
			}
			if got := buildClient.creates.Load(); got != tc.wantCreates {
				t.Errorf("created %d Builds, want %d", got, tc.wantCreates)
			}
			if got := buildClient.deletes.Load(); got != tc.wantDeletes {
				t.Errorf("attempted %d Build deletions, want %d", got, tc.wantDeletes)
			}
			var current buildapi.Build
			if err := buildClient.Get(ctx, key, &current); err != nil {
				t.Fatal(err)
			}
			wantUID := types.UID("cached")
			if tc.wantCreates > 0 {
				wantUID = "fresh"
			}
			if current.UID != wantUID {
				t.Errorf("Build has UID %q, want %q", current.UID, wantUID)
			}
			if tc.wantCachedLog {
				checkBuildLog(t, filepath.Join(artifacts, "build-logs", "cached-failures", key.Name+".log.gz"), "cached\n")
				checkBuildLog(t, filepath.Join(artifacts, "build-logs", key.Name+".log.gz"), "fresh\n")
			}
		})
	}
}

// cachedBuildTestClient supplies Build controller status and orders competing deletions.
type cachedBuildTestClient struct {
	BuildClient
	before             time.Time
	freshPhase         buildapi.BuildPhase
	freshTime          meta.Time
	finishRunning      bool
	bothDeleting       chan struct{}
	replacementCreated chan struct{}
	secondDeleteErr    error
	rvConflictOnce     bool
	creates, deletes   atomic.Int32
}

func (c *cachedBuildTestClient) RetryFailedCachedBuildsBefore() time.Time { return c.before }

func (c *cachedBuildTestClient) run(ctx context.Context, pods *testhelper_kube.FakePodClient, build buildapi.Build, result chan<- error) {
	result <- handleBuild(ctx, c, pods, build)
}

func (c *cachedBuildTestClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	build := obj.(*buildapi.Build)
	build.UID = "fresh"
	build.CreationTimestamp = c.freshTime
	build.Status = buildapi.BuildStatus{Phase: c.freshPhase, CompletionTimestamp: &c.freshTime, Message: "fresh failure"}
	err := c.BuildClient.Create(ctx, build, opts...)
	if err == nil {
		if c.creates.Add(1) == 1 && c.replacementCreated != nil {
			close(c.replacementCreated)
		}
	}
	if c.finishRunning && kerrors.IsAlreadyExists(err) {
		existing := &buildapi.Build{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(build), existing); err != nil {
			return err
		}
		existing.Status.Phase = buildapi.BuildPhaseFailed
		existing.Status.CompletionTimestamp = &c.freshTime
		if err := c.Status().Update(ctx, existing); err != nil {
			return err
		}
	}
	return err
}

func (c *cachedBuildTestClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	count := c.deletes.Add(1)
	if c.bothDeleting != nil {
		gate := c.bothDeleting
		if count == 2 {
			close(c.bothDeleting)
			gate = c.replacementCreated
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	preconditions := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
	if preconditions == nil || preconditions.UID == nil || *preconditions.UID != obj.GetUID() ||
		preconditions.ResourceVersion == nil || *preconditions.ResourceVersion != obj.GetResourceVersion() {
		return fmt.Errorf("missing delete preconditions for %s", client.ObjectKeyFromObject(obj))
	}
	if c.rvConflictOnce && count == 1 {
		existing := &buildapi.Build{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), existing); err != nil {
			return err
		}
		if existing.Annotations == nil {
			existing.Annotations = map[string]string{}
		}
		existing.Annotations["ci-operator.openshift.io/rv-conflict-test"] = "1"
		if err := c.Update(ctx, existing); err != nil {
			return err
		}
		return kerrors.NewConflict(buildapi.Resource("builds"), obj.GetName(), fmt.Errorf("resource version mismatch"))
	}
	if count == 2 && c.secondDeleteErr != nil {
		// The server can report that the old Build was absent before the replacement appeared.
		return c.secondDeleteErr
	}
	return c.BuildClient.Delete(ctx, obj, opts...)
}

func (c *cachedBuildTestClient) Logs(namespace, name string, _ *buildapi.BuildLogOptions) (io.ReadCloser, error) {
	build := &buildapi.Build{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, build); err != nil {
		return nil, err
	}
	return io.NopCloser(strings.NewReader(string(build.UID) + "\n")), nil
}

// checkBuildLog compares the decompressed build log artifact with the expected contents.
func checkBuildLog(t *testing.T, path, want string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	log, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, string(log)); diff != "" {
		t.Errorf("unexpected build log (-want +got):\n%s", diff)
	}
}

func TestWaitForBuild(t *testing.T) {
	ns := "ns"
	now := meta.Time{Time: time.Now()}
	start, end := meta.Time{Time: now.Time.Add(-3 * time.Second)}, now
	var testCases = []struct {
		name        string
		buildClient BuildClient
		timeout     time.Duration
		expected    error
	}{
		{
			name: "timeout",
			buildClient: NewBuildClient(loggingclient.New(fakectrlruntimeclient.NewClientBuilder().
				WithIndex(&coreapi.Event{}, "involvedObject.uid", fakeInvolvedObjectUIDEventIndex).
				WithRuntimeObjects(
					&buildapi.Build{
						ObjectMeta: meta.ObjectMeta{
							Name:              "some-build",
							Namespace:         ns,
							CreationTimestamp: start,
							Annotations: map[string]string{
								buildapi.BuildPodNameAnnotation: "some-build-build",
							},
						},
						Status: buildapi.BuildStatus{
							Phase:               buildapi.BuildPhasePending,
							StartTimestamp:      &start,
							CompletionTimestamp: &end,
						},
					},
				).Build(), nil), nil, nil, "", "", nil, time.Time{}),
			expected: fmt.Errorf("build didn't start running within 0s (phase: Pending)"),
		},
		{
			name: "timeout with pod",
			buildClient: NewBuildClient(loggingclient.New(fakectrlruntimeclient.NewClientBuilder().
				WithIndex(&coreapi.Event{}, "involvedObject.uid", fakeInvolvedObjectUIDEventIndex).
				WithRuntimeObjects(
					&buildapi.Build{
						ObjectMeta: meta.ObjectMeta{
							Name:              "some-build",
							Namespace:         ns,
							CreationTimestamp: start,
							Annotations: map[string]string{
								buildapi.BuildPodNameAnnotation: "some-build-build",
							},
						},
						Status: buildapi.BuildStatus{
							Phase:               buildapi.BuildPhasePending,
							StartTimestamp:      &start,
							CompletionTimestamp: &end,
						},
					},
					&coreapi.Pod{
						ObjectMeta: meta.ObjectMeta{
							Name:      "some-build-build",
							Namespace: ns,
						},
					},
				).Build(), nil), nil, nil, "", "", nil, time.Time{}),
			expected: fmt.Errorf("build didn't start running within 0s (phase: Pending):\nFound 0 events for Pod some-build-build:"),
		},
		{
			name: "timeout with pod and events",
			buildClient: NewBuildClient(loggingclient.New(fakectrlruntimeclient.NewClientBuilder().
				WithIndex(&coreapi.Event{}, "involvedObject.uid", fakeInvolvedObjectUIDEventIndex).
				WithRuntimeObjects(
					&buildapi.Build{
						ObjectMeta: meta.ObjectMeta{
							Name:              "some-build",
							Namespace:         ns,
							CreationTimestamp: start,
							Annotations: map[string]string{
								buildapi.BuildPodNameAnnotation: "some-build-build",
							},
						},
						Status: buildapi.BuildStatus{
							Phase:               buildapi.BuildPhasePending,
							StartTimestamp:      &start,
							CompletionTimestamp: &end,
						},
					},
					&coreapi.Pod{
						ObjectMeta: meta.ObjectMeta{
							Name:      "some-build-build",
							Namespace: ns,
							UID:       "UID",
						},
						Status: coreapi.PodStatus{
							ContainerStatuses: []coreapi.ContainerStatus{{
								Name: "the-container",
								State: coreapi.ContainerState{
									Waiting: &coreapi.ContainerStateWaiting{
										Reason:  "the_reason",
										Message: "the_message",
									},
								},
							}},
						},
					},
				).Build(), nil), nil, nil, "", "", nil, time.Time{}),
			expected: fmt.Errorf(`build didn't start running within 0s (phase: Pending):
* Container the-container is not ready with reason the_reason and message the_message
Found 0 events for Pod some-build-build:`),
		},
		{
			name: "build succeeded",
			buildClient: NewBuildClient(loggingclient.New(fakectrlruntimeclient.NewClientBuilder().WithIndex(&coreapi.Event{}, "involvedObject.uid", fakeInvolvedObjectUIDEventIndex).WithRuntimeObjects(
				&buildapi.Build{
					ObjectMeta: meta.ObjectMeta{
						Name:              "some-build",
						Namespace:         ns,
						CreationTimestamp: start,
					},
					Status: buildapi.BuildStatus{
						Phase:               buildapi.BuildPhaseComplete,
						StartTimestamp:      &start,
						CompletionTimestamp: &end,
					},
				}).Build(), nil), nil, nil, "", "", nil, time.Time{}),
			timeout: 30 * time.Minute,
		},
		{
			name: "build failed",
			buildClient: NewFakeBuildClient(loggingclient.New(fakectrlruntimeclient.NewClientBuilder().WithIndex(&coreapi.Event{}, "involvedObject.uid", fakeInvolvedObjectUIDEventIndex).WithRuntimeObjects(
				&buildapi.Build{
					ObjectMeta: meta.ObjectMeta{
						Name:              "some-build",
						Namespace:         ns,
						CreationTimestamp: start,
					},
					Status: buildapi.BuildStatus{
						Phase:               buildapi.BuildPhaseCancelled,
						Reason:              "reason",
						Message:             "msg",
						LogSnippet:          "snippet",
						StartTimestamp:      &start,
						CompletionTimestamp: &end,
					},
				}).Build(), nil), "abc\n"), // the line break is for gotestsum https://github.com/gotestyourself/gotestsum/issues/141#issuecomment-1209146526
			timeout:  30 * time.Minute,
			expected: fmt.Errorf("%s\n\n%s", "the build some-build failed after 3s with reason reason: msg", "snippet"),
		},
		{
			name: "build already succeeded",
			buildClient: NewBuildClient(loggingclient.New(fakectrlruntimeclient.NewClientBuilder().WithRuntimeObjects(
				&buildapi.Build{
					ObjectMeta: meta.ObjectMeta{
						Name:      "some-build",
						Namespace: ns,
						CreationTimestamp: meta.Time{
							Time: now.Add(-60 * time.Minute),
						},
					},
					Status: buildapi.BuildStatus{
						Phase: buildapi.BuildPhaseComplete,
						StartTimestamp: &meta.Time{
							Time: now.Add(-60 * time.Minute),
						},
						CompletionTimestamp: &meta.Time{
							Time: now.Add(-59 * time.Minute),
						},
					},
				}).Build(), nil), nil, nil, "", "", nil, time.Time{}),
			timeout: 30 * time.Minute,
		},
		{
			name: "build already failed",
			buildClient: NewFakeBuildClient(loggingclient.New(fakectrlruntimeclient.NewClientBuilder().WithRuntimeObjects(
				&buildapi.Build{
					ObjectMeta: meta.ObjectMeta{
						Name:      "some-build",
						Namespace: ns,
						CreationTimestamp: meta.Time{
							Time: now.Add(-60 * time.Minute),
						},
					},
					Status: buildapi.BuildStatus{
						Phase:      buildapi.BuildPhaseCancelled,
						Reason:     "reason",
						Message:    "msg",
						LogSnippet: "snippet",
						StartTimestamp: &meta.Time{
							Time: now.Add(-60 * time.Minute),
						},
						CompletionTimestamp: &meta.Time{
							Time: now.Add(-59 * time.Minute),
						},
					},
				}).Build(), nil), "abc\n"),
			timeout:  30 * time.Minute,
			expected: fmt.Errorf("%s\n\n%s", "the build some-build failed after 1m0s with reason reason: msg", "snippet"),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			client := testhelper_kube.FakePodClient{
				FakePodExecutor: &testhelper_kube.FakePodExecutor{
					LoggingClient: testCase.buildClient,
				},
				PendingTimeout: testCase.timeout,
			}
			actual := waitForBuild(context.TODO(), testCase.buildClient, &client, ns, "some-build")
			if diff := cmp.Diff(testCase.expected, actual, testhelper.EquateErrorMessage); diff != "" {
				t.Errorf("%s: mismatch (-expected +actual), diff: %s", testCase.name, diff)
			}
		})
	}
}

func TestHandleFailedBuildUsesWatchSnapshot(t *testing.T) {
	ns := "ns"
	uid := types.UID("uid-1")
	waitErr := &failedBuildError{
		build: &buildapi.Build{
			ObjectMeta: meta.ObjectMeta{Name: "src-amd64", Namespace: ns, UID: uid},
			Status: buildapi.BuildStatus{
				Phase:      buildapi.BuildPhaseFailed,
				Reason:     buildapi.StatusReasonFetchImageContentFailed,
				LogSnippet: "authentication required",
			},
		},
		err: fmt.Errorf("the build src-amd64 failed"),
	}
	client := NewFakeBuildClient(loggingclient.New(fakectrlruntimeclient.NewClientBuilder().Build(), nil), "")
	if err := handleFailedBuild(context.Background(), client, ns, "src-amd64", waitErr); err != nil {
		t.Fatalf("expected retry (nil), got %v", err)
	}
}

func TestRetryFailedCachedBuild(t *testing.T) {
	start := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	completed := meta.NewTime(start.Add(-time.Minute))
	for _, tc := range []struct {
		name    string
		reason  buildapi.StatusReason
		snippet string
	}{
		{name: "infrastructure reason", reason: buildapi.StatusReasonBuildPodEvicted},
		{name: "infrastructure log hint", snippet: "net/http: TLS handshake timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			failed := &buildapi.Build{
				ObjectMeta: meta.ObjectMeta{Namespace: "target-namespace", Name: "image-amd64", UID: "cached"},
				Status: buildapi.BuildStatus{
					Phase: buildapi.BuildPhaseFailed, CompletionTimestamp: &completed, Reason: tc.reason, LogSnippet: tc.snippet,
				},
			}
			key := client.ObjectKeyFromObject(failed)
			buildClient := NewFakeBuildClient(loggingclient.New(fakectrlruntimeclient.NewClientBuilder().WithObjects(failed).Build(), nil), "")
			if err := retryFailedCachedBuild(ctx, buildClient, key, start); err != nil {
				t.Fatal(err)
			}
			var current buildapi.Build
			if err := buildClient.Get(ctx, key, &current); err != nil {
				t.Fatalf("infrastructure failure should remain for the existing retry path: %v", err)
			}
			if err := handleFailedBuild(ctx, buildClient, key.Namespace, key.Name, &failedBuildError{build: &current, err: errors.New("build failed")}); err != nil {
				t.Fatalf("existing infrastructure retry returned %v", err)
			}
			if err := buildClient.Get(ctx, key, &current); !kerrors.IsNotFound(err) {
				t.Errorf("infrastructure retry should remove the failed build, got %v", err)
			}
		})
	}
}

func TestCheckPending(t *testing.T) {
	now := meta.Time{Time: time.Now()}
	for _, tc := range []struct {
		name     string
		build    buildapi.Build
		expected error
	}{{
		name: "build completed",
		build: buildapi.Build{
			ObjectMeta: meta.ObjectMeta{
				Name:      "some-build",
				Namespace: "ns",
				CreationTimestamp: meta.Time{
					Time: now.Add(-60 * time.Minute),
				},
			},
			Status: buildapi.BuildStatus{Phase: buildapi.BuildPhaseComplete},
		},
	}, {
		name: "build cancelled",
		build: buildapi.Build{
			ObjectMeta: meta.ObjectMeta{
				Name:      "some-build",
				Namespace: "ns",
				CreationTimestamp: meta.Time{
					Time: now.Add(-60 * time.Minute),
				},
			},
			Status: buildapi.BuildStatus{Phase: buildapi.BuildPhaseCancelled},
		},
	}, {
		name: "build running",
		build: buildapi.Build{
			ObjectMeta: meta.ObjectMeta{
				Name:      "some-build",
				Namespace: "ns",
				CreationTimestamp: meta.Time{
					Time: now.Add(-60 * time.Minute),
				},
			},
			Status: buildapi.BuildStatus{Phase: buildapi.BuildPhaseRunning},
		},
	}, {
		name: "new build within timeout period",
		build: buildapi.Build{
			ObjectMeta: meta.ObjectMeta{
				Name:              "some-build",
				Namespace:         "ns",
				CreationTimestamp: now,
			},
			Status: buildapi.BuildStatus{Phase: buildapi.BuildPhaseNew},
		},
	}, {
		name: "new build outside timeout period",
		build: buildapi.Build{
			ObjectMeta: meta.ObjectMeta{
				Name:      "some-build",
				Namespace: "ns",
				CreationTimestamp: meta.Time{
					Time: now.Add(-60 * time.Minute),
				},
			},
			Status: buildapi.BuildStatus{Phase: buildapi.BuildPhaseNew},
		},
		expected: errors.New("build didn't start running within 30m0s (phase: New)"),
	}, {
		name: "build pending within timeout period",
		build: buildapi.Build{
			ObjectMeta: meta.ObjectMeta{
				Name:              "some-build",
				Namespace:         "ns",
				CreationTimestamp: now,
			},
			Status: buildapi.BuildStatus{Phase: buildapi.BuildPhasePending},
		},
	}, {
		name: "build pending outside timeout period",
		build: buildapi.Build{
			ObjectMeta: meta.ObjectMeta{
				Name:      "some-build",
				Namespace: "ns",
				CreationTimestamp: meta.Time{
					Time: now.Add(-60 * time.Minute),
				},
			},
			Status: buildapi.BuildStatus{Phase: buildapi.BuildPhasePending},
		},
		expected: errors.New("build didn't start running within 30m0s (phase: Pending)"),
	}} {
		t.Run(tc.name, func(t *testing.T) {
			timeout := 30 * time.Minute
			client := testhelper_kube.FakePodClient{
				FakePodExecutor: &testhelper_kube.FakePodExecutor{
					LoggingClient: loggingclient.New(fakectrlruntimeclient.NewClientBuilder().Build(), nil),
				},
				PendingTimeout: timeout,
			}
			actual := checkPending(context.Background(), &client, &tc.build, timeout, now.Time)
			if diff := cmp.Diff(tc.expected, actual, testhelper.EquateErrorMessage); diff != "" {
				t.Errorf("%s: mismatch (-expected +actual), diff: %s", tc.name, diff)
			}
		})
	}
}

type fakeBuildClient struct {
	loggingclient.LoggingClient
	logContent        string
	nodeArchitectures []string
}

func NewFakeBuildClient(client loggingclient.LoggingClient, logContent string) BuildClient {
	return &fakeBuildClient{
		LoggingClient: client,
		logContent:    logContent,
	}
}

func (c *fakeBuildClient) Logs(namespace, name string, options *buildapi.BuildLogOptions) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(c.logContent)), nil
}

func (c *fakeBuildClient) NodeArchitectures() []string {
	return c.nodeArchitectures
}

func (c *fakeBuildClient) ManifestToolDockerCfg() string {
	return ""
}
func (c *fakeBuildClient) LocalRegistryDNS() string {
	return ""
}

func (c *fakeBuildClient) MetricsAgent() *metrics.MetricsAgent { return nil }

func (c *fakeBuildClient) RetryFailedCachedBuildsBefore() time.Time { return time.Time{} }

func (c *fakeBuildClient) Client() loggingclient.LoggingClient {
	return c.LoggingClient
}

func Test_constructMultiArchBuilds(t *testing.T) {
	tests := []struct {
		name              string
		build             buildapi.Build
		stepArchitectures []string
		want              []buildapi.Build
	}{
		{
			name:              "basic case - only amd64",
			stepArchitectures: []string{"amd64"},
			build: buildapi.Build{
				ObjectMeta: meta.ObjectMeta{Name: "test-build"},
				Spec: buildapi.BuildSpec{
					CommonSpec: buildapi.CommonSpec{
						Output: buildapi.BuildOutput{
							ImageLabels: []buildapi.ImageLabel{
								{Name: "io.openshift.build.namespace", Value: "namespace"},
								{Name: "io.openshift.build.commit.id", Value: "commit-id"},
								{Name: "io.openshift.build.commit.ref", Value: "commit-id"},
							},
						},
					},
				},
			},
			want: []buildapi.Build{
				{
					ObjectMeta: meta.ObjectMeta{Name: "test-build-amd64"},
					Spec: buildapi.BuildSpec{
						CommonSpec: buildapi.CommonSpec{
							NodeSelector: map[string]string{
								"kubernetes.io/arch": "amd64",
							},
							Output: buildapi.BuildOutput{
								ImageLabels: []buildapi.ImageLabel{
									{Name: "io.openshift.build.namespace", Value: "namespace"},
									{Name: "io.openshift.build.commit.id", Value: "commit-id"},
									{Name: "io.openshift.build.commit.ref", Value: "commit-id"},
								},
								To: &coreapi.ObjectReference{Name: "pipeline:test-build-amd64"},
							},
						},
					},
				},
			},
		},
		{
			name: "basic case - empty architecture - default to amd64",
			build: buildapi.Build{
				ObjectMeta: meta.ObjectMeta{Name: "test-build"},
				Spec: buildapi.BuildSpec{
					CommonSpec: buildapi.CommonSpec{
						Output: buildapi.BuildOutput{
							ImageLabels: []buildapi.ImageLabel{
								{Name: "io.openshift.build.namespace", Value: "namespace"},
								{Name: "io.openshift.build.commit.id", Value: "commit-id"},
								{Name: "io.openshift.build.commit.ref", Value: "commit-id"},
							},
						},
					},
				},
			},
			want: []buildapi.Build{
				{
					ObjectMeta: meta.ObjectMeta{Name: "test-build-amd64"},
					Spec: buildapi.BuildSpec{
						CommonSpec: buildapi.CommonSpec{
							NodeSelector: map[string]string{
								"kubernetes.io/arch": "amd64",
							},
							Output: buildapi.BuildOutput{
								ImageLabels: []buildapi.ImageLabel{
									{Name: "io.openshift.build.namespace", Value: "namespace"},
									{Name: "io.openshift.build.commit.id", Value: "commit-id"},
									{Name: "io.openshift.build.commit.ref", Value: "commit-id"},
								},
								To: &coreapi.ObjectReference{Name: "pipeline:test-build-amd64"},
							},
						},
					},
				},
			},
		},
		{
			name:              "basic case - multi architectures",
			stepArchitectures: []string{"amd64", "arm64", "ppc64"},
			build: buildapi.Build{
				ObjectMeta: meta.ObjectMeta{Name: "test-build"},
				Spec: buildapi.BuildSpec{
					CommonSpec: buildapi.CommonSpec{
						Output: buildapi.BuildOutput{
							ImageLabels: []buildapi.ImageLabel{
								{Name: "io.openshift.build.namespace", Value: "namespace"},
								{Name: "io.openshift.build.commit.id", Value: "commit-id"},
								{Name: "io.openshift.build.commit.ref", Value: "commit-id"},
							},
						},
					},
				},
			},
			want: []buildapi.Build{
				{
					ObjectMeta: meta.ObjectMeta{Name: "test-build-amd64"},
					Spec: buildapi.BuildSpec{
						CommonSpec: buildapi.CommonSpec{
							NodeSelector: map[string]string{
								"kubernetes.io/arch": "amd64",
							},
							Output: buildapi.BuildOutput{
								ImageLabels: []buildapi.ImageLabel{
									{Name: "io.openshift.build.namespace", Value: "namespace"},
									{Name: "io.openshift.build.commit.id", Value: "commit-id"},
									{Name: "io.openshift.build.commit.ref", Value: "commit-id"},
								},
								To: &coreapi.ObjectReference{Name: "pipeline:test-build-amd64"},
							},
						},
					},
				},
				{
					ObjectMeta: meta.ObjectMeta{Name: "test-build-arm64"},
					Spec: buildapi.BuildSpec{
						CommonSpec: buildapi.CommonSpec{
							NodeSelector: map[string]string{
								"kubernetes.io/arch": "arm64",
							},
							Output: buildapi.BuildOutput{
								ImageLabels: []buildapi.ImageLabel{
									{Name: "io.openshift.build.namespace", Value: "namespace"},
									{Name: "io.openshift.build.commit.id", Value: "commit-id"},
									{Name: "io.openshift.build.commit.ref", Value: "commit-id"},
								},
								To: &coreapi.ObjectReference{Name: "pipeline:test-build-arm64"},
							},
						},
					},
				},
				{
					ObjectMeta: meta.ObjectMeta{Name: "test-build-ppc64"},
					Spec: buildapi.BuildSpec{
						CommonSpec: buildapi.CommonSpec{
							NodeSelector: map[string]string{
								"kubernetes.io/arch": "ppc64",
							},
							Output: buildapi.BuildOutput{
								ImageLabels: []buildapi.ImageLabel{
									{Name: "io.openshift.build.namespace", Value: "namespace"},
									{Name: "io.openshift.build.commit.id", Value: "commit-id"},
									{Name: "io.openshift.build.commit.ref", Value: "commit-id"},
								},
								To: &coreapi.ObjectReference{Name: "pipeline:test-build-ppc64"},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if diff := cmp.Diff(constructMultiArchBuilds(tt.build, tt.stepArchitectures), tt.want, cmpopts.IgnoreFields(coreapi.ObjectReference{}, "Kind")); diff != "" {
				t.Fatal(diff)
			}
		})
	}
}

func fakeInvolvedObjectUIDEventIndex(object client.Object) []string {
	p, ok := object.(*coreapi.Event)
	if !ok {
		panic(fmt.Errorf("indexer function for type %T's involvedObject.uid field received object of type %T", coreapi.Event{}, object))
	}
	return []string{string(p.InvolvedObject.UID)}
}

func TestHintsAtInfraReason(t *testing.T) {
	testCases := []struct {
		name       string
		logSnippet string
		expected   bool
	}{
		{
			name:       "empty log snippet",
			logSnippet: "",
			expected:   false,
		},
		{
			name:       "unrelated error",
			logSnippet: "error: something went wrong",
			expected:   false,
		},
		{
			name:       "no such image",
			logSnippet: "error: build error: no such image",
			expected:   true,
		},
		{
			name:       "no more mirrors",
			logSnippet: "[Errno 256] No more mirrors to try.",
			expected:   true,
		},
		{
			name:       "failed to synchronize cache",
			logSnippet: "Error: Failed to synchronize cache for repo",
			expected:   true,
		},
		{
			name:       "could not resolve host",
			logSnippet: "Could not resolve host: registry.example.com",
			expected:   true,
		},
		{
			name:       "TLS handshake timeout",
			logSnippet: "net/http: TLS handshake timeout",
			expected:   true,
		},
		{
			name:       "all mirrors tried",
			logSnippet: "All mirrors were tried",
			expected:   true,
		},
		{
			name:       "connection reset by peer",
			logSnippet: "connection reset by peer",
			expected:   true,
		},
		{
			name:       "network is unreachable",
			logSnippet: "network is unreachable",
			expected:   true,
		},
		{
			name:       "no route to host",
			logSnippet: "no route to host",
			expected:   true,
		},
		{
			name:       "DNS resolution failure - name not known",
			logSnippet: "fatal: unable to access 'https://github.com/org/repo/': Could not resolve 'github.com': Name or service not known",
			expected:   true,
		},
		{
			name:       "DNS resolution failure - temporary failure",
			logSnippet: "getaddrinfo: Temporary failure in name resolution",
			expected:   true,
		},
		{
			name:       "DNS failure in build log context",
			logSnippet: "Step 3/10 : RUN dnf install -y pkg\nName or service not known",
			expected:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := hintsAtInfraReason(tc.logSnippet)
			if result != tc.expected {
				t.Errorf("hintsAtInfraReason(%q) = %v, want %v", tc.logSnippet, result, tc.expected)
			}
		})
	}
}

func TestBuildArchitectures(t *testing.T) {
	testCases := []struct {
		name          string
		architectures sets.Set[string]
		expected      []string
	}{
		{
			name:          "no architectures report the amd64 default build",
			architectures: sets.New[string](),
			expected:      []string{"amd64"},
		},
		{
			name:          "architectures required by dependents are reported unchanged",
			architectures: sets.New[string]("arm64"),
			expected:      []string{"arm64"},
		},
		{
			name:          "multiple architectures are reported unchanged",
			architectures: sets.New[string]("amd64", "arm64"),
			expected:      []string{"amd64", "arm64"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.expected, sets.List(buildArchitectures(tc.architectures))); diff != "" {
				t.Errorf("unexpected result (-want +got):\n%s", diff)
			}
		})
	}
}
