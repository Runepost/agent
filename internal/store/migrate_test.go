package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMigrateMovesTheOldLayoutIntoRun(t *testing.T) {
	wd := t.TempDir()
	st := New(wd)
	for _, d := range []string{"tasks", "state", "locks", "archive", "controller", "flows", "prompts"} {
		os.MkdirAll(filepath.Join(st.Root, d), 0o755)
	}
	os.WriteFile(filepath.Join(st.Root, "tasks", "GH-1.md"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(st.Root, "config.yaml"), []byte("x"), 0o644)

	moved, err := st.Migrate()
	if err != nil || len(moved) != 5 {
		t.Fatalf("moved %v, err %v", moved, err)
	}
	if _, err := os.Stat(st.TaskFile("GH-1")); err != nil {
		t.Fatalf("task file not under run/: %v", err)
	}
	for _, keep := range []string{"flows", "prompts", "config.yaml"} {
		if _, err := os.Stat(filepath.Join(st.Root, keep)); err != nil {
			t.Fatalf("%s must stay where it is: %v", keep, err)
		}
	}
	if _, err := os.Stat(filepath.Join(st.Root, "tasks")); !os.IsNotExist(err) {
		t.Fatal("old tasks dir should be gone")
	}
	if moved, err := st.Migrate(); err != nil || len(moved) != 0 { // idempotent
		t.Fatalf("second run moved %v, err %v", moved, err)
	}
}

func TestMigrateNeverOverwritesRun(t *testing.T) {
	st := New(t.TempDir())
	os.MkdirAll(filepath.Join(st.Root, "tasks"), 0o755)
	os.MkdirAll(st.TasksDir(), 0o755)
	os.WriteFile(filepath.Join(st.TasksDir(), "new.md"), []byte("x"), 0o644)
	if moved, _ := st.Migrate(); len(moved) != 0 {
		t.Fatalf("moved %v over an existing run/tasks", moved)
	}
	if _, err := os.Stat(filepath.Join(st.TasksDir(), "new.md")); err != nil {
		t.Fatal(err)
	}
}
