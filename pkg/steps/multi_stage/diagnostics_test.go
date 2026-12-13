package multi_stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	coreapi "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	fakectrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	prowdapi "sigs.k8s.io/prow/pkg/pod-utils/downwardapi"
	"sigs.k8s.io/prow/pkg/secretutil"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/steps"
)

var diagnosticsTestTime = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// secretText is a synthetic value that must never reach the artifact; it
// stands in for a credential embedded in a control-plane message.
const secretText = "fake-secret-do-not-use"

// privateInfraText collects fictional values shaped like the private
// infrastructure identifiers, image references and internal URLs that real
// kubelet and scheduler messages carry. The hostnames use the RFC 2606
// reserved example.com and .invalid names and the RFC 5737 documentation
// address range, so none of them can resolve to or name real infrastructure.
// None may reach the artifact.
var privateInfraText = []string{
	secretText,
	"node-7.nodes.example.invalid",
	"node-8.nodes.example.invalid",
	"registry.example.com",
	"pipeline:src",
	"https://registry.example.com/v2/",
}

// pendingPod builds a pod that was scheduled but whose containers never
// started, which is the situation a pending timeout reports. Its node name and
// images carry synthetic private infrastructure text on purpose.
func pendingPod() *coreapi.Pod {
	return &coreapi.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "e2e-aws-ipi-install",
			Namespace:         "ci-op-abcdef",
			UID:               types.UID("pod-uid"),
			CreationTimestamp: metav1.NewTime(diagnosticsTestTime),
			Labels:            map[string]string{steps.LabelMetadataStep: "ipi-install"},
		},
		Spec: coreapi.PodSpec{
			NodeName:       "node-7.nodes.example.invalid",
			InitContainers: []coreapi.Container{{Name: "cp-secret-wrapper", Image: "registry.example.com/ci-op-abcdef/pipeline:src"}},
			Containers: []coreapi.Container{
				{Name: "test", Image: "registry.example.com/ci-op-abcdef/pipeline:src"},
				{Name: "sidecar", Image: "registry.example.com/ci-op-abcdef/pipeline:src"},
			},
		},
		Status: coreapi.PodStatus{Phase: coreapi.PodPending},
	}
}

// startupEvent builds an allowlisted warning event scoped to the test pod,
// whose source host carries fictional node text that must never be emitted.
func startupEvent(name, reason, message string, at time.Time) coreapi.Event {
	return coreapi.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: "ci-op-abcdef"},
		InvolvedObject: coreapi.ObjectReference{UID: types.UID("pod-uid")},
		Type:           coreapi.EventTypeWarning,
		Reason:         reason,
		Message:        message,
		Count:          1,
		Source:         coreapi.EventSource{Component: "kubelet", Host: "node-7.nodes.example.invalid"},
		FirstTimestamp: metav1.NewTime(at),
		LastTimestamp:  metav1.NewTime(at),
	}
}

// podWithoutUID builds a pod the API server has not assigned a UID to, so
// that event evidence cannot be attributed to this instance.
func podWithoutUID() *coreapi.Pod {
	pod := pendingPod()
	pod.UID = ""
	return pod
}

// otherPodEvent builds an event involving a different pod instance, so that a
// test can prove UID scoping rejects it.
func otherPodEvent(name, reason, message string) *coreapi.Event {
	event := startupEvent(name, reason, message, diagnosticsTestTime)
	event.InvolvedObject.UID = types.UID("a-different-pod-uid")
	return &event
}

