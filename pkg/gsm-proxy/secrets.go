package gsmproxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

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

// ErrInvalidSecretMetadata is returned when annotations exceed the GSM limit or the Jira project label is missing or invalid.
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
	client      gsmsecrets.SecretManagerClient
	parent      string
	closeClient func() error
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
		client:      secretManagerClient,
		parent:      gsmsecrets.GetProjectResourceString(config.ProjectIdString),
		closeClient: secretManagerClient.Close,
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
	if len(request.Payload) == 0 || len(request.Payload) > 64<<10 {
		return ErrInvalidSecretPayload
	}
	metadata := request.Metadata
	if !jiraProjectPattern.MatchString(metadata.JiraProject) {
		return ErrInvalidSecretMetadata
	}
	annotations := map[string]string{}
	annotationSize := 0
	if metadata.RotationInstructions != "" {
		annotations[rotationInstructionsAnnotation] = metadata.RotationInstructions
		annotationSize += len(rotationInstructionsAnnotation) + len(metadata.RotationInstructions)
	}
	if metadata.RequestInformation != "" {
		annotations[requestInformationAnnotation] = metadata.RequestInformation
		annotationSize += len(requestInformationAnnotation) + len(metadata.RequestInformation)
	}
	if annotationSize >= 16<<10 {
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
