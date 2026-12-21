package branchingorchestrator

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestVersionSet(t *testing.T) {
	type versionCase struct {
		name, version string
		want          *VersionSet
		wantErr       string
	}
	testCases := []versionCase{
		{"regular minor", "5.1", &VersionSet{"5.0", "5.1", "5.2", "5.3"}, ""},
		{"4.19 to 4.20", "4.19", &VersionSet{"4.18", "4.19", "4.20", "4.21"}, ""},
		{"5.9 to 5.10", "5.9", &VersionSet{"5.8", "5.9", "5.10", "5.11"}, ""},
		{"cross-major previous", "5.0", &VersionSet{"4.22", "5.0", "5.1", "5.2"}, ""},
		{"underivable previous", "4.0", nil, "failed to derive previous version for 4.0"},
	}
	for _, version := range []string{"", "5", "5.1.2", ".5", "5.", "05.1", "5.01", "x.y", "five.one", "5.-1", "-5.1", "5.1 ", " 5.1"} {
		testCases = append(testCases, versionCase{fmt.Sprintf("malformed %q", version), version, nil, "not in strict major.minor format"})
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveVersionSet(tc.version)
			requireErrorContains(t, err, tc.wantErr)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("unexpected version set (-want +got):\n%s", diff)
			}
		})
	}
}