func TestNewPodStartupDiagnostics(t *testing.T) {
	manyEvents := make([]coreapi.Event, 0, maxStartupDiagnosticEvents+5)
	for i := 0; i < maxStartupDiagnosticEvents+5; i++ {
		manyEvents = append(manyEvents, startupEvent(fmt.Sprintf("event-%02d", i), "Pulling", "pulling image", diagnosticsTestTime.Add(time.Duration(i)*time.Second)))
	}

	manyContainers := pendingPod()
	for i := 0; i < maxStartupDiagnosticContainers+3; i++ {
		manyContainers.Spec.Containers = append(manyContainers.Spec.Containers, coreapi.Container{Name: fmt.Sprintf("extra-%02d", i)})
	}

	withStatuses := pendingPod()
	withStatuses.Status.StartTime = &metav1.Time{Time: diagnosticsTestTime.Add(time.Second)}
	withStatuses.Status.Conditions = []coreapi.PodCondition{{
		Type:               coreapi.PodScheduled,
		Status:             coreapi.ConditionFalse,
		Reason:             "Unschedulable",
		Message:            "0/6 nodes are available: 3 Insufficient cpu, 3 node(s) had untolerated taint {node-role: }",
		LastTransitionTime: metav1.NewTime(diagnosticsTestTime.Add(time.Second)),
	}}
	withStatuses.Status.InitContainerStatuses = []coreapi.ContainerStatus{{
		Name:  "cp-secret-wrapper",
		Image: "registry.example.com/ci-op-abcdef/pipeline:src",
		State: coreapi.ContainerState{Waiting: &coreapi.ContainerStateWaiting{
			Reason:  "ImagePullBackOff",
			Message: `Back-off pulling image "registry.example.com/ci-op-abcdef/pipeline:src"`,
		}},
	}}

	unscheduled := pendingPod()
	unscheduled.Spec.NodeName = ""

	terminated := pendingPod()
	terminated.Spec.Containers = nil
	terminated.Status.InitContainerStatuses = []coreapi.ContainerStatus{{
		Name:         "cp-secret-wrapper",
		RestartCount: 2,
		State: coreapi.ContainerState{Terminated: &coreapi.ContainerStateTerminated{
			Reason:     "Error",
			ExitCode:   137,
			StartedAt:  metav1.NewTime(diagnosticsTestTime.Add(time.Second)),
			FinishedAt: metav1.NewTime(diagnosticsTestTime.Add(2 * time.Second)),
			Message:    "killed on node-7.nodes.example.invalid",
		}},
	}}

	manyConditions := pendingPod()
	for i := 0; i < maxStartupDiagnosticConditions+4; i++ {
		manyConditions.Status.Conditions = append(manyConditions.Status.Conditions, coreapi.PodCondition{
			Type:               coreapi.PodScheduled,
			Status:             coreapi.ConditionTrue,
			LastTransitionTime: metav1.NewTime(diagnosticsTestTime),
		})
	}

	for _, tc := range []struct {
		name   string
		test   string
		pod    *coreapi.Pod
		events []coreapi.Event
		want   podStartupDiagnostics
	}{
		{
			name: "pod whose containers never started still reports every container",
			test: "e2e-aws",
			pod:  pendingPod(),
			want: podStartupDiagnostics{
				SchemaVersion: startupDiagnosticsSchemaVersion,
				Test:          "e2e-aws",
				Step:          "ipi-install",
				Namespace:     "ci-op-abcdef",
				PodName:       "e2e-aws-ipi-install",
				PodUID:        "pod-uid",
				CollectedAt:   diagnosticsTestTime,
				Phase:         string(coreapi.PodPending),
				Scheduled:     true,
				CreatedAt:     diagnosticsTestTime,
				InitContainers: []containerStateSummary{
					{Name: "cp-secret-wrapper", State: "unknown"},
				},
				Containers: []containerStateSummary{
					{Name: "test", State: "unknown"},
					{Name: "sidecar", State: "unknown"},
				},
			},
		},
		{
			name: "an unscheduled pod reports scheduled false and no node identity",
			test: "e2e-aws",
			pod:  unscheduled,
			want: podStartupDiagnostics{
				SchemaVersion: startupDiagnosticsSchemaVersion,
				Test:          "e2e-aws",
				Step:          "ipi-install",
				Namespace:     "ci-op-abcdef",
				PodName:       "e2e-aws-ipi-install",
				PodUID:        "pod-uid",
				CollectedAt:   diagnosticsTestTime,
				Phase:         string(coreapi.PodPending),
				Scheduled:     false,
				CreatedAt:     diagnosticsTestTime,
				InitContainers: []containerStateSummary{
					{Name: "cp-secret-wrapper", State: "unknown"},
				},
				Containers: []containerStateSummary{
					{Name: "test", State: "unknown"},
					{Name: "sidecar", State: "unknown"},
				},
			},
		},
		{
			name: "messages are reduced to classes and never copied",
			test: "e2e-aws",
			pod:  withStatuses,
			want: podStartupDiagnostics{
				SchemaVersion: startupDiagnosticsSchemaVersion,
				Test:          "e2e-aws",
				Step:          "ipi-install",
				Namespace:     "ci-op-abcdef",
				PodName:       "e2e-aws-ipi-install",
				PodUID:        "pod-uid",
				CollectedAt:   diagnosticsTestTime,
				Phase:         string(coreapi.PodPending),
				Scheduled:     true,
				CreatedAt:     diagnosticsTestTime,
				StartedAt:     ptr.To(diagnosticsTestTime.Add(time.Second)),
				Conditions: []podConditionSummary{{
					Type:               "PodScheduled",
					Status:             "False",
					Reason:             "Unschedulable",
					Class:              classInsufficientResources,
					LastTransitionTime: diagnosticsTestTime.Add(time.Second),
				}},
				InitContainers: []containerStateSummary{{
					Name:   "cp-secret-wrapper",
					State:  "waiting",
					Reason: "ImagePullBackOff",
					Class:  classImageBackOff,
				}},
				Containers: []containerStateSummary{
					{Name: "test", State: "unknown"},
					{Name: "sidecar", State: "unknown"},
				},
				Classes: []string{classImageBackOff, classInsufficientResources},
			},
		},
		{
			name: "a terminated init container reports its exit code and times",
			test: "e2e-aws",
			pod:  terminated,
			want: podStartupDiagnostics{
				SchemaVersion: startupDiagnosticsSchemaVersion,
				Test:          "e2e-aws",
				Step:          "ipi-install",
				Namespace:     "ci-op-abcdef",
				PodName:       "e2e-aws-ipi-install",
				PodUID:        "pod-uid",
				CollectedAt:   diagnosticsTestTime,
				Phase:         string(coreapi.PodPending),
				Scheduled:     true,
				CreatedAt:     diagnosticsTestTime,
				InitContainers: []containerStateSummary{{
					Name:         "cp-secret-wrapper",
					RestartCount: 2,
					State:        "terminated",
					Reason:       "Error",
					StartedAt:    ptr.To(diagnosticsTestTime.Add(time.Second)),
					FinishedAt:   ptr.To(diagnosticsTestTime.Add(2 * time.Second)),
					ExitCode:     ptr.To(int32(137)),
				}},
			},
		},
		{
			name: "only allowlisted event reasons are recorded",
			test: "e2e-aws",
			pod:  pendingPod(),
			events: []coreapi.Event{
				startupEvent("a", "FailedCreatePodSandBox", "Failed to create pod sandbox: rpc error: failed to setup network for sandbox", diagnosticsTestTime.Add(2*time.Second)),
				startupEvent("b", "SomeChattyReason", "noise", diagnosticsTestTime.Add(3*time.Second)),
				startupEvent("c", "Failed", `Failed to pull image "registry.example.com/ci-op-abcdef/pipeline:src": unauthorized, token=`+secretText, diagnosticsTestTime.Add(time.Second)),
			},
			want: podStartupDiagnostics{
				SchemaVersion: startupDiagnosticsSchemaVersion,
				Test:          "e2e-aws",
				Step:          "ipi-install",
				Namespace:     "ci-op-abcdef",
				PodName:       "e2e-aws-ipi-install",
				PodUID:        "pod-uid",
				CollectedAt:   diagnosticsTestTime,
				Phase:         string(coreapi.PodPending),
				Scheduled:     true,
				CreatedAt:     diagnosticsTestTime,
				InitContainers: []containerStateSummary{
					{Name: "cp-secret-wrapper", State: "unknown"},
				},
				Containers: []containerStateSummary{
					{Name: "test", State: "unknown"},
					{Name: "sidecar", State: "unknown"},
				},
				Events: []podEventSummary{
					{
						Type:           coreapi.EventTypeWarning,
						Reason:         "Failed",
						Source:         "kubelet",
						Count:          1,
						FirstTimestamp: diagnosticsTestTime.Add(time.Second),
						LastTimestamp:  diagnosticsTestTime.Add(time.Second),
						Class:          classImageAuth,
					},
					{
						Type:           coreapi.EventTypeWarning,
						Reason:         "FailedCreatePodSandBox",
						Source:         "kubelet",
						Count:          1,
						FirstTimestamp: diagnosticsTestTime.Add(2 * time.Second),
						LastTimestamp:  diagnosticsTestTime.Add(2 * time.Second),
						Class:          classSandboxNetwork,
					},
				},
				Classes:       []string{classImageAuth, classSandboxNetwork},
				EventsOmitted: 1,
				Truncated:     true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newPodStartupDiagnostics(tc.test, tc.pod, tc.events, diagnosticsTestTime)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("unexpected result (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("event count is bounded", func(t *testing.T) {
		got := newPodStartupDiagnostics("e2e-aws", pendingPod(), manyEvents, diagnosticsTestTime)
		if len(got.Events) != maxStartupDiagnosticEvents {
			t.Errorf("expected %d events, got %d", maxStartupDiagnosticEvents, len(got.Events))
		}
		if got.EventsOmitted != 5 || !got.Truncated {
			t.Errorf("expected 5 omitted events and a truncation marker, got %d and %t", got.EventsOmitted, got.Truncated)
		}
		// The most recent evidence is the evidence that is kept.
		if last := got.Events[len(got.Events)-1].LastTimestamp; !last.Equal(diagnosticsTestTime.Add(29 * time.Second)) {
			t.Errorf("expected the newest event to be kept, got %s", last)
		}
	})

	t.Run("condition count is bounded", func(t *testing.T) {
		got := newPodStartupDiagnostics("e2e-aws", manyConditions, nil, diagnosticsTestTime)
		if len(got.Conditions) != maxStartupDiagnosticConditions {
			t.Errorf("expected %d conditions, got %d", maxStartupDiagnosticConditions, len(got.Conditions))
		}
		if !got.Truncated {
			t.Error("expected the truncation marker to be set")
		}
	})

	t.Run("a scheduler event keeps its time, count and source and its class survives the cap", func(t *testing.T) {
		// events.k8s.io/v1 leaves the legacy fields empty.
		scheduling := coreapi.Event{
			ObjectMeta:          metav1.ObjectMeta{Name: "sched", Namespace: "ci-op-abcdef"},
			InvolvedObject:      coreapi.ObjectReference{UID: types.UID("pod-uid")},
			Type:                coreapi.EventTypeWarning,
			Reason:              "FailedScheduling",
			Message:             "0/6 nodes are available: 6 Insufficient cpu",
			ReportingController: "default-scheduler",
			EventTime:           metav1.NewMicroTime(diagnosticsTestTime),
			Series:              &coreapi.EventSeries{Count: 9, LastObservedTime: metav1.NewMicroTime(diagnosticsTestTime.Add(time.Second))},
		}
		got := newPodStartupDiagnostics("e2e-aws", pendingPod(), []coreapi.Event{scheduling}, diagnosticsTestTime)
		if len(got.Events) != 1 {
			t.Fatalf("expected the scheduling event to be recorded, got %d events", len(got.Events))
		}
		event := got.Events[0]
		if event.Source != "default-scheduler" || event.Count != 9 {
			t.Errorf("expected the reporting controller and series count, got source=%q count=%d", event.Source, event.Count)
		}
		if !event.LastTimestamp.Equal(diagnosticsTestTime.Add(time.Second)) || !event.FirstTimestamp.Equal(diagnosticsTestTime) {
			t.Errorf("expected the series and event times, got first=%s last=%s", event.FirstTimestamp, event.LastTimestamp)
		}

		// Even when the cap discards it, its class must still be summarized.
		capped := newPodStartupDiagnostics("e2e-aws", pendingPod(), append([]coreapi.Event{scheduling}, manyEvents...), diagnosticsTestTime)
		if !sets.New[string](capped.Classes...).Has(classInsufficientResources) {
			t.Errorf("expected %q to survive the event cap, got %v", classInsufficientResources, capped.Classes)
		}
	})

	t.Run("container count is bounded", func(t *testing.T) {
		got := newPodStartupDiagnostics("e2e-aws", manyContainers, nil, diagnosticsTestTime)
		if len(got.Containers) != maxStartupDiagnosticContainers {
			t.Errorf("expected %d containers, got %d", maxStartupDiagnosticContainers, len(got.Containers))
		}
		if !got.Truncated {
			t.Error("expected the truncation marker to be set")
		}
	})
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reason  string
		message string
		want    string
	}{
		{name: "nothing to report"},
		{
			name:    "registry auth failure",
			reason:  "Failed",
			message: `Failed to pull image "registry.example.com/x:y": unauthorized: authentication required`,
			want:    classImageAuth,
		},
		{
			name:    "rate limiting wins over auth",
			reason:  "Failed",
			message: "toomanyrequests: You have reached your pull rate limit, unauthorized",
			want:    classImageRateLimited,
		},
		{
			name:    "missing manifest",
			reason:  "Failed",
			message: `Failed to pull image "x": manifest unknown`,
			want:    classImageNotFound,
		},
		{
			name:    "registry network failure",
			reason:  "Failed",
			message: `Get "https://registry.example.com/v2/": dial tcp 192.0.2.10:443: i/o timeout`,
			want:    classImageNetwork,
		},
		{
			name:    "image pull back-off",
			reason:  "BackOff",
			message: `Back-off pulling image "registry.example.com/x:y"`,
			want:    classImageBackOff,
		},
		{
			name:    "insufficient resources",
			reason:  "FailedScheduling",
			message: "0/6 nodes are available: 6 Insufficient cpu.",
			want:    classInsufficientResources,
		},
		{
			name:    "untolerated taint",
			reason:  "FailedScheduling",
			message: "0/6 nodes are available: 6 node(s) had untolerated taint {node-role: }",
			want:    classUntoleratedTaint,
		},
		{
			name:    "sandbox network failure",
			reason:  "FailedCreatePodSandBox",
			message: "Failed to create pod sandbox: failed to setup network for sandbox",
			want:    classSandboxNetwork,
		},
		{
			name:    "reason supplies the class when no message matches",
			reason:  "FailedMount",
			message: "MountVolume.SetUp failed for volume secret",
			want:    classVolumeFailure,
		},
		{
			// Runtimes phrase CNI failures with the same transport text a
			// registry failure uses; the reason must win.
			name:    "a sandbox failure with transport text is not a registry failure",
			reason:  "FailedCreatePodSandBox",
			message: `Failed to create pod sandbox: failed to setup network for sandbox: dial tcp 192.0.2.10:443: i/o timeout`,
			want:    classSandboxNetwork,
		},
		{
			name:    "a CSI mount failure with transport text stays a volume failure",
			reason:  "FailedMount",
			message: "MountVolume.SetUp failed: transport: Error while dialing csi.sock: connect: connection refused",
			want:    classVolumeFailure,
		},
		{
			name:    "a volume attach failure with transport text stays a volume failure",
			reason:  "FailedAttachVolume",
			message: "AttachVolume.Attach failed: dial tcp 192.0.2.10:443: i/o timeout",
			want:    classVolumeFailure,
		},
		{
			name:    "sandbox failure falls back to its reason",
			reason:  "FailedCreatePodSandBox",
			message: "something the runtime said that we do not recognize",
			want:    classSandboxFailure,
		},
		{
			name:    "an unrecognized reason and message yield no class",
			reason:  "Pulling",
			message: `Pulling image "registry.example.com/x:y"`,
			want:    "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classify(tc.reason, tc.message)
			if got != tc.want {
				t.Errorf("unexpected result (-want +got):\n%s", cmp.Diff(tc.want, got))
			}
			// The class must always be one of the declared constants, never
			// anything derived from the message text.
			if got != "" && !allDiagnosticClasses().Has(got) {
				t.Errorf("class %q is not one of the declared constants", got)
			}
		})
	}
}

