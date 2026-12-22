package branchingorchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// newTestStore opens the 5.1 state store and registers its cleanup.
func newTestStore(t *testing.T, dir string) *Store {
	t.Helper()
	store, err := OpenStore(dir, "5.1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

// TestStepRecordObserveUnknown checks deduplication and receipt timestamps.
func TestStepRecordObserveUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, reason    string
		count, receipts int
	}{
		{"same reason replaces previous timestamp", "outage", 2, 1},
		{"different reason adds observation", "conflict", 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := &StepRecord{}
			record.observeUnknown(time.Unix(1, 0).UTC(), "outage")
			now := time.Unix(2, 0).UTC()
			record.observeUnknown(now, tc.reason)
			if record.Status != StatusUnknown || record.Error != tc.reason || record.UnknownObservations != tc.count || len(record.Receipts) != tc.receipts || record.Receipts[tc.receipts-1] != now.Format(time.RFC3339Nano)+": "+tc.reason {
				t.Fatalf("unexpected observation: %+v", record)
			}
		})
	}
}

// denyStateRename injects a failure at the final atomic replacement.
func denyStateRename(string, string) error { return os.ErrPermission }

// TestStoreSave checks roundtrip fidelity, receipt capping, and atomic rename failure.
func TestStoreSave(t *testing.T) {
	for _, tc := range []struct {
		name       string
		receipts   int
		failRename bool
	}{
		{"roundtrip preserves state and small receipt history", 2, false},
		{"receipt history capped at 20 and legacy merge SHA retained", 23, false},
		{"atomic rename failure leaves prior state and no temp file", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := newTestStore(t, dir)
			stamp := time.Unix(5, 0).UTC()
			record := &StepRecord{ID: "step", Status: StatusDone, PRNumber: 5, PRURL: "https://example.invalid/5", StartedAt: &stamp, EndedAt: &stamp, Receipts: []string{"GitHub reconciliation: PR #5 merged as fixture"}, UnknownObservations: 3}
			for i := 1; i < tc.receipts; i++ {
				record.Receipts = append(record.Receipts, stamp.Add(time.Duration(i)*time.Second).String())
			}
			wantReceipts := append([]string(nil), record.Receipts[max(0, tc.receipts-20):]...)
			state := &State{Versions: *versionsFixture(), ReleaseRepoSHA: "base", Steps: map[string]*StepRecord{record.ID: record}}
			if err := store.Save(state); err != nil {
				t.Fatal(err)
			}
			if tc.failRename {
				original := readFile(t, store.statePath)
				previous := renameFile
				renameFile = denyStateRename
				t.Cleanup(func() { renameFile = previous })
				changed := *state
				changed.Steps = stateWith(map[string]StepStatus{"partial": StatusDone}).Steps
				requireErrorContains(t, store.Save(&changed), "permission denied")
				if got := readFile(t, store.statePath); got != original {
					t.Fatal("failed rename modified original state")
				}
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 2 {
					t.Fatalf("expected only state and lock files, got %v", entries)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			loaded, err := newTestStore(t, dir).LoadOrCreate(versionsFixture())
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(state, loaded); diff != "" {
				t.Fatalf("roundtrip (-want +got):\n%s", diff)
			}
			got := loaded.Steps[record.ID]
			if diff := cmp.Diff(wantReceipts, got.Receipts); diff != "" {
				t.Errorf("receipts (-want +got):\n%s", diff)
			}
			if loaded.Version != "5.1" || loaded.SchemaVersion != schemaVersion || got.UnknownObservations != 0 || got.prerequisiteMergeSHA() != "fixture" {
				t.Errorf("unexpected persisted state: %+v, record: %+v", loaded, got)
			}
		})
	}
}

// TestStoreLoadOrCreate checks fresh state and rejects unreadable persisted state.
func TestStoreLoadOrCreate(t *testing.T) {
	for _, tc := range []struct{ name, data, wantErr string }{
		{"missing state creates fresh state", "", ""},
		{"invalid JSON", "{not json", "is corrupt, refusing to continue"},
		{"null record", `{"schemaVersion":1,"version":"5.1","steps":{"pre:configs-pr":null}}`, `null record for step "pre:configs-pr"`},
		{"unsupported schema", `{"schemaVersion":99,"version":"5.1"}`, "unsupported schema version 99"},
		{"version mismatch", `{"schemaVersion":1,"version":"4.19","steps":{}}`, "is for version 4.19, expected 5.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t, t.TempDir())
			if tc.data != "" {
				if err := os.WriteFile(store.statePath, []byte(tc.data), 0644); err != nil {
					t.Fatal(err)
				}
			}
			got, err := store.LoadOrCreate(versionsFixture())
			if tc.wantErr != "" {
				requireErrorContains(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := &State{SchemaVersion: schemaVersion, Version: "5.1", Versions: *versionsFixture(), Steps: map[string]*StepRecord{}}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("fresh state (-want +got):\n%s", diff)
			}
		})
	}
}

// TestStoreLock checks version-scoped exclusion and release.
func TestStoreLock(t *testing.T) {
	for _, tc := range []struct {
		name, version, wantErr string
		release                bool
	}{
		{"concurrent run of same version is refused", "5.1", "appears to be in progress", false},
		{"concurrent run of different version is permitted", "5.2", "", false},
		{"same version can reopen after lock release", "5.1", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := newTestStore(t, dir)
			if tc.release {
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
			}
			other, err := OpenStore(dir, tc.version)
			if tc.wantErr != "" {
				requireErrorContains(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := other.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, lockFileName(tc.version))); !os.IsNotExist(err) {
				t.Errorf("lock file remains after Close: %v", err)
			}
		})
	}
}

// TestFailedSteps checks that failures are selected and sorted.
func TestFailedSteps(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses map[string]StepStatus
		want     string
	}{
		{"empty state", nil, ""},
		{"failures only in sorted order", map[string]StepStatus{"z": StatusFailed, "b": StatusWaitingMerge, "a": StatusFailed, "c": StatusDone}, "a,z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(FailedSteps(stateWith(tc.statuses)), ","); got != tc.want {
				t.Errorf("FailedSteps() = %q, want %q", got, tc.want)
			}
		})
	}
}
