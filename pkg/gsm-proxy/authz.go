package gsmproxy

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/openshift/ci-tools/pkg/group"
)

// adminRoverGroup identifies the Rover group allowed to request cross-collection access.
// it should be the same rover group owning the test-platform-infra collection in GSM.
const adminRoverGroup = "test-platform-gsm-secrets-owners"

// ErrForbidden is returned when the caller may not access a collection.
var ErrForbidden = errors.New("forbidden")

// Authorizer checks whether an authenticated caller may access a collection in normal or admin mode.
// The caller's Rover groups (Identity.Groups) come from a Dex ID token already validated by TokenVerifier.
// Collection ownership comes from sync-rover-groups/_config.yaml in release repository.
// Access denials must return an error wrapping ErrForbidden.
type Authorizer interface {
	Authorize(id Identity, collection string, requestsAdmin bool) error
}

// CollectionAuthorizer uses an immutable configuration snapshot loaded by group.LoadConfig.
// Configuration replacements are atomic, so each authorization uses one complete snapshot.
type CollectionAuthorizer struct {
	config atomic.Pointer[group.Config]
}

var _ Authorizer = (*CollectionAuthorizer)(nil)

// NewCollectionAuthorizer returns an authorizer deciding access from the given ownership configuration.
func NewCollectionAuthorizer(config *group.Config) *CollectionAuthorizer {
	authorizer := &CollectionAuthorizer{}
	authorizer.config.Store(config)
	return authorizer
}

// Authorize checks collection ownership, or membership in adminRoverGroup
// when requestsAdmin is true. Missing configuration denies all access. Every denial wraps ErrForbidden.
func (a *CollectionAuthorizer) Authorize(id Identity, collection string, requestsAdmin bool) error {
	if config := a.config.Load(); config != nil {
		if requestsAdmin {
			if slices.Contains(id.Groups, adminRoverGroup) {
				return nil
			}
			return fmt.Errorf("admin access denied: %w", ErrForbidden)
		}
		for _, name := range id.Groups {
			owner, found := config.Groups[name]
			if !found || owner.Unclaimed {
				continue
			}
			if slices.Contains(owner.SecretCollections, collection) {
				return nil
			}
		}
	}
	return fmt.Errorf("collection access denied: %w", ErrForbidden)
}
