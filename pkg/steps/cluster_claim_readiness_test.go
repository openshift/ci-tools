package steps

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

const (
	claimProbeAPIHost      = "api.example.test"
	claimProbeOAuthHost    = "oauth.apps.example.test"
	claimProbeTokenPayload = "ci-tools-unit-test-token"
	claimProbeToken        = "sha256~" + claimProbeTokenPayload
)

type claimProbeHTTPResponse struct {
	host          string
	path          string
	method        string
	authorization string
	status        int
	body          string
	location      string
	err           error
}

type claimProbeHTTPTransport struct {
	t         *testing.T
	responses []claimProbeHTTPResponse
}

func (f *claimProbeHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if len(f.responses) == 0 {
		f.t.Error("unexpected readiness request")
		return nil, errors.New("unexpected readiness request")
	}
	want := f.responses[0]
	f.responses = f.responses[1:]
	if req.URL.Scheme != "https" || req.URL.Host != want.host || req.URL.Path != want.path || req.Method != want.method {
		f.t.Errorf("unexpected readiness request: %s %s %s", req.Method, req.URL.Host, req.URL.Path)
	}
	if want.path == "/oauth/authorize" {
		username, password, ok := req.BasicAuth()
		query := req.URL.Query()
		if !ok || username != "kubeadmin" || password != "test-password" || req.Header.Get("X-CSRF-Token") == "" ||
			query.Get("client_id") != "openshift-challenging-client" || query.Get("response_type") != "token" ||
			query.Get("redirect_uri") != "https://"+claimProbeOAuthHost+"/oauth/token/implicit" {
			f.t.Error("expected kubeadmin OAuth challenge request to the verified origin")
		}
	} else if req.Header.Get("Authorization") != want.authorization {
		f.t.Error("request did not carry the expected authentication")
	}
	if want.err != nil {
		return nil, want.err
	}
	resp := &http.Response{
		StatusCode: want.status,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(want.body)),
		Request:    req,
	}
	if want.location != "" {
		resp.Header.Set("Location", want.location)
	}
	return resp, nil
}

