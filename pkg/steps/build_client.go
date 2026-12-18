package steps

import (
	"context"
	"io"
	"time"

	"k8s.io/client-go/rest"

	buildapi "github.com/openshift/api/build/v1"
	"github.com/openshift/client-go/build/clientset/versioned/scheme"

	"github.com/openshift/ci-tools/pkg/metrics"
	"github.com/openshift/ci-tools/pkg/steps/loggingclient"
)

type BuildClient interface {
	loggingclient.LoggingClient
	Client() loggingclient.LoggingClient
	Logs(namespace, name string, options *buildapi.BuildLogOptions) (io.ReadCloser, error)
	NodeArchitectures() []string
	ManifestToolDockerCfg() string
	LocalRegistryDNS() string
	MetricsAgent() *metrics.MetricsAgent
	RetryFailedCachedBuildsBefore() time.Time
}

type buildClient struct {
	loggingclient.LoggingClient
	client                rest.Interface
	nodeArchitectures     []string
	manifestToolDockerCfg string
	localRegistryDNS      string
	metricsAgent          *metrics.MetricsAgent

	retryFailedCachedBuildsBefore time.Time
}

// NewBuildClient constructs the Build client with an optional cutoff for retrying cached failures.
func NewBuildClient(client loggingclient.LoggingClient, restClient rest.Interface, nodeArchitectures []string, manifestToolDockerCfg, localRegistryDNS string, metricsAgent *metrics.MetricsAgent, retryFailedCachedBuildsBefore time.Time) BuildClient {
	return &buildClient{
		LoggingClient:         client,
		client:                restClient,
		nodeArchitectures:     nodeArchitectures,
		manifestToolDockerCfg: manifestToolDockerCfg,
		localRegistryDNS:      localRegistryDNS,
		metricsAgent:          metricsAgent,

		retryFailedCachedBuildsBefore: retryFailedCachedBuildsBefore,
	}
}

func (c *buildClient) Logs(namespace, name string, options *buildapi.BuildLogOptions) (io.ReadCloser, error) {
	return c.client.Get().
		Namespace(namespace).
		Name(name).
		Resource("builds").
		SubResource("log").
		VersionedParams(options, scheme.ParameterCodec).
		Stream(context.TODO())
}

func (c *buildClient) NodeArchitectures() []string {
	return c.nodeArchitectures
}

func (c *buildClient) ManifestToolDockerCfg() string {
	return c.manifestToolDockerCfg
}

func (c *buildClient) LocalRegistryDNS() string {
	return c.localRegistryDNS
}

func (c *buildClient) MetricsAgent() *metrics.MetricsAgent {
	return c.metricsAgent
}

// RetryFailedCachedBuildsBefore returns the invocation start time, or zero when cached failures are reused.
func (c *buildClient) RetryFailedCachedBuildsBefore() time.Time {
	return c.retryFailedCachedBuildsBefore
}

func (c *buildClient) Client() loggingclient.LoggingClient {
	return c.LoggingClient
}
