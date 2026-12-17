package gsmproxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	gsmsecrets "github.com/openshift/ci-tools/pkg/gsm-secrets"
	gsmvalidation "github.com/openshift/ci-tools/pkg/gsm-validation"
)

const (
	jiraProjectLabel               = "jira-project"
	rotationInstructionsAnnotation = "rotation-instructions"
	requestInformationAnnotation   = "request-information"
)

// ErrInvalidSecretPath is returned for a secret path that is malformed or identifies a reserved secret.
var ErrInvalidSecretPath = errors.New("invalid secret path")

// ErrInvalidSecretPayload is returned when a secret payload is empty or exceeds the GSM size limit.
var ErrInvalidSecretPayload = errors.New("invalid secret payload")

// ErrInvalidSecretMetadata is returned for an empty metadata update, oversized annotations, or an invalid Jira project label.
var ErrInvalidSecretMetadata = errors.New("invalid secret metadata")

// errInitialVersionWrite indicates that the secret was created but its first version could not be confirmed.
var errInitialVersionWrite = errors.New("failed to confirm initial secret version")

// jiraProjectPattern matches valid Jira project label values: 1-63 lowercase alphanumeric
// characters or hyphens, starting with a letter and not ending with a hyphen.
var jiraProjectPattern = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// CreateSecretRequest contains a collection-relative path, a base64-encoded payload in JSON, and metadata with a required Jira project.
type CreateSecretRequest struct {
	Path     string         `json:"path"`
	Payload  []byte         `json:"payload"`
	Metadata SecretMetadata `json:"metadata"`
}

// UpdateSecretRequest contains a base64-encoded secret value in JSON.
type UpdateSecretRequest struct {
	Payload []byte `json:"payload"`
}

// UpdateSecretMetadataRequest specifies metadata to replace. Omitted fields are unchanged.
// An empty string clears an annotation; JiraProject must be a valid, non-empty project label.
type UpdateSecretMetadataRequest struct {
	JiraProject          *string `json:"jira_project,omitempty"`
	RotationInstructions *string `json:"rotation_instructions,omitempty"`
	RequestInformation   *string `json:"request_information,omitempty"`
}

// SecretMetadata contains the supported ownership and rotation metadata of a secret.
type SecretMetadata struct {
	JiraProject          string `json:"jira_project"`
	RotationInstructions string `json:"rotation_instructions"`
	RequestInformation   string `json:"request_information"`
}

// SecretDescription is the metadata returned for one secret.
type SecretDescription struct {
	CreateTime *time.Time     `json:"create_time,omitempty"`
	Metadata   SecretMetadata `json:"metadata"`
}

// GSMClient performs secret operations using one Google client and project.
type GSMClient struct {
	client       gsmsecrets.SecretManagerClient
	updateSecret func(context.Context, *secretmanagerpb.UpdateSecretRequest, ...gax.CallOption) (*secretmanagerpb.Secret, error)
	parent       string
	closeClient  func() error
}

// NewGSMClient opens a Secret Manager client for the configured project.
func NewGSMClient(ctx context.Context, config gsmsecrets.Config, opts ...option.ClientOption) (*GSMClient, error) {
	if config.ProjectIdString == "" {
		return nil, errors.New("GSM project ID must not be empty")
	}
	// The SDK can log full responses at debug level, including user annotations.
	// Override even an explicitly supplied logger so proxy verbosity cannot leak metadata.
	secretManagerClient, err := secretmanager.NewClient(ctx, append(opts, option.WithLogger(slog.New(slog.DiscardHandler)))...)
	if err != nil {
		return nil, fmt.Errorf("failed to create GSM client: %w", err)
	}
	return &GSMClient{
		client:       secretManagerClient,
		updateSecret: secretManagerClient.UpdateSecret,
		parent:       gsmsecrets.GetProjectResourceString(config.ProjectIdString),
		closeClient:  secretManagerClient.Close,
	}, nil
}

// Close releases the Google client resources.
func (c *GSMClient) Close() error {
	return c.closeClient()
}

// List returns sorted data-secret paths belonging to the collection.
func (c *GSMClient) List(ctx context.Context, collection string) ([]string, error) {
	if !gsmvalidation.ValidateCollectionName(collection) {
		return nil, errors.New("invalid collection name")
	}
	it := c.client.ListSecrets(ctx, &secretmanagerpb.ListSecretsRequest{
		Parent: c.parent,
		// This substring filter only narrows candidates; it is not an access boundary.
		Filter: fmt.Sprintf("name:%q", collection+gsmvalidation.CollectionSecretDelimiter),
	})

	var names []string
	for {
		secret, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to list secrets: %w", err)
		}
		secretID := gsmsecrets.GetSecretID(secret.GetName())
		if gsmsecrets.ExtractCollectionFromSecretName(secretID) == collection && gsmsecrets.ClassifySecret(secretID) == gsmsecrets.SecretTypeGeneric {
			_, path, found := strings.Cut(secretID, gsmvalidation.CollectionSecretDelimiter)
			if found {
				names = append(names, strings.ReplaceAll(path, gsmvalidation.CollectionSecretDelimiter, "/"))
			}
		}
	}
	sort.Strings(names)
	return names, nil
}

