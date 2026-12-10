package steps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/prow/pkg/kube"

	hivev1 "github.com/openshift/hive/apis/hive/v1"

	"github.com/openshift/ci-tools/pkg/api"
	apiutils "github.com/openshift/ci-tools/pkg/api/utils"
	"github.com/openshift/ci-tools/pkg/junit"
	"github.com/openshift/ci-tools/pkg/kubernetes"
	"github.com/openshift/ci-tools/pkg/results"
	"github.com/openshift/ci-tools/pkg/secrets"
	"github.com/openshift/ci-tools/pkg/steps/loggingclient"
	"github.com/openshift/ci-tools/pkg/steps/utils"
	"github.com/openshift/ci-tools/pkg/util"
)

const (
	// claimAttemptAnnotation identifies a claim creation or credential publication
	// across an API response that may have timed out after the write succeeded.
	claimAttemptAnnotation = "ci.openshift.io/cluster-claim-attempt"
	// claimCleanupRetryInterval spaces retries while removing published claim credentials.
	claimCleanupRetryInterval = 100 * time.Millisecond
	// claimWaitPollInterval spaces opted-in Hive claim GETs while waiting for Running.
	// Keep this shorter than typical short claim budgets so a Running transition is observed.
	claimWaitPollInterval = time.Second
	// claimReleaseTimeout bounds Hive release I/O, including cancellation and the default path.
	claimReleaseTimeout = 30 * time.Second
)

// errUnconfirmedClaimCredentialCleanup means published claim credentials may still
// exist, so the Hive claim must be retained rather than released.
var errUnconfirmedClaimCredentialCleanup = errors.New("claim credential cleanup was not confirmed")

type clusterClaimStep struct {
	as              string
	clusterClaim    *api.ClusterClaim
	hiveClient      ctrlruntimeclient.WithWatch
	client          loggingclient.LoggingClient
	jobSpec         *api.JobSpec
	wrapped         api.Step
	censor          *secrets.DynamicCensor
	verifyReadiness func(context.Context, []byte, []byte) error
}

func (s clusterClaimStep) Inputs() (api.InputDefinition, error) {
	return s.wrapped.Inputs()
}

var NoHiveClientErr = errors.New("step claims a cluster without providing a Hive client")

func (s *clusterClaimStep) Validate() error {
	if s.hiveClient == nil {
		return NoHiveClientErr
	}
	return nil
}

func (s *clusterClaimStep) Name() string                        { return s.wrapped.Name() }
func (s *clusterClaimStep) Description() string                 { return s.wrapped.Description() }
func (s *clusterClaimStep) Requires() []api.StepLink            { return s.wrapped.Requires() }
func (s *clusterClaimStep) Creates() []api.StepLink             { return s.wrapped.Creates() }
func (s *clusterClaimStep) Objects() []ctrlruntimeclient.Object { return s.wrapped.Objects() }
func (s *clusterClaimStep) Provides() api.ParameterMap          { return s.wrapped.Provides() }

func (s *clusterClaimStep) SubTests() []*junit.TestCase {
	if subTests, ok := s.wrapped.(SubtestReporter); ok {
		return subTests.SubTests()
	}
	return nil
}

func (s *clusterClaimStep) SubSteps() []api.CIOperatorStepDetailInfo {
	if subSteps, ok := s.wrapped.(SubStepReporter); ok {
		return subSteps.SubSteps()
	}
	return nil
}

func (s *clusterClaimStep) Run(ctx context.Context) error {
	return results.ForReason("utilizing_cluster_claim").ForError(s.run(ctx))
}

