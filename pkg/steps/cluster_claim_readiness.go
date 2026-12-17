package steps

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	routev1 "github.com/openshift/api/route/v1"
	userv1 "github.com/openshift/api/user/v1"
	"github.com/openshift/library-go/pkg/oauth/oauthdiscovery"
)

const (
	// claimRequestTimeout caps each remote API or OAuth request.
	claimRequestTimeout = 5 * time.Second
	// claimReadinessPollInterval spaces checks while a claim resumes.
	claimReadinessPollInterval = 5 * time.Second
	// claimReadinessTimeout caps the OpenShift checks after Hive reports running.
	claimReadinessTimeout = 2 * time.Minute
	// oauthServingCAPath locates the public trust bundle published by OpenShift's authentication operator.
	oauthServingCAPath = "/api/v1/namespaces/openshift-config-managed/configmaps/oauth-serving-cert"
)

var (
	// errClaimReadinessConfig marks credentials that cannot be used to construct a probe.
	errClaimReadinessConfig = errors.New("invalid cluster claim credentials")
	// errProbeTokenRevocation stops polling before another token can be minted.
	errProbeTokenRevocation = errors.New("revoking kubeadmin probe token")
)

// openshiftClaimProbe uses the Hive admin identity for the health checks and a
// separate certificate-free transport for checking the probe token.
type openshiftClaimProbe struct {
	apiOrigin   string
	apiClient   *http.Client
	tokenClient *http.Client
	apiCA       []byte
	password    string
}

// verifyOpenShiftClaimReadiness polls live APIs and kubeadmin login within the claim deadline.
func verifyOpenShiftClaimReadiness(ctx context.Context, kubeconfig, password []byte) error {
	// The handoff writes the original bytes. The shell consumer strips trailing
	// newlines when it reads the password file with command substitution.
	kubeadminPassword := strings.TrimRight(string(password), "\n")
	if kubeadminPassword == "" {
		return fmt.Errorf("%w: empty kubeadmin password", errClaimReadinessConfig)
	}
	config, err := claimProbeRESTConfig(kubeconfig)
	if err != nil {
		return err
	}
	apiOrigin, err := url.Parse(config.Host)
	if err != nil || apiOrigin.Scheme != "https" || apiOrigin.Hostname() == "" || apiOrigin.User != nil ||
		(apiOrigin.Path != "" && apiOrigin.Path != "/") || apiOrigin.RawQuery != "" || apiOrigin.Fragment != "" || apiOrigin.ForceQuery {
		return fmt.Errorf("%w: Hive admin kubeconfig must specify an HTTPS API origin", errClaimReadinessConfig)
	}

	adminTransport, err := rest.TransportFor(config)
	if err != nil {
		return fmt.Errorf("%w: cannot configure Hive admin transport", errClaimReadinessConfig)
	}
	tokenTransport, err := rest.TransportFor(rest.AnonymousClientConfig(config))
	if err != nil {
		return fmt.Errorf("%w: cannot configure kubeadmin token transport", errClaimReadinessConfig)
	}
	probe := openshiftClaimProbe{
		apiOrigin:   "https://" + apiOrigin.Host,
		apiClient:   newClaimProbeClient(adminTransport),
		tokenClient: newClaimProbeClient(tokenTransport),
		apiCA:       config.CAData,
		password:    kubeadminPassword,
	}
	var lastErr error
	err = wait.PollUntilContextTimeout(ctx, claimReadinessPollInterval, claimReadinessTimeout, true, func(ctx context.Context) (bool, error) {
		lastErr = probe.check(ctx)
		if errors.Is(lastErr, errProbeTokenRevocation) {
			return false, lastErr
		}
		return lastErr == nil, nil
	})
	if err != nil && lastErr != nil {
		return fmt.Errorf("OpenShift claim readiness failed: %w", lastErr)
	}
	return err
}

// claimProbeRESTConfig loads the Hive credentials without allowing local files or auth plugins.
func claimProbeRESTConfig(kubeconfig []byte) (*rest.Config, error) {
	raw, err := clientcmd.Load(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot load Hive admin kubeconfig", errClaimReadinessConfig)
	}
	active := raw.Contexts[raw.CurrentContext]
	if active == nil {
		return nil, fmt.Errorf("%w: Hive admin kubeconfig has no active context", errClaimReadinessConfig)
	}
	cluster := raw.Clusters[active.Cluster]
	auth := raw.AuthInfos[active.AuthInfo]
	if cluster == nil || auth == nil || cluster.InsecureSkipTLSVerify || cluster.CertificateAuthority != "" ||
		auth.TokenFile != "" || auth.ClientCertificate != "" || auth.ClientKey != "" || auth.Exec != nil || auth.AuthProvider != nil {
		return nil, fmt.Errorf("%w: Hive admin kubeconfig must use verified TLS and self-contained credentials", errClaimReadinessConfig)
	}
	config, err := clientcmd.NewNonInteractiveClientConfig(*raw, raw.CurrentContext, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("%w: cannot configure Hive admin client", errClaimReadinessConfig)
	}
	return config, nil
}

