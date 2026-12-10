package promotionreconciler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"golang.org/x/time/rate"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/kubernetes/pkg/credentialprovider"
)

// publishedImage contains the floating tag's digest and one platform's build metadata.
type publishedImage struct {
	digest  string
	created time.Time
	labels  map[string]string
}

// commitFor returns the commit only when the image was built from the configured repo and branch.
func (p publishedImage) commitFor(metadata api.Metadata) string {
	source := strings.TrimSuffix(p.labels["io.openshift.build.source-location"], ".git")
	if !strings.EqualFold(source, "https://github.com/"+metadata.Org+"/"+metadata.Repo) ||
		p.labels["io.openshift.build.commit.ref"] != metadata.Branch {
		return ""
	}
	return p.labels["io.openshift.build.commit.id"]
}

// quayReader reads images from QCI with the app.ci registry pull credentials.
type quayReader struct {
	secrets client.Reader
	limit   *rate.Limiter

	mu        sync.Mutex
	puller    *remote.Puller
	refreshAt time.Time
}

// newQuayReader limits registry traffic during startup and periodic scans.
func newQuayReader(secrets client.Reader) *quayReader {
	return &quayReader{secrets: secrets, limit: rate.NewLimiter(5, 5)}
}

// read resolves a promotion target's floating tag and reads its build labels without pulling layers.
func (r *quayReader) read(ctx context.Context, target api.ImageStreamTagReference) (publishedImage, error) {
	if err := r.limit.Wait(ctx); err != nil {
		return publishedImage{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	puller, err := r.registryPuller(ctx)
	if err != nil {
		return publishedImage{}, err
	}
	ref, err := name.NewTag(api.QuayImage(target), name.StrictValidation)
	if err != nil {
		return publishedImage{}, err
	}
	manifest, err := puller.Get(ctx, ref)
	if err != nil {
		if manifestUnknown(err) {
			return publishedImage{}, nil
		}
		r.invalidatePuller(puller)
		return publishedImage{}, err
	}

	image, err := imageForMetadata(manifest)
	if err != nil {
		return publishedImage{}, err
	}
	config, err := image.ConfigFile()
	if err != nil {
		return publishedImage{}, err
	}
	return publishedImage{
		digest:  manifest.Digest.String(),
		created: config.Created.Time,
		labels:  config.Config.Labels,
	}, nil
}

// manifestUnknown distinguishes an absent tag from registry or token service failures.
func manifestUnknown(err error) bool {
	var registryErr *transport.Error
	if !errors.As(err, &registryErr) || registryErr.StatusCode != http.StatusNotFound || len(registryErr.Errors) == 0 {
		return false
	}
	for _, diagnostic := range registryErr.Errors {
		if diagnostic.Code != transport.ManifestUnknownErrorCode {
			return false
		}
	}
	return true
}

// imageForMetadata picks a Linux child from an index, preferring amd64.
func imageForMetadata(manifest *remote.Descriptor) (v1.Image, error) {
	if !manifest.MediaType.IsIndex() {
		return manifest.Image()
	}
	index, err := manifest.ImageIndex()
	if err != nil {
		return nil, err
	}
	indexManifest, err := index.IndexManifest()
	if err != nil {
		return nil, err
	}
	digest, err := linuxImageDigest(indexManifest.Manifests)
	if err != nil {
		return nil, err
	}
	return index.Image(digest)
}

// linuxImageDigest selects a Linux image descriptor and skips non-image entries such as attestations.
func linuxImageDigest(manifests []v1.Descriptor) (v1.Hash, error) {
	var first v1.Hash
	for _, manifest := range manifests {
		if manifest.Platform == nil || manifest.Platform.OS != "linux" || !manifest.MediaType.IsImage() {
			continue
		}
		if manifest.Platform.Architecture == string(api.ReleaseArchitectureAMD64) {
			return manifest.Digest, nil
		}
		if first == (v1.Hash{}) {
			first = manifest.Digest
		}
	}
	if first == (v1.Hash{}) {
		return first, errors.New("Quay manifest index contains no Linux image")
	}
	return first, nil
}

// registryPuller reuses the repository's authenticated transport and periodically reloads credentials.
func (r *quayReader) registryPuller(ctx context.Context) (*remote.Puller, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.puller != nil && time.Now().Before(r.refreshAt) {
		return r.puller, nil
	}
	auth, err := r.credentials(ctx)
	if err != nil {
		return nil, err
	}
	puller, err := remote.NewPuller(remote.WithAuth(auth))
	if err != nil {
		return nil, err
	}
	r.puller = puller
	r.refreshAt = time.Now().Add(5 * time.Minute)
	return puller, nil
}

// invalidatePuller allows a retry to initialize a fresh transport if authentication or setup failed.
func (r *quayReader) invalidatePuller(puller *remote.Puller) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.puller == puller {
		r.puller = nil
	}
}

// credentials selects the repository-scoped QCI robot credentials from the shared pull secret.
func (r *quayReader) credentials(ctx context.Context) (authn.Authenticator, error) {
	key := types.NamespacedName{Namespace: "ci", Name: api.RegistryPullCredentialsSecret}
	var secret corev1.Secret
	if err := r.secrets.Get(ctx, key, &secret); err != nil {
		return nil, fmt.Errorf("read Quay pull credentials: %w", err)
	}
	var config credentialprovider.DockerConfigJSON
	if err := json.Unmarshal(secret.Data[corev1.DockerConfigJsonKey], &config); err != nil {
		return nil, fmt.Errorf("decode Quay pull credentials: %w", err)
	}
	creds, ok := config.Auths[api.QuayOpenShiftCIRepo]
	if !ok || creds.Username == "" || creds.Password == "" {
		return nil, fmt.Errorf("pull secret %s has no credentials for %s", key, api.QuayOpenShiftCIRepo)
	}
	return authn.FromConfig(authn.AuthConfig{Username: creds.Username, Password: creds.Password}), nil
}
