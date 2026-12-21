package util

import "testing"

func TestCompareMountPaths(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  string
		second string
		want   MountPathRelation
	}{
		{name: "same path after cleaning", first: "/images/../data", second: "/data//./", want: MountPathsEqual},
		{name: "root equals itself", first: "/", second: "///", want: MountPathsEqual},
		{name: "root contains an absolute path", first: "/", second: "/data", want: MountPathContains},
		{name: "dots in a child name are literal", first: "/data/..files", second: "/data", want: MountPathContained},
		{name: "shared prefix is not a directory boundary", first: "/data", second: "/data-other", want: MountPathsDisjoint},
		{name: "relative path is invalid", first: "/", second: "data", want: MountPathsDisjoint},
		{name: "empty path is invalid", first: "", second: "", want: MountPathsDisjoint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CompareMountPaths(tc.first, tc.second); got != tc.want {
				t.Errorf("CompareMountPaths(%q, %q) = %d, want %d", tc.first, tc.second, got, tc.want)
			}
		})
	}
}
