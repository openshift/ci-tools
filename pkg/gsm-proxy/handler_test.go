package gsmproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/openshift/ci-tools/pkg/group"
)

func TestNewServeMux(t *testing.T) {
	testCases := []struct {
		name        string
		method      string
		path        string
		header      string
		adminHeader string
		groups      []string
		authorizer  Authorizer
		authzErr    error
		wantStatus  int
		wantHandler string
		wantAudit   logrus.Fields
	}{
		{
			name:       "healthz needs no token and is not audited",
			method:     http.MethodGet,
			path:       "/healthz",
			wantStatus: http.StatusOK,
		},
		{
			name:       "route without a token is rejected and audited",
			method:     http.MethodGet,
			path:       "/api/v1/collections/acm-qe/secrets",
			wantStatus: http.StatusUnauthorized,
			wantAudit:  logrus.Fields{"action": ListSecretsAction, "collection": "acm-qe", "status": http.StatusUnauthorized, "outcome": "unauthenticated"},
		},
		{
			name:       "forbidden caller does not reach the route and is audited",
			method:     http.MethodGet,
			path:       "/api/v1/collections/acm-qe/secrets",
			header:     "Bearer good",
			authzErr:   ErrForbidden,
			wantStatus: http.StatusForbidden,
			wantAudit:  logrus.Fields{"action": ListSecretsAction, "collection": "acm-qe", "user": "test-user", "status": http.StatusForbidden, "outcome": "forbidden"},
		},
		{
			name:        "authorized caller reaches the list route",
			method:      http.MethodGet,
			path:        "/api/v1/collections/acm-qe/secrets",
			header:      "Bearer good",
			wantStatus:  http.StatusNoContent,
			wantHandler: "list",
			wantAudit:   logrus.Fields{"action": ListSecretsAction, "collection": "acm-qe", "user": "test-user", "status": http.StatusNoContent, "outcome": "success"},
		},
		{
			name:       "describe route without a token is rejected and audited with the secret path",
			method:     http.MethodGet,
			path:       "/api/v1/collections/acm-qe/secrets/aws/prod/password",
			wantStatus: http.StatusUnauthorized,
			wantAudit:  logrus.Fields{"action": DescribeSecretAction, "collection": "acm-qe", "secret": "aws/prod/password", "status": http.StatusUnauthorized, "outcome": "unauthenticated"},
		},
		{
			name:        "authorized caller reaches the describe route with a nested secret path",
			method:      http.MethodGet,
			path:        "/api/v1/collections/acm-qe/secrets/aws/prod/password",
			header:      "Bearer good",
			wantStatus:  http.StatusNoContent,
			wantHandler: "describe",
			wantAudit:   logrus.Fields{"action": DescribeSecretAction, "collection": "acm-qe", "user": "test-user", "secret": "aws/prod/password", "status": http.StatusNoContent, "outcome": "success"},
		},
		{
			name:        "trailing slash reaches the describe route with an empty secret path",
			method:      http.MethodGet,
			path:        "/api/v1/collections/acm-qe/secrets/",
			header:      "Bearer good",
			wantStatus:  http.StatusNoContent,
			wantHandler: "describe",
			wantAudit:   logrus.Fields{"action": DescribeSecretAction, "collection": "acm-qe", "user": "test-user", "status": http.StatusNoContent, "outcome": "success"},
		},
		{
			name:       "create route requires a token",
			method:     http.MethodPost,
			path:       "/api/v1/collections/acm-qe/secrets",
			wantStatus: http.StatusUnauthorized,
			wantAudit:  logrus.Fields{"action": CreateSecretAction, "collection": "acm-qe", "status": http.StatusUnauthorized, "outcome": "unauthenticated"},
		},
		{
			name:       "create route enforces collection ownership",
			method:     http.MethodPost,
			path:       "/api/v1/collections/acm-qe/secrets",
			header:     "Bearer good",
			authzErr:   ErrForbidden,
			wantStatus: http.StatusForbidden,
			wantAudit:  logrus.Fields{"action": CreateSecretAction, "collection": "acm-qe", "user": "test-user", "status": http.StatusForbidden, "outcome": "forbidden"},
		},
		{
			name:   "verified admin can create in a foreign collection",
			method: http.MethodPost, path: "/api/v1/collections/acm-qe/secrets", header: "Bearer good", adminHeader: "true",
			groups:     []string{"test-platform-gsm-secrets-owners"},
			authorizer: NewCollectionAuthorizer(&group.Config{}),
			wantStatus: http.StatusNoContent, wantHandler: "create",
			wantAudit: logrus.Fields{"action": CreateSecretAction, "collection": "acm-qe", "user": "test-user", "status": http.StatusNoContent, "outcome": "success", "admin_requested": true, "admin_authorized": true},
		},
		{
			name:       "update route enforces collection ownership",
			method:     http.MethodPut,
			path:       "/api/v1/collections/acm-qe/secrets/aws/key",
			header:     "Bearer good",
			authzErr:   ErrForbidden,
			wantStatus: http.StatusForbidden,
			wantAudit:  logrus.Fields{"action": UpdateSecretAction, "collection": "acm-qe", "secret": "aws/key", "user": "test-user", "status": http.StatusForbidden, "outcome": "forbidden"},
		},
		{
			name:        "authorized caller reaches the delete route with a nested path",
			method:      http.MethodDelete,
			path:        "/api/v1/collections/acm-qe/secrets/aws/prod/key",
			header:      "Bearer good",
			wantStatus:  http.StatusNoContent,
			wantHandler: "delete",
			wantAudit:   logrus.Fields{"action": DeleteSecretAction, "collection": "acm-qe", "secret": "aws/prod/key", "user": "test-user", "status": http.StatusNoContent, "outcome": "success"},
		},
		{
			name:   "verified admin can delete in a foreign collection",
			method: http.MethodDelete, path: "/api/v1/collections/acm-qe/secrets/aws/key", header: "Bearer good", adminHeader: "true",
			groups:     []string{"test-platform-gsm-secrets-owners"},
			authorizer: NewCollectionAuthorizer(&group.Config{}),
			wantStatus: http.StatusNoContent, wantHandler: "delete",
			wantAudit: logrus.Fields{"action": DeleteSecretAction, "collection": "acm-qe", "secret": "aws/key", "user": "test-user", "status": http.StatusNoContent, "outcome": "success", "admin_requested": true, "admin_authorized": true},
		},
		{
			name:   "admin header without verified membership is forbidden",
			method: http.MethodGet, path: "/api/v1/collections/acm-qe/secrets", header: "Bearer good", adminHeader: "true",
			authorizer: NewCollectionAuthorizer(&group.Config{}),
			wantStatus: http.StatusForbidden,
			wantAudit:  logrus.Fields{"action": ListSecretsAction, "collection": "acm-qe", "user": "test-user", "status": http.StatusForbidden, "outcome": "forbidden", "admin_requested": true, "admin_authorized": false},
		},
		{
			name:   "admin membership alone does not allow cross-collection deletes",
			method: http.MethodDelete, path: "/api/v1/collections/acm-qe/secrets/aws/key", header: "Bearer good",
			groups:     []string{"test-platform-gsm-secrets-owners"},
			authorizer: NewCollectionAuthorizer(&group.Config{}),
			wantStatus: http.StatusForbidden,
			wantAudit:  logrus.Fields{"action": DeleteSecretAction, "collection": "acm-qe", "secret": "aws/key", "user": "test-user", "status": http.StatusForbidden, "outcome": "forbidden"},
		},
		{
			name:       "updater service account route requires a token",
			method:     http.MethodGet,
			path:       "/api/v1/collections/acm-qe/updater-service-account",
			wantStatus: http.StatusUnauthorized,
			wantAudit:  logrus.Fields{"action": GetUpdaterSAAction, "collection": "acm-qe", "status": http.StatusUnauthorized, "outcome": "unauthenticated"},
		},
		{
			name:       "updater service account route enforces collection ownership",
			method:     http.MethodGet,
			path:       "/api/v1/collections/acm-qe/updater-service-account",
			header:     "Bearer good",
			authzErr:   ErrForbidden,
			wantStatus: http.StatusForbidden,
			wantAudit:  logrus.Fields{"action": GetUpdaterSAAction, "collection": "acm-qe", "user": "test-user", "status": http.StatusForbidden, "outcome": "forbidden"},
		},
		{
			name:        "authorized caller reaches the updater service account route",
			method:      http.MethodGet,
			path:        "/api/v1/collections/acm-qe/updater-service-account",
			header:      "Bearer good",
			wantStatus:  http.StatusNoContent,
			wantHandler: "get-updater-sa",
			wantAudit:   logrus.Fields{"action": GetUpdaterSAAction, "collection": "acm-qe", "user": "test-user", "status": http.StatusNoContent, "outcome": "success"},
		},
		{
			name:       "unknown path is not audited",
			method:     http.MethodGet,
			path:       "/api/v1/unknown",
			header:     "Bearer good",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "unregistered method is not audited",
			method:     http.MethodPatch,
			path:       "/api/v1/collections/acm-qe/secrets",
			header:     "Bearer good",
			wantStatus: http.StatusMethodNotAllowed,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			logger, hook := logrustest.NewNullLogger()
			var calledHandler string
			route := func(name string) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calledHandler = name
					w.WriteHeader(http.StatusNoContent)
				})
			}
			authorizer := tc.authorizer
			if authorizer == nil {
				authorizer = &fakeAuthorizer{err: tc.authzErr}
			}
			groups := tc.groups
			if groups == nil {
				groups = []string{"team-a"}
			}
			mux := NewServeMux(
				&fakeVerifier{id: Identity{Username: "test-user", Groups: groups}},
				authorizer,
				logrus.NewEntry(logger),
				Route{Pattern: ListSecretsPattern, Action: ListSecretsAction, Handler: route("list")},
				Route{Pattern: DescribeSecretPattern, Action: DescribeSecretAction, Handler: route("describe")},
				Route{Pattern: CreateSecretPattern, Action: CreateSecretAction, Handler: route("create")},
				Route{Pattern: UpdateSecretPattern, Action: UpdateSecretAction, Handler: route("update")},
				Route{Pattern: DeleteSecretPattern, Action: DeleteSecretAction, Handler: route("delete")},
				Route{Pattern: GetUpdaterSAPattern, Action: GetUpdaterSAAction, Handler: route("get-updater-sa")},
			)
			request := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.header != "" {
				request.Header.Set("Authorization", tc.header)
			}
			if tc.adminHeader != "" {
				request.Header.Set(AdminHeader, tc.adminHeader)
			}
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, request)

			if recorder.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", recorder.Code, tc.wantStatus)
			}
			if calledHandler != tc.wantHandler {
				t.Errorf("called handler = %q, want %q", calledHandler, tc.wantHandler)
			}
			var audits []logrus.Fields
			for _, entry := range hook.AllEntries() {
				if entry.Message == "audit" {
					audits = append(audits, entry.Data)
				}
			}
			var wantAudits []logrus.Fields
			if tc.wantAudit != nil {
				wantAudits = []logrus.Fields{tc.wantAudit}
			}
			if diff := cmp.Diff(wantAudits, audits); diff != "" {
				t.Errorf("audit entries mismatch (-want +got): %s", diff)
			}
		})
	}
}

