package clusterinstall

import (
	rhcostream "github.com/coreos/stream-metadata-go/stream"

	"k8s.io/client-go/rest"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"

	"github.com/openshift/ci-tools/pkg/clusterinit/installconfig"
	"github.com/openshift/ci-tools/pkg/clusterinit/manifest"
	"github.com/openshift/ci-tools/pkg/clusterinit/types"
	"github.com/openshift/ci-tools/pkg/clusterinit/types/aws"
	"github.com/openshift/ci-tools/pkg/clusterinit/types/gcp"
)

const (
	MachineProfileWorker string = "worker"
	MachineProfileInfra  string = "infra"
	BuildsWorkload       string = "builds"
	TestsWorkload        string = "tests"
	LongTestsWorkload    string = "longtests"
	ProwJobsWorkload     string = "prowjobs"
)

var (
	CIWorkloadDefaults     []string = []string{BuildsWorkload, TestsWorkload, LongTestsWorkload, ProwJobsWorkload}
	MachineProfileDefaults []string = []string{MachineProfileWorker, MachineProfileInfra}
)

type ClusterInstall struct {
	ClusterName     string                          `json:"clusterName,omitempty"`
	CredentialsMode operatorv1.CloudCredentialsMode `json:"credentialsMode,omitempty"`
	Provision       Provision                       `json:"provision"`
	Onboard         Onboard                         `json:"onboard"`
	InstallBase     string
	Infrastructure  configv1.Infrastructure
	InstallConfig   installconfig.InstallConfig
	// This is needed to get info about available OS images
	CoreOSStream rhcostream.Stream
	Config       *rest.Config
}

func (ci *ClusterInstall) IsOCP() bool {
	return !(*ci.Onboard.Hosted || *ci.Onboard.OSD || *ci.Onboard.Unmanaged)
}

type Provision struct {
	AWS *aws.Provision `json:"aws,omitempty"`
	GCP *gcp.Provision `json:"gcp,omitempty"`
}

type Onboard struct {
	ReleaseRepo string
	// True if the cluster is an OSD cluster. Set to true by default
	OSD *bool `json:"osd,omitempty"`
	// True if the cluster is hosted (i.e., HyperShift hosted cluster). Set to false by default
	Hosted *bool `json:"hosted,omitempty"`
	// True if the cluster is unmanaged (i.e., not managed by DPTP). Set to false by default
	Unmanaged *bool `json:"unmanaged,omitempty"`
	// True if the token files are used in kubeconfigs. Set to true by default
	UseTokenFileInKubeconfig   *bool                      `json:"useTokenFileInKubeconfig,omitempty"`
	Multiarch                  *bool                      `json:"multiarch,omitempty"`
	Dex                        Dex                        `json:"dex"`
	Certificate                Certificate                `json:"certificate"`
	CISchedulingWebhook        CISchedulingWebhook        `json:"ciSchedulingWebhook"`
	MachineSet                 MachineSet                 `json:"machineSet"`
	MultiarchBuilderController MultiarchBuilderController `json:"multiarchBuilderController"`
	ImageRegistry              ImageRegistry              `json:"imageRegistry"`
	PassthroughManifest        PassthroughManifest        `json:"passthrough"`
	CloudabilityAgent          CloudabilityAgent          `json:"cloudabilityAgent"`
	OpenshiftMonitoring        OpenshiftMonitoring        `json:"openshiftMonitoring"`
	MultiarchTuningOperator    MultiarchTuningOperator    `json:"multiarchTuningOperator"`
	CertManagerOperator        CertManagerOperator        `json:"certManagerOperator"`
	OAuthTemplate              OAuthTemplate              `json:"oauthTemplate"`
	CloudCredential            CloudCredential            `json:"cloudCredential"`
	NestedPodman               NestedPodman               `json:"nestedPodman"`
}

type Dex struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch `json:"patches,omitempty"`
}

type CISchedulingWebhook struct {
	types.SkipStep
	types.ExcludeManifest
	Patches     []manifest.Patch        `json:"patches,omitempty"`
	AWS         aws.CISchedulingWebhook `json:"aws"`
	GenerateDNS bool                    `json:"dns,omitempty"`
}

type MachineSet struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch `json:"patches,omitempty"`
	AWS     aws.MachineSet   `json:"aws"`
}

type MultiarchBuilderController struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch `json:"patches,omitempty"`
}

type ImageRegistry struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch `json:"patches,omitempty"`
}

type PassthroughManifest struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch `json:"patches,omitempty"`
}

type CloudabilityAgent struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch `json:"patches,omitempty"`
}

type OpenshiftMonitoring struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch `json:"patches,omitempty"`
}

type MultiarchTuningOperator struct {
	types.SkipStep
}

type Certificate struct {
	types.SkipStep
	types.ExcludeManifest
	Patches                 []manifest.Patch `json:"patches,omitempty"`
	ImageRegistryPublicHost string           `json:"imageRegistryPublicHost,omitempty"`
}

type CertManagerOperator struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch `json:"patches,omitempty"`
}

type OAuthTemplate struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch `json:"patches,omitempty"`
}

type CloudCredential struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch     `json:"patches,omitempty"`
	AWS     *aws.CloudCredential `json:"aws,omitempty"`
}

type NestedPodman struct {
	types.SkipStep
	types.ExcludeManifest
	Patches []manifest.Patch `json:"patches,omitempty"`
}
