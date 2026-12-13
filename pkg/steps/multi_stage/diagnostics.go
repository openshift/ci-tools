package multi_stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	coreapi "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/ci-tools/pkg/api"
	base_steps "github.com/openshift/ci-tools/pkg/steps"
)

// This artifact is published to public Prow storage, so it obeys one rule:
// every string it emits is either an identifier the job already owns (test,
// step, namespace, pod name, pod UID, container name) or a member of a
// compile-time allowlist declared in this file. Free-form text from the
// control plane (event, status, condition and container messages) is read only
// to derive a fixed diagnostic class and is never copied into the output, so
// node names, image pull specs, registry hostnames and credentials that appear
// in those messages cannot reach the artifact. Censoring at write time remains
// as defense in depth. The rule is a property of this artifact only; other
// ci-operator outputs have their own, less restrictive, conventions.

const (
	// startupDiagnosticsFile is the name of the artifact written next to the
	// artifacts a step pod would have uploaded itself, had it ever started.
	startupDiagnosticsFile = "pod-startup-diagnostics.json"
	// startupDiagnosticsSchemaVersion identifies the layout of the artifact so
	// that consumers can detect incompatible changes.
	startupDiagnosticsSchemaVersion = 2
	// startupDiagnosticsTimeout bounds the time spent collecting diagnostics so
	// that a slow or unresponsive API server cannot delay pod deletion.
	startupDiagnosticsTimeout = 10 * time.Second
	// maxStartupDiagnosticEvents bounds how many events are recorded.
	maxStartupDiagnosticEvents = 25
	// maxStartupDiagnosticContainers bounds how many container statuses are
	// recorded for each of the init and regular container lists.
	maxStartupDiagnosticContainers = 20
	// maxStartupDiagnosticConditions bounds how many pod conditions are
	// recorded.
	maxStartupDiagnosticConditions = 10
	// maxStartupDiagnosticEventFetch bounds how many events are requested from
	// the API server in the single page this collection performs. It is a
	// multiple of the recorded cap so that filtering by reason still has
	// candidates, while keeping the request finite in a namespace with a large
	// event stream.
	maxStartupDiagnosticEventFetch = 200
	// maxStartupDiagnosticBytes bounds the size of the serialized artifact.
	maxStartupDiagnosticBytes = 32 * 1024
	// otherValue replaces any control-plane enum value that is not allowlisted,
	// so that an unrecognized value is visible without being disclosed.
	otherValue = "Other"
)

// Diagnostic classes. These are the only descriptions of a failure the
// artifact carries; they are derived from control-plane messages, which are
// themselves never emitted.
const (
	classImageAuth             = "ImagePullAuthFailure"
	classImageNotFound         = "ImageNotFound"
	classImageRateLimited      = "ImagePullRateLimited"
	classImageNetwork          = "ImagePullNetworkFailure"
	classImageInvalid          = "InvalidImageReference"
	classImageBackOff          = "ImagePullBackOff"
	classInsufficientResources = "InsufficientResources"
	classNoMatchingNode        = "NoMatchingNode"
	classUntoleratedTaint      = "UntoleratedTaint"
	classVolumeFailure         = "VolumeFailure"
	classSandboxNetwork        = "SandboxNetworkFailure"
	classSandboxFailure        = "PodSandboxFailure"
	classNodeNotReady          = "NodeNotReady"
	classPreempted             = "Preempted"
	classEvicted               = "Evicted"
	classUnclassified          = "Unclassified"
)

// startupEventReasons is the allowlist of event reasons recorded in the
// artifact. It covers scheduling, image pull, sandbox creation, volume and
// container lifecycle evidence, which is what explains a pod that never left
// the pending phase.
var startupEventReasons = sets.New[string](
	// scheduling
	"FailedScheduling",
	"NotTriggerScaleUp",
	"Preempted",
	"Scheduled",
	"TriggeredScaleUp",
	// image pull
	"BackOff",
	"ErrImageNeverPull",
	"Failed",
	"InspectFailed",
	"Pulled",
	"Pulling",
	// sandbox and node runtime
	"FailedCreatePodSandBox",
	"FailedSync",
	"NetworkNotReady",
	"NodeNotReady",
	"SandboxChanged",
	// volumes
	"FailedAttachVolume",
	"FailedMount",
	// container lifecycle
	"Created",
	"Evicted",
	"Killing",
	"Started",
)