func TestListSecretsHandlerServeHTTP(t *testing.T) {
	const sentinel = "upstream-detail-must-not-leak"
	testCases := []struct {
		name       string
		collection string
		names      []string
		err        error
		wantStatus int
		wantNames  []string
		wantError  string
	}{
		{
			name:       "lister failure returns the fixed message",
			collection: "acm-qe",
			err:        errors.New(sentinel),
			wantStatus: http.StatusInternalServerError,
			wantError:  MessageInternal,
		},
		{
			name:       "success returns the lister's names",
			collection: "acm-qe",
			names:      []string{"aws/key-id", "gcp/sa"},
			wantStatus: http.StatusOK,
			wantNames:  []string{"aws/key-id", "gcp/sa"},
		},
		{
			name:       "nil list returns an empty array",
			collection: "foo",
			wantStatus: http.StatusOK,
			wantNames:  []string{},
		},
		{
			name:       "empty list returns an empty array",
			collection: "foo",
			names:      []string{},
			wantStatus: http.StatusOK,
			wantNames:  []string{},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			lister := &fakeLister{names: tc.names, err: tc.err}
			var logs bytes.Buffer
			logger := logrus.New()
			logger.SetOutput(&logs)
			logger.SetLevel(logrus.TraceLevel)
			handler := &ListSecretsHandler{
				List: lister.List,
				Log:  logrus.NewEntry(logger),
			}
			ctx := context.WithValue(context.Background(), identityContextKey{}, Identity{Username: "test-user"})
			request := httptest.NewRequest(http.MethodGet, "/api/v1/collections/"+tc.collection+"/secrets", nil).WithContext(ctx)
			request.SetPathValue("collection", tc.collection)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body %s", recorder.Code, tc.wantStatus, recorder.Body.String())
			}
			if tc.wantStatus == http.StatusOK {
				var got ListSecretsResponse
				if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(tc.wantNames, got.Secrets); diff != "" {
					t.Errorf("secrets mismatch (-want +got): %s", diff)
				}
			} else {
				var got ErrorResponse
				if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if got.Error != tc.wantError {
					t.Errorf("error = %q, want %q", got.Error, tc.wantError)
				}
				if strings.Contains(recorder.Body.String(), sentinel) {
					t.Errorf("response leaked upstream error: %s", recorder.Body.String())
				}
			}
			for _, sensitive := range append([]string{"test-user", "kerberos", tc.collection, sentinel}, tc.names...) {
				if strings.Contains(logs.String(), sensitive) {
					t.Errorf("logs contain sensitive request data %q: %s", sensitive, logs.String())
				}
			}
			if !lister.called || lister.gotCollection != tc.collection {
				t.Errorf("lister called = %t, collection = %q, want %q", lister.called, lister.gotCollection, tc.collection)
			}
			if lister.gotContext != ctx {
				t.Error("lister did not receive the request context")
			}
		})
	}
}

