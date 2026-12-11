package gsmproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// AdminHeader requests cross-collection access using the caller's verified admin-group membership.
const AdminHeader = "GSM-Admin"

// maxCreateBodyBytes is the maximum accepted size of a create secret request body.
const maxCreateBodyBytes = 256 << 10

const (
	ListSecretsPattern    = "GET /api/v1/collections/{collection}/secrets"
	ListSecretsAction     = "list-secrets"
	DescribeSecretPattern = "GET /api/v1/collections/{collection}/secrets/{path...}"
	DescribeSecretAction  = "describe-secret"
	CreateSecretPattern   = "POST /api/v1/collections/{collection}/secrets"
	CreateSecretAction    = "create-secret"
	DeleteSecretPattern   = "DELETE /api/v1/collections/{collection}/secrets/{path...}"
	DeleteSecretAction    = "delete-secret"
)

// Route is a collection endpoint: a ServeMux pattern containing a {collection} path
// parameter, the action name used in audit logs, and the handler serving it.
type Route struct {
	Pattern string
	Action  string
	Handler http.Handler
}

type ListSecretsResponse struct {
	Secrets []string `json:"secrets"`
}

// ErrorResponse carries a fixed message without exposing upstream error details.
type ErrorResponse struct {
	Error string `json:"error"`
}

const (
	MessageUnauthenticated = "a valid identity token is required"
	MessageForbidden       = "you are not a member of a rover group that owns this secret collection"
	MessageAdminForbidden  = "you are not authorized to use admin mode"
	MessageBadAdmin        = "invalid admin request"
	MessageBadCollection   = "the secret collection name is malformed"
	MessageInternal        = "the request could not be completed"
	MessageBadSecretPath   = "the secret path must be a valid group/field path"
	MessageSecretNotFound  = "the secret does not exist"
	MessageSecretExists    = "the secret already exists"
	MessageBadCreateBody   = "invalid create secret request"
	MessageBodyTooLarge    = "the request body must not exceed 256 KiB"
	MessageBadPayload      = "the secret payload must be between 1 byte and 64 KiB"
	MessageBadMetadata     = "the secret metadata is invalid"
	MessageInitialVersion  = "the secret was created, but writing its initial value could not be confirmed"
)

// ListSecretsHandler serves the secret names of one collection.
// It must be registered as a Route through NewServeMux.
type ListSecretsHandler struct {
	List func(context.Context, string) ([]string, error)
	Log  *logrus.Entry
}

// DescribeSecretHandler serves the metadata of one secret.
// It must be registered as a Route through NewServeMux.
type DescribeSecretHandler struct {
	Describe func(context.Context, string, string) (SecretDescription, error)
	Log      *logrus.Entry
}

// CreateSecretHandler creates one secret with an initial value. It must be registered as a Route through NewServeMux.
type CreateSecretHandler struct {
	Create func(context.Context, string, CreateSecretRequest) error
	Log    *logrus.Entry
}

// DeleteSecretHandler deletes one secret. It must be registered as a Route through NewServeMux.
type DeleteSecretHandler struct {
	Delete func(context.Context, string, string) error
	Log    *logrus.Entry
}

// NewServeMux returns an HTTP handler that passes each request to the matching route's handler.
func NewServeMux(verifier TokenVerifier, authorizer Authorizer, logger *logrus.Entry, routes ...Route) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	for _, route := range routes {
		mux.Handle(route.Pattern, Audit(route.Action, logger, RequireCollectionAccess(verifier, authorizer, logger, route.Handler)))
	}
	return mux
}

// ServeHTTP writes the secret paths for the collection identified by the request.
func (h *ListSecretsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	collection := r.PathValue("collection")
	names, err := h.List(r.Context(), collection)
	if err != nil {
		h.Log.Error("failed to list secrets")
		writeError(w, http.StatusInternalServerError, MessageInternal)
		return
	}
	if names == nil {
		names = []string{}
	}
	writeJSON(w, http.StatusOK, ListSecretsResponse{Secrets: names})
}

// ServeHTTP writes the metadata for the secret identified by the request's collection and path.
func (h *DescribeSecretHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	description, err := h.Describe(r.Context(), r.PathValue("collection"), r.PathValue("path"))
	if err != nil {
		writeSecretError(w, err, h.Log)
		return
	}
	writeJSON(w, http.StatusOK, description)
}

// ServeHTTP creates a secret from the request's path, payload, and metadata in the specified collection.
func (h *CreateSecretHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request CreateSecretRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCreateBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeCreateBodyError(w, err)
		return
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		writeCreateBodyError(w, err)
		return
	}
	recordAuditSecretPath(r.Context(), request.Path)
	err := h.Create(r.Context(), r.PathValue("collection"), request)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusCreated)
	case errors.Is(err, ErrInvalidSecretPayload):
		writeError(w, http.StatusBadRequest, MessageBadPayload)
	case errors.Is(err, ErrInvalidSecretMetadata):
		writeError(w, http.StatusBadRequest, MessageBadMetadata)
	case errors.Is(err, errInitialVersionWrite):
		h.Log.WithField("grpc_code", status.Code(err).String()).Error("failed to confirm initial secret version")
		writeError(w, http.StatusInternalServerError, MessageInitialVersion)
	case status.Code(err) == codes.AlreadyExists:
		writeError(w, http.StatusConflict, MessageSecretExists)
	default:
		writeSecretError(w, err, h.Log)
	}
}

// ServeHTTP deletes the secret identified by the request's collection and path.
func (h *DeleteSecretHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := h.Delete(r.Context(), r.PathValue("collection"), r.PathValue("path")); err != nil {
		writeSecretError(w, err, h.Log)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeSecretError writes the fixed error response for an error returned by a secret operation:
// 400 for ErrInvalidSecretPath, 404 for a Google NotFound status, and 500 otherwise.
func writeSecretError(w http.ResponseWriter, err error, log *logrus.Entry) {
	if errors.Is(err, ErrInvalidSecretPath) {
		writeError(w, http.StatusBadRequest, MessageBadSecretPath)
		return
	}
	if status.Code(err) == codes.NotFound {
		writeError(w, http.StatusNotFound, MessageSecretNotFound)
		return
	}
	log.WithField("grpc_code", status.Code(err).String()).Error("failed to complete secret operation")
	writeError(w, http.StatusInternalServerError, MessageInternal)
}

// writeCreateBodyError writes 413 if err reports an oversized request body, and 400 otherwise.
func writeCreateBodyError(w http.ResponseWriter, err error) {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		writeError(w, http.StatusRequestEntityTooLarge, MessageBodyTooLarge)
		return
	}
	writeError(w, http.StatusBadRequest, MessageBadCreateBody)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, ErrorResponse{Error: message})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		logrus.Error("failed to write response")
	}
}