// eventSourceComponents is the allowlist of event source components. The
// source's host field is deliberately never read, because it is a node name.
var eventSourceComponents = sets.New[string](
	"cluster-autoscaler",
	"containerd",
	"cri-o",
	"default-scheduler",
	"kube-controller-manager",
	"kubelet",
	"machine-config-daemon",
	"multus",
	"node-controller",
	"taint-controller",
)

// eventTypes is the allowlist of event types.
var eventTypes = sets.New[string](coreapi.EventTypeNormal, coreapi.EventTypeWarning)

// podPhases is the allowlist of pod phases.
var podPhases = sets.New[string](
	string(coreapi.PodPending),
	string(coreapi.PodRunning),
	string(coreapi.PodSucceeded),
	string(coreapi.PodFailed),
	string(coreapi.PodUnknown),
)

// podConditionTypes is the allowlist of pod condition types. Kubernetes allows
// custom readiness gate conditions whose type is caller-defined, so an
// unrecognized type must not be echoed.
var podConditionTypes = sets.New[string](
	string(coreapi.ContainersReady),
	string(coreapi.PodInitialized),
	string(coreapi.PodReady),
	string(coreapi.PodScheduled),
	"DisruptionTarget",
	"PodReadyToStartContainers",
)

// conditionStatuses is the allowlist of condition statuses.
var conditionStatuses = sets.New[string](
	string(coreapi.ConditionTrue),
	string(coreapi.ConditionFalse),
	string(coreapi.ConditionUnknown),
)

// containerWaitingReasons is the allowlist of kubelet waiting reasons.
var containerWaitingReasons = sets.New[string](
	"ContainerCreating",
	"ContainerStatusUnknown",
	"CrashLoopBackOff",
	"CreateContainerConfigError",
	"CreateContainerError",
	"ErrImageNeverPull",
	"ErrImagePull",
	"ImageInspectError",
	"ImagePullBackOff",
	"InvalidImageName",
	"PodInitializing",
	"RegistryUnavailable",
	"RunContainerError",
)

// containerTerminatedReasons is the allowlist of kubelet termination reasons.
var containerTerminatedReasons = sets.New[string](
	"Completed",
	"ContainerStatusUnknown",
	"DeadlineExceeded",
	"Error",
	"Evicted",
	"OOMKilled",
)

// podStatusReasons is the allowlist of pod-level status reasons.
var podStatusReasons = sets.New[string](
	"DeadlineExceeded",
	"Evicted",
	"NodeAffinity",
	"NodeLost",
	"OutOfcpu",
	"OutOfmemory",
	"OutOfpods",
	"Preempting",
	"Shutdown",
	"TerminationByKubelet",
	"UnexpectedAdmissionError",
)

// podConditionReasons is the allowlist of pod condition reasons.
var podConditionReasons = sets.New[string](
	"ContainersNotInitialized",
	"ContainersNotReady",
	"PodCompleted",
	"PodFailed",
	"ReadinessGatesNotReady",
	"SchedulerError",
	"SchedulingGated",
	"Unschedulable",
)

// messageClass maps a lowercase substring of a control-plane message to the
// diagnostic class it indicates.
type messageClass struct {
	substring string
	class     string
}

