package promotionreconciler

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	controllerruntime "sigs.k8s.io/controller-runtime"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/github"

	imagev1 "github.com/openshift/api/image/v1"
	"github.com/openshift/library-go/pkg/image/imageutil"

	cioperatorapi "github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/controller/promotionreconciler/prowjobreconciler"
	"github.com/openshift/ci-tools/pkg/load/agents"
	"github.com/openshift/ci-tools/pkg/steps/release"
)

// Options configures promotion recovery and access to Prow, GitHub and app.ci.
type Options struct {
	DryRun                bool
	CIOperatorConfigAgent agents.ConfigAgent
	ConfigGetter          config.Getter
	GitHubClient          github.Client
	RegistryManager       controllerruntime.Manager
	IgnoredImageStreams   []*regexp.Regexp
	Since                 time.Duration
}

// ControllerName is the name of the promotion recovery controller.
const ControllerName = "promotionreconciler"

// configIndexName identifies the index of configurations by promotion target.
const configIndexName = "release-build-config-by-promotion-target"

// scanInterval bounds the delay before detecting a change made directly in QCI.
const scanInterval = 24 * time.Hour

// AddToManager registers the promotion reconciler and its ProwJob creator.
func AddToManager(mgr controllerruntime.Manager, opts Options) error {
	if err := opts.CIOperatorConfigAgent.AddIndex(configIndexName, configIndexFn); err != nil {
		return fmt.Errorf("add promotion config index: %w", err)
	}
	changes, err := opts.CIOperatorConfigAgent.SubscribeToIndexChanges(configIndexName)
	if err != nil {
		return fmt.Errorf("subscribe to promotion config changes: %w", err)
	}
	enqueueJob, err := prowjobreconciler.AddToManager(mgr, opts.ConfigGetter, opts.DryRun)
	if err != nil {
		return fmt.Errorf("construct promotion job creator: %w", err)
	}

	r := &reconciler{
		log:     logrus.WithField("controller", ControllerName),
		configs: opts.CIOperatorConfigAgent,
		streams: opts.RegistryManager.GetAPIReader(),
		images:  newQuayReader(mgr.GetAPIReader()),
		github:  opts.GitHubClient,
		enqueue: enqueueJob,
		ignored: opts.IgnoredImageStreams,
		since:   opts.Since,
	}
	c, err := controller.New(ControllerName, mgr, controller.Options{
		Reconciler:              r,
		MaxConcurrentReconciles: 10,
	})
	if err != nil {
		return fmt.Errorf("construct promotion reconciler: %w", err)
	}
	return c.Watch(&promotionTargets{configs: opts.CIOperatorConfigAgent, changes: changes})
}

// promotionTargets queues configured targets at startup, after config changes and on periodic scans.
type promotionTargets struct {
	configs agents.ConfigAgent
	changes <-chan agents.IndexDelta
}

// Start starts the target queue producer in the controller's context.
func (s *promotionTargets) Start(ctx context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	go s.scan(ctx, queue)
	return nil
}

// scan queues target checks even when Quay updates produce no Kubernetes events.
func (s *promotionTargets) scan(ctx context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	ticker := time.NewTicker(scanInterval)
	defer ticker.Stop()
	s.enqueueAll(queue)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.enqueueAll(queue)
		case delta, open := <-s.changes:
			if !open {
				s.changes = nil
				continue
			}
			if len(delta.Added) > 0 {
				queue.Add(targetRequest(delta.IndexKey))
			}
		}
	}
}

// enqueueAll queues each configured QCI target.
func (s *promotionTargets) enqueueAll(queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	for _, org := range s.configs.GetAll() {
		for _, repo := range org {
			for _, cfg := range repo {
				for _, target := range configIndexFn(cfg) {
					queue.Add(targetRequest(target))
				}
			}
		}
	}
}

// targetRequest turns a promotion index key into a controller request.
func targetRequest(key string) reconcile.Request {
	namespace, name, _ := strings.Cut(key, "/")
	return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}
}

// configIndexFn returns the QCI targets of a CI Operator configuration.
func configIndexFn(cfg cioperatorapi.ReleaseBuildConfiguration) []string {
	if cfg.PromotionConfiguration == nil || cfg.PromotionConfiguration.RegistryOverride != "" {
		return nil
	}
	targets := sets.New[string]()
	for _, target := range release.PromotedTags(&cfg) {
		targets.Insert(target.ISTagName())
	}
	return sets.List(targets)
}

// githubClient resolves a branch head for a promotion job.
type githubClient interface {
	GetRef(org, repo, ref string) (string, error)
}

