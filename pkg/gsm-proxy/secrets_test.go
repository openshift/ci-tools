package gsmproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"go.uber.org/mock/gomock"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"k8s.io/utils/ptr"

	gsmsecrets "github.com/openshift/ci-tools/pkg/gsm-secrets"
)

type fakeGSMServer struct {
	secretmanagerpb.UnimplementedSecretManagerServiceServer
	list       func(context.Context, *secretmanagerpb.ListSecretsRequest) (*secretmanagerpb.ListSecretsResponse, error)
	secret     *secretmanagerpb.Secret
	getError   error
	getRequest *secretmanagerpb.GetSecretRequest

	updateError   error
	updateRequest *secretmanagerpb.UpdateSecretRequest

	deleteError   error
	deleteRequest *secretmanagerpb.DeleteSecretRequest

	addedVersion    *secretmanagerpb.SecretVersion
	addError        error
	addRequest      *secretmanagerpb.AddSecretVersionRequest
	versions        []*secretmanagerpb.SecretVersion
	versionsError   error
	versionsRequest *secretmanagerpb.ListSecretVersionsRequest
	destroyError    error
	destroyRequests []*secretmanagerpb.DestroySecretVersionRequest
}

func (s *fakeGSMServer) ListSecrets(ctx context.Context, request *secretmanagerpb.ListSecretsRequest) (*secretmanagerpb.ListSecretsResponse, error) {
	return s.list(ctx, request)
}

func (s *fakeGSMServer) GetSecret(_ context.Context, request *secretmanagerpb.GetSecretRequest) (*secretmanagerpb.Secret, error) {
	s.getRequest = request
	return s.secret, s.getError
}

func (s *fakeGSMServer) UpdateSecret(_ context.Context, request *secretmanagerpb.UpdateSecretRequest) (*secretmanagerpb.Secret, error) {
	s.updateRequest = request
	return request.GetSecret(), s.updateError
}

func (s *fakeGSMServer) DeleteSecret(_ context.Context, request *secretmanagerpb.DeleteSecretRequest) (*emptypb.Empty, error) {
	s.deleteRequest = request
	return &emptypb.Empty{}, s.deleteError
}

func (s *fakeGSMServer) AddSecretVersion(_ context.Context, request *secretmanagerpb.AddSecretVersionRequest) (*secretmanagerpb.SecretVersion, error) {
	s.addRequest = request
	return s.addedVersion, s.addError
}

func (s *fakeGSMServer) ListSecretVersions(_ context.Context, request *secretmanagerpb.ListSecretVersionsRequest) (*secretmanagerpb.ListSecretVersionsResponse, error) {
	s.versionsRequest = request
	return &secretmanagerpb.ListSecretVersionsResponse{Versions: s.versions}, s.versionsError
}

func (s *fakeGSMServer) DestroySecretVersion(_ context.Context, request *secretmanagerpb.DestroySecretVersionRequest) (*secretmanagerpb.SecretVersion, error) {
	s.destroyRequests = append(s.destroyRequests, request)
	return &secretmanagerpb.SecretVersion{}, s.destroyError
}

func newTestGSMClient(t *testing.T, fake *fakeGSMServer) *GSMClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	secretmanagerpb.RegisterSecretManagerServiceServer(server, fake)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("fake GSM server: %v", err)
		}
	}()
	t.Cleanup(func() { server.Stop(); listener.Close() })
	connection, err := grpc.NewClient("passthrough:///fake-gsm",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	client, err := NewGSMClient(context.Background(), gsmsecrets.Config{ProjectIdString: "test-project"},
		option.WithGRPCConn(connection), option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close GSM client: %v", err)
		}
	})
	return client
}