func TestClassifyEvent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event coreapi.Event
		want  string
	}{
		{
			name:  "a warning with no recognized evidence is still flagged",
			event: coreapi.Event{Type: coreapi.EventTypeWarning, Reason: "FailedSync", Message: "mystery"},
			want:  classUnclassified,
		},
		{
			name:  "a normal progress event carries no class",
			event: coreapi.Event{Type: coreapi.EventTypeNormal, Reason: "Scheduled", Message: "Successfully assigned ci-op-abcdef/pod to node-7.nodes.example.invalid"},
			want:  "",
		},
		{
			name:  "a classified warning keeps its class",
			event: coreapi.Event{Type: coreapi.EventTypeWarning, Reason: "Failed", Message: "unauthorized"},
			want:  classImageAuth,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyEvent(tc.event); got != tc.want {
				t.Errorf("unexpected result (-want +got):\n%s", cmp.Diff(tc.want, got))
			}
		})
	}
}

func TestAllowlisted(t *testing.T) {
	allowed := sets.New[string]("Known")
	for _, tc := range []struct {
		name  string
		value string
		want  string
	}{
		{name: "empty stays empty", value: "", want: ""},
		{name: "a known value passes through", value: "Known", want: "Known"},
		{name: "an unknown value is replaced", value: "node-7.nodes.example.invalid", want: otherValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := allowlisted(tc.value, allowed); got != tc.want {
				t.Errorf("unexpected result (-want +got):\n%s", cmp.Diff(tc.want, got))
			}
		})
	}
}

