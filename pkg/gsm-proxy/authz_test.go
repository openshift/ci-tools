package gsmproxy

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/openshift/ci-tools/pkg/group"
)

func TestCollectionAuthorizer(t *testing.T) {
	ownershipConfig, err := group.LoadConfig(filepath.Join("testdata", "ownership.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	const adminGroup = "test-platform-gsm-secrets-owners"
	testCases := []struct {
		name          string
		groups        []string
		collection    string
		requestsAdmin bool
		noConfig      bool
		emptyConfig   bool
		wantAllow     bool
	}{
		{name: "owner", groups: []string{"team-a"}, collection: "foo", wantAllow: true},
		{name: "second collection", groups: []string{"team-a"}, collection: "foo-extra", wantAllow: true},
		{name: "second owner of shared collection", groups: []string{"team-b"}, collection: "shared", wantAllow: true},
		{name: "owner among unrelated groups", groups: []string{"unknown", "team-b", "team-a"}, collection: "foo", wantAllow: true},
		{name: "duplicate memberships", groups: []string{"team-a", "team-a"}, collection: "foo", wantAllow: true},
		{name: "claimed ownership still grants access when also listed as unclaimed", groups: []string{"unclaimed-secrets", "team-a"}, collection: "shared", wantAllow: true},
		{name: "another team's collection", groups: []string{"team-a"}, collection: "bar"},
		{name: "no groups", collection: "foo"},
		{name: "empty groups", groups: []string{}, collection: "foo"},
		{name: "unknown group", groups: []string{"unknown"}, collection: "foo"},
		{name: "group without collections", groups: []string{"team-without-collections"}, collection: "foo"},
		{name: "unknown collection", groups: []string{"team-a"}, collection: "unknown"},
		{name: "collection prefix", groups: []string{"team-a"}, collection: "fo"},
		{name: "collection suffix", groups: []string{"team-a"}, collection: "foo-suffix"},
		{name: "collection substring", groups: []string{"team-a"}, collection: "oo"},
		{name: "collection case mismatch", groups: []string{"team-a"}, collection: "Foo"},
		{name: "empty collection", groups: []string{"team-a"}},
		{name: "group prefix", groups: []string{"team"}, collection: "foo"},
		{name: "group suffix", groups: []string{"team-a-suffix"}, collection: "foo"},
		{name: "group case mismatch", groups: []string{"Team-a"}, collection: "foo"},
		{name: "group email is not the Rover group name", groups: []string{"team-a@redhat.com"}, collection: "foo"},
		{name: "Kubernetes rename does not grant ownership", groups: []string{"kubernetes-team-a"}, collection: "foo"},
		{name: "unclaimed owner", groups: []string{"unclaimed-secrets"}, collection: "orphaned"},
		{name: "unclaimed membership alone does not grant shared collection", groups: []string{"unclaimed-secrets"}, collection: "shared"},
		{name: "unrelated claimed group does not grant unclaimed collection", groups: []string{"unclaimed-secrets", "team-a"}, collection: "orphaned"},
		{name: "missing ownership config", groups: []string{"team-a"}, collection: "foo", noConfig: true},
		{name: "empty ownership config", groups: []string{"team-a"}, collection: "foo", emptyConfig: true},
		{name: "admin accesses another team's collection", groups: []string{adminGroup}, collection: "bar", requestsAdmin: true, wantAllow: true},
		{name: "admin accesses unclaimed collection", groups: []string{adminGroup}, collection: "orphaned", requestsAdmin: true, wantAllow: true},
		{name: "admin accesses a collection absent from ownership config", groups: []string{adminGroup}, collection: "unknown", requestsAdmin: true, wantAllow: true},
		{name: "admin membership is exact among other groups", groups: []string{"team-a", adminGroup}, collection: "bar", requestsAdmin: true, wantAllow: true},
		{name: "admin must explicitly request elevation", groups: []string{adminGroup}, collection: "bar"},
		{name: "ordinary owner cannot request admin", groups: []string{"team-a"}, collection: "foo", requestsAdmin: true},
		{name: "no group membership cannot request admin", collection: "bar", requestsAdmin: true},
		{name: "admin group prefix rejected", groups: []string{"test-platform-gsm"}, collection: "bar", requestsAdmin: true},
		{name: "admin group suffix rejected", groups: []string{adminGroup + "-other"}, collection: "bar", requestsAdmin: true},
		{name: "admin group case mismatch rejected", groups: []string{"Test-platform-gsm-secrets-owners"}, collection: "bar", requestsAdmin: true},
		{name: "empty group does not enable admin", groups: []string{""}, collection: "bar", requestsAdmin: true},
		{name: "missing config denies admin", groups: []string{adminGroup}, collection: "bar", requestsAdmin: true, noConfig: true},
		{name: "empty ownership config permits admin", groups: []string{adminGroup}, collection: "bar", requestsAdmin: true, emptyConfig: true, wantAllow: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			caseConfig := ownershipConfig
			if tc.noConfig {
				caseConfig = nil
			}
			if tc.emptyConfig {
				caseConfig = &group.Config{}
			}
			authorizer := NewCollectionAuthorizer(caseConfig)
			err := authorizer.Authorize(Identity{Username: "test-user", Groups: tc.groups}, tc.collection, tc.requestsAdmin)
			if tc.wantAllow {
				if err != nil {
					t.Fatalf("expected collection access, got %v", err)
				}
				return
			}
			if !errors.Is(err, ErrForbidden) {
				t.Fatalf("error = %v, want ErrForbidden", err)
			}
		})
	}
}