func TestDescribeSecretHandlerServeHTTP(t *testing.T) {
	const sentinel = "upstream-detail-must-not-leak"
	description := SecretDescription{Metadata: SecretMetadata{RequestInformation: "metadata-must-not-be-logged"}}
	testCases := []struct {
		name         string
		err          error
		wantStatus   int
		wantError    string
		wantGRPCCode string
	}{
		{
			name:       "success returns the description",
			wantStatus: http.StatusOK,
		},
		{
			name:       "invalid path returns bad request",
			err:        ErrInvalidSecretPath,
			wantStatus: http.StatusBadRequest,
			wantError:  MessageBadSecretPath,
		},
		{
			name:       "missing secret returns not found",
			err:        status.Error(codes.NotFound, sentinel),
			wantStatus: http.StatusNotFound,
			wantError:  MessageSecretNotFound,
		},
		{
			name:         "backend permission denied is an internal error, not a caller denial",
			err:          status.Error(codes.PermissionDenied, sentinel),
			wantStatus:   http.StatusInternalServerError,
			wantError:    MessageInternal,
			wantGRPCCode: "PermissionDenied",
		},
		{
			name:         "backend unavailable returns the fixed message",
			err:          status.Error(codes.Unavailable, sentinel),
			wantStatus:   http.StatusInternalServerError,
			wantError:    MessageInternal,
			wantGRPCCode: "Unavailable",
		},
		{
			name:         "wrapped backend status is logged with its code",
			err:          fmt.Errorf("%s: %w", sentinel, status.Error(codes.PermissionDenied, sentinel)),
			wantStatus:   http.StatusInternalServerError,
			wantError:    MessageInternal,
			wantGRPCCode: "PermissionDenied",
		},
		{
			name:         "non-gRPC failure is logged as unknown",
			err:          errors.New(sentinel),
			wantStatus:   http.StatusInternalServerError,
			wantError:    MessageInternal,
			wantGRPCCode: "Unknown",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := logrus.New()
			logger.SetOutput(&logs)
			logger.SetLevel(logrus.TraceLevel)
			hook := logrustest.NewLocal(logger)
			describer := &fakeDescriber{description: description, err: tc.err}
			handler := &DescribeSecretHandler{Describe: describer.Describe, Log: logrus.NewEntry(logger)}
			request := httptest.NewRequest(http.MethodGet, "/api/v1/collections/team/secrets/aws/prod/password", nil)
			request.SetPathValue("collection", "team")
			request.SetPathValue("path", "aws/prod/password")
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body %s", recorder.Code, tc.wantStatus, recorder.Body.String())
			}
			if !describer.called || describer.gotCollection != "team" || describer.gotPath != "aws/prod/password" {
				t.Errorf("Describe called = %t with %q/%q, want team/aws/prod/password", describer.called, describer.gotCollection, describer.gotPath)
			}
			if tc.wantStatus == http.StatusOK {
				var got SecretDescription
				if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(description, got); diff != "" {
					t.Errorf("description mismatch (-want +got): %s", diff)
				}
			} else {
				var got ErrorResponse
				if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if got.Error != tc.wantError {
					t.Errorf("error = %q, want %q", got.Error, tc.wantError)
				}
			}
			var errorFields []logrus.Fields
			for _, entry := range hook.AllEntries() {
				if entry.Level == logrus.ErrorLevel {
					errorFields = append(errorFields, entry.Data)
				}
			}
			var wantErrorFields []logrus.Fields
			if tc.wantGRPCCode != "" {
				wantErrorFields = []logrus.Fields{{"grpc_code": tc.wantGRPCCode}}
			}
			if diff := cmp.Diff(wantErrorFields, errorFields); diff != "" {
				t.Errorf("error log fields mismatch (-want +got): %s", diff)
			}
			if strings.Contains(recorder.Body.String(), sentinel) || strings.Contains(logs.String(), sentinel) {
				t.Error("response or logs exposed upstream error details")
			}
			if strings.Contains(logs.String(), "metadata-must-not-be-logged") {
				t.Error("logs exposed secret metadata")
			}
		})
	}
}