// allDiagnosticClasses returns every class constant the artifact may carry.
func allDiagnosticClasses() sets.Set[string] {
	return sets.New[string](
		classImageAuth, classImageNotFound, classImageRateLimited, classImageNetwork,
		classImageInvalid, classImageBackOff, classInsufficientResources, classNoMatchingNode,
		classUntoleratedTaint, classVolumeFailure, classSandboxNetwork, classSandboxFailure,
		classNodeNotReady, classPreempted, classEvicted, classUnclassified,
	)
}

// jobOwnedIdentifiers returns the strings the job already owns and therefore
// may appear verbatim in its own artifact.
func jobOwnedIdentifiers() sets.Set[string] {
	return sets.New[string](
		"e2e-aws", "ipi-install", "ci-op-abcdef", "e2e-aws-ipi-install", "pod-uid",
		"cp-secret-wrapper", "test", "sidecar",
	)
}

// disclosureAllowlist returns every string value the artifact is permitted to
// emit, beyond timestamps and job-owned identifiers.
func disclosureAllowlist() sets.Set[string] {
	allowed := sets.New[string]()
	allowed.Insert(sets.List(allDiagnosticClasses())...)
	allowed.Insert(sets.List(jobOwnedIdentifiers())...)
	allowed.Insert(sets.List(startupEventReasons)...)
	allowed.Insert(sets.List(eventSourceComponents)...)
	allowed.Insert(sets.List(eventTypes)...)
	allowed.Insert(sets.List(containerWaitingReasons)...)
	allowed.Insert(sets.List(containerTerminatedReasons)...)
	allowed.Insert(sets.List(podStatusReasons)...)
	allowed.Insert(sets.List(podConditionReasons)...)
	allowed.Insert(sets.List(podPhases)...)
	allowed.Insert(sets.List(podConditionTypes)...)
	allowed.Insert(sets.List(conditionStatuses)...)
	// Container states and the replacement for an unrecognized value.
	allowed.Insert("unknown", "waiting", "running", "terminated", otherValue)
	return allowed
}