func TestOpenshiftClaimProbeCheckClusterAPIs(t *testing.T) {
	const route = "/apis/route.openshift.io/v1/namespaces/openshift-authentication/routes/oauth-openshift"
	const users = "/apis/user.openshift.io/v1/users"
	const discovery = "/.well-known/oauth-authorization-server"
	cases := []struct {
		name      string
		strictErr string
		failureAt int
		status    int
		body      string
		wireErr   error
		wantCA    string
	}{
		{name: "ready API, live aggregations, matching issuer and published CA", failureAt: -1, wantCA: "oauth-ca"},
		{name: "core API EOF", failureAt: 0, wireErr: io.EOF, strictErr: "checking kubeconfig API /readyz: EOF"},
		{name: "OAuth route unavailable", failureAt: 1, status: http.StatusServiceUnavailable, strictErr: "getting OpenShift OAuth route: unexpected HTTP status 503"},
		{name: "OAuth route missing", failureAt: 1, status: http.StatusNotFound, strictErr: "getting OpenShift OAuth route: unexpected HTTP status 404"},
		{name: "Users aggregation unavailable", failureAt: 2, status: http.StatusServiceUnavailable, strictErr: "listing OpenShift Users: unexpected HTTP status 503"},
		{name: "Users response is not a real list", failureAt: 2, status: http.StatusOK, body: `{}`, strictErr: "listing OpenShift Users: response is not a UserList"},
		{name: "issuer points to another host", failureAt: 3, status: http.StatusOK,
			body:      `{"issuer":"https://unexpected.example.test"}`,
			strictErr: "validating OpenShift OAuth discovery: HTTPS issuer does not match the oauth-openshift route"},
		{name: "issuer uses HTTP", failureAt: 3, status: http.StatusOK,
			body:      `{"issuer":"http://oauth.apps.example.test"}`,
			strictErr: "validating OpenShift OAuth discovery: HTTPS issuer does not match the oauth-openshift route"},
		{name: "authorization would use a different origin", failureAt: 3, status: http.StatusOK,
			body:      `{"issuer":"https://oauth.apps.example.test","authorization_endpoint":"https://unexpected.example.test/oauth/authorize"}`,
			strictErr: "validating OpenShift OAuth discovery: authorization endpoint does not match the OAuth issuer"},
		{name: "OAuth uses other trusted roots if no CA is published", failureAt: 4, status: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			all := []claimProbeHTTPResponse{
				{host: claimProbeAPIHost, path: "/readyz", method: http.MethodGet, status: http.StatusOK},
				{host: claimProbeAPIHost, path: route, method: http.MethodGet, status: http.StatusOK,
					body: `{"metadata":{"name":"oauth-openshift","namespace":"openshift-authentication"},"spec":{"host":"oauth.apps.example.test"}}`},
				{host: claimProbeAPIHost, path: users, method: http.MethodGet, status: http.StatusOK, body: `{"kind":"UserList","items":[]}`},
				{host: claimProbeAPIHost, path: discovery, method: http.MethodGet, status: http.StatusOK,
					body: `{"issuer":"https://oauth.apps.example.test","authorization_endpoint":"https://oauth.apps.example.test/oauth/authorize"}`},
				{host: claimProbeAPIHost, path: oauthServingCAPath, method: http.MethodGet, status: http.StatusOK, body: `{"data":{"ca-bundle.crt":"oauth-ca"}}`},
			}
			if tc.failureAt >= 0 {
				all = all[:tc.failureAt+1]
				all[tc.failureAt].status, all[tc.failureAt].body, all[tc.failureAt].err = tc.status, tc.body, tc.wireErr
			}
			transport := &claimProbeHTTPTransport{t: t, responses: all}
			probe := openshiftClaimProbe{apiOrigin: "https://" + claimProbeAPIHost, apiClient: newClaimProbeClient(transport)}
			issuer, ca, err := probe.checkClusterAPIs(context.Background())
			if diff := cmp.Diff(tc.strictErr, probeErrorString(err)); diff != "" {
				t.Errorf("unexpected readiness error (-want +got):\n%s", diff)
			}
			if tc.strictErr == "" && issuer != "https://"+claimProbeOAuthHost {
				t.Errorf("unexpected issuer %q", issuer)
			}
			if string(ca) != tc.wantCA {
				t.Errorf("unexpected CA %q", ca)
			}
			if len(transport.responses) != 0 {
				t.Errorf("%d expected API probes did not run", len(transport.responses))
			}
		})
	}
}