func (s *clusterClaimStep) run(ctx context.Context) error {
	if s.clusterClaim == nil {
		// should never happen
		return fmt.Errorf("cannot claim a nil cluster")
	}
	clusterClaim, publishedAttempt, err := s.acquireCluster(ctx, s.waitForHiveClaim)
	if err == nil && s.clusterClaim.VerifyOpenShiftReadiness {
		if cancelErr := ctx.Err(); cancelErr != nil {
			// Cancellation can arrive after both Secret writes succeeded.
			err = aggregateWrappedErrorAndReleaseError(cancelErr, s.removePublishedClaimCredentials(CleanupCtx, publishedAttempt))
		}
	}
	if err != nil {
		acquireErr := results.ForReason("acquiring_cluster_claim").ForError(err)
		var releaseErr error
		// Keep the claim while credential removal is unresolved so a late Secret
		// create cannot outlive Hive release.
		if clusterClaim != nil && !errors.Is(err, errUnconfirmedClaimCredentialCleanup) {
			releaseErr = results.ForReason("releasing_cluster_claim").ForError(s.releaseCluster(CleanupCtx, clusterClaim, true))
		}
		return aggregateWrappedErrorAndReleaseError(acquireErr, releaseErr)
	}

	// Cancellation must release the claim even if the wrapped step blocks.
	// Cache only a successful release so a later exit path can retry a failed DELETE.
	// Keep the callback registered until release succeeds so a later cancel can retry.
	cleanup := &activeClaimCleanup{step: s, claim: clusterClaim, attempt: publishedAttempt}
	stop := context.AfterFunc(ctx, cleanup.releaseOnCancel)

	wrappedErr := results.ForReason("executing_test").ForError(s.wrapped.Run(ctx))
	releaseErr := results.ForReason("releasing_cluster_claim").ForError(cleanup.release())
	if releaseErr == nil {
		stop()
	}
	return aggregateWrappedErrorAndReleaseError(wrappedErr, releaseErr)
}

// activeClaimCleanup serializes cancellation and exit releases for one claim.
type activeClaimCleanup struct {
	step     *clusterClaimStep
	claim    *hivev1.ClusterClaim
	attempt  string
	mu       sync.Mutex
	released bool
}

func (c *activeClaimCleanup) release() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.released {
		return nil
	}
	if c.attempt != "" {
		if err := c.step.removePublishedClaimCredentials(CleanupCtx, c.attempt); err != nil {
			// Keep the claim while credential removal is unresolved.
			return err
		}
	}
	if err := c.step.releaseCluster(CleanupCtx, c.claim, false); err != nil {
		return err
	}
	c.released = true
	return nil
}

func (c *activeClaimCleanup) releaseOnCancel() {
	if err := c.release(); err != nil {
		logrus.WithError(err).Error("failed to release cluster claim")
	}
}

// runningClusterClaim reports Hive's ClusterRunning condition for a claim.
func runningClusterClaim(obj runtime.Object) (bool, error) {
	claim, ok := obj.(*hivev1.ClusterClaim)
	if !ok {
		return false, fmt.Errorf("expected a cluster claim, got %T", obj)
	}
	for _, condition := range claim.Status.Conditions {
		if condition.Type == hivev1.ClusterRunningCondition && condition.Status == corev1.ConditionTrue {
			return true, nil
		}
	}
	return false, nil
}

// waitForHiveClaim waits for the claim to be running and returns the resolved claim.
func (s *clusterClaimStep) waitForHiveClaim(ctx context.Context, client ctrlruntimeclient.WithWatch, namespace, name string, timeout time.Duration) (*hivev1.ClusterClaim, error) {
	key := ctrlruntimeclient.ObjectKey{Namespace: namespace, Name: name}
	claim := &hivev1.ClusterClaim{}
	if s.clusterClaim.VerifyOpenShiftReadiness {
		// Poll in-process instead of the shared watch helper, which does a final GET
		// outside the acquisition context. A one-second interval fits short claim budgets.
		err := wait.PollUntilContextCancel(ctx, claimWaitPollInterval, true, func(ctx context.Context) (bool, error) {
			if err := client.Get(ctx, key, claim); err != nil {
				if isTransientClaimAPIError(err) {
					return false, nil
				}
				return false, err
			}
			return runningClusterClaim(claim)
		})
		if err != nil {
			return claim, err
		}
		return claim, nil
	}
	if err := kubernetes.WaitForConditionOnObject(ctx, client, key, &hivev1.ClusterClaimList{}, claim, runningClusterClaim, timeout); err != nil {
		return claim, err
	}
	return claim, nil
}

// isTransientClaimAPIError reports API failures that should be retried within a deadline.
func isTransientClaimAPIError(err error) bool {
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err)
}