func TestCreateSecretHandlerServeHTTP(t *testing.T) {
	const body = `{"path":"aws/prod/key","payload":"AP8K","metadata":{"jira_project":"dptp","request_information":"private metadata"}}`
	const detail = "private backend detail"
	for _, tc := range []struct {
		name       string
		body       string
		err        error
		wantCall   bool
		wantStatus int
		wantError  string
	}{
		{name: "success", body: body, wantCall: true, wantStatus: http.StatusCreated},
		{name: "malformed JSON", body: `{`, wantStatus: http.StatusBadRequest, wantError: MessageBadCreateBody},
		{name: "trailing JSON", body: body + ` {}`, wantStatus: http.StatusBadRequest, wantError: MessageBadCreateBody},
		{name: "oversized request", body: `{"path":"` + strings.Repeat("a", maxSecretBodyBytes) + `"}`, wantStatus: http.StatusRequestEntityTooLarge, wantError: MessageBodyTooLarge},
		{name: "oversized trailing data", body: body + strings.Repeat(" ", maxSecretBodyBytes), wantStatus: http.StatusRequestEntityTooLarge, wantError: MessageBodyTooLarge},
		{name: "invalid base64", body: `{"payload":"%%%"}`, wantStatus: http.StatusBadRequest, wantError: MessageBadCreateBody},
		{name: "unsupported metadata field", body: `{"metadata":{"labels":{"arbitrary":"label"}}}`, wantStatus: http.StatusBadRequest, wantError: MessageBadCreateBody},
		{name: "invalid path", body: body, err: ErrInvalidSecretPath, wantCall: true, wantStatus: http.StatusBadRequest, wantError: MessageBadSecretPath},
		{name: "invalid payload", body: body, err: ErrInvalidSecretPayload, wantCall: true, wantStatus: http.StatusBadRequest, wantError: MessageBadPayload},
		{name: "invalid metadata", body: body, err: ErrInvalidSecretMetadata, wantCall: true, wantStatus: http.StatusBadRequest, wantError: MessageBadMetadata},
		{name: "existing secret", body: body, err: status.Error(codes.AlreadyExists, detail), wantCall: true, wantStatus: http.StatusConflict, wantError: MessageSecretExists},
		{name: "backend failure is sanitized", body: body, err: status.Error(codes.PermissionDenied, detail), wantCall: true, wantStatus: http.StatusInternalServerError, wantError: MessageInternal},
		{name: "initial version failure explains partial success", body: body, err: errors.Join(errInitialVersionWrite, status.Error(codes.Unavailable, detail)), wantCall: true, wantStatus: http.StatusInternalServerError, wantError: MessageInitialVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, hook := logrustest.NewNullLogger()
			log := logrus.NewEntry(logger)
			creator := &fakeCreator{err: tc.err}
			handler := NewServeMux(
				&fakeVerifier{id: Identity{Username: "test-user"}}, &fakeAuthorizer{}, log,
				Route{Pattern: CreateSecretPattern, Action: CreateSecretAction, Handler: &CreateSecretHandler{Create: creator.Create, Log: log}},
			)
			request := httptest.NewRequest(http.MethodPost, "/api/v1/collections/team/secrets", strings.NewReader(tc.body))
			request.Header.Set("Authorization", "Bearer good")
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, tc.wantStatus)
			}
			if creator.called != tc.wantCall {
				t.Errorf("Create called = %t, want %t", creator.called, tc.wantCall)
			}
			if tc.wantCall {
				want := CreateSecretRequest{Path: "aws/prod/key", Payload: []byte{0, 255, 10}, Metadata: SecretMetadata{JiraProject: "dptp", RequestInformation: "private metadata"}}
				if diff := cmp.Diff(want, creator.request); diff != "" || creator.collection != "team" {
					t.Errorf("unexpected create request for collection %q (-want +got): %s", creator.collection, diff)
				}
			}
			if tc.wantError == "" {
				if recorder.Body.Len() != 0 {
					t.Error("unexpected success body")
				}
			} else {
				var got ErrorResponse
				if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if got.Error != tc.wantError {
					t.Errorf("error = %q, want %q", got.Error, tc.wantError)
				}
			}
			if audit := hook.LastEntry(); audit == nil || audit.Message != "audit" {
				t.Error("missing audit entry")
			} else if tc.wantCall && audit.Data["secret"] != "aws/prod/key" {
				t.Errorf("audit secret = %v, want aws/prod/key", audit.Data["secret"])
			}
			for _, entry := range hook.AllEntries() {
				logged := fmt.Sprint(entry.Message, entry.Data)
				if strings.Contains(logged, detail) || strings.Contains(logged, "AP8K") || strings.Contains(logged, "private metadata") {
					t.Error("logs leaked request or upstream error details")
				}
			}
		})
	}
}