// Describe returns the metadata for the secret defined by collection and path.
// It returns ErrInvalidSecretPath if path is malformed or identifies a reserved secret.
func (c *GSMClient) Describe(ctx context.Context, collection, path string) (SecretDescription, error) {
	name, err := c.secretResourceName(collection, path)
	if err != nil {
		return SecretDescription{}, err
	}
	secret, err := c.client.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: name})
	if err != nil {
		return SecretDescription{}, fmt.Errorf("failed to describe secret: %w", err)
	}
	result := SecretDescription{
		Metadata: SecretMetadata{
			JiraProject:          secret.Labels[jiraProjectLabel],
			RotationInstructions: secret.Annotations[rotationInstructionsAnnotation],
			RequestInformation:   secret.Annotations[requestInformationAnnotation],
		},
	}
	if secret.CreateTime != nil {
		created := secret.CreateTime.AsTime()
		result.CreateTime = &created
	}
	return result, nil
}

// Create stores a new secret and its first version in collection. It returns ErrInvalidSecretPath,
// ErrInvalidSecretPayload, or ErrInvalidSecretMetadata for invalid requests, and AlreadyExists without
// modifying an existing secret. The new secret remains if writing its first version fails.
func (c *GSMClient) Create(ctx context.Context, collection string, request CreateSecretRequest) error {
	name, err := c.secretResourceName(collection, request.Path)
	if err != nil {
		return err
	}
	if !validSecretPayload(request.Payload) {
		return ErrInvalidSecretPayload
	}
	metadata := request.Metadata
	if !jiraProjectPattern.MatchString(metadata.JiraProject) {
		return ErrInvalidSecretMetadata
	}
	annotations := map[string]string{}
	if metadata.RotationInstructions != "" {
		annotations[rotationInstructionsAnnotation] = metadata.RotationInstructions
	}
	if metadata.RequestInformation != "" {
		annotations[requestInformationAnnotation] = metadata.RequestInformation
	}
	if !validSecretAnnotations(annotations) {
		return ErrInvalidSecretMetadata
	}
	if _, err := c.client.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
		Parent:   c.parent,
		SecretId: gsmsecrets.GetSecretID(name),
		Secret: &secretmanagerpb.Secret{
			Labels:      map[string]string{jiraProjectLabel: metadata.JiraProject},
			Annotations: annotations,
			Replication: &secretmanagerpb.Replication{
				Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}},
			},
		},
	}); err != nil {
		return fmt.Errorf("failed to create secret: %w", err)
	}
	if _, err := c.client.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
		Parent:  name,
		Payload: &secretmanagerpb.SecretPayload{Data: request.Payload},
	}); err != nil {
		return errors.Join(errInitialVersionWrite, err)
	}
	return nil
}

// UpdateMetadata changes the supplied metadata on the secret defined by collection and path.
// It preserves other metadata and secret versions and fails if the secret changed concurrently.
func (c *GSMClient) UpdateMetadata(ctx context.Context, collection, path string, request UpdateSecretMetadataRequest) error {
	name, err := c.secretResourceName(collection, path)
	if err != nil {
		return err
	}
	updateAnnotations := request.RotationInstructions != nil || request.RequestInformation != nil
	if request.JiraProject == nil && !updateAnnotations {
		return ErrInvalidSecretMetadata
	}
	if request.JiraProject != nil && (*request.JiraProject == "none" || !jiraProjectPattern.MatchString(*request.JiraProject)) {
		return ErrInvalidSecretMetadata
	}
	secret, err := c.client.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: name})
	if err != nil {
		return fmt.Errorf("failed to get secret metadata: %w", err)
	}
	if secret.GetEtag() == "" {
		return errors.New("cannot update secret metadata without an etag")
	}
	updated := &secretmanagerpb.Secret{Name: name, Etag: secret.GetEtag()}
	mask := &fieldmaskpb.FieldMask{}
	if request.JiraProject != nil {
		updated.Labels = make(map[string]string, len(secret.GetLabels())+1)
		maps.Copy(updated.Labels, secret.GetLabels())
		updated.Labels[jiraProjectLabel] = *request.JiraProject
		mask.Paths = append(mask.Paths, "labels")
	}
	if updateAnnotations {
		annotations := make(map[string]string, len(secret.GetAnnotations()))
		maps.Copy(annotations, secret.GetAnnotations())
		for key, value := range map[string]*string{
			rotationInstructionsAnnotation: request.RotationInstructions,
			requestInformationAnnotation:   request.RequestInformation,
		} {
			if value == nil {
				continue
			}
			if *value == "" {
				delete(annotations, key)
				continue
			}
			annotations[key] = *value
		}
		if !validSecretAnnotations(annotations) {
			return ErrInvalidSecretMetadata
		}
		updated.Annotations = annotations
		mask.Paths = append(mask.Paths, "annotations")
	}
	if _, err := c.updateSecret(ctx, &secretmanagerpb.UpdateSecretRequest{
		Secret:     updated,
		UpdateMask: mask,
	}); err != nil {
		return fmt.Errorf("failed to update secret metadata: %w", err)
	}
	return nil
}