// waitForClaimCleanupRetry pauses between credential cleanup attempts until the deadline.
func waitForClaimCleanupRetry(ctx context.Context) error {
	timer := time.NewTimer(claimCleanupRetryInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// getPublishedClaimSecret loads a published claim Secret, retrying transient API errors.
func getPublishedClaimSecret(ctx context.Context, client ctrlruntimeclient.Client, key ctrlruntimeclient.ObjectKey) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	var lastTransient error
	for {
		err := client.Get(ctx, key, secret)
		if err == nil {
			return secret, nil
		}
		if apierrors.IsNotFound(err) || !isTransientClaimAPIError(err) {
			return nil, err
		}
		lastTransient = err
		if err := waitForClaimCleanupRetry(ctx); err != nil {
			return nil, lastTransient
		}
	}
}

// deletePublishedClaimSecret deletes a published claim Secret, retrying transient API errors.
func deletePublishedClaimSecret(ctx context.Context, client ctrlruntimeclient.Client, secret *corev1.Secret) error {
	uid := secret.UID
	var lastTransient error
	for {
		err := client.Delete(ctx, secret, ctrlruntimeclient.Preconditions{UID: &uid})
		if err == nil || apierrors.IsNotFound(err) {
			return nil
		}
		if !isTransientClaimAPIError(err) {
			return err
		}
		lastTransient = err
		if err := waitForClaimCleanupRetry(ctx); err != nil {
			return lastTransient
		}
	}
}

// claimWaiter waits for a Hive claim and returns the resolved claim.
type claimWaiter func(ctx context.Context, client ctrlruntimeclient.WithWatch, ns, name string, timeout time.Duration) (*hivev1.ClusterClaim, error)

// acquireCluster obtains a cluster and publishes its credentials. Opted-in claims
// share one acquisition deadline and may replace one unhealthy candidate.
func (s *clusterClaimStep) acquireCluster(ctx context.Context, waitForClaim claimWaiter) (*hivev1.ClusterClaim, string, error) {
	started := time.Now()
	timeout := time.Hour
	if s.clusterClaim.Timeout != nil {
		timeout = s.clusterClaim.Timeout.Duration
	}
	if s.clusterClaim.VerifyOpenShiftReadiness {
		if timeout <= 0 {
			return nil, "", fmt.Errorf("cluster claim timeout must be positive when verify_openshift_readiness is enabled")
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	clusterPool, err := utils.ClusterPoolFromClaim(ctx, s.clusterClaim, s.hiveClient)
	if err != nil {
		return nil, "", err
	}
	logrus.Infof("Claiming cluster from pool %s/%s owned by %s", clusterPool.Namespace, clusterPool.Name, clusterPool.Labels["owner"])

	claimName := s.jobSpec.ProwJobID
	if !s.clusterClaim.VerifyOpenShiftReadiness {
		claim, _, attempt, err := s.acquireClaimCandidate(ctx, clusterPool, claimName, waitForClaim, timeout)
		return claim, attempt, err
	}

	// Reserve half of the original budget for a replacement, but let it use
	// any time the first claim did not need.
	deadline, _ := ctx.Deadline()
	firstDeadline := started.Add(deadline.Sub(started) / 2)
	firstCtx, cancelFirst := context.WithDeadline(ctx, firstDeadline)
	claim, retry, attempt, firstErr := s.acquireClaimCandidate(firstCtx, clusterPool, claimName, waitForClaim, time.Until(firstDeadline))
	cancelFirst()
	if firstErr == nil {
		return claim, attempt, nil
	}
	firstErr = fmt.Errorf("cluster claim %s/%s: %w", clusterPool.Namespace, claimName, firstErr)
	if !retry || ctx.Err() != nil {
		return claim, "", firstErr
	}

	logrus.WithError(firstErr).Warn("Rejecting unhealthy cluster claim and requesting one replacement")
	if err := s.releaseCluster(ctx, claim, true); err != nil {
		return claim, "", utilerrors.NewAggregate([]error{firstErr, fmt.Errorf("releasing rejected claim: %w", err)})
	}

	const retrySuffix = "-retry"
	replacementName := strings.TrimRight(claimName[:min(len(claimName), 63-len(retrySuffix))], ".-") + retrySuffix
	if err := ctx.Err(); err != nil {
		return nil, "", utilerrors.NewAggregate([]error{firstErr, fmt.Errorf("requesting replacement claim: %w", err)})
	}
	claim, _, attempt, err = s.acquireClaimCandidate(ctx, clusterPool, replacementName, waitForClaim, time.Until(deadline))
	if err != nil {
		return claim, "", utilerrors.NewAggregate([]error{firstErr, fmt.Errorf("cluster claim %s/%s: %w", clusterPool.Namespace, replacementName, err)})
	}
	return claim, attempt, nil
}

// acquireClaimCandidate creates one claim and publishes its credentials only
// after all requested checks pass. The bool indicates a retryable failure.
func (s *clusterClaimStep) acquireClaimCandidate(ctx context.Context, clusterPool *hivev1.ClusterPool, claimName string, waitForClaim claimWaiter, timeout time.Duration) (*hivev1.ClusterClaim, bool, string, error) {
	claimNamespace := clusterPool.Namespace
	claim := &hivev1.ClusterClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      claimName,
			Namespace: claimNamespace,
			Labels: apiutils.SanitizeLabels(map[string]string{
				kube.ProwJobAnnotation: s.jobSpec.Job,
				kube.ProwBuildIDLabel:  s.jobSpec.BuildID,
			}),
		},
		Spec: hivev1.ClusterClaimSpec{
			ClusterPoolName: clusterPool.Name,
			Lifetime:        &metav1.Duration{Duration: 4 * time.Hour},
		},
	}
	if s.clusterClaim.VerifyOpenShiftReadiness {
		claim.Annotations = map[string]string{claimAttemptAnnotation: string(uuid.NewUUID())}
	}
	if err := s.hiveClient.Create(ctx, claim); err != nil {
		createErr := fmt.Errorf("failed to create cluster claim %s in namespace %s: %w", claimName, claimNamespace, err)
		timedOut := wait.Interrupted(err) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err)
		if s.clusterClaim.VerifyOpenShiftReadiness && (timedOut || apierrors.ReasonForError(err) == metav1.StatusReasonUnknown) {
			// Hive may have created the claim before the caller saw the error.
			// Only replace after releaseCluster observes this attempt.
			return claim, timedOut, "", createErr
		}
		return nil, false, "", createErr
	}
	logrus.Infof("Waiting for cluster claim %s/%s to be fulfilled.", claimNamespace, claimName)
	claimStart := time.Now()
	into, err := waitForClaim(ctx, s.hiveClient, claimNamespace, claimName, timeout)
	if err != nil {
		return claim, wait.Interrupted(err) || errors.Is(ctx.Err(), context.DeadlineExceeded), "", fmt.Errorf("failed to wait for the created cluster claim to become ready: %w", err)
	}
	if into.Spec.Namespace == "" {
		return claim, false, "", fmt.Errorf("running cluster claim has no assigned namespace")
	}
	if s.clusterClaim.VerifyOpenShiftReadiness && (into.Annotations[claimAttemptAnnotation] != claim.Annotations[claimAttemptAnnotation] ||
		(claim.UID != "" && into.UID != claim.UID)) {
		return claim, false, "", fmt.Errorf("running cluster claim belongs to a different acquisition attempt")
	}
	claim = into
	logrus.Infof("Hive reported cluster %s running after %s.", claim.Spec.Namespace, time.Since(claimStart).Truncate(time.Second))

	kubeconfig, password, err := s.readClaimCredentials(ctx, claim.Spec.Namespace)
	if err != nil {
		// Missing or unusable Hive credentials are candidate faults and get one replacement.
		retry := errors.Is(ctx.Err(), context.DeadlineExceeded) || s.clusterClaim.VerifyOpenShiftReadiness
		return claim, retry, "", err
	}
	if s.clusterClaim.VerifyOpenShiftReadiness {
		if err := s.verifyReadiness(ctx, kubeconfig.Data[api.HiveAdminKubeconfigSecretKey], password.Data[api.HiveAdminPasswordSecretKey]); err != nil {
			return claim, true, "", err
		}
		if err := ctx.Err(); err != nil {
			return claim, errors.Is(err, context.DeadlineExceeded), "", err
		}
	}
	attempt, err := s.publishClaimCredentials(ctx, kubeconfig, password)
	if err != nil {
		return claim, false, "", err
	}
	return claim, false, attempt, nil
}