type fakeCreator struct {
	called     bool
	collection string
	request    CreateSecretRequest
	err        error
}

func (f *fakeCreator) Create(_ context.Context, collection string, request CreateSecretRequest) error {
	f.called, f.collection, f.request = true, collection, request
	return f.err
}

type fakeMetadataUpdater struct {
	collection string
	path       string
	request    UpdateSecretMetadataRequest
	err        error
}

func (f *fakeMetadataUpdater) UpdateMetadata(_ context.Context, collection, path string, request UpdateSecretMetadataRequest) error {
	f.collection, f.path, f.request = collection, path, request
	return f.err
}

func TestUpdateSecretMetadataHandlerServeHTTP(t *testing.T) {
	const body = `{"jira_project":"other-project","request_information":"","rotation_instructions":"private annotation"}`
	for _, tc := range []struct {
		name, body, wantMessage string
		err, authErr            error
		wantStatus              int
		wantCall                bool
	}{
		{name: "success", body: body, wantStatus: http.StatusNoContent, wantCall: true},
		{name: "forbidden", body: body, authErr: ErrForbidden, wantStatus: http.StatusForbidden, wantMessage: MessageForbidden},
		{name: "bad path", body: body, err: ErrInvalidSecretPath, wantStatus: http.StatusBadRequest, wantMessage: MessageBadSecretPath, wantCall: true},
		{name: "missing secret", body: body, err: status.Error(codes.NotFound, "private backend detail"), wantStatus: http.StatusNotFound, wantMessage: MessageSecretNotFound, wantCall: true},
		{name: "conflicting edit", body: body, err: status.Error(codes.FailedPrecondition, "private backend detail"), wantStatus: http.StatusConflict, wantMessage: MessageMetadataConflict, wantCall: true},
		{name: "invalid metadata", body: `{}`, err: ErrInvalidSecretMetadata, wantStatus: http.StatusBadRequest, wantMessage: MessageBadMetadata, wantCall: true},
		{name: "reject non-string Jira project", body: `{"jira_project":42}`, wantStatus: http.StatusBadRequest, wantMessage: MessageBadMetadataBody},
		{name: "cannot update value", body: `{"payload":"AP8K"}`, wantStatus: http.StatusBadRequest, wantMessage: MessageBadMetadataBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, hook := logrustest.NewNullLogger()
			log := logrus.NewEntry(logger)
			updater := &fakeMetadataUpdater{err: tc.err}
			mux := NewServeMux(&fakeVerifier{id: Identity{Username: "test-user"}}, &fakeAuthorizer{err: tc.authErr}, log,
				Route{Pattern: UpdateSecretMetadataPattern, Action: UpdateSecretMetadataAction, Handler: &UpdateSecretMetadataHandler{UpdateMetadata: updater.UpdateMetadata, Log: log}},
			)
			request := httptest.NewRequest(http.MethodPatch, "/api/v1/collections/team/secrets/aws/prod/key", strings.NewReader(tc.body))
			request.Header.Set("Authorization", "Bearer good")
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, request)
			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, tc.wantStatus)
			}
			if tc.wantCall {
				if updater.collection != "team" || updater.path != "aws/prod/key" {
					t.Errorf("unexpected update target: %s/%s", updater.collection, updater.path)
				}
				if tc.body == body && (updater.request.JiraProject == nil || *updater.request.JiraProject != "other-project" || updater.request.RequestInformation == nil || *updater.request.RequestInformation != "" || updater.request.RotationInstructions == nil || *updater.request.RotationInstructions != "private annotation") {
					t.Error("patch did not preserve the submitted fields")
				}
			} else if updater.collection != "" {
				t.Error("unexpected metadata update")
			}
			if tc.wantMessage == "" {
				if recorder.Body.Len() != 0 {
					t.Error("expected an empty response body")
				}
			} else {
				var response ErrorResponse
				if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || response.Error != tc.wantMessage {
					t.Errorf("expected fixed error %q, got %s (%v)", tc.wantMessage, recorder.Body, err)
				}
			}
			if audit := hook.LastEntry(); audit == nil || audit.Data["action"] != UpdateSecretMetadataAction || audit.Data["secret"] != "aws/prod/key" {
				t.Errorf("unexpected metadata audit entry: %v", audit)
			}
			for _, entry := range hook.AllEntries() {
				if strings.Contains(fmt.Sprint(entry.Message, entry.Data), "private") {
					t.Error("metadata or backend details leaked in logs")
				}
			}
		})
	}
}