// messageClasses is scanned in order; the first matching substring wins. The
// substrings are the stable fragments emitted by the scheduler, the kubelet
// and the container runtimes. It is only consulted for reasons that do not
// already name a subsystem, because generic transport text such as "i/o
// timeout" appears verbatim in CNI, CSI and registry failures alike.
var messageClasses = []messageClass{
	{"toomanyrequests", classImageRateLimited},
	{"rate limit", classImageRateLimited},
	{"unauthorized", classImageAuth},
	{"authentication required", classImageAuth},
	{"403 forbidden", classImageAuth},
	{"pull access denied", classImageAuth},
	{"manifest unknown", classImageNotFound},
	{"name unknown", classImageNotFound},
	{"repository does not exist", classImageNotFound},
	{"not found: manifest", classImageNotFound},
	{"invalid reference format", classImageInvalid},
	{"couldn't parse image", classImageInvalid},
	{"back-off pulling image", classImageBackOff},
	{"i/o timeout", classImageNetwork},
	{"connection refused", classImageNetwork},
	{"no such host", classImageNetwork},
	{"tls handshake", classImageNetwork},
	{"dial tcp", classImageNetwork},
	{"insufficient", classInsufficientResources},
	{"didn't match pod's node affinity", classNoMatchingNode},
	{"didn't match node selector", classNoMatchingNode},
	{"didn't match pod anti-affinity", classNoMatchingNode},
	{"untolerated taint", classUntoleratedTaint},
	{"had taint", classUntoleratedTaint},
	{"unable to attach or mount volumes", classVolumeFailure},
}

// sandboxNetworkSubstrings refine a pod sandbox failure into a network one.
var sandboxNetworkSubstrings = []string{
	"failed to setup network",
	"failed to set up sandbox",
	"networkplugin",
	"cni plugin",
	"cni network",
}

// reasonClasses maps an event reason to the class used when no message
// substring matches.
var reasonClasses = map[string]string{
	"Evicted":                classEvicted,
	"FailedAttachVolume":     classVolumeFailure,
	"FailedCreatePodSandBox": classSandboxFailure,
	"FailedMount":            classVolumeFailure,
	"NetworkNotReady":        classSandboxNetwork,
	"NodeNotReady":           classNodeNotReady,
	"Preempted":              classPreempted,
}

// podStartupDiagnostics is an allowlisted summary of why a pod never started.
type podStartupDiagnostics struct {
	SchemaVersion int    `json:"schemaVersion"`
	Test          string `json:"test"`
	Step          string `json:"step,omitempty"`
	Namespace     string `json:"namespace"`
	PodName       string `json:"podName"`
	// PodUID identifies the exact pod instance the evidence was scoped to.
	PodUID      string    `json:"podUID"`
	CollectedAt time.Time `json:"collectedAt"`
	// Phase and StatusReason are control-plane enums, both allowlisted.
	Phase        string `json:"phase"`
	StatusReason string `json:"statusReason,omitempty"`
	// Scheduled reports whether a node was assigned. The node's identity is
	// deliberately not recorded.
	Scheduled bool      `json:"scheduled"`
	CreatedAt time.Time `json:"createdAt"`
	// StartedAt is nil while the kubelet has not acknowledged the pod.
	StartedAt      *time.Time              `json:"startedAt,omitempty"`
	Conditions     []podConditionSummary   `json:"conditions,omitempty"`
	InitContainers []containerStateSummary `json:"initContainers,omitempty"`
	Containers     []containerStateSummary `json:"containers,omitempty"`
	Events         []podEventSummary       `json:"events,omitempty"`
	// Classes is the deduplicated, sorted set of diagnostic classes derived
	// from all collected evidence, as a summary for consumers that aggregate.
	// It is computed before any size trimming, so it still reports a class
	// whose event was later dropped to fit the byte bound.
	Classes []string `json:"classes,omitempty"`
	// EventsOmitted counts events dropped because their reason is not on the
	// allowlist or because a size bound was reached.
	EventsOmitted int `json:"eventsOmitted,omitempty"`
	// Truncated reports that bounds forced content out of the artifact.
	Truncated bool `json:"truncated,omitempty"`
}

