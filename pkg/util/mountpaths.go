package util

import (
	"path"
	"strings"
)

// MountPathRelation describes how two absolute paths in a container overlap.
type MountPathRelation int

const (
	// MountPathsDisjoint means the paths are disjoint or one is not absolute.
	MountPathsDisjoint MountPathRelation = iota
	// MountPathsEqual means the paths refer to the same location after cleaning.
	MountPathsEqual
	// MountPathContains means the first path is a strict parent of the second.
	MountPathContains
	// MountPathContained means the first path is strictly below the second.
	MountPathContained
)

// CompareMountPaths compares absolute container paths after lexical normalization.
func CompareMountPaths(first, second string) MountPathRelation {
	if !path.IsAbs(first) || !path.IsAbs(second) {
		return MountPathsDisjoint
	}
	first, second = path.Clean(first), path.Clean(second)
	switch {
	case first == second:
		return MountPathsEqual
	case strings.HasPrefix(second, strings.TrimSuffix(first, "/")+"/"):
		return MountPathContains
	case strings.HasPrefix(first, strings.TrimSuffix(second, "/")+"/"):
		return MountPathContained
	default:
		return MountPathsDisjoint
	}
}