func TestUpdateSecretHandlerServeHTTP(t *testing.T) {
	const body = `{"payload":"AP8K"}`
	for _, tc := range []struct {
		name        string
		body        string
		err         error
		cleanupErr  error
		wantStatus  int
		wantMessage string
		wantCall    bool
	}{
		{name: "success", body: body, wantStatus: http.StatusOK, wantCall: true},
		{name: "cleanup failure warns after success", body: body, cleanupErr: errors.New("private backend detail"), wantStatus: http.StatusOK, wantMessage: MessageVersionPrune, wantCall: true},
		{name: "missing secret", body: body, err: status.Error(codes.NotFound, "private backend detail"), wantStatus: http.StatusNotFound, wantMessage: MessageSecretNotFound, wantCall: true},
		{name: "invalid payload", body: body, err: ErrInvalidSecretPayload, wantStatus: http.StatusBadRequest, wantMessage: MessageBadPayload, wantCall: true},
		{name: "invalid path", body: body, err: ErrInvalidSecretPath, wantStatus: http.StatusBadRequest, wantMessage: MessageBadSecretPath, wantCall: true},
		{name: "metadata cannot be changed", body: `{"payload":"AP8K","metadata":{}}`, wantStatus: http.StatusBadRequest, wantMessage: MessageBadUpdateBody},
		{name: "malformed body", body: body + ` {}`, wantStatus: http.StatusBadRequest, wantMessage: MessageBadUpdateBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, hook := logrustest.NewNullLogger()
			log := logrus.NewEntry(logger)
			updater := &fakeUpdater{err: tc.err, cleanupErr: tc.cleanupErr}
			mux := NewServeMux(
				&fakeVerifier{id: Identity{Username: "test-user"}}, &fakeAuthorizer{}, log,
				Route{Pattern: UpdateSecretPattern, Action: UpdateSecretAction, Handler: &UpdateSecretHandler{Update: updater.Update, Log: log}},
			)
			request := httptest.NewRequest(http.MethodPut, "/api/v1/collections/team/secrets/aws/prod/key", strings.NewReader(tc.body))
			request.Header.Set("Authorization", "Bearer good")
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, request)
			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, tc.wantStatus)
			}
			if updater.called != tc.wantCall {
				t.Fatalf("Update called = %t, want %t", updater.called, tc.wantCall)
			}
			if tc.wantCall && (updater.collection != "team" || updater.path != "aws/prod/key" || !bytes.Equal(updater.payload, []byte{0, 255, 10})) {
				t.Errorf("Update called with collection %q, path %q, payload %v; want %q, %q, %v", updater.collection, updater.path, updater.payload, "team", "aws/prod/key", []byte{0, 255, 10})
			}
			want := map[string]string{}
			if tc.wantStatus != http.StatusOK {
				want["error"] = tc.wantMessage
			} else if tc.wantMessage != "" {
				want["warning"] = tc.wantMessage
			}
			var got map[string]string
			if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("response mismatch (-want +got): %s", diff)
			}
			if audit := hook.LastEntry(); audit == nil || audit.Data["action"] != UpdateSecretAction || audit.Data["secret"] != "aws/prod/key" {
				t.Errorf("unexpected update audit entry: %v", audit)
			}
			var warnings []logrus.Fields
			for _, entry := range hook.AllEntries() {
				if entry.Level == logrus.WarnLevel {
					warnings = append(warnings, entry.Data)
				}
			}
			var wantWarnings []logrus.Fields
			if tc.cleanupErr != nil {
				wantWarnings = []logrus.Fields{{"collection": "team", "secret": "aws/prod/key", "grpc_code": codes.Unknown.String()}}
			}
			if diff := cmp.Diff(wantWarnings, warnings); diff != "" {
				t.Errorf("cleanup warning mismatch (-want +got): %s", diff)
			}
		})
	}
}