// readClaimCredentials loads both Hive secrets before publishing either one.
func (s *clusterClaimStep) readClaimCredentials(ctx context.Context, namespace string) (*corev1.Secret, *corev1.Secret, error) {
	clusterDeployment := &hivev1.ClusterDeployment{}
	if err := s.hiveClient.Get(ctx, ctrlruntimeclient.ObjectKey{Name: namespace, Namespace: namespace}, clusterDeployment); err != nil {
		return nil, nil, fmt.Errorf("failed to get cluster deployment %s in namespace %s: %w", namespace, namespace, err)
	}
	metadata := clusterDeployment.Spec.ClusterMetadata
	if metadata == nil {
		return nil, nil, fmt.Errorf("got nil cluster metadata from cluster deployment %s in namespace %s", namespace, namespace)
	}
	if metadata.AdminPasswordSecretRef == nil {
		return nil, nil, fmt.Errorf("got nil admin password secret reference from cluster deployment %s in namespace %s", namespace, namespace)
	}

	kubeconfig, err := s.readClaimSecret(ctx, namespace, metadata.AdminKubeconfigSecretRef.Name, api.HiveAdminKubeconfigSecret)
	if err != nil {
		return nil, nil, err
	}
	password, err := s.readClaimSecret(ctx, namespace, metadata.AdminPasswordSecretRef.Name, api.HiveAdminPasswordSecret)
	if err != nil {
		return nil, nil, err
	}
	return kubeconfig, password, nil
}

