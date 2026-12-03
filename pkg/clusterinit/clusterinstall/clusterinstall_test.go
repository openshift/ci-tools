package clusterinstall

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestApplyDefault(t *testing.T) {
	ci := ClusterInstall{}
	applyDefaults(&ci, "/install/base/cluster-install.yaml")
	wantCI := ClusterInstall{
		InstallBase: "/install/base",
		Onboard: Onboard{
			Hosted:                   new(false),
			Unmanaged:                new(false),
			OSD:                      new(true),
			UseTokenFileInKubeconfig: new(true),
			Multiarch:                new(false),
		},
	}
	if diff := cmp.Diff(wantCI, ci); diff != "" {
		t.Errorf("unexpected diff:\n%s", diff)
	}
}