type fakeUpdater struct {
	called           bool
	collection, path string
	payload          []byte
	cleanupErr, err  error
}

func (f *fakeUpdater) Update(_ context.Context, collection, path string, request UpdateSecretRequest) (error, error) {
	f.called, f.collection, f.path, f.payload = true, collection, path, request.Payload
	return f.cleanupErr, f.err
}

type fakeUpdaterSAReader struct {
	collection string
	payload    []byte
	err        error
}

func (f *fakeUpdaterSAReader) GetUpdaterSA(_ context.Context, collection string) ([]byte, error) {
	f.collection = collection
	return f.payload, f.err
}

func TestGetUpdaterSAHandlerServeHTTP(t *testing.T) {
	const detail = "private backend detail"
	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantBody   string
	}{
		{name: "success returns base64 credentials", wantStatus: http.StatusOK, wantBody: `{"payload":"ZXhhbXBsZQ=="}`},
		{name: "missing credentials", err: status.Error(codes.NotFound, detail), wantStatus: http.StatusNotFound, wantBody: `{"error":"the secret does not exist"}`},
		{name: "backend denial is sanitized", err: status.Error(codes.PermissionDenied, detail), wantStatus: http.StatusInternalServerError, wantBody: `{"error":"the request could not be completed"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, hook := logrustest.NewNullLogger()
			reader := &fakeUpdaterSAReader{payload: []byte("example"), err: tc.err}
			handler := &GetUpdaterSAHandler{GetUpdaterSA: reader.GetUpdaterSA, Log: logrus.NewEntry(logger)}
			request := httptest.NewRequest(http.MethodGet, "/api/v1/collections/team/updater-service-account", nil)
			request.SetPathValue("collection", "team")
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			if recorder.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", recorder.Code, tc.wantStatus)
			}
			if reader.collection != "team" {
				t.Errorf("collection = %q, want team", reader.collection)
			}
			if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			if diff := cmp.Diff(tc.wantBody+"\n", recorder.Body.String()); diff != "" {
				t.Errorf("unexpected response (-want +got):\n%s", diff)
			}
			for _, entry := range hook.AllEntries() {
				if strings.Contains(fmt.Sprint(entry.Message, entry.Data), detail) {
					t.Error("logs leaked upstream error details")
				}
			}
		})
	}
}

func TestDeleteSecretHandlerServeHTTP(t *testing.T) {
	const detail = "private backend detail"
	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantError  string
	}{
		{name: "success has no body", wantStatus: http.StatusNoContent},
		{name: "invalid target", err: ErrInvalidSecretPath, wantStatus: http.StatusBadRequest, wantError: MessageBadSecretPath},
		{name: "already deleted", err: status.Error(codes.NotFound, detail), wantStatus: http.StatusNotFound, wantError: MessageSecretNotFound},
		{name: "backend permission failure is sanitized", err: status.Error(codes.PermissionDenied, detail), wantStatus: http.StatusInternalServerError, wantError: MessageInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, hook := logrustest.NewNullLogger()
			deleter := &fakeDeleter{err: tc.err}
			handler := &DeleteSecretHandler{Delete: deleter.Delete, Log: logrus.NewEntry(logger)}
			request := httptest.NewRequest(http.MethodDelete, "/api/v1/collections/team/secrets/aws/prod/key", nil)
			request.SetPathValue("collection", "team")
			request.SetPathValue("path", "aws/prod/key")
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body %s", recorder.Code, tc.wantStatus, recorder.Body)
			}
			if deleter.gotCollection != "team" || deleter.gotPath != "aws/prod/key" || deleter.gotContext != request.Context() {
				t.Errorf("Delete did not receive the request context and team/aws/prod/key: %+v", deleter)
			}
			if tc.wantError == "" {
				if recorder.Body.Len() != 0 {
					t.Errorf("unexpected success body: %s", recorder.Body)
				}
				return
			}
			var got ErrorResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Error != tc.wantError {
				t.Errorf("error = %q, want %q", got.Error, tc.wantError)
			}
			for _, entry := range hook.AllEntries() {
				if strings.Contains(fmt.Sprint(entry.Message, entry.Data), detail) {
					t.Error("logs leaked upstream error details")
				}
			}
		})
	}
}

type fakeDeleter struct {
	err                    error
	gotCollection, gotPath string
	gotContext             context.Context
}

func (f *fakeDeleter) Delete(ctx context.Context, collection, path string) error {
	f.gotContext, f.gotCollection, f.gotPath = ctx, collection, path
	return f.err
}

type fakeLister struct {
	names         []string
	err           error
	called        bool
	gotCollection string
	gotContext    context.Context
}

func (f *fakeLister) List(ctx context.Context, collection string) ([]string, error) {
	f.called = true
	f.gotCollection = collection
	f.gotContext = ctx
	return f.names, f.err
}

type fakeDescriber struct {
	description   SecretDescription
	err           error
	called        bool
	gotCollection string
	gotPath       string
}

func (f *fakeDescriber) Describe(_ context.Context, collection, path string) (SecretDescription, error) {
	f.called = true
	f.gotCollection, f.gotPath = collection, path
	return f.description, f.err
}
