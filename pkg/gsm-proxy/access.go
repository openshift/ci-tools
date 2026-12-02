package gsmproxy

import (
	"context"
	"errors"
	"net/http"

	"github.com/sirupsen/logrus"

	gsmvalidation "github.com/openshift/ci-tools/pkg/gsm-validation"
)

// RequireCollectionAccess protects a collection endpoint by validating the collection
// name, verifying the caller's bearer token, and checking normal or explicitly requested admin access.
// If any check fails, it writes an error response without calling next. Otherwise,
// it passes the request to next with the verified identity in the request context.
// After verification it records the username for Audit, if the request is wrapped by it.
// Register the returned handler on a route with a {collection} path parameter.
func RequireCollectionAccess(verifier TokenVerifier, authorizer Authorizer, logger *logrus.Entry, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		collection := r.PathValue("collection")
		if !gsmvalidation.ValidateCollectionName(collection) {
			writeError(w, http.StatusBadRequest, MessageBadCollection)
			return
		}

		token, err := BearerToken(r.Header.Get("Authorization"))
		if err != nil {
			logger.Debug("rejected a request without a usable bearer token")
			writeError(w, http.StatusUnauthorized, MessageUnauthenticated)
			return
		}

		identity, err := verifier.Verify(r.Context(), token)
		if err != nil {
			logger.Debug("rejected a token")
			writeError(w, http.StatusUnauthorized, MessageUnauthenticated)
			return
		}

		recordAuditUsername(r.Context(), identity.Username)

		adminHeaders := r.Header.Values(AdminHeader)
		requestsAdmin := len(adminHeaders) == 1 && adminHeaders[0] == "true"
		if len(adminHeaders) != 0 && !requestsAdmin {
			writeError(w, http.StatusBadRequest, MessageBadAdmin)
			return
		}
		if err := authorizer.Authorize(identity, collection, requestsAdmin); err != nil {
			if errors.Is(err, ErrForbidden) {
				message := MessageForbidden
				if requestsAdmin {
					message = MessageAdminForbidden
				}
				writeError(w, http.StatusForbidden, message)
				return
			}
			logger.Error("authorization failed")
			writeError(w, http.StatusInternalServerError, MessageInternal)
			return
		}

		if record, ok := r.Context().Value(auditRecordContextKey{}).(*auditRecord); ok {
			record.adminAuthorized = requestsAdmin
		}
		ctx := context.WithValue(r.Context(), identityContextKey{}, identity)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
