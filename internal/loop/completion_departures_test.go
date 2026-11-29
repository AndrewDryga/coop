package loop

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestUnrestoredCompletionDepartures(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(*testing.T) []string
		departed []string
		restored []string
		want     []string
		wantErr  bool
	}{
		{
			name: "discount restored departure and retain direct archive departure",
			setup: func(t *testing.T) []string {
				root := t.TempDir()
				writeTaskFile(t, filepath.Join(root, stateInProgress, "restored", "task.md"), "# restored\n")
				writeTaskFile(t, filepath.Join(root, stateInProgress, "direct", "task.md"), "# direct\n")
				return []string{root}
			},
			departed: []string{"restored", "direct"},
			restored: []string{"restored"},
			want:     []string{"direct"},
		},
		{
			name: "reject restored duplicate across roots",
			setup: func(t *testing.T) []string {
				first, second := t.TempDir(), t.TempDir()
				writeTaskFile(t, filepath.Join(first, stateInProgress, "ambiguous", "task.md"), "# live copy\n")
				writeTaskFile(t, filepath.Join(second, stateDone, "ambiguous", "task.md"), "# archived copy\n")
				return []string{first, second}
			},
			departed: []string{"ambiguous", "direct"},
			restored: []string{"ambiguous"},
			wantErr:  true,
		},
		{
			name: "report malformed task metadata",
			setup: func(t *testing.T) []string {
				root := t.TempDir()
				writeTaskFile(t, filepath.Join(root, stateTodo, "malformed", "task.md"), "# malformed\n")
				taskFile := filepath.Join(root, stateTodo, "malformed", "task.md")
				if err := os.Remove(taskFile); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(taskFile, 0o755); err != nil {
					t.Fatal(err)
				}
				return []string{root}
			},
			departed: []string{"restored"},
			restored: []string{"restored"},
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hosts := tt.setup(t)
			hostsBefore := slices.Clone(hosts)
			departed, restored := slices.Clone(tt.departed), slices.Clone(tt.restored)
			got, err := unrestoredCompletionDepartures(hosts, departed, restored)
			if (err != nil) != tt.wantErr {
				t.Fatalf("unrestoredCompletionDepartures() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && !slices.Equal(got, tt.want) {
				t.Errorf("unrestoredCompletionDepartures() = %v, want %v", got, tt.want)
			}
			if !slices.Equal(departed, tt.departed) {
				t.Errorf("departed input changed to %v, want %v", departed, tt.departed)
			}
			if !slices.Equal(restored, tt.restored) {
				t.Errorf("restored input changed to %v, want %v", restored, tt.restored)
			}
			if !slices.Equal(hosts, hostsBefore) {
				t.Errorf("hosts input changed to %v, want %v", hosts, hostsBefore)
			}
		})
	}
}