// readClaimSecret prepares a secret for the job without writing it.
func (s *clusterClaimStep) readClaimSecret(ctx context.Context, namespace, source, destination string) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	if err := s.hiveClient.Get(ctx, ctrlruntimeclient.ObjectKey{Name: source, Namespace: namespace}, secret); err != nil {
		return nil, fmt.Errorf("failed to get secret %s in namespace %s: %w", source, namespace, err)
	}
	return getHiveSecret(secret, destination, s.jobSpec.Namespace(), s.as)
}

// publishClaimCredentials writes the immutable credentials for the accepted claim.
func (s *clusterClaimStep) publishClaimCredentials(ctx context.Context, kubeconfig, password *corev1.Secret) (string, error) {
	credentials := []*corev1.Secret{kubeconfig, password}
	attempt := ""
	if s.clusterClaim.VerifyOpenShiftReadiness {
		attempt = string(uuid.NewUUID())
	}
	var unconfirmedCreates []string
	for _, secret := range credentials {
		if attempt != "" {
			secret.Annotations = map[string]string{claimAttemptAnnotation: attempt}
		}
		if _, err := util.UpsertImmutableSecret(ctx, s.client, secret); err != nil {
			publishErr := fmt.Errorf("failed to upsert immutable secret %s in namespace %s: %w", secret.Name, secret.Namespace, err)
			if attempt != "" {
				if isUnconfirmedSecretWrite(err) {
					unconfirmedCreates = append(unconfirmedCreates, secret.Name)
				}
				return "", aggregateWrappedErrorAndReleaseError(publishErr, s.removePublishedClaimCredentials(context.WithoutCancel(ctx), attempt, unconfirmedCreates...))
			}
			return "", publishErr
		}
	}
	return attempt, nil
}

// isUnconfirmedSecretWrite reports Create/Update results where the server may still
// have accepted the write after the caller stopped waiting.
func isUnconfirmedSecretWrite(err error) bool {
	return wait.Interrupted(err) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		apierrors.ReasonForError(err) == metav1.StatusReasonUnknown
}

