package branchingorchestrator

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
)

// schemaVersion is the version of the persisted state schema.
const schemaVersion = 1

// maxStepReceipts bounds the history to the newest receipts per step.
const maxStepReceipts = 20

// StepStatus is the status of a step.
type StepStatus string

const (
	StatusPending                     StepStatus = "Pending"
	StatusReady                       StepStatus = "Ready"
	StatusRunning                     StepStatus = "Running"
	StatusWaitingExternal             StepStatus = "WaitingExternal"
	StatusWaitingExternalVerification StepStatus = "WaitingExternalVerification"
	StatusWaitingMerge                StepStatus = "WaitingMerge"
	StatusDone                        StepStatus = "Done"
	StatusFailed                      StepStatus = "Failed"
	StatusBlocked                     StepStatus = "Blocked"
	StatusSkipped                     StepStatus = "Skipped"
)

// StepRecord is the durable record of a step.
type StepRecord struct {
	ID        string     `json:"id"`
	Status    StepStatus `json:"status"`
	PRNumber  int        `json:"prNumber,omitempty"`
	PRURL     string     `json:"prURL,omitempty"`
	MergeSHA  string     `json:"mergeSHA,omitempty"`
	Receipts  []string   `json:"receipts,omitempty"`
	StartedAt *time.Time `json:"startedAt,omitempty"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	Error     string     `json:"error,omitempty"`
	// NeverPublished is positive evidence from this engine that publication
	// has not started. A legacy Ready or Failed record without it is ambiguous.
	NeverPublished bool `json:"neverPublished,omitempty"`
	// UnknownObservations counts consecutive occurrences of the latest Unknown reason.
	UnknownObservations int `json:"unknownObservations,omitempty"`
}

// observeUnknown appends a new observation or replaces the last identical one.
func (r *StepRecord) observeUnknown(now time.Time, reason string) {
	receipt := fmt.Sprintf("%s: %s", now.Format(time.RFC3339Nano), reason)
	if last := len(r.Receipts) - 1; last >= 0 && r.Status == StatusUnknown && r.Error == reason {
		stamp, message, _ := strings.Cut(r.Receipts[last], ": ")
		if _, err := time.Parse(time.RFC3339Nano, stamp); err == nil && message == reason {
			r.Receipts[last] = receipt
			r.UnknownObservations = max(1, r.UnknownObservations) + 1
			return
		}
	}
	r.Status, r.Error, r.UnknownObservations = StatusUnknown, reason, 1
	r.Receipts = append(r.Receipts, receipt)
}

// prerequisiteMergeSHA also reads receipts written before MergeSHA was persisted.
func (r *StepRecord) prerequisiteMergeSHA() string {
	if r.MergeSHA != "" {
		return r.MergeSHA
	}
	for i := len(r.Receipts) - 1; i >= 0; i-- {
		if strings.HasPrefix(r.Receipts[i], "GitHub reconciliation: PR #") {
			if _, sha, ok := strings.Cut(r.Receipts[i], " merged as "); ok {
				return sha
			}
		}
	}
	return ""
}

// State is the durable state of the orchestrator for one release.
type State struct {
	SchemaVersion  int                    `json:"schemaVersion"`
	Version        string                 `json:"version"`
	Versions       VersionSet             `json:"versions"`
	ReleaseRepoSHA string                 `json:"releaseRepoSHA"`
	Steps          map[string]*StepRecord `json:"steps"`
	UpdatedAt      time.Time              `json:"updatedAt"`
}

// FailedSteps returns the sorted IDs of the steps whose status in the
// given state is Failed, so the CLI can exit non-zero whenever the final
// state contains a persisted failure, not only when the current
// invocation failed a step.
func FailedSteps(state *State) []string {
	return StepsWithStatus(state, StatusFailed)
}

// StepsWithStatus returns the sorted IDs of records with the given status.
func StepsWithStatus(state *State, status StepStatus) []string {
	var ids []string
	for id, record := range state.Steps {
		if record.Status == status {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// UnknownSteps returns the sorted IDs of unresolved steps in the given plan.
func UnknownSteps(steps []Step, state *State) []string {
	var ids []string
	for _, step := range steps {
		if record := state.Steps[step.ID]; record != nil && record.Status == StatusUnknown {
			ids = append(ids, step.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// UnknownBlockingPublication finds Unknown records on unfinished paths
// from the selected phase's publish steps. Offline rehearsals ignore
// Unknown records that don't affect those steps.
func UnknownBlockingPublication(steps, scope []Step, state *State) []string {
	byID := map[string]Step{}
	for _, step := range scope {
		byID[step.ID] = step
	}
	unknown, visited := sets.New[string](), sets.New[string]()
	var visit func(string)
	visit = func(id string) {
		if visited.Has(id) {
			return
		}
		visited.Insert(id)
		if record := state.Steps[id]; record != nil {
			switch record.Status {
			case StatusUnknown:
				unknown.Insert(id)
				return
			case StatusReady, StatusDone, StatusWaitingMerge, StatusWaitingExternal, StatusWaitingExternalVerification, StatusFailed, StatusSkipped:
				return
			}
		}
		for _, dep := range byID[id].DependsOn {
			visit(dep)
		}
	}
	for _, step := range steps {
		if step.Kind == KindPublish {
			visit(step.ID)
		}
	}
	var ids []string
	for id := range unknown {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Store persists a State in a directory and guards against concurrent runs.
type Store struct {
	version   string
	statePath string
	lockPath  string
	lockFile  *os.File
}

// stateFileName and lockFileName are keyed by version so that concurrent
// orchestrations of different releases do not collide.
func stateFileName(version string) string {
	return fmt.Sprintf("branching-orchestrator-%s.json", version)
}

func lockFileName(version string) string {
	return fmt.Sprintf("branching-orchestrator-%s.lock", version)
}

// renameFile is a hook so tests can simulate rename failures.
var renameFile = os.Rename

// OpenStore opens (and locks) the store for the given version. The lock is
// released with Close. A corrupt state file is a hard error; the state is
// never silently reset.
func OpenStore(dir, version string) (*Store, error) {
	if dir == "" {
		return nil, fmt.Errorf("state dir must not be empty")
	}
	if version == "" {
		return nil, fmt.Errorf("version must not be empty")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create state dir %s: %w", dir, err)
	}
	store := &Store{
		version:   version,
		statePath: filepath.Join(dir, stateFileName(version)),
		lockPath:  filepath.Join(dir, lockFileName(version)),
	}
	if err := store.acquireLock(); err != nil {
		return nil, err
	}
	return store, nil
}

// Close releases the concurrent-run lock.
func (s *Store) Close() error {
	if s.lockFile == nil {
		return nil
	}
	err := os.Remove(s.lockPath)
	if closeErr := s.lockFile.Close(); err == nil {
		err = closeErr
	}
	s.lockFile = nil
	return err
}

// acquireLock creates the lock file with O_CREATE|O_EXCL so that a second
// run for the same version fails instead of racing. The lock file records
// the PID and start time for diagnosing stale locks left behind by a
// hard-killed process; the lock is released on normal exit via Close.
func (s *Store) acquireLock() error {
	f, err := os.OpenFile(s.lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("another branching-orchestrator run for version %s appears to be in progress (lock file %s exists)", s.version, s.lockPath)
		}
		return fmt.Errorf("failed to create lock file %s: %w", s.lockPath, err)
	}
	s.lockFile = f
	if _, err := f.WriteString(fmt.Sprintf("pid=%d started=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))); err != nil {
		if cleanupErr := s.Close(); cleanupErr != nil {
			return fmt.Errorf("failed to write lock file %s: %w (cleanup failed: %v)", s.lockPath, err, cleanupErr)
		}
		return fmt.Errorf("failed to write lock file %s: %w", s.lockPath, err)
	}
	return nil
}

// LoadOrCreate loads the state for the version, creating a fresh state if
// none exists yet. A corrupt state file results in a hard error.
func (s *Store) LoadOrCreate(versions *VersionSet) (*State, error) {
	data, err := os.ReadFile(s.statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return &State{
				SchemaVersion: schemaVersion,
				Version:       s.version,
				Versions:      *versions,
				Steps:         map[string]*StepRecord{},
			}, nil
		}
		return nil, fmt.Errorf("failed to read state file %s: %w", s.statePath, err)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("state file %s is corrupt, refusing to continue: %w", s.statePath, err)
	}
	if state.SchemaVersion != schemaVersion {
		return nil, fmt.Errorf("state file %s has unsupported schema version %d (expected %d)", s.statePath, state.SchemaVersion, schemaVersion)
	}
	if state.Version != s.version {
		return nil, fmt.Errorf("state file %s is for version %s, expected %s", s.statePath, state.Version, s.version)
	}
	if state.Steps == nil {
		state.Steps = map[string]*StepRecord{}
	}
	for id, record := range state.Steps {
		if record == nil {
			return nil, fmt.Errorf("state file %s is corrupt, refusing to continue: null record for step %q", s.statePath, id)
		}
	}
	return &state, nil
}

// Save atomically persists the state: it writes a temporary file in the
// same directory and renames it over the state file, so a crash mid-write
// never leaves a partial state file behind.
func (s *Store) Save(state *State) error {
	state.SchemaVersion = schemaVersion
	state.Version = s.version
	state.UpdatedAt = time.Now().UTC()
	for _, record := range state.Steps {
		if record.Status != StatusUnknown {
			record.UnknownObservations = 0
		}
		if len(record.Receipts) > maxStepReceipts {
			record.MergeSHA = record.prerequisiteMergeSHA()
			record.Receipts = record.Receipts[len(record.Receipts)-maxStepReceipts:]
		}
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to serialize state: %w", err)
	}
	return writeFileAtomicWithRename(s.statePath, data, 0600, true, renameFile)
}