func TestGSMClientGetUpdaterSA(t *testing.T) {
	for _, tc := range []struct {
		name, collection string
		wantResource     string
		wantPayload      []byte
		upstreamErr      error
		wantCode         codes.Code
	}{
		{name: "reads only the canonical latest version", collection: "psalajova-first-secret", wantResource: "projects/test-project/secrets/psalajova-first-secret__updater-service-account/versions/latest", wantPayload: []byte(`{"type":"service_account"}`)},
		{name: "invalid collection does not reach GSM", collection: "foo__aws", wantCode: codes.Unknown},
		{name: "missing credentials", collection: "team", wantResource: "projects/test-project/secrets/team__updater-service-account/versions/latest", upstreamErr: status.Error(codes.NotFound, "missing"), wantCode: codes.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := gsmsecrets.NewMockSecretManagerClient(gomock.NewController(t))
			if tc.wantResource != "" {
				upstream.EXPECT().AccessSecretVersion(gomock.Any(), &secretmanagerpb.AccessSecretVersionRequest{Name: tc.wantResource}).Return(
					&secretmanagerpb.AccessSecretVersionResponse{Payload: &secretmanagerpb.SecretPayload{Data: tc.wantPayload}}, tc.upstreamErr,
				)
			}
			client := &GSMClient{client: upstream, parent: "projects/test-project"}
			payload, err := client.GetUpdaterSA(context.Background(), tc.collection)
			if got := status.Code(err); got != tc.wantCode {
				t.Errorf("status = %v, want %v (error: %v)", got, tc.wantCode, err)
			}
			if diff := cmp.Diff(tc.wantPayload, payload); diff != "" {
				t.Errorf("unexpected payload (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGSMClientList(t *testing.T) {
	type page struct {
		secretIDs     []string
		nextPageToken string
		err           error
	}
	testCases := []struct {
		name          string
		collection    string
		pages         map[string]page
		cancelContext bool
		want          []string
		wantErr       bool
		wantCode      codes.Code
		wantRequests  int32
	}{
		{
			name:       "sorted paths preserve underscores and encoded names",
			collection: "foo_bar",
			pages: map[string]page{
				"": {secretIDs: []string{"foo_bar__z", "foo_bar__g_1__nested__f_1", "foo_bar__a", "foo_bar__g__--dot--field--uu--name"}},
			},
			want:         []string{"a", "g/--dot--field--uu--name", "g_1/nested/f_1", "z"},
			wantRequests: 1,
		},
		{
			name:       "all pages are consumed",
			collection: "foo",
			pages: map[string]page{
				"":         {secretIDs: []string{"foo__z"}, nextPageToken: "page-two"},
				"page-two": {secretIDs: []string{"foo__a"}},
			},
			want:         []string{"a", "z"},
			wantRequests: 2,
		},
		{
			name:       "only secrets from the exact collection are returned",
			collection: "foo",
			pages: map[string]page{
				"": {secretIDs: []string{
					"foo__a", "foo__g__f",
					"foo-bar__a", "foobar__a", "foo_bar__a", "barfoo__a",
					"bar__foo__f", "Foo__g__f", "other__foo__leak",
				}},
			},
			want:         []string{"a", "g/f"},
			wantRequests: 1,
		},
		{
			name:       "index, updater, and malformed secrets are excluded",
			collection: "foo",
			pages: map[string]page{
				"": {secretIDs: []string{
					"foo____index", "foo__updater-service-account",
					"foo__g__service-account",
					"foo", "no-delimiter", "foo__", "",
				}},
			},
			wantRequests: 1,
			want:         []string{"g/service-account"},
		},
		{
			name:         "first page failure",
			collection:   "foo",
			pages:        map[string]page{"": {err: status.Error(codes.PermissionDenied, "upstream failure")}},
			wantErr:      true,
			wantCode:     codes.PermissionDenied,
			wantRequests: 1,
		},
		{
			name:       "later page failure discards partial results",
			collection: "foo",
			pages: map[string]page{
				"":         {secretIDs: []string{"foo__g__f"}, nextPageToken: "page-two"},
				"page-two": {err: status.Error(codes.PermissionDenied, "upstream failure")},
			},
			wantErr:      true,
			wantCode:     codes.PermissionDenied,
			wantRequests: 2,
		},
		{
			name:         "empty result",
			collection:   "foo",
			pages:        map[string]page{"": {}},
			wantRequests: 1,
		},
		{
			name:          "cancelled context",
			collection:    "foo",
			pages:         map[string]page{"": {}},
			cancelContext: true,
			wantErr:       true,
			wantCode:      codes.Canceled,
		},
		{
			name:    "empty collection is rejected",
			wantErr: true,
		},
		{
			name:       "uppercase collection is rejected",
			collection: "Foo",
			wantErr:    true,
		},
		{
			name:       "filter injection is rejected",
			collection: `foo" OR name:*`,
			wantErr:    true,
		},
		{
			name:       "collection containing the secret delimiter is rejected",
			collection: "foo__bar",
			wantErr:    true,
		},
		{
			name:       "collection containing a slash is rejected",
			collection: "foo/bar",
			wantErr:    true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			client := newTestGSMClient(t, &fakeGSMServer{list: func(_ context.Context, req *secretmanagerpb.ListSecretsRequest) (*secretmanagerpb.ListSecretsResponse, error) {
				requests.Add(1)
				if req.Parent != "projects/test-project" || req.Filter != fmt.Sprintf("name:%q", tc.collection+"__") {
					t.Errorf("request parent/filter = %q / %q", req.Parent, req.Filter)
				}
				page, ok := tc.pages[req.PageToken]
				if !ok {
					return nil, status.Error(codes.InvalidArgument, "unexpected page token")
				}
				if page.err != nil {
					return nil, page.err
				}
				// Deliberately ignore Google's filter to exercise the local access boundary.
				response := &secretmanagerpb.ListSecretsResponse{NextPageToken: page.nextPageToken}
				for _, secretID := range page.secretIDs {
					response.Secrets = append(response.Secrets, &secretmanagerpb.Secret{
						Name: "projects/test-project/secrets/" + secretID,
					})
				}
				return response, nil
			}})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelContext {
				cancel()
			}
			got, err := client.List(ctx, tc.collection)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error = %t", err, tc.wantErr)
			}
			if tc.wantErr && got != nil {
				t.Fatalf("names = %v, want nil names on error", got)
			}
			if tc.wantCode != codes.OK && status.Code(err) != tc.wantCode {
				t.Errorf("error status = %v, want %v", status.Code(err), tc.wantCode)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("names mismatch (-want +got): %s", diff)
			}
			if got := requests.Load(); got != tc.wantRequests {
				t.Errorf("page fetch count = %d, want %d", got, tc.wantRequests)
			}
		})
	}
}

func TestGSMClientDescribe(t *testing.T) {
	const passwordSecret = "projects/test-project/secrets/team__aws__prod__password"
	created := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	testCases := []struct {
		name        string
		path        string
		secret      *secretmanagerpb.Secret
		getErr      error
		want        SecretDescription
		wantErr     error
		wantCode    codes.Code
		wantRequest string
	}{
		{
			name: "only the supported metadata is returned",
			path: "aws/prod/password",
			secret: &secretmanagerpb.Secret{
				Name:        "projects/test-project/secrets/team__aws__prod__password",
				CreateTime:  timestamppb.New(created),
				Etag:        "etag-1",
				Labels:      map[string]string{"jira-project": "dptp", "extra": "ignored"},
				Annotations: map[string]string{"rotation-instructions": "rotate yearly", "request-information": "ticket-123", "extra": "ignored"},
			},
			want: SecretDescription{
				CreateTime: &created,
				Metadata:   SecretMetadata{JiraProject: "dptp", RotationInstructions: "rotate yearly", RequestInformation: "ticket-123"},
			},
			wantRequest: passwordSecret,
		},
		{
			name:        "secret without metadata returns an empty description",
			path:        "aws/prod/password",
			secret:      &secretmanagerpb.Secret{},
			wantRequest: passwordSecret,
		},
		{
			name:    "malformed path makes no Google call",
			path:    "aws//password",
			wantErr: ErrInvalidSecretPath,
		},
		{
			name:    "path without a group makes no Google call",
			path:    "updater-service-account",
			wantErr: ErrInvalidSecretPath,
		},
		{
			name:    "field containing the delimiter makes no Google call",
			path:    "aws/__index",
			wantErr: ErrInvalidSecretPath,
		},
		{
			name:    "reserved updater service account secret makes no Google call",
			path:    "aws/updater-service-account",
			wantErr: ErrInvalidSecretPath,
		},
		{
			name:        "Google NotFound status is preserved",
			path:        "aws/prod/password",
			getErr:      status.Error(codes.NotFound, "not found"),
			wantCode:    codes.NotFound,
			wantRequest: passwordSecret,
		},
		{
			name:        "Google PermissionDenied status is preserved",
			path:        "aws/prod/password",
			getErr:      status.Error(codes.PermissionDenied, "denied"),
			wantCode:    codes.PermissionDenied,
			wantRequest: passwordSecret,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &fakeGSMServer{secret: tc.secret, getError: tc.getErr}
			client := newTestGSMClient(t, upstream)

			got, err := client.Describe(context.Background(), "team", tc.path)

			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("error = %v, want %v", err, tc.wantErr)
				}
			case tc.wantCode != codes.OK:
				if status.Code(err) != tc.wantCode {
					t.Errorf("error code = %v, want %v (error: %v)", status.Code(err), tc.wantCode, err)
				}
			case err != nil:
				t.Errorf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("description mismatch (-want +got): %s", diff)
			}
			var gotRequest string
			if upstream.getRequest != nil {
				gotRequest = upstream.getRequest.Name
			}
			if gotRequest != tc.wantRequest {
				t.Errorf("Google request = %q, want %q", gotRequest, tc.wantRequest)
			}
		})
	}
}