// timestampFields names every artifact field that holds an RFC3339 timestamp
// rather than an allowlisted or job-owned value.
var timestampFields = sets.New[string](
	"collectedAt", "createdAt", "startedAt", "finishedAt",
	"lastTransitionTime", "firstTimestamp", "lastTimestamp",
)

// collectJSONStrings returns every string value in a decoded JSON document,
// keyed by its path, so that a test can audit what the artifact discloses.
func collectJSONStrings(t *testing.T, value any, path string, into map[string]string) {
	t.Helper()
	switch typed := value.(type) {
	case map[string]any:
		for key, nested := range typed {
			collectJSONStrings(t, nested, path+"/"+key, into)
		}
	case []any:
		for i, nested := range typed {
			collectJSONStrings(t, nested, fmt.Sprintf("%s[%d]", path, i), into)
		}
	case string:
		into[path] = typed
	}
}

// TestPodStartupDiagnosticsDisclosure is the audit of what reaches public Prow
// storage: every string in the artifact must be a timestamp, an identifier the
// job owns, or a member of a compile-time allowlist.
func TestPodStartupDiagnosticsDisclosure(t *testing.T) {
	hostile := pendingPod()
	hostile.Status.Phase = coreapi.PodPhase("CustomPhase-node-7.nodes.example.invalid")
	hostile.Status.Reason = "node-7.nodes.example.invalid was lost"
	hostile.Status.Message = "node node-7.nodes.example.invalid: token=" + secretText
	hostile.Status.Conditions = []coreapi.PodCondition{{
		Type:               coreapi.PodScheduled,
		Status:             coreapi.ConditionFalse,
		Reason:             "Unschedulable",
		Message:            "0/6 nodes are available: node-8.nodes.example.invalid had untolerated taint",
		LastTransitionTime: metav1.NewTime(diagnosticsTestTime),
	}, {
		// A custom readiness gate: Kubernetes lets the caller name the type,
		// and a status field could carry anything at all.
		Type:               coreapi.PodConditionType("gate.example.invalid/node-7"),
		Status:             coreapi.ConditionStatus("registry.example.com"),
		Reason:             "node-8.nodes.example.invalid",
		LastTransitionTime: metav1.NewTime(diagnosticsTestTime),
	}}
	hostile.Status.InitContainerStatuses = []coreapi.ContainerStatus{{
		Name:  "cp-secret-wrapper",
		Image: "registry.example.com/ci-op-abcdef/pipeline:src",
		State: coreapi.ContainerState{Waiting: &coreapi.ContainerStateWaiting{
			Reason:  "ErrImagePull",
			Message: `Get "https://registry.example.com/v2/": unauthorized, token=` + secretText,
		}},
	}}
	events := []coreapi.Event{
		{
			ObjectMeta:     metav1.ObjectMeta{Name: "e1", Namespace: "ci-op-abcdef"},
			InvolvedObject: coreapi.ObjectReference{UID: types.UID("pod-uid")},
			Type:           coreapi.EventTypeNormal, Reason: "Scheduled", Count: 1,
			Source:         coreapi.EventSource{Component: "default-scheduler", Host: "node-7.nodes.example.invalid"},
			Message:        "Successfully assigned ci-op-abcdef/e2e-aws-ipi-install to node-7.nodes.example.invalid",
			FirstTimestamp: metav1.NewTime(diagnosticsTestTime), LastTimestamp: metav1.NewTime(diagnosticsTestTime),
		},
		{
			ObjectMeta:     metav1.ObjectMeta{Name: "e2", Namespace: "ci-op-abcdef"},
			InvolvedObject: coreapi.ObjectReference{UID: types.UID("pod-uid")},
			Type:           coreapi.EventTypeWarning, Reason: "Failed", Count: 4,
			Source:         coreapi.EventSource{Component: "private-operator", Host: "node-8.nodes.example.invalid"},
			Message:        `Failed to pull image "registry.example.com/ci-op-abcdef/pipeline:src": unauthorized, token=` + secretText,
			FirstTimestamp: metav1.NewTime(diagnosticsTestTime), LastTimestamp: metav1.NewTime(diagnosticsTestTime.Add(time.Minute)),
		},
	}

	data, err := marshalPodStartupDiagnostics(newPodStartupDiagnostics("e2e-aws", hostile, events, diagnosticsTestTime))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	rendered := string(data)

	for _, forbidden := range privateInfraText {
		if strings.Contains(rendered, forbidden) {
			t.Errorf("artifact discloses %q:\n%s", forbidden, rendered)
		}
	}

	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("artifact is not valid JSON: %v", err)
	}
	strs := map[string]string{}
	collectJSONStrings(t, decoded, "", strs)
	allowed := disclosureAllowlist()
	for path, value := range strs {
		if timestampFields.Has(path[strings.LastIndex(path, "/")+1:]) {
			if _, err := time.Parse(time.RFC3339, value); err != nil {
				t.Errorf("%s = %q is not an RFC3339 timestamp", path, value)
			}
			continue
		}
		if !allowed.Has(value) {
			t.Errorf("%s = %q is neither job-owned nor allowlisted", path, value)
		}
	}

	// The unrecognized values must be reported as such, not dropped silently.
	if got := strs["/statusReason"]; got != otherValue {
		t.Errorf("expected an unrecognized status reason to become %q, got %q", otherValue, got)
	}
	if got := strs["/events[1]/source"]; got != otherValue {
		t.Errorf("expected an unrecognized event source to become %q, got %q", otherValue, got)
	}
	for _, path := range []string{"/phase", "/conditions[1]/type", "/conditions[1]/status", "/conditions[1]/reason"} {
		if got := strs[path]; got != otherValue {
			t.Errorf("expected unrecognized %s to become %q, got %q", path, otherValue, got)
		}
	}
}

