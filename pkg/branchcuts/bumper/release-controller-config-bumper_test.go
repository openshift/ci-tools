package bumper_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/openshift/ci-tools/pkg/branchcuts/bumper"
)

func TestBumpReleaseControllerConfig(t *testing.T) {
	tests := []struct {
		name              string
		releaseConfig     *bumper.ReleaseConfig
		wantReleaseConfig *bumper.ReleaseConfig
		ocpRelease        string
	}{
		{
			name: "Bump config properly",
			releaseConfig: &bumper.ReleaseConfig{
				Name:             "name*4.10",
				Message:          "message-4.10",
				MirrorPrefix:     "mirror-prefix_4.10",
				OverrideCLIImage: "cli-4.10",
				Check: map[string]bumper.ReleaseCheck{
					"check1": {
						ConsistentImages: &bumper.CheckConsistentImages{
							Parent: "parent_4.10",
						},
					},
				},
				Verify: map[string]bumper.ReleaseVerification{
					"verify1": {
						ProwJob: &bumper.ProwJobVerification{
							Name: "pj-4.10",
						},
					},
				},
				Publish: map[string]bumper.ReleasePublish{
					"pub1": {
						VerifyBugs: &bumper.PublishVerifyBugs{
							PreviousReleaseTag: &bumper.VerifyBugsTagInfo{
								Name: "prt-4.10",
								Tag:  "t-4.10-from-4.9",
							},
						},
						ImageStreamRef: &bumper.PublishStreamReference{
							Name: "isr_4.10",
						},
						TagRef: &bumper.PublishTagReference{
							Name: "tr_4.10",
						},
					},
				},
			},
			wantReleaseConfig: &bumper.ReleaseConfig{
				Name:             "name*4.11",
				Message:          "message-4.11",
				MirrorPrefix:     "mirror-prefix_4.11",
				OverrideCLIImage: "cli-4.11",
				Check: map[string]bumper.ReleaseCheck{
					"check1": {
						ConsistentImages: &bumper.CheckConsistentImages{
							Parent: "parent_4.11",
						},
					},
				},
				Verify: map[string]bumper.ReleaseVerification{
					"verify1": {
						ProwJob: &bumper.ProwJobVerification{
							Name: "pj-4.11",
						},
					},
				},
				Publish: map[string]bumper.ReleasePublish{
					"pub1": {
						VerifyBugs: &bumper.PublishVerifyBugs{
							PreviousReleaseTag: &bumper.VerifyBugsTagInfo{
								Name: "prt-4.11",
								Tag:  "t-4.11-from-4.10",
							},
						},
						ImageStreamRef: &bumper.PublishStreamReference{
							Name: "isr_4.11",
						},
						TagRef: &bumper.PublishTagReference{
							Name: "tr_4.11",
						},
					},
				},
			},
			ocpRelease: "4.10",
		},
		{
			name: "Handle nils properly",
			releaseConfig: &bumper.ReleaseConfig{
				Name:             "name*4.10",
				Message:          "message-4.10",
				MirrorPrefix:     "mirror-prefix_4.10",
				OverrideCLIImage: "cli-4.10",
				Check: map[string]bumper.ReleaseCheck{
					"check2": {
						ConsistentImages: nil,
					},
				},
				Verify: map[string]bumper.ReleaseVerification{
					"verify2": {
						ProwJob: nil,
					},
				},
				Publish: map[string]bumper.ReleasePublish{
					"pub2": {
						VerifyBugs:     nil,
						ImageStreamRef: nil,
						TagRef:         nil,
					},
				},
			},
			wantReleaseConfig: &bumper.ReleaseConfig{
				Name:             "name*4.11",
				Message:          "message-4.11",
				MirrorPrefix:     "mirror-prefix_4.11",
				OverrideCLIImage: "cli-4.11",
				Check: map[string]bumper.ReleaseCheck{
					"check2": {
						ConsistentImages: nil,
					},
				},
				Verify: map[string]bumper.ReleaseVerification{
					"verify2": {
						ProwJob: nil,
					},
				},
				Publish: map[string]bumper.ReleasePublish{
					"pub2": {
						VerifyBugs:     nil,
						ImageStreamRef: nil,
						TagRef:         nil,
					},
				},
			},
			ocpRelease: "4.10",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			b, err := bumper.NewReleaseControllerConfigBumper(test.ocpRelease, "")
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			result, err := b.BumpContent(test.releaseConfig)
			if err != nil {
				t.Error(err)
			}
			diff := cmp.Diff(result, test.wantReleaseConfig)
			if diff != "" {
				t.Errorf("Unexpected changes '%s'", diff)
			}
		})
	}
}

func TestReleaseControllerConfigBumperGetFiles(t *testing.T) {
	// The _releases collection must include the SCOS configs
	// (release-okd-scos-<version>-*.json) like the ocp and okd ones, so
	// the pre-phase generation covers them; files of other releases stay
	// excluded.
	dir := t.TempDir()
	files := []string{
		"release-ocp-5.2.json",
		"release-ocp-5.2-ci.json",
		"release-okd-5.2.json",
		"release-okd-scos-5.2.art.json",
		"release-okd-scos-5.2.art-arm64.json",
		"release-okd-scos-5.2.ci.json",
		"release-okd-scos-5.2.ci-arm64.json",
		"release-okd-scos-5.20-ci.json",
		"release-ocp-5.1.json",
		"release-okd-scos-5.1.json",
		"README.md",
	}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := bumper.NewReleaseControllerConfigBumper("5.2", dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got, err := b.GetFiles()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var names []string
	for _, file := range got {
		names = append(names, filepath.Base(file))
	}
	want := []string{
		"release-ocp-5.2-ci.json",
		"release-ocp-5.2.json",
		"release-okd-5.2.json",
		"release-okd-scos-5.2.art-arm64.json",
		"release-okd-scos-5.2.art.json",
		"release-okd-scos-5.2.ci-arm64.json",
		"release-okd-scos-5.2.ci.json",
	}
	if diff := cmp.Diff(want, names); diff != "" {
		t.Errorf("unexpected files (-want +got):\n%s", diff)
	}
	bumped, err := b.BumpFilename("release-okd-scos-5.2.ci.json", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if filepath.Base(bumped) != "release-okd-scos-5.3.ci.json" {
		t.Errorf("bumped filename = %s, expected the SCOS config bumped to 5.3", bumped)
	}
}