func TestGSMClientCreate(t *testing.T) {
	const parent = "projects/test-project"
	const id = "team__aws__prod__password"
	const name = parent + "/secrets/" + id
	const path = "aws/prod/password"
	payload := []byte{0, 255, 10}
	metadata := SecretMetadata{JiraProject: "dptp", RotationInstructions: "rotate yearly", RequestInformation: "ticket-123"}
	jiraOnly := SecretMetadata{JiraProject: "dptp"}
	versionErr := status.Error(codes.Unavailable, "initial version failed")
	for _, tc := range []struct {
		name           string
		request        CreateSecretRequest
		annotations    map[string]string
		wantCreateCall bool
		createErr      error
		versionErr     error
		wantErr        error
		wantCode       codes.Code
	}{
		{
			name:           "creates a nested secret with metadata and a binary initial version",
			request:        CreateSecretRequest{Path: path, Payload: payload, Metadata: metadata},
			annotations:    map[string]string{"rotation-instructions": "rotate yearly", "request-information": "ticket-123"},
			wantCreateCall: true,
		},
		{name: "accepts only the Jira project and a 64 KiB payload", request: CreateSecretRequest{Path: path, Payload: make([]byte, 64<<10), Metadata: jiraOnly}, wantCreateCall: true},
		{name: "rejects invalid path", request: CreateSecretRequest{Path: "aws//key", Payload: payload}, wantErr: ErrInvalidSecretPath},
		{name: "rejects reserved secret", request: CreateSecretRequest{Path: "aws/updater-service-account", Payload: payload}, wantErr: ErrInvalidSecretPath},
		{name: "rejects missing payload", request: CreateSecretRequest{Path: path}, wantErr: ErrInvalidSecretPayload},
		{name: "rejects oversized payload", request: CreateSecretRequest{Path: path, Payload: make([]byte, (64<<10)+1)}, wantErr: ErrInvalidSecretPayload},
		{name: "rejects missing Jira project", request: CreateSecretRequest{Path: path, Payload: payload}, wantErr: ErrInvalidSecretMetadata},
		{name: "rejects invalid Jira label", request: CreateSecretRequest{Path: path, Payload: payload, Metadata: SecretMetadata{JiraProject: "INVALID"}}, wantErr: ErrInvalidSecretMetadata},
		{name: "counts annotation bytes including keys", request: CreateSecretRequest{Path: path, Payload: payload, Metadata: SecretMetadata{JiraProject: "dptp", RotationInstructions: strings.Repeat("é", (16<<10-len(rotationInstructionsAnnotation))/2+1)}}, wantErr: ErrInvalidSecretMetadata},
		{name: "does not mutate an existing secret", request: CreateSecretRequest{Path: path, Payload: payload, Metadata: jiraOnly}, wantCreateCall: true, createErr: status.Error(codes.AlreadyExists, "exists"), wantCode: codes.AlreadyExists},
		{name: "does not add a version if create fails", request: CreateSecretRequest{Path: path, Payload: payload, Metadata: jiraOnly}, wantCreateCall: true, createErr: status.Error(codes.PermissionDenied, "denied"), wantCode: codes.PermissionDenied},
		{name: "keeps the secret if adding the first version fails", request: CreateSecretRequest{Path: path, Payload: payload, Metadata: jiraOnly}, wantCreateCall: true, versionErr: versionErr, wantErr: errInitialVersionWrite, wantCode: codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := gsmsecrets.NewMockSecretManagerClient(gomock.NewController(t))
			client := &GSMClient{client: upstream, parent: parent}
			if tc.wantCreateCall {
				annotations := tc.annotations
				if annotations == nil {
					annotations = map[string]string{}
				}
				create := upstream.EXPECT().CreateSecret(gomock.Any(), &secretmanagerpb.CreateSecretRequest{
					Parent:   parent,
					SecretId: id,
					Secret: &secretmanagerpb.Secret{
						Labels:      map[string]string{"jira-project": "dptp"},
						Annotations: annotations,
						Replication: &secretmanagerpb.Replication{
							Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}},
						},
					},
				}).Return(&secretmanagerpb.Secret{}, tc.createErr)
				if tc.createErr == nil {
					upstream.EXPECT().AddSecretVersion(gomock.Any(), &secretmanagerpb.AddSecretVersionRequest{
						Parent:  name,
						Payload: &secretmanagerpb.SecretPayload{Data: tc.request.Payload},
					}).After(create).Return(nil, tc.versionErr)
				}
			}
			err := client.Create(context.Background(), "team", tc.request)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("error = %v, want %v", err, tc.wantErr)
				}
				if tc.wantCode == codes.OK {
					return
				}
			}
			if got := status.Code(err); got != tc.wantCode {
				t.Errorf("error code = %v, want %v (error: %v)", got, tc.wantCode, err)
			}
		})
	}
}