// removePublishedClaimCredentials cleans up both writes, including a write whose
// response timed out. Matching secrets reused by UpsertImmutableSecret keep their
// previous annotation and are not part of this publication.
// The cleanup context must outlive job cancellation; this helper still bounds the work.
// unconfirmedCreates are Secret names whose Create/Update outcome was ambiguous; a
// NotFound for those names is unresolved rather than confirmed absence.
func (s *clusterClaimStep) removePublishedClaimCredentials(ctx context.Context, attempt string, unconfirmedCreates ...string) error {
	if attempt == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, claimRequestTimeout)
	defer cancel()
	pending := map[string]bool{}
	for _, name := range unconfirmedCreates {
		pending[name] = true
	}
	var errs []error
	for _, name := range []string{api.HiveAdminKubeconfigSecret, api.HiveAdminPasswordSecret} {
		key := ctrlruntimeclient.ObjectKey{Name: NamePerTest(name, s.as), Namespace: s.jobSpec.Namespace()}
		current, err := getPublishedClaimSecret(ctx, s.client, key)
		if err != nil {
			if apierrors.IsNotFound(err) {
				if pending[key.Name] {
					errs = append(errs, fmt.Errorf("secret %s create was not confirmed", key.Name))
				}
				continue
			}
			errs = append(errs, fmt.Errorf("checking partially published secret %s: %w", key.Name, err))
			continue
		}
		if current.Annotations[claimAttemptAnnotation] != attempt {
			continue
		}
		if current.UID == "" {
			errs = append(errs, fmt.Errorf("partially published secret %s has no UID", current.Name))
			continue
		}
		if err := deletePublishedClaimSecret(ctx, s.client, current); err != nil {
			errs = append(errs, fmt.Errorf("removing partially published secret %s: %w", key.Name, err))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(append([]error{errUnconfirmedClaimCredentialCleanup}, errs...)...)
}

func NamePerTest(name, testName string) string {
	return strings.ReplaceAll(apiutils.Trim63(fmt.Sprintf("%s-%s", testName, name)), ".", "-")
}

func getHiveSecret(src *corev1.Secret, name, namespace, testName string) (*corev1.Secret, error) {
	var key string
	if name == api.HiveAdminKubeconfigSecret {
		key = api.HiveAdminKubeconfigSecretKey
	} else if name == api.HiveAdminPasswordSecret {
		key = api.HiveAdminPasswordSecretKey
	} else {
		return nil, fmt.Errorf("cannot mutate secret %s in namespace %s", src.Name, src.Namespace)
	}
	_, ok := src.Data[key]
	if !ok {
		return nil, fmt.Errorf("failed to find key %s in secret %s in namespace %s", key, src.Name, src.Namespace)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: NamePerTest(name, testName), Namespace: namespace},
		Data:       map[string][]byte{key: src.Data[key]},
		Type:       src.Type,
	}, nil
}

func (s *clusterClaimStep) releaseCluster(ctx context.Context, clusterClaim *hivev1.ClusterClaim, printConditions bool) error {
	var deleteOptions []ctrlruntimeclient.DeleteOption
	// Bound release I/O on every path, including cancellation and flag-off claims,
	// so a stalled Hive call cannot block the step indefinitely while holding cleanup.
	releaseCtx, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), claimReleaseTimeout)
	defer cancelRelease()
	if s.clusterClaim.VerifyOpenShiftReadiness {
		if clusterClaim.UID == "" {
			// Resolve an ambiguous Create result before deleting by name.
			current := &hivev1.ClusterClaim{}
			if err := s.hiveClient.Get(releaseCtx, ctrlruntimeclient.ObjectKeyFromObject(clusterClaim), current); err != nil {
				if apierrors.IsNotFound(err) {
					// Do not treat an unseen Create as released; a late commit could still appear.
					return fmt.Errorf("cluster claim create was not confirmed before release")
				}
				return fmt.Errorf("checking ownership of cluster claim before release: %w", err)
			}
			attempt := clusterClaim.Annotations[claimAttemptAnnotation]
			if current.UID == "" || attempt == "" || current.Annotations[claimAttemptAnnotation] != attempt {
				return fmt.Errorf("cannot verify ownership of cluster claim %s/%s before release", current.Namespace, current.Name)
			}
			clusterClaim = current
		}
		deleteOptions = append(deleteOptions, ctrlruntimeclient.Preconditions{UID: &clusterClaim.UID})
	}
	logger := logrus.WithField("clusterClaim.Namespace", clusterClaim.Namespace).WithField("clusterClaim.Name", clusterClaim.Name)
	artifactCtx := releaseCtx
	if s.clusterClaim.VerifyOpenShiftReadiness {
		var stopSaving context.CancelFunc
		artifactCtx, stopSaving = context.WithTimeout(context.WithoutCancel(ctx), claimRequestTimeout)
		defer stopSaving()
	}
	if err := s.saveArtifacts(artifactCtx, clusterClaim.Namespace, clusterClaim.Name, printConditions); err != nil {
		// logging the error without failing the test
		logger.WithError(err).Error("Failed to save artifacts before releasing the claimed cluster")
	}
	logrus.Infof("Releasing cluster claims for test %s", s.Name())
	logger.Debug("Deleting cluster claim.")
	retry := 3
	for i := range retry {
		if err := s.hiveClient.Delete(releaseCtx, clusterClaim, deleteOptions...); err != nil && !apierrors.IsNotFound(err) {
			logger.WithField("i", i).Debug("Failed to delete cluster claim.")
			if i+1 < retry {
				continue
			}
			return fmt.Errorf("failed to delete cluster claim %s in namespace %s: %w", clusterClaim.Name, clusterClaim.Namespace, err)
		}
		break
	}
	return nil
}