// promotionImageReader reads the currently published floating QCI tag.
type promotionImageReader interface {
	read(ctx context.Context, target cioperatorapi.ImageStreamTagReference) (publishedImage, error)
}

// reconciler compares each configured promotion target with QCI and app.ci.
type reconciler struct {
	log     *logrus.Entry
	configs agents.ConfigAgent
	streams ctrlruntimeclient.Reader
	images  promotionImageReader
	github  githubClient
	enqueue prowjobreconciler.Enqueuer
	ignored []*regexp.Regexp
	since   time.Duration
}

// Reconcile queues a promotion postsubmit for a missing or stale target.
func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	if ignored(req, r.ignored) {
		return reconcile.Result{}, nil
	}
	configs, err := r.configs.GetFromIndex(configIndexName, req.String())
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("look up promotion configuration: %w", err)
	}
	if len(configs) == 0 {
		return reconcile.Result{}, nil
	}
	if len(configs) > 1 {
		r.log.WithField("target", req.String()).Warn("Multiple configurations promote to this target")
		return reconcile.Result{}, nil
	}
	stream, tag, err := imageutil.ParseImageStreamTagName(req.Name)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("parse promotion target: %w", err)
	}
	target := cioperatorapi.ImageStreamTagReference{Namespace: req.Namespace, Name: stream, Tag: tag}
	return reconcile.Result{}, r.reconcileTarget(ctx, target, configs[0])
}

// ignored reports whether the target's stream matches the configured exclusions.
func ignored(req reconcile.Request, streams []*regexp.Regexp) bool {
	stream, _, _ := strings.Cut(req.Name, ":")
	for _, re := range streams {
		if re.MatchString(req.Namespace + "/" + stream) {
			return true
		}
	}
	return false
}

// reconcileTarget checks publication before looking up the commit to build.
func (r *reconciler) reconcileTarget(ctx context.Context, target cioperatorapi.ImageStreamTagReference, cfg *cioperatorapi.ReleaseBuildConfiguration) error {
	image, err := r.images.read(ctx, target)
	if err != nil {
		return fmt.Errorf("read QCI image %s: %w", cioperatorapi.QuayImage(target), err)
	}
	if image.digest != "" && !image.created.IsZero() && image.created.Before(time.Now().Add(-r.since)) {
		return nil
	}

	reason := "missing Quay image"
	if image.digest != "" {
		reason = ""
		if cioperatorapi.RefersToQuayReferenceImage(target.Namespace, cioperatorapi.WithOKD) {
			current, err := payloadReferenceIsCurrent(ctx, r.streams, target, image.digest)
			if err != nil {
				return fmt.Errorf("read payload source reference for %s: %w", target.ISTagName(), err)
			}
			if !current {
				reason = "missing or stale payload source reference"
			}
		}
	}

	metadata := cfg.Metadata
	publishedCommit := image.commitFor(metadata)
	checkCommit := !cfg.Images.BuildIfAffected && publishedCommit != ""
	if reason == "" && !checkCommit {
		return nil
	}
	head, err := r.github.GetRef(metadata.Org, metadata.Repo, "heads/"+metadata.Branch)
	if github.IsNotFound(err) {
		return nil
	}
	var tooManyRefs github.GetRefTooManyResultsError
	if errors.As(err, &tooManyRefs) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get branch head for %s/%s/%s: %w", metadata.Org, metadata.Repo, metadata.Branch, err)
	}
	if reason == "" {
		if publishedCommit == head {
			return nil
		}
		reason = "stale Quay image"
	}
	r.log.WithFields(logrus.Fields{"target": target.ISTagName(), "reason": reason, "commit": head}).Info("Requesting promotion job")
	r.enqueue(prowjobreconciler.OrgRepoBranchCommit{
		Org:     metadata.Org,
		Repo:    metadata.Repo,
		Branch:  metadata.Branch,
		Commit:  head,
		Variant: metadata.Variant,
	})
	return nil
}

// payloadReferenceIsCurrent checks the ImageStream spec because source references may have no Image object.
func payloadReferenceIsCurrent(ctx context.Context, reader ctrlruntimeclient.Reader, target cioperatorapi.ImageStreamTagReference, digest string) (bool, error) {
	stream := &imagev1.ImageStream{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: target.Namespace, Name: target.Name}, stream); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	tag, exists := imageutil.SpecHasTag(stream, target.Tag)
	if !exists || tag.From == nil || tag.From.Kind != "DockerImage" || tag.ReferencePolicy.Type != imagev1.SourceTagReferencePolicy {
		return false, nil
	}
	repository, _, _ := strings.Cut(cioperatorapi.QuayImageReference(target), ":")
	return tag.From.Name == repository+"@"+digest, nil
}