func TestGSMClientUpdateMetadata(t *testing.T) {
	const name = "projects/test-project/secrets/team__aws__prod__key"
	for _, tc := range []struct {
		name       string
		path       string
		request    UpdateSecretMetadataRequest
		getErr     error
		updateErr  error
		noEtag     bool
		wantErr    error
		wantCode   codes.Code
		wantGet    bool
		wantUpdate map[string]string
		wantLabels map[string]string
	}{
		{name: "change Jira project only", request: UpdateSecretMetadataRequest{JiraProject: ptr.To("other-project")}, wantGet: true, wantLabels: map[string]string{jiraProjectLabel: "other-project", "other": "keep"}},
		{name: "change Jira project and clear an annotation", request: UpdateSecretMetadataRequest{JiraProject: ptr.To("other-project"), RequestInformation: ptr.To("")}, wantGet: true, wantLabels: map[string]string{jiraProjectLabel: "other-project", "other": "keep"}, wantUpdate: map[string]string{rotationInstructionsAnnotation: "old", "other": "keep"}},
		{name: "cannot clear Jira project", request: UpdateSecretMetadataRequest{JiraProject: ptr.To("")}, wantErr: ErrInvalidSecretMetadata},
		{name: "cannot unset Jira project with none", request: UpdateSecretMetadataRequest{JiraProject: ptr.To("none")}, wantErr: ErrInvalidSecretMetadata},
		{name: "invalid Jira label rejects the entire patch", request: UpdateSecretMetadataRequest{JiraProject: ptr.To("bad project"), RequestInformation: ptr.To("new")}, wantErr: ErrInvalidSecretMetadata},
		{name: "change rotation only", request: UpdateSecretMetadataRequest{RotationInstructions: ptr.To("new")}, wantGet: true, wantUpdate: map[string]string{rotationInstructionsAnnotation: "new", requestInformationAnnotation: "ticket", "other": "keep"}},
		{name: "clear request and leave rotation", request: UpdateSecretMetadataRequest{RequestInformation: ptr.To("")}, wantGet: true, wantUpdate: map[string]string{rotationInstructionsAnnotation: "old", "other": "keep"}},
		{name: "change both", request: UpdateSecretMetadataRequest{RotationInstructions: ptr.To("new"), RequestInformation: ptr.To("new ticket")}, wantGet: true, wantUpdate: map[string]string{rotationInstructionsAnnotation: "new", requestInformationAnnotation: "new ticket", "other": "keep"}},
		{name: "empty patch", wantErr: ErrInvalidSecretMetadata},
		{name: "reserved path", path: "aws/updater-service-account", request: UpdateSecretMetadataRequest{RequestInformation: ptr.To("new")}, wantErr: ErrInvalidSecretPath},
		{name: "combined annotations over limit", request: UpdateSecretMetadataRequest{RequestInformation: ptr.To(strings.Repeat("é", 8<<10))}, wantGet: true, wantErr: ErrInvalidSecretMetadata},
		{name: "missing secret", request: UpdateSecretMetadataRequest{RequestInformation: ptr.To("new")}, getErr: status.Error(codes.NotFound, "missing"), wantGet: true, wantCode: codes.NotFound},
		{name: "missing etag prevents unguarded write", request: UpdateSecretMetadataRequest{RequestInformation: ptr.To("new")}, noEtag: true, wantGet: true, wantCode: codes.Unknown},
		{name: "concurrent edit prevents overwrite", request: UpdateSecretMetadataRequest{RequestInformation: ptr.To("")}, updateErr: status.Error(codes.FailedPrecondition, "etag mismatch"), wantGet: true, wantCode: codes.FailedPrecondition, wantUpdate: map[string]string{rotationInstructionsAnnotation: "old", "other": "keep"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secret := &secretmanagerpb.Secret{Etag: "etag-1", Labels: map[string]string{jiraProjectLabel: "dptp", "other": "keep"}, Annotations: map[string]string{rotationInstructionsAnnotation: "old", requestInformationAnnotation: "ticket", "other": "keep"}}
			if tc.noEtag {
				secret.Etag = ""
			}
			fake := &fakeGSMServer{secret: secret, getError: tc.getErr, updateError: tc.updateErr}
			client := newTestGSMClient(t, fake)
			path := tc.path
			if path == "" {
				path = "aws/prod/key"
			}
			err := client.UpdateMetadata(context.Background(), "team", path, tc.request)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
			} else if status.Code(err) != tc.wantCode {
				t.Fatalf("error = %v, want code %v", err, tc.wantCode)
			}
			if (fake.getRequest != nil) != tc.wantGet || (tc.wantGet && fake.getRequest.GetName() != name) {
				t.Errorf("unexpected get request: %v", fake.getRequest)
			}
			update := fake.updateRequest
			if (update == nil) != (tc.wantUpdate == nil && tc.wantLabels == nil) {
				t.Fatalf("unexpected update request: %v", update)
			}
			if update == nil {
				return
			}
			if diff := cmp.Diff(tc.wantUpdate, update.GetSecret().GetAnnotations()); diff != "" {
				t.Errorf("annotations mismatch (-want +got): %s", diff)
			}
			if diff := cmp.Diff(tc.wantLabels, update.GetSecret().GetLabels()); diff != "" {
				t.Errorf("labels mismatch (-want +got): %s", diff)
			}
			var wantMask []string
			if tc.wantLabels != nil {
				wantMask = append(wantMask, "labels")
			}
			if tc.wantUpdate != nil {
				wantMask = append(wantMask, "annotations")
			}
			if diff := cmp.Diff(wantMask, update.GetUpdateMask().GetPaths()); diff != "" {
				t.Errorf("field mask mismatch (-want +got): %s", diff)
			}
			if updated := update.GetSecret(); updated.GetName() != name || updated.GetEtag() != "etag-1" {
				t.Errorf("unexpected update target: %v", updated)
			}
		})
	}
}