func TestOpenshiftClaimProbeCheckOAuth(t *testing.T) {
	const expectedCallback = "https://" + claimProbeOAuthHost + "/oauth/token/implicit"
	const identityPath = "/apis/user.openshift.io/v1/users/~"
	// OpenShift addresses OAuthAccessTokens by the hash of the token payload.
	digest := sha256.Sum256([]byte(claimProbeTokenPayload))
	revokePath := "/apis/oauth.openshift.io/v1/oauthaccesstokens/sha256~" + base64.RawURLEncoding.EncodeToString(digest[:])
	cases := []struct {
		name           string
		healthStatus   int
		loginStatus    int
		location       string
		identityStatus int
		user           string
		revokeStatus   int
		wantErr        string
	}{
		{name: "health, login, identity and revocation", healthStatus: 200, loginStatus: 302, location: expectedCallback + "#access_token=" + claimProbeToken,
			identityStatus: 200, user: "kube:admin", revokeStatus: 200},
		{name: "health redirect is not followed", healthStatus: 302, location: "https://unexpected.example.test", wantErr: "checking OpenShift OAuth /healthz: unexpected HTTP status 302"},
		{name: "invalid password", healthStatus: 200, loginStatus: 401, wantErr: "authenticating kubeadmin with OpenShift OAuth: unexpected HTTP status 401"},
		{name: "authorization redirect to another origin is not followed", healthStatus: 200, loginStatus: 302,
			location: "https://unexpected.example.test/oauth/token/implicit#access_token=" + claimProbeToken, wantErr: "authenticating kubeadmin with OpenShift OAuth: unexpected OpenShift OAuth token redirect"},
		{name: "malformed redirect does not expose its token", healthStatus: 200, loginStatus: 302,
			location: "https://[malformed/#access_token=" + claimProbeToken, wantErr: "authenticating kubeadmin with OpenShift OAuth: HTTP request failed"},
		{name: "redirect without issued token", healthStatus: 200, loginStatus: 302,
			location: expectedCallback + "#error=access_denied", wantErr: "authenticating kubeadmin with OpenShift OAuth: OpenShift OAuth did not return an access token"},
		{name: "unexpected identity still revoked", healthStatus: 200, loginStatus: 302, location: expectedCallback + "#access_token=" + claimProbeToken,
			identityStatus: 200, user: "system:admin", revokeStatus: 200, wantErr: "checking kubeadmin OAuth token identity: expected kube:admin"},
		{name: "expired or unusable token still revoked", healthStatus: 200, loginStatus: 302, location: expectedCallback + "#access_token=" + claimProbeToken,
			identityStatus: 401, revokeStatus: 200, wantErr: "checking kubeadmin OAuth token identity: unexpected HTTP status 401"},
		{name: "missing revocation endpoint prevents handoff even for kubeadmin", healthStatus: 200, loginStatus: 302, location: expectedCallback + "#access_token=" + claimProbeToken,
			identityStatus: 200, user: "kube:admin", revokeStatus: 404, wantErr: "revoking kubeadmin probe token\nunexpected HTTP status 404"},
		{name: "failure to revoke prevents handoff", healthStatus: 200, loginStatus: 302, location: expectedCallback + "#access_token=" + claimProbeToken,
			identityStatus: 200, user: "kube:admin", revokeStatus: 503, wantErr: "revoking kubeadmin probe token\nunexpected HTTP status 503"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &claimProbeHTTPTransport{
				t:         t,
				responses: []claimProbeHTTPResponse{{host: claimProbeOAuthHost, path: "/healthz", method: http.MethodGet, status: tc.healthStatus}},
			}
			if tc.healthStatus == http.StatusFound {
				transport.responses[0].location = tc.location
			}
			if tc.loginStatus != 0 {
				transport.responses = append(transport.responses, claimProbeHTTPResponse{host: claimProbeOAuthHost, path: "/oauth/authorize", method: http.MethodGet,
					status: tc.loginStatus, location: tc.location, body: "secret content " + claimProbeToken + " test-password"})
			}
			if tc.identityStatus != 0 {
				transport.responses = append(transport.responses, claimProbeHTTPResponse{host: claimProbeAPIHost, path: identityPath, method: http.MethodGet,
					status: tc.identityStatus, authorization: "Bearer " + claimProbeToken, body: `{"metadata":{"name":"` + tc.user + `"}}`})
			}
			if tc.revokeStatus != 0 {
				transport.responses = append(transport.responses, claimProbeHTTPResponse{host: claimProbeAPIHost, path: revokePath, method: http.MethodDelete, status: tc.revokeStatus})
			}
			probe := openshiftClaimProbe{
				apiOrigin: "https://" + claimProbeAPIHost, apiClient: newClaimProbeClient(transport),
				tokenClient: newClaimProbeClient(transport), password: "test-password",
			}
			err := probe.checkOAuth(context.Background(), newClaimProbeClient(transport), "https://"+claimProbeOAuthHost)
			if diff := cmp.Diff(tc.wantErr, probeErrorString(err)); diff != "" {
				t.Errorf("unexpected OAuth probe error (-want +got):\n%s", diff)
			}
			if len(transport.responses) != 0 {
				t.Errorf("%d expected OAuth probes did not run", len(transport.responses))
			}
		})
	}
}

func probeErrorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