// newClaimProbeClient bounds requests and keeps authentication on the original destination.
func newClaimProbeClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, Timeout: claimRequestTimeout, CheckRedirect: rejectClaimProbeRedirect}
}

// rejectClaimProbeRedirect returns the redirect response without following it.
func rejectClaimProbeRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// check probes the authenticated cluster APIs before making any password request.
func (p openshiftClaimProbe) check(ctx context.Context) error {
	oauthOrigin, oauthCA, err := p.checkClusterAPIs(ctx)
	if err != nil {
		return err
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return fmt.Errorf("loading system trust for OAuth: %w", err)
	}
	for _, bundle := range [][]byte{p.apiCA, oauthCA} {
		if len(bundle) != 0 && !roots.AppendCertsFromPEM(bundle) {
			return fmt.Errorf("loading cluster trust for OAuth: no PEM certificates in CA bundle")
		}
	}
	oauthTransport := utilnet.SetTransportDefaults(&http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
	})
	defer oauthTransport.CloseIdleConnections()
	return p.checkOAuth(ctx, newClaimProbeClient(oauthTransport), oauthOrigin)
}

// checkClusterAPIs checks live operations through the kubeconfig and obtains the
// OAuth route and trust information from the same authenticated API.
func (p openshiftClaimProbe) checkClusterAPIs(ctx context.Context) (string, []byte, error) {
	if _, err := readClaimProbeResponse(ctx, p.apiClient, p.apiOrigin+"/readyz", "", nil); err != nil {
		return "", nil, fmt.Errorf("checking kubeconfig API /readyz: %w", err)
	}

	route := &routev1.Route{}
	routePath := "/apis/route.openshift.io/v1/namespaces/openshift-authentication/routes/oauth-openshift"
	if _, err := readClaimProbeResponse(ctx, p.apiClient, p.apiOrigin+routePath, "", route); err != nil {
		return "", nil, fmt.Errorf("getting OpenShift OAuth route: %w", err)
	}
	if route.Name != "oauth-openshift" || route.Namespace != "openshift-authentication" || route.Spec.Host == "" {
		return "", nil, fmt.Errorf("getting OpenShift OAuth route: oauth-openshift route is missing")
	}
	users := &userv1.UserList{}
	if _, err := readClaimProbeResponse(ctx, p.apiClient, p.apiOrigin+"/apis/user.openshift.io/v1/users?limit=1", "", users); err != nil {
		return "", nil, fmt.Errorf("listing OpenShift Users: %w", err)
	}
	if users.Kind != "UserList" {
		return "", nil, fmt.Errorf("listing OpenShift Users: response is not a UserList")
	}

	metadata := &oauthdiscovery.OauthAuthorizationServerMetadata{}
	if _, err := readClaimProbeResponse(ctx, p.apiClient, p.apiOrigin+"/.well-known/oauth-authorization-server", "", metadata); err != nil {
		return "", nil, fmt.Errorf("discovering OpenShift OAuth: %w", err)
	}
	oauthOrigin, err := claimOAuthOrigin(route.Spec.Host, metadata)
	if err != nil {
		return "", nil, err
	}

	ca := &corev1.ConfigMap{}
	if status, err := readClaimProbeResponse(ctx, p.apiClient, p.apiOrigin+oauthServingCAPath, "", ca); err != nil && status != http.StatusNotFound {
		return "", nil, fmt.Errorf("reading OpenShift OAuth serving CA: %w", err)
	}
	return oauthOrigin, []byte(ca.Data["ca-bundle.crt"]), nil
}

// claimOAuthOrigin validates the discovery issuer and authorization endpoint before using the password.
func claimOAuthOrigin(routeHost string, metadata *oauthdiscovery.OauthAuthorizationServerMetadata) (string, error) {
	route, err := url.Parse("https://" + routeHost)
	if err != nil || route.Hostname() == "" || route.Host != routeHost || route.User != nil {
		return "", fmt.Errorf("validating OpenShift OAuth discovery: route does not have a valid host")
	}
	issuer, err := url.Parse(metadata.Issuer)
	if err != nil || issuer.Scheme != "https" || !strings.EqualFold(issuer.Host, route.Host) || issuer.User != nil ||
		(issuer.Path != "" && issuer.Path != "/") || issuer.RawQuery != "" || issuer.Fragment != "" || issuer.ForceQuery {
		return "", fmt.Errorf("validating OpenShift OAuth discovery: HTTPS issuer does not match the oauth-openshift route")
	}
	origin := "https://" + issuer.Host
	if metadata.AuthorizationEndpoint != oauthdiscovery.OpenShiftOAuthAuthorizeURL(origin) {
		return "", fmt.Errorf("validating OpenShift OAuth discovery: authorization endpoint does not match the OAuth issuer")
	}
	return origin, nil
}