func TestGSMClientUpdate(t *testing.T) {
	const parent = "projects/test-project/secrets/team__aws__key"
	const versionPrefix = "projects/123/secrets/team__aws__key/versions/"
	created := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	v1 := &secretmanagerpb.SecretVersion{Name: versionPrefix + "1", Etag: "etag1", State: secretmanagerpb.SecretVersion_ENABLED, CreateTime: timestamppb.New(created.Add(-3 * time.Second))}
	v2 := &secretmanagerpb.SecretVersion{Name: versionPrefix + "2", Etag: "etag2", State: secretmanagerpb.SecretVersion_ENABLED, CreateTime: timestamppb.New(created.Add(-2 * time.Second))}
	v9 := &secretmanagerpb.SecretVersion{Name: versionPrefix + "9", Etag: "etag9", State: secretmanagerpb.SecretVersion_ENABLED, CreateTime: timestamppb.New(created.Add(-time.Second))}
	v10 := &secretmanagerpb.SecretVersion{Name: versionPrefix + "10", State: secretmanagerpb.SecretVersion_ENABLED, CreateTime: timestamppb.New(created)}
	newer := &secretmanagerpb.SecretVersion{Name: versionPrefix + "11", State: secretmanagerpb.SecretVersion_ENABLED, CreateTime: timestamppb.New(created.Add(time.Second))}
	recreated := &secretmanagerpb.SecretVersion{Name: versionPrefix + "3", State: secretmanagerpb.SecretVersion_ENABLED, CreateTime: timestamppb.New(created.Add(time.Minute))}
	disabled := &secretmanagerpb.SecretVersion{Name: versionPrefix + "8", State: secretmanagerpb.SecretVersion_DISABLED, CreateTime: timestamppb.New(created.Add(-time.Second))}
	noEtag := &secretmanagerpb.SecretVersion{Name: versionPrefix + "5", State: secretmanagerpb.SecretVersion_ENABLED, CreateTime: timestamppb.New(created.Add(-4 * time.Second))}
	unparsable := &secretmanagerpb.SecretVersion{Name: versionPrefix + "latest", State: secretmanagerpb.SecretVersion_ENABLED, CreateTime: timestamppb.New(created.Add(-time.Second))}
	malformedAdded := &secretmanagerpb.SecretVersion{Name: "projects/123/secrets/team__aws__key", State: secretmanagerpb.SecretVersion_ENABLED, CreateTime: timestamppb.New(created)}
	payload := []byte{0, 255, 10}
	for _, tc := range []struct {
		name        string
		path        string
		payload     []byte
		added       *secretmanagerpb.SecretVersion
		versions    []*secretmanagerpb.SecretVersion
		addErr      error
		listErr     error
		destroyErr  error
		wantErr     error
		wantCode    codes.Code
		wantCleanup bool
		wantDestroy []string
	}{
		{name: "keeps the newest predecessor and never destroys concurrent versions", path: "aws/key", payload: payload, versions: []*secretmanagerpb.SecretVersion{v2, newer, disabled, v9, recreated, v10, v1}, wantDestroy: []string{v2.Name + ":etag2", v1.Name + ":etag1"}},
		{name: "keeps the only previous version", path: "aws/key", payload: payload, versions: []*secretmanagerpb.SecretVersion{v1, v10}},
		{name: "list failure is reported after successful write", path: "aws/key", payload: payload, listErr: status.Error(codes.PermissionDenied, "list failed"), wantCleanup: true},
		{name: "destroy failure is reported after successful write", path: "aws/key", payload: payload, versions: []*secretmanagerpb.SecretVersion{v1, v2}, destroyErr: status.Error(codes.PermissionDenied, "destroy failed"), wantCleanup: true, wantDestroy: []string{v1.Name + ":etag1"}},
		{name: "listed version without an etag is not destroyed", path: "aws/key", payload: payload, versions: []*secretmanagerpb.SecretVersion{v9, noEtag}, wantCleanup: true},
		{name: "unparsable listed version stops cleanup", path: "aws/key", payload: payload, versions: []*secretmanagerpb.SecretVersion{v1, unparsable, v9}, wantCleanup: true},
		{name: "unidentifiable new version stops cleanup", path: "aws/key", payload: payload, added: malformedAdded, wantCleanup: true},
		{name: "missing secret is not created or pruned", path: "aws/key", payload: payload, addErr: status.Error(codes.NotFound, "missing"), wantCode: codes.NotFound},
		{name: "rejects reserved path without a write", path: "aws/updater-service-account", payload: payload, wantErr: ErrInvalidSecretPath},
		{name: "rejects empty payload without a write", path: "aws/key", wantErr: ErrInvalidSecretPayload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			added := v10
			if tc.added != nil {
				added = tc.added
			}
			upstream := &fakeGSMServer{addedVersion: added, addError: tc.addErr, versions: tc.versions, versionsError: tc.listErr, destroyError: tc.destroyErr}
			client := newTestGSMClient(t, upstream)
			cleanupErr, err := client.Update(context.Background(), "team", tc.path, UpdateSecretRequest{Payload: tc.payload})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || upstream.addRequest != nil {
					t.Errorf("error = %v, want %v without a write", err, tc.wantErr)
				}
			} else {
				if status.Code(err) != tc.wantCode {
					t.Errorf("update status = %v, want %v", status.Code(err), tc.wantCode)
				}
				if upstream.addRequest.GetParent() != parent || !bytes.Equal(upstream.addRequest.GetPayload().GetData(), tc.payload) {
					t.Error("unexpected version write request")
				}
			}
			if err != nil || tc.added != nil {
				if upstream.versionsRequest != nil {
					t.Error("listed versions without an identified new version")
				}
			} else if upstream.versionsRequest.GetParent() != parent || upstream.versionsRequest.GetFilter() != "state:ENABLED" {
				t.Error("unexpected version list request")
			}
			if (cleanupErr != nil) != tc.wantCleanup {
				t.Errorf("cleanup error = %v, want error = %t", cleanupErr, tc.wantCleanup)
			}
			var destroyed []string
			for _, request := range upstream.destroyRequests {
				destroyed = append(destroyed, request.GetName()+":"+request.GetEtag())
			}
			if diff := cmp.Diff(tc.wantDestroy, destroyed); diff != "" {
				t.Errorf("destroyed versions mismatch (-want +got): %s", diff)
			}
		})
	}
}