func (s *clusterClaimStep) saveArtifacts(ctx context.Context, namespace, name string, printConditions bool) error {
	logrus.WithField("clusterClaim.Namespace", namespace).WithField("clusterClaim.Name", name).Debug("Saving artifacts.")
	var errs []error
	namespaceDir := api.NamespaceDir
	if printConditions && s.clusterClaim.VerifyOpenShiftReadiness {
		namespaceDir = filepath.Join(namespaceDir, "rejected-cluster-claims", name)
	}
	claim := hivev1.ClusterClaim{}
	if err := s.saveObjectAsArtifact(
		ctx,
		ctrlruntimeclient.ObjectKey{Namespace: namespace, Name: name},
		&claim,
		"cluster claim",
		filepath.Join(namespaceDir, "clusterClaim.json"),
	); err != nil {
		errs = append(errs, err)
	}
	if printConditions {
		var relevantConditions []hivev1.ClusterClaimCondition
		for _, condition := range claim.Status.Conditions {
			if condition.Status == corev1.ConditionUnknown || condition.Reason == "Initialized" {
				continue
			}
			relevantConditions = append(relevantConditions, condition)
		}
		builder := &strings.Builder{}
		_, _ = builder.WriteString(fmt.Sprintf("Found %d conditions for ClusterClaim:\n", len(relevantConditions)))
		sort.Slice(relevantConditions, func(i, j int) bool {
			return relevantConditions[i].LastTransitionTime.Before(&relevantConditions[j].LastTransitionTime)
		})
		for _, condition := range relevantConditions {
			_, _ = builder.WriteString(fmt.Sprintf("\n  *[%s]%s: %s", condition.LastTransitionTime.Format(time.RFC3339), condition.Reason, condition.Message))
		}
		_, _ = builder.WriteString("\n")
		logrus.Warn(builder.String())
	}

	if claim.Spec.Namespace != "" {
		clusterDeployment := hivev1.ClusterDeployment{}
		if err := s.saveObjectAsArtifact(
			ctx,
			ctrlruntimeclient.ObjectKey{Namespace: claim.Spec.Namespace, Name: claim.Spec.Namespace},
			&clusterDeployment,
			"cluster deployment",
			filepath.Join(namespaceDir, "clusterDeployment.json"),
		); err != nil {
			errs = append(errs, err)
		}
		if printConditions {
			builder := &strings.Builder{}
			_, _ = builder.WriteString(fmt.Sprintf("Found %d conditions for ClusterDeployment:", len(clusterDeployment.Status.Conditions)))
			sort.Slice(clusterDeployment.Status.Conditions, func(i, j int) bool {
				return clusterDeployment.Status.Conditions[i].LastTransitionTime.Before(&clusterDeployment.Status.Conditions[j].LastTransitionTime)
			})
			for _, condition := range clusterDeployment.Status.Conditions {
				if condition.Status == corev1.ConditionUnknown || condition.Reason == "Initialized" {
					continue
				}
				_, _ = builder.WriteString(fmt.Sprintf("\n[%s] %s: %s", condition.LastTransitionTime.Format(time.RFC3339), condition.Reason, condition.Message))
			}
			logrus.Warn(builder.String())
		}
	}

	return utilerrors.NewAggregate(errs)
}

func (s *clusterClaimStep) saveObjectAsArtifact(ctx context.Context, key ctrlruntimeclient.ObjectKey, obj ctrlruntimeclient.Object, kind, path string) error {
	if err := s.hiveClient.Get(ctx, key, obj); err != nil {
		return fmt.Errorf("failed to get %s %s in namespace %s: %w", kind, key.Name, key.Namespace, err)
	}
	data, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return err
	}
	return api.SaveArtifact(s.censor, path, data)
}

func ClusterClaimStep(as string, clusterClaim *api.ClusterClaim, hiveClient ctrlruntimeclient.WithWatch, client loggingclient.LoggingClient, jobSpec *api.JobSpec, wrapped api.Step, censor *secrets.DynamicCensor) api.Step {
	return &clusterClaimStep{
		as:              as,
		clusterClaim:    clusterClaim,
		hiveClient:      hiveClient,
		client:          client,
		jobSpec:         jobSpec,
		wrapped:         wrapped,
		censor:          censor,
		verifyReadiness: verifyOpenShiftClaimReadiness,
	}
}