// checkOAuth checks the OAuth route and exercises the kubeadmin password end to end.
func (p openshiftClaimProbe) checkOAuth(ctx context.Context, oauthClient *http.Client, oauthOrigin string) error {
	if _, err := readClaimProbeResponse(ctx, oauthClient, oauthOrigin+"/healthz", "", nil); err != nil {
		return fmt.Errorf("checking OpenShift OAuth /healthz: %w", err)
	}
	token, err := requestClaimOAuthToken(ctx, oauthClient, oauthOrigin, p.password)
	if err != nil {
		return fmt.Errorf("authenticating kubeadmin with OpenShift OAuth: %w", err)
	}

	user := &userv1.User{}
	_, identityErr := readClaimProbeResponse(ctx, p.tokenClient, p.apiOrigin+"/apis/user.openshift.io/v1/users/~", token, user)
	// Revoke a minted token even if identity verification or the claim is canceled.
	revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimRequestTimeout)
	defer cancel()
	if err := p.revokeProbeToken(revokeCtx, token); err != nil {
		return errors.Join(errProbeTokenRevocation, err)
	}
	if identityErr != nil {
		return fmt.Errorf("checking kubeadmin OAuth token identity: %w", identityErr)
	}
	if user.Name != "kube:admin" {
		return fmt.Errorf("checking kubeadmin OAuth token identity: expected kube:admin")
	}
	return nil
}

// requestClaimOAuthToken uses the OpenShift CLI's OAuth challenge client and
// reads the token from its redirect without following that redirect.
func requestClaimOAuthToken(ctx context.Context, client *http.Client, origin, password string) (string, error) {
	callback := oauthdiscovery.OpenShiftOAuthTokenImplicitURL(origin)
	query := url.Values{
		"response_type": {"token"},
		"client_id":     {"openshift-challenging-client"},
		"redirect_uri":  {callback},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, oauthdiscovery.OpenShiftOAuthAuthorizeURL(origin)+"?"+query.Encode(), nil)
	if err != nil {
		return "", fmt.Errorf("creating OpenShift OAuth request")
	}
	req.Header.Set("X-CSRF-Token", "1")
	req.SetBasicAuth("kubeadmin", password)
	response, err := doClaimProbeRequest(client, req)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		return "", fmt.Errorf("unexpected HTTP status %d", response.StatusCode)
	}
	location, err := response.Location()
	if err != nil {
		return "", fmt.Errorf("invalid OpenShift OAuth token redirect")
	}
	_, fragment, _ := strings.Cut(response.Header.Get("Location"), "#")
	location.Fragment, location.RawFragment = "", ""
	if location.String() != callback {
		return "", fmt.Errorf("unexpected OpenShift OAuth token redirect")
	}
	values, err := url.ParseQuery(fragment)
	if err != nil || values.Get("error") != "" || values.Get("access_token") == "" {
		return "", fmt.Errorf("OpenShift OAuth did not return an access token")
	}
	return values.Get("access_token"), nil
}

// revokeProbeToken deletes the credential by its stored name, using the Hive admin transport.
func (p openshiftClaimProbe) revokeProbeToken(ctx context.Context, token string) error {
	const hashPrefix = "sha256~"
	name := token
	if raw, ok := strings.CutPrefix(token, hashPrefix); ok {
		hash := sha256.Sum256([]byte(raw))
		name = hashPrefix + base64.RawURLEncoding.EncodeToString(hash[:])
	}
	target := p.apiOrigin + "/apis/oauth.openshift.io/v1/oauthaccesstokens/" + url.PathEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return fmt.Errorf("creating OpenShift token revocation request")
	}
	response, err := doClaimProbeRequest(p.apiClient, req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	// A 404 could mean the OAuth API endpoint is missing, so only accept
	// a successful deletion of the token we just minted.
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("unexpected HTTP status %d", response.StatusCode)
	}
	return nil
}

// readClaimProbeResponse makes a bounded GET, optionally decoding a JSON object.
func readClaimProbeResponse(ctx context.Context, client *http.Client, target, token string, result any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, fmt.Errorf("creating OpenShift readiness request")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := doClaimProbeRequest(client, req)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return response.StatusCode, fmt.Errorf("unexpected HTTP status %d", response.StatusCode)
	}
	if result != nil {
		if err := json.NewDecoder(io.LimitReader(response.Body, 1024*1024)).Decode(result); err != nil {
			return response.StatusCode, fmt.Errorf("invalid API response")
		}
	}
	return response.StatusCode, nil
}

// doClaimProbeRequest reports transport failures without exposing request URLs or
// response details. net/http can embed a malformed Location header in its errors
// before the client's no-redirect policy gets a chance to run.
func doClaimProbeRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	response, err := client.Do(req)
	if err == nil {
		return response, nil
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, io.EOF, io.ErrUnexpectedEOF} {
		if errors.Is(err, cause) {
			return nil, cause
		}
	}
	var verificationErr *tls.CertificateVerificationError
	if errors.As(err, &verificationErr) {
		return nil, fmt.Errorf("server certificate verification failed")
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return nil, fmt.Errorf("DNS lookup failed")
	}
	var networkErr *net.OpError
	if errors.As(err, &networkErr) {
		return nil, fmt.Errorf("network connection failed")
	}
	return nil, fmt.Errorf("HTTP request failed")
}
