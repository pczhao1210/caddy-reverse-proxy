package persistence

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirectorySyncFailureRestoresPreviousState(t *testing.T) {
	for _, scenario := range []string{"existing", "missing", "restore-sync-failed"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if scenario != "missing" {
				if err := os.WriteFile(path, []byte(`{"revision":1}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			failure := errors.New("directory sync failed")
			calls := 0
			err := replaceAndSync(path, []byte(`{"revision":2}`), func() error {
				calls++
				if calls == 1 || scenario == "restore-sync-failed" {
					return failure
				}
				return nil
			})
			if !errors.Is(err, failure) || calls != 2 || strings.Contains(err.Error(), "unconfirmed") != (scenario == "restore-sync-failed") {
				t.Fatalf("unexpected compensation result: %v, sync calls=%d", err, calls)
			}
			data, err := os.ReadFile(path)
			if scenario == "missing" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("first write survived a failed commit")
				}
			} else if err != nil || string(data) != `{"revision":1}` {
				t.Fatal("previous state was not restored", err)
			}
		})
	}
}
