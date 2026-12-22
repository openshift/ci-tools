package branchingorchestrator

import (
	"fmt"
	"regexp"

	"github.com/openshift/ci-tools/pkg/api/ocplifecycle"
)

// strictVersionRegexp matches canonical major.minor versions without leading zeros
// (e.g. 4.19, 5.2) and rejects anything malformed (5, 5.1.2, 05.1, 5.-1, x.y).
var strictVersionRegexp = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// VersionSet is the full set of releases implied by "cut release C".
// For --version 5.1 it resolves to Previous=5.0, Current=5.1, Next=5.2, Future=5.3.
type VersionSet struct {
	// Previous is the release cut before the current one (C-1).
	Previous string `json:"previous"`
	// Current is the release being cut (C).
	Current string `json:"current"`
	// Next is the development release being opened (C+1 minor).
	Next string `json:"next"`
	// Future is the bootstrap release (C+2 minor).
	Future string `json:"future"`
}

// ResolveVersionSet derives the full VersionSet for cutting the given release.
// It uses pkg/api/ocplifecycle helpers for all version math so that
// X.9 -> X.10 rollovers and cross-major transitions follow existing rules.
func ResolveVersionSet(version string) (*VersionSet, error) {
	if !strictVersionRegexp.MatchString(version) {
		return nil, fmt.Errorf("version %q is not in strict major.minor format (e.g. 4.19)", version)
	}
	current, err := ocplifecycle.ParseMajorMinor(version)
	if err != nil {
		return nil, fmt.Errorf("failed to parse version %s: %w", version, err)
	}
	previous, err := current.GetPastVersion()
	if err != nil {
		return nil, fmt.Errorf("failed to derive previous version for %s: %w", version, err)
	}
	next := current.GetFutureVersion()
	nextMM, err := ocplifecycle.ParseMajorMinor(next)
	if err != nil {
		return nil, fmt.Errorf("failed to parse next version %s: %w", next, err)
	}
	future := nextMM.GetFutureVersion()
	return &VersionSet{
		Previous: previous,
		Current:  current.GetVersion(),
		Next:     next,
		Future:   future,
	}, nil
}