func TestMarshalPodStartupDiagnostics(t *testing.T) {
	huge := podStartupDiagnostics{SchemaVersion: startupDiagnosticsSchemaVersion, PodName: "pod"}
	for i := 0; i < 5000; i++ {
		huge.Events = append(huge.Events, podEventSummary{Reason: "Pulling", Source: "kubelet", Class: classUnclassified})
	}

	for _, tc := range []struct {
		name          string
		diagnostics   podStartupDiagnostics
		wantTruncated bool
		wantNoLists   bool
	}{
		{
			name:        "small artifact is serialized unchanged",
			diagnostics: newPodStartupDiagnostics("e2e-aws", pendingPod(), nil, diagnosticsTestTime),
		},
		{
			name:          "oversized artifact falls back to the header",
			diagnostics:   huge,
			wantTruncated: true,
			wantNoLists:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := marshalPodStartupDiagnostics(tc.diagnostics)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(data) > maxStartupDiagnosticBytes {
				t.Errorf("artifact exceeds the %d byte bound: %d", maxStartupDiagnosticBytes, len(data))
			}
			var got podStartupDiagnostics
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("artifact is not valid JSON: %v", err)
			}
			if got.Truncated != tc.wantTruncated {
				t.Errorf("expected truncated=%t, got %t", tc.wantTruncated, got.Truncated)
			}
			if tc.wantNoLists {
				if len(got.Events)+len(got.Conditions)+len(got.InitContainers)+len(got.Containers) != 0 {
					t.Error("expected the backstop to drop every per-item list")
				}
				if got.EventsOmitted != len(tc.diagnostics.Events) {
					t.Errorf("expected %d omitted events, got %d", len(tc.diagnostics.Events), got.EventsOmitted)
				}
			}
		})
	}
}

// errorOnEventList makes every List of events fail, simulating a cluster that
// cannot answer while the pending pod is being cleaned up.
func errorOnEventList(ctx context.Context, client ctrlruntimeclient.WithWatch, list ctrlruntimeclient.ObjectList, opts ...ctrlruntimeclient.ListOption) error {
	if _, ok := list.(*coreapi.EventList); ok {
		return errors.New("injected list failure")
	}
	return client.List(ctx, list, opts...)
}

// eventInvolvedObjectUIDIndexer lets the fake client serve the field selector
// that scopes events to one pod instance.
func eventInvolvedObjectUIDIndexer(object ctrlruntimeclient.Object) []string {
	event, ok := object.(*coreapi.Event)
	if !ok {
		return nil
	}
	return []string{string(event.InvolvedObject.UID)}
}

func TestSavePodStartupDiagnostics(t *testing.T) {
	events := []ctrlruntimeclient.Object{
		ptr.To(startupEvent("a", "Failed", `Failed to pull image: unauthorized, token=`+secretText, diagnosticsTestTime)),
		ptr.To(startupEvent("b", "ChattyReason", "noise", diagnosticsTestTime)),
		// Scoped to a different pod instance: must never be collected.
		otherPodEvent("c", "Failed", "evidence from a recycled pod name"),
	}

	for _, tc := range []struct {
		name           string
		noArtifactDir  bool
		pod            *coreapi.Pod
		failEventList  bool
		censorValue    string
		wantErr        string
		wantNoArtifact bool
		wantEvents     int
		wantContains   []string
		wantAbsent     []string
	}{
		{
			name:         "diagnostics for a pod that never started are written, scoped to its UID",
			pod:          pendingPod(),
			wantEvents:   1,
			wantContains: []string{`"podUID": "pod-uid"`, `"step": "ipi-install"`, `"name": "test"`, `"state": "unknown"`, `"class": "` + classImageAuth + `"`},
			wantAbsent:   []string{secretText, "ChattyReason", "recycled", "a-different-pod-uid"},
		},
		{
			name:          "a failure to list events still produces the artifact",
			pod:           pendingPod(),
			failEventList: true,
			wantErr:       diagnosticsFailureListEvents,
			wantContains:  []string{`"podUID": "pod-uid"`, `"state": "unknown"`},
			wantAbsent:    []string{`"events"`},
		},
		{
			name:           "no artifact directory is a no-op",
			pod:            pendingPod(),
			noArtifactDir:  true,
			wantNoArtifact: true,
		},
		{
			name:    "a nil pod is reported, not dereferenced",
			wantErr: diagnosticsFailureInvalidPod,
		},
		{
			// Events cannot be attributed to an exact instance without a UID,
			// so they are skipped, but the pod's own state is still safe.
			name:         "a pod without a UID still yields its status, with no events",
			pod:          podWithoutUID(),
			wantErr:      diagnosticsFailureListEvents,
			wantEvents:   0,
			wantContains: []string{`"state": "unknown"`},
			wantAbsent:   []string{`"events"`},
		},
		{
			// Nothing free-form is emitted any more, so the censorer can only
			// be observed through a value the artifact does emit. Registering
			// the step name proves the censoring path is still wired up as
			// defense in depth for anything a future field might carry.
			name:         "the censorer is still applied to what is written",
			pod:          pendingPod(),
			censorValue:  "ipi-install",
			wantEvents:   1,
			wantContains: []string{`"podUID": "pod-uid"`},
			wantAbsent:   []string{"ipi-install"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.noArtifactDir {
				// t.Setenv first so the original value is restored on cleanup;
				// an empty ARTIFACTS still counts as set, so it must be unset.
				t.Setenv("ARTIFACTS", dir)
				if err := os.Unsetenv("ARTIFACTS"); err != nil {
					t.Fatalf("could not unset ARTIFACTS: %v", err)
				}
			} else {
				t.Setenv("ARTIFACTS", dir)
			}

			censor := secretutil.NewCensorer()
			censorValue := secretText
			if tc.censorValue != "" {
				censorValue = tc.censorValue
			}
			censor.Refresh(censorValue)

			builder := fakectrlruntimeclient.NewClientBuilder().
				WithIndex(&coreapi.Event{}, "involvedObject.uid", eventInvolvedObjectUIDIndexer).
				WithObjects(events...)
			if tc.failEventList {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{List: errorOnEventList})
			}
			step := &multiStageTestStep{name: "e2e-aws", censor: censor}

			err := step.savePodStartupDiagnostics(context.Background(), builder.Build(), tc.pod)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Fatalf("expected error %q, got %v", tc.wantErr, err)
			}

			path := filepath.Join(dir, "e2e-aws", "ipi-install", startupDiagnosticsFile)
			data, readErr := os.ReadFile(path)
			if tc.wantNoArtifact || tc.pod == nil {
				if readErr == nil {
					t.Fatalf("expected no artifact at %s, got %q", path, string(data))
				}
				return
			}
			if readErr != nil {
				t.Fatalf("expected an artifact at %s: %v", path, readErr)
			}
			if len(data) > maxStartupDiagnosticBytes {
				t.Errorf("artifact exceeds the %d byte bound: %d", maxStartupDiagnosticBytes, len(data))
			}
			var got podStartupDiagnostics
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("artifact is not valid JSON: %v", err)
			}
			if len(got.Events) != tc.wantEvents {
				t.Errorf("expected %d events scoped to the pod UID, got %d", tc.wantEvents, len(got.Events))
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(string(data), want) {
					t.Errorf("expected artifact to contain %q:\n%s", want, string(data))
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(string(data), absent) {
					t.Errorf("expected artifact not to contain %q:\n%s", absent, string(data))
				}
			}
		})
	}
}