// validSecretAnnotations reports whether the annotations fit the Secret Manager size limit.
func validSecretAnnotations(annotations map[string]string) bool {
	size := 0
	for key, value := range annotations {
		size += len(key) + len(value)
	}
	return size < 16<<10
}

// Update writes a new value to the existing secret at collection and path without changing its
// metadata. It returns ErrInvalidSecretPath or ErrInvalidSecretPayload for invalid requests, and
// NotFound without creating a missing secret. After a successful write, it keeps the newest previous
// enabled version, permanently destroys older enabled versions, and reports any cleanup failure as cleanupErr.
func (c *GSMClient) Update(ctx context.Context, collection, path string, request UpdateSecretRequest) (cleanupErr, err error) {
	name, err := c.secretResourceName(collection, path)
	if err != nil {
		return nil, err
	}
	if !validSecretPayload(request.Payload) {
		return nil, ErrInvalidSecretPayload
	}
	version, err := c.client.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
		Parent:  name,
		Payload: &secretmanagerpb.SecretPayload{Data: request.Payload},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to add secret version: %w", err)
	}
	return c.pruneSecretVersions(ctx, name, version), nil
}

// pruneSecretVersions retains the newest enabled predecessor of updated and removes older enabled versions.
func (c *GSMClient) pruneSecretVersions(ctx context.Context, name string, updated *secretmanagerpb.SecretVersion) error {
	parent, suffix, ok := strings.Cut(updated.GetName(), "/versions/")
	updatedID, err := strconv.ParseUint(suffix, 10, 64)
	if !ok || err != nil || updatedID == 0 || updated.GetCreateTime() == nil {
		return errors.New("cannot identify the new secret version")
	}
	it := c.client.ListSecretVersions(ctx, &secretmanagerpb.ListSecretVersionsRequest{Parent: name, Filter: "state:ENABLED"})
	var older []*secretmanagerpb.SecretVersion
	var keepID uint64
	var keepName string
	for {
		version, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to list secret versions: %w", err)
		}
		if version.GetState() != secretmanagerpb.SecretVersion_ENABLED {
			continue
		}
		suffix, ok := strings.CutPrefix(version.GetName(), parent+"/versions/")
		id, err := strconv.ParseUint(suffix, 10, 64)
		if !ok || err != nil || id == 0 || version.GetCreateTime() == nil {
			return errors.New("cannot identify a listed secret version")
		}
		// An update may overlap another writer or a delete and recreate of this secret.
		if id >= updatedID || !version.GetCreateTime().AsTime().Before(updated.GetCreateTime().AsTime()) {
			continue
		}
		older = append(older, version)
		if id > keepID {
			keepID, keepName = id, version.GetName()
		}
	}
	for _, version := range older {
		if version.GetName() == keepName {
			continue
		}
		if version.GetEtag() == "" {
			return errors.New("cannot prune a secret version without an etag")
		}
		if _, err := c.client.DestroySecretVersion(ctx, &secretmanagerpb.DestroySecretVersionRequest{
			Name: version.GetName(), Etag: version.GetEtag(),
		}); err != nil {
			return fmt.Errorf("failed to prune secret version: %w", err)
		}
	}
	return nil
}

// validSecretPayload reports whether payload fits the Secret Manager size limits.
func validSecretPayload(payload []byte) bool {
	return len(payload) > 0 && len(payload) <= 64<<10
}

// Delete permanently removes the secret defined by collection and path.
func (c *GSMClient) Delete(ctx context.Context, collection, path string) error {
	name, err := c.secretResourceName(collection, path)
	if err != nil {
		return err
	}
	if err := c.client.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{Name: name}); err != nil {
		return fmt.Errorf("failed to delete secret: %w", err)
	}
	return nil
}

// GetUpdaterSA returns the latest updater service account credentials for collection.
func (c *GSMClient) GetUpdaterSA(ctx context.Context, collection string) ([]byte, error) {
	if !gsmvalidation.ValidateCollectionName(collection) {
		return nil, errors.New("invalid collection name")
	}
	name := c.parent + "/secrets/" + gsmsecrets.GetUpdaterSASecretName(collection)
	return gsmsecrets.GetSecretPayload(ctx, c.client, name)
}

// secretResourceName returns the GSM resource name for a valid, non-reserved collection secret.
// For example, in project "test-project", collection "team" and path "aws/prod/password"
// resolves to "projects/test-project/secrets/team__aws__prod__password".
func (c *GSMClient) secretResourceName(collection, path string) (string, error) {
	group, field, ok := gsmvalidation.ParseSecretPath(collection, path)
	if !ok {
		return "", ErrInvalidSecretPath
	}
	name := gsmsecrets.GetGSMSecretName(collection, group, field)
	if gsmsecrets.ClassifySecret(name) != gsmsecrets.SecretTypeGeneric {
		return "", ErrInvalidSecretPath
	}
	return c.parent + "/secrets/" + name, nil
}