// podConditionSummary records one pod condition. The condition message is read
// only to derive a class and is not emitted.
type podConditionSummary struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	Reason             string    `json:"reason,omitempty"`
	Class              string    `json:"class,omitempty"`
	LastTransitionTime time.Time `json:"lastTransitionTime"`
}

// containerStateSummary records the startup state of a single container. The
// container's image is deliberately not recorded, because an image pull spec
// discloses the registry it came from.
type containerStateSummary struct {
	Name  string `json:"name"`
	Ready bool   `json:"ready"`
	// RestartCount is relevant when a container crash-loops before the pod
	// leaves the pending phase.
	RestartCount int32 `json:"restartCount,omitempty"`
	// State is one of "waiting", "running", "terminated" or "unknown"; the last
	// value means the kubelet has not reported on the container at all.
	State      string     `json:"state"`
	Reason     string     `json:"reason,omitempty"`
	Class      string     `json:"class,omitempty"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	ExitCode   *int32     `json:"exitCode,omitempty"`
}

// podEventSummary records one allowlisted event. The event message is read
// only to derive Class and is not emitted.
type podEventSummary struct {
	Type           string    `json:"type,omitempty"`
	Reason         string    `json:"reason"`
	Source         string    `json:"source,omitempty"`
	Count          int32     `json:"count,omitempty"`
	FirstTimestamp time.Time `json:"firstTimestamp"`
	LastTimestamp  time.Time `json:"lastTimestamp"`
	Class          string    `json:"class,omitempty"`
}

// Failure categories. savePodStartupDiagnostics reports one of these instead
// of the upstream error, because the caller writes the result to the
// ci-operator log, which is published alongside the artifact. API server and
// filesystem errors routinely carry node names, cluster-internal URLs and
// absolute paths, so none of that text may be propagated.
const (
	diagnosticsFailureInvalidPod    = "InvalidPod"
	diagnosticsFailureListEvents    = "ListEventsFailed"
	diagnosticsFailureSerialize     = "SerializeFailed"
	diagnosticsFailureWrite         = "WriteFailed"
	diagnosticsFailureUncategorized = "Unknown"
)

// startupDiagnosticsError reports that startup diagnostics could not be
// recorded. Its message is always one of the fixed failure categories, never
// upstream error text, so that callers can log it to a published log.
type startupDiagnosticsError struct {
	category string
}

// Error returns the fixed failure category. It is capitalised because it is
// an identifier consumers match on, not an error sentence.
func (e *startupDiagnosticsError) Error() string {
	return e.category
}

// startupDiagnosticsCategory returns the fixed failure category for err, or
// "Unknown" when err did not come from startup diagnostics collection. It
// exists so that a caller cannot accidentally log upstream error text.
func startupDiagnosticsCategory(err error) string {
	var diagErr *startupDiagnosticsError
	if errors.As(err, &diagErr) {
		return diagErr.category
	}
	return diagnosticsFailureUncategorized
}

// savePodStartupDiagnostics writes an allowlisted summary of why pod never
// started to the ci-operator artifact directory, under the same relative path
// the pod's own artifacts would have used. It must be called while the pod
// still exists, because the evidence it records disappears with the pod.
// Collection is bounded in time, in the number of objects fetched and in
// size, event evidence is scoped to the exact pod UID, and the result is
// censored before being written. A pod with no UID still yields its own
// status summary; only the event evidence, which cannot be attributed to an
// exact instance without one, is skipped. On failure it returns a
// *startupDiagnosticsError naming a fixed category; callers are expected to
// treat that as diagnostic noise rather than a step outcome. The underlying
// cause is deliberately dropped rather than wrapped, because it cannot be
// published.
func (s *multiStageTestStep) savePodStartupDiagnostics(ctx context.Context, client ctrlruntimeclient.Client, pod *coreapi.Pod) error {
	if pod == nil {
		return &startupDiagnosticsError{category: diagnosticsFailureInvalidPod}
	}
	if _, set := api.Artifacts(); !set {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, startupDiagnosticsTimeout)
	defer cancel()

	events, fetchTruncated, listErr := listPodEvents(ctx, client, pod)
	diagnostics := newPodStartupDiagnostics(s.name, pod, events, time.Now())
	if fetchTruncated {
		diagnostics.Truncated = true
	}
	data, err := marshalPodStartupDiagnostics(diagnostics)
	if err != nil {
		return &startupDiagnosticsError{category: diagnosticsFailureSerialize}
	}
	if err := api.SaveArtifact(s.censor, filepath.Join(stepArtifactDir(s.name, pod), startupDiagnosticsFile), data); err != nil {
		return &startupDiagnosticsError{category: diagnosticsFailureWrite}
	}
	if listErr != nil {
		return &startupDiagnosticsError{category: diagnosticsFailureListEvents}
	}
	return nil
}

// listPodEvents returns the events whose involved object is exactly pod. The
// request is a single page capped at maxStartupDiagnosticEventFetch, so it is
// finite regardless of how many events the namespace holds; the returned
// boolean reports that the server had more to give. Membership is checked both
// by the API field selector and locally by UID, so a recycled pod name cannot
// contribute evidence.
func listPodEvents(ctx context.Context, client ctrlruntimeclient.Client, pod *coreapi.Pod) ([]coreapi.Event, bool, error) {
	if client == nil {
		return nil, false, fmt.Errorf("no client available to list events for pod %s", pod.Name)
	}
	uid := pod.GetUID()
	if uid == "" {
		return nil, false, fmt.Errorf("pod %s has no UID to scope events to", pod.Name)
	}
	list := &coreapi.EventList{}
	if err := client.List(ctx, list, &ctrlruntimeclient.ListOptions{
		Namespace:     pod.Namespace,
		FieldSelector: fields.OneTermEqualSelector("involvedObject.uid", string(uid)),
		Limit:         maxStartupDiagnosticEventFetch,
	}); err != nil {
		return nil, false, fmt.Errorf("could not list events for pod %s: %w", pod.Name, err)
	}
	// A continuation token means the server truncated the page. Collection
	// deliberately does not follow it: the artifact keeps far fewer events than
	// one page holds, and paging an unbounded event stream would defeat the
	// time bound this runs under.
	truncated := list.Continue != "" || len(list.Items) >= maxStartupDiagnosticEventFetch
	var events []coreapi.Event
	for _, event := range list.Items {
		if event.InvolvedObject.UID != uid {
			continue
		}
		events = append(events, event)
	}
	return events, truncated, nil
}

// newPodStartupDiagnostics builds the artifact contents for pod in test from
// events, recording only allowlisted values and derived diagnostic classes.
func newPodStartupDiagnostics(test string, pod *coreapi.Pod, events []coreapi.Event, collectedAt time.Time) podStartupDiagnostics {
	diagnostics := podStartupDiagnostics{
		SchemaVersion: startupDiagnosticsSchemaVersion,
		Test:          test,
		Step:          pod.Labels[base_steps.LabelMetadataStep],
		Namespace:     pod.Namespace,
		PodName:       pod.Name,
		PodUID:        string(pod.GetUID()),
		CollectedAt:   collectedAt.UTC(),
		Phase:         allowlisted(string(pod.Status.Phase), podPhases),
		StatusReason:  allowlisted(pod.Status.Reason, podStatusReasons),
		Scheduled:     pod.Spec.NodeName != "",
		CreatedAt:     pod.CreationTimestamp.Time.UTC(),
	}
	if pod.Status.StartTime != nil {
		started := pod.Status.StartTime.Time.UTC()
		diagnostics.StartedAt = &started
	}
	conditions := pod.Status.Conditions
	if len(conditions) > maxStartupDiagnosticConditions {
		conditions = conditions[:maxStartupDiagnosticConditions]
		diagnostics.Truncated = true
	}
	for _, condition := range conditions {
		diagnostics.Conditions = append(diagnostics.Conditions, podConditionSummary{
			Type:               allowlisted(string(condition.Type), podConditionTypes),
			Status:             allowlisted(string(condition.Status), conditionStatuses),
			Reason:             allowlisted(condition.Reason, podConditionReasons),
			Class:              classify(condition.Reason, condition.Message),
			LastTransitionTime: condition.LastTransitionTime.Time.UTC(),
		})
	}
	// Containers that the kubelet never reported on have no status, yet they are
	// exactly the ones a pending timeout is about, so fall back to the spec.
	initContainers, initTruncated := containerStateSummaries(pod.Spec.InitContainers, pod.Status.InitContainerStatuses)
	containers, containersTruncated := containerStateSummaries(pod.Spec.Containers, pod.Status.ContainerStatuses)
	diagnostics.InitContainers = initContainers
	diagnostics.Containers = containers
	diagnostics.Truncated = diagnostics.Truncated || initTruncated || containersTruncated

	diagnostics.Events, diagnostics.EventsOmitted = podEventSummaries(events)
	if diagnostics.EventsOmitted != 0 {
		diagnostics.Truncated = true
	}
	// Classes are derived from every allowlisted event, including any the cap
	// dropped, so that a capped-out failure still contributes its class.
	diagnostics.Classes = collectClasses(diagnostics, eventClasses(events))
	return diagnostics
}

// allowlisted returns value when it is a member of allowed, the empty string
// when it is empty, and otherValue otherwise, so that an unrecognized
// control-plane value is reported without being disclosed.
func allowlisted(value string, allowed sets.Set[string]) string {
	if value == "" {
		return ""
	}
	if allowed.Has(value) {
		return value
	}
	return otherValue
}

// classify derives a fixed diagnostic class from a control-plane reason and
// message. The message is only scanned: no part of it is returned. An empty
// string is returned when there is nothing to report, so that normal progress
// events carry no class.
func classify(reason, message string) string {
	lower := strings.ToLower(message)
	// A reason that already names the failing subsystem wins. Container
	// runtimes phrase CNI and CSI failures with the same "i/o timeout" and
	// "connection refused" text a registry failure uses, so scanning the
	// message first would report a cluster networking outage as a registry
	// problem, and the message is not published for anyone to notice.
	if class, ok := reasonClasses[reason]; ok {
		if class == classSandboxFailure && containsAny(lower, sandboxNetworkSubstrings) {
			return classSandboxNetwork
		}
		return class
	}
	for _, candidate := range messageClasses {
		if strings.Contains(lower, candidate.substring) {
			return candidate.class
		}
	}
	return ""
}

// containsAny reports whether lower contains any of the substrings.
func containsAny(lower string, substrings []string) bool {
	for _, substring := range substrings {
		if strings.Contains(lower, substring) {
			return true
		}
	}
	return false
}

// classifyEvent derives the diagnostic class for an event. Warning events
// always carry a class so that an unrecognized failure is still visible.
func classifyEvent(event coreapi.Event) string {
	class := classify(event.Reason, event.Message)
	if class == "" && event.Type == coreapi.EventTypeWarning {
		return classUnclassified
	}
	return class
}

// eventClasses returns the diagnostic classes of every allowlisted event,
// before any cap is applied.
func eventClasses(events []coreapi.Event) sets.Set[string] {
	classes := sets.New[string]()
	for _, event := range events {
		if !startupEventReasons.Has(event.Reason) {
			continue
		}
		if class := classifyEvent(event); class != "" {
			classes.Insert(class)
		}
	}
	return classes
}

// collectClasses returns the deduplicated, sorted diagnostic classes present
// in the recorded evidence, unioned with fromEvents.
func collectClasses(diagnostics podStartupDiagnostics, fromEvents sets.Set[string]) []string {
	classes := sets.New[string]()
	classes.Insert(sets.List(fromEvents)...)
	for _, condition := range diagnostics.Conditions {
		if condition.Class != "" {
			classes.Insert(condition.Class)
		}
	}
	for _, container := range append(append([]containerStateSummary{}, diagnostics.InitContainers...), diagnostics.Containers...) {
		if container.Class != "" {
			classes.Insert(container.Class)
		}
	}
	if classes.Len() == 0 {
		return nil
	}
	return sets.List(classes)
}

// containerStateSummaries pairs each container in specs with its status, if the
// kubelet reported one, and reports whether the container bound was hit.
func containerStateSummaries(specs []coreapi.Container, statuses []coreapi.ContainerStatus) ([]containerStateSummary, bool) {
	byName := make(map[string]coreapi.ContainerStatus, len(statuses))
	for _, status := range statuses {
		byName[status.Name] = status
	}
	names := make([]string, 0, len(specs)+len(statuses))
	seen := sets.New[string]()
	for _, spec := range specs {
		if seen.Has(spec.Name) {
			continue
		}
		seen.Insert(spec.Name)
		names = append(names, spec.Name)
	}
	// A status without a matching spec should not happen, but recording it is
	// cheaper than losing the evidence.
	for _, status := range statuses {
		if seen.Has(status.Name) {
			continue
		}
		seen.Insert(status.Name)
		names = append(names, status.Name)
	}

	truncated := false
	if len(names) > maxStartupDiagnosticContainers {
		names = names[:maxStartupDiagnosticContainers]
		truncated = true
	}

	var summaries []containerStateSummary
	for _, name := range names {
		status, reported := byName[name]
		summary := containerStateSummary{Name: name, State: "unknown"}
		if !reported {
			summaries = append(summaries, summary)
			continue
		}
		summary.Ready = status.Ready
		summary.RestartCount = status.RestartCount
		switch {
		case status.State.Waiting != nil:
			summary.State = "waiting"
			summary.Reason = allowlisted(status.State.Waiting.Reason, containerWaitingReasons)
			summary.Class = classify(status.State.Waiting.Reason, status.State.Waiting.Message)
		case status.State.Running != nil:
			summary.State = "running"
			started := status.State.Running.StartedAt.Time.UTC()
			summary.StartedAt = &started
		case status.State.Terminated != nil:
			summary.State = "terminated"
			summary.Reason = allowlisted(status.State.Terminated.Reason, containerTerminatedReasons)
			summary.Class = classify(status.State.Terminated.Reason, status.State.Terminated.Message)
			started := status.State.Terminated.StartedAt.Time.UTC()
			finished := status.State.Terminated.FinishedAt.Time.UTC()
			exitCode := status.State.Terminated.ExitCode
			summary.StartedAt = &started
			summary.FinishedAt = &finished
			summary.ExitCode = &exitCode
		}
		summaries = append(summaries, summary)
	}
	return summaries, truncated
}

// podEventSummaries filters events down to the allowlisted startup reasons,
// orders them by the time they were last seen and keeps the most recent ones.
// It returns the kept summaries and the number of events that were dropped.
func podEventSummaries(events []coreapi.Event) ([]podEventSummary, int) {
	var kept []coreapi.Event
	omitted := 0
	for _, event := range events {
		if !startupEventReasons.Has(event.Reason) {
			omitted++
			continue
		}
		kept = append(kept, event)
	}
	sort.Slice(kept, func(i, j int) bool {
		if left, right := eventTime(kept[i]), eventTime(kept[j]); !left.Equal(right) {
			return left.Before(right)
		}
		return kept[i].Name < kept[j].Name
	})
	if len(kept) > maxStartupDiagnosticEvents {
		omitted += len(kept) - maxStartupDiagnosticEvents
		kept = kept[len(kept)-maxStartupDiagnosticEvents:]
	}
	var summaries []podEventSummary
	for _, event := range kept {
		summaries = append(summaries, podEventSummary{
			Type:           allowlisted(event.Type, eventTypes),
			Reason:         event.Reason,
			Source:         eventSource(event),
			Count:          eventCount(event),
			FirstTimestamp: eventStart(event).UTC(),
			LastTimestamp:  eventTime(event).UTC(),
			Class:          classifyEvent(event),
		})
	}
	return summaries, omitted
}

// eventTime returns the most recent time known for event. Events written
// through events.k8s.io/v1, which is what the scheduler uses, leave the
// legacy timestamps empty and carry the time in Series.LastObservedTime or
// EventTime instead; without this fallback a FailedScheduling event would
// sort as the zero time and be the first evidence discarded by the cap.
func eventTime(event coreapi.Event) time.Time {
	if !event.LastTimestamp.Time.IsZero() {
		return event.LastTimestamp.Time
	}
	if event.Series != nil && !event.Series.LastObservedTime.Time.IsZero() {
		return event.Series.LastObservedTime.Time
	}
	if !event.EventTime.Time.IsZero() {
		return event.EventTime.Time
	}
	return event.FirstTimestamp.Time
}

// eventStart returns the first time known for event, with the same
// events.k8s.io/v1 fallback as eventTime.
func eventStart(event coreapi.Event) time.Time {
	if !event.FirstTimestamp.Time.IsZero() {
		return event.FirstTimestamp.Time
	}
	if !event.EventTime.Time.IsZero() {
		return event.EventTime.Time
	}
	return eventTime(event)
}

// eventCount returns the occurrence count for event, falling back to the
// series count used by events.k8s.io/v1.
func eventCount(event coreapi.Event) int32 {
	if event.Count != 0 {
		return event.Count
	}
	if event.Series != nil {
		return event.Series.Count
	}
	return 0
}

// eventSource returns the allowlisted component that reported event, falling
// back to the reporting controller used by events.k8s.io/v1.
func eventSource(event coreapi.Event) string {
	if event.Source.Component != "" {
		return allowlisted(event.Source.Component, eventSourceComponents)
	}
	return allowlisted(event.ReportingController, eventSourceComponents)
}

// marshalPodStartupDiagnostics serializes diagnostics. The event and container
// bounds applied during collection already keep the result an order of
// magnitude below the byte bound, so the second pass is a backstop against a
// future field growing without one: it drops every per-item list and keeps the
// header, which cannot exceed the bound because Kubernetes names are short.
// It therefore serializes at most twice, whatever the input.
func marshalPodStartupDiagnostics(diagnostics podStartupDiagnostics) ([]byte, error) {
	data, err := json.MarshalIndent(diagnostics, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("could not serialize startup diagnostics for pod %s: %w", diagnostics.PodName, err)
	}
	if len(data) <= maxStartupDiagnosticBytes {
		return data, nil
	}
	diagnostics.EventsOmitted += len(diagnostics.Events)
	diagnostics.Events = nil
	diagnostics.Conditions = nil
	diagnostics.InitContainers = nil
	diagnostics.Containers = nil
	diagnostics.Truncated = true
	if data, err = json.MarshalIndent(diagnostics, "", "  "); err != nil {
		return nil, fmt.Errorf("could not serialize startup diagnostics for pod %s: %w", diagnostics.PodName, err)
	}
	if len(data) > maxStartupDiagnosticBytes {
		return nil, fmt.Errorf("startup diagnostics header for pod %s exceeds %d bytes", diagnostics.PodName, maxStartupDiagnosticBytes)
	}
	return data, nil
}

// stepArtifactDir returns the artifact directory, relative to $ARTIFACTS, that
// the pod's own sidecar would upload into, so that diagnostics for a pod that
// never started appear where its artifacts are expected.
func stepArtifactDir(test string, pod *coreapi.Pod) string {
	step := pod.Labels[base_steps.LabelMetadataStep]
	if step == "" {
		step = strings.TrimPrefix(pod.Name, test+"-")
	}
	if step == "" {
		step = pod.Name
	}
	return filepath.Join(test, step)
}