func TestStepArtifactDir(t *testing.T) {
	for _, tc := range []struct {
		name string
		test string
		pod  *coreapi.Pod
		want string
	}{
		{
			name: "the step label determines the directory",
			test: "e2e-aws",
			pod:  pendingPod(),
			want: "e2e-aws/ipi-install",
		},
		{
			name: "without the label the pod name prefix is trimmed",
			test: "e2e-aws",
			pod:  &coreapi.Pod{ObjectMeta: metav1.ObjectMeta{Name: "e2e-aws-ipi-install"}},
			want: "e2e-aws/ipi-install",
		},
		{
			name: "an unrelated pod name is used verbatim",
			test: "e2e-aws",
			pod:  &coreapi.Pod{ObjectMeta: metav1.ObjectMeta{Name: "observer"}},
			want: "e2e-aws/observer",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stepArtifactDir(tc.test, tc.pod); got != tc.want {
				t.Errorf("unexpected result (-want +got):\n%s", cmp.Diff(tc.want, got))
			}
		})
	}

	// The diagnostics must land where the step's own artifacts would have, so
	// check against pods built by the real generator rather than by hand.
	t.Run("matches the directory the real generator gives the sidecar", func(t *testing.T) {
		const testName, stepName = "e2e-aws", "ipi-install"
		jobSpec := api.JobSpec{JobSpec: prowdapi.JobSpec{
			Job: "job", BuildID: "build_id", ProwJobID: "prow_job_id", Type: prowapi.PeriodicJob,
			DecorationConfig: &prowapi.DecorationConfig{
				Timeout:       &prowapi.Duration{Duration: time.Minute},
				GracePeriod:   &prowapi.Duration{Duration: time.Second},
				UtilityImages: &prowapi.UtilityImages{Sidecar: "sidecar", Entrypoint: "entrypoint"},
			},
		}}
		jobSpec.SetNamespace("ns")
		literal := []api.LiteralTestStep{{As: stepName}}
		step := MultiStageTestStep(api.TestStepConfiguration{
			As:                                 testName,
			MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{Test: literal},
		}, &api.ReleaseBuildConfiguration{}, fakeStepParams{}, nil, &jobSpec, nil, "node-name", "", nil, false, nil, false, wait.Backoff{}, nil)
		pods, _, err := step.(*multiStageTestStep).generatePods(literal, nil, nil, nil, nil)
		if err != nil {
			t.Fatalf("could not generate pods: %v", err)
		}
		// gen.go hands the sidecar "<test>/<step>" as its upload subdirectory.
		want := fmt.Sprintf("%s/%s", testName, stepName)
		generated := pods[0]
		if got := stepArtifactDir(testName, &generated); got != want {
			t.Errorf("labeled pod: expected %q, got %q", want, got)
		}
		if got := generated.Labels[steps.LabelMetadataStep]; got != stepName {
			t.Errorf("expected the generator to set %s=%s, got %q", steps.LabelMetadataStep, stepName, got)
		}
		// The same pod with the label dropped must still resolve identically,
		// because the fallback trims the test-name prefix from the pod name.
		unlabeled := generated.DeepCopy()
		delete(unlabeled.Labels, steps.LabelMetadataStep)
		if got := stepArtifactDir(testName, unlabeled); got != want {
			t.Errorf("unlabeled pod: expected %q, got %q", want, got)
		}
	})
}