func TestGSMClientDelete(t *testing.T) {
	const passwordSecret = "projects/test-project/secrets/team__aws__prod__password"
	testCases := []struct {
		name        string
		path        string
		deleteErr   error
		wantErr     error
		wantCode    codes.Code
		wantRequest string
	}{
		{
			name:        "nested secret is deleted",
			path:        "aws/prod/password",
			wantRequest: passwordSecret,
		},
		{
			name:        "CLI-created group ending with a hyphen is deleted",
			path:        "aws-/key",
			wantRequest: "projects/test-project/secrets/team__aws-__key",
		},
		{
			name:    "malformed path makes no Google call",
			path:    "aws//password",
			wantErr: ErrInvalidSecretPath,
		},
		{
			name:    "reserved updater service account secret makes no Google call",
			path:    "aws/updater-service-account",
			wantErr: ErrInvalidSecretPath,
		},
		{
			name:        "Google NotFound status is preserved",
			path:        "aws/prod/password",
			deleteErr:   status.Error(codes.NotFound, "not found"),
			wantCode:    codes.NotFound,
			wantRequest: passwordSecret,
		},
		{
			name:        "Google PermissionDenied status is preserved",
			path:        "aws/prod/password",
			deleteErr:   status.Error(codes.PermissionDenied, "denied"),
			wantCode:    codes.PermissionDenied,
			wantRequest: passwordSecret,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &fakeGSMServer{deleteError: tc.deleteErr}
			client := newTestGSMClient(t, upstream)

			err := client.Delete(context.Background(), "team", tc.path)

			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("error = %v, want %v", err, tc.wantErr)
				}
			case tc.wantCode != codes.OK:
				if status.Code(err) != tc.wantCode {
					t.Errorf("error code = %v, want %v (error: %v)", status.Code(err), tc.wantCode, err)
				}
			case err != nil:
				t.Errorf("unexpected error: %v", err)
			}
			var gotRequest string
			if upstream.deleteRequest != nil {
				gotRequest = upstream.deleteRequest.Name
			}
			if gotRequest != tc.wantRequest {
				t.Errorf("Google request = %q, want %q", gotRequest, tc.wantRequest)
			}
		})
	}
}