// eventListRecorder captures the ListOptions a collection actually sends and
// serves a canned page back, so a test can assert the request is finite and
// exactly scoped without relying on the fake client's selector support.
type eventListRecorder struct {
	opts          ctrlruntimeclient.ListOptions
	items         []coreapi.Event
	continueToken string
	calls         int
}

func (r *eventListRecorder) intercept(ctx context.Context, client ctrlruntimeclient.WithWatch, list ctrlruntimeclient.ObjectList, opts ...ctrlruntimeclient.ListOption) error {
	events, ok := list.(*coreapi.EventList)
	if !ok {
		return client.List(ctx, list, opts...)
	}
	r.calls++
	for _, opt := range opts {
		opt.ApplyToList(&r.opts)
	}
	events.Items = append([]coreapi.Event{}, r.items...)
	events.Continue = r.continueToken
	return nil
}

// repeatedEvents builds n allowlisted events scoped to the test pod.
func repeatedEvents(n int) []coreapi.Event {
	events := make([]coreapi.Event, 0, n)
	for i := 0; i < n; i++ {
		events = append(events, startupEvent(fmt.Sprintf("event-%04d", i), "Pulling", "pulling image", diagnosticsTestTime))
	}
	return events
}

func TestListPodEvents(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pod           *coreapi.Pod
		items         []coreapi.Event
		continueToken string
		wantCount     int
		wantTruncated bool
		wantErr       string
		wantNoCall    bool
	}{
		{
			name:      "a short page is collected whole and is not truncated",
			pod:       pendingPod(),
			items:     repeatedEvents(3),
			wantCount: 3,
		},
		{
			name:          "a continuation token means the server had more",
			pod:           pendingPod(),
			items:         repeatedEvents(3),
			continueToken: "next-page-token",
			wantCount:     3,
			wantTruncated: true,
		},
		{
			name:          "a full page is reported as truncated even without a token",
			pod:           pendingPod(),
			items:         repeatedEvents(maxStartupDiagnosticEventFetch),
			wantCount:     maxStartupDiagnosticEventFetch,
			wantTruncated: true,
		},
		{
			name:      "events involving another pod instance are dropped locally",
			pod:       pendingPod(),
			items:     []coreapi.Event{*otherPodEvent("x", "Failed", "not ours"), startupEvent("y", "Pulling", "ours", diagnosticsTestTime)},
			wantCount: 1,
		},
		{
			name:       "a pod without a UID is never listed unscoped",
			pod:        podWithoutUID(),
			items:      repeatedEvents(3),
			wantErr:    "pod e2e-aws-ipi-install has no UID to scope events to",
			wantNoCall: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &eventListRecorder{items: tc.items, continueToken: tc.continueToken}
			client := fakectrlruntimeclient.NewClientBuilder().
				WithInterceptorFuncs(interceptor.Funcs{List: recorder.intercept}).Build()

			events, truncated, err := listPodEvents(context.Background(), client, tc.pod)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Fatalf("expected error %q, got %v", tc.wantErr, err)
			}
			if tc.wantNoCall {
				if recorder.calls != 0 {
					t.Errorf("expected no API call, got %d", recorder.calls)
				}
				return
			}
			if recorder.calls != 1 {
				t.Errorf("expected exactly one finite page request, got %d", recorder.calls)
			}
			if recorder.opts.Limit != maxStartupDiagnosticEventFetch {
				t.Errorf("expected the request to cap results at %d, got %d", maxStartupDiagnosticEventFetch, recorder.opts.Limit)
			}
			if got := recorder.opts.Namespace; got != tc.pod.Namespace {
				t.Errorf("expected namespace %q, got %q", tc.pod.Namespace, got)
			}
			wantSelector := "involvedObject.uid=" + string(tc.pod.GetUID())
			if recorder.opts.FieldSelector == nil || recorder.opts.FieldSelector.String() != wantSelector {
				t.Errorf("expected field selector %q, got %v", wantSelector, recorder.opts.FieldSelector)
			}
			if len(events) != tc.wantCount {
				t.Errorf("expected %d events, got %d", tc.wantCount, len(events))
			}
			if truncated != tc.wantTruncated {
				t.Errorf("expected truncated=%t, got %t", tc.wantTruncated, truncated)
			}
		})
	}
}

func TestStartupDiagnosticsCategory(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "a collection failure reports its category", err: &startupDiagnosticsError{category: diagnosticsFailureWrite}, want: diagnosticsFailureWrite},
		{
			name: "a wrapped collection failure still reports its category",
			err:  fmt.Errorf("outer: %w", &startupDiagnosticsError{category: diagnosticsFailureListEvents}),
			want: diagnosticsFailureListEvents,
		},
		{
			// Anything else must be reduced, never echoed: a stray error can
			// carry a node name or an absolute path.
			name: "a foreign error is reduced to Unknown",
			err:  errors.New(`Get "https://registry.example.com/v2/": dial tcp 192.0.2.10:443: i/o timeout`),
			want: diagnosticsFailureUncategorized,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := startupDiagnosticsCategory(tc.err)
			if got != tc.want {
				t.Errorf("unexpected result (-want +got):\n%s", cmp.Diff(tc.want, got))
			}
			if !diagnosticsFailureCategories().Has(got) {
				t.Errorf("category %q is not one of the declared constants", got)
			}
			if tc.err != nil && strings.Contains(got, "example") {
				t.Errorf("category %q echoes upstream error text", got)
			}
		})
	}
}

// diagnosticsFailureCategories returns every category a caller may log.
func diagnosticsFailureCategories() sets.Set[string] {
	return sets.New[string](
		diagnosticsFailureInvalidPod, diagnosticsFailureListEvents,
		diagnosticsFailureSerialize, diagnosticsFailureWrite,
		diagnosticsFailureUncategorized,
	)
}
