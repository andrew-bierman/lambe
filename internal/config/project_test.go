package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeProject(t *testing.T, root string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(root, ProjectConfigRel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("harness: pi\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // beat the umask
		t.Fatal(err)
	}
	return p
}

func TestFindProjectWalksUpButStopsAtHome(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, "work", "p")
	deep := filepath.Join(proj, "a", "b")
	if err := os.MkdirAll(deep, 0o750); err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(writeProject(t, proj, 0o600))
	if got, err := FindProject(deep, home); err != nil || got != want {
		t.Fatalf("walk up: %q %v", got, err)
	}
	writeProject(t, home, 0o600) // at home itself: never read
	other := filepath.Join(home, "elsewhere")
	if err := os.MkdirAll(other, 0o750); err != nil {
		t.Fatal(err)
	}
	if got, err := FindProject(other, home); err != nil || got != "" {
		t.Fatalf("must stop at home: %q %v", got, err)
	}
	out := t.TempDir() // outside home: only the start folder
	writeProject(t, out, 0o600)
	sub := filepath.Join(out, "sub")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	if got, _ := FindProject(sub, home); got != "" {
		t.Fatalf("outside home must not walk up: %q", got)
	}
	if got, _ := FindProject(out, home); got == "" {
		t.Fatal("outside home still checks the start folder")
	}
}

func TestFindProjectRefusesUnsafeFiles(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, "p")
	writeProject(t, proj, 0o666)
	if got, err := FindProject(proj, home); err == nil || got != "" {
		t.Fatalf("world-writable must be refused: %q %v", got, err)
	}
	proj2 := filepath.Join(home, "q")
	target := writeProject(t, filepath.Join(home, "real"), 0o600)
	if err := os.MkdirAll(filepath.Join(proj2, ".lambe"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(proj2, ProjectConfigRel)); err != nil {
		t.Fatal(err)
	}
	if got, err := FindProject(proj2, home); err == nil || got != "" {
		t.Fatalf("symlink must be refused: %q %v", got, err)
	}
}

// An unreadable .lambe directory must not fall back to another config, but a
// file that merely has the name is not a project.
func TestFindProjectReportsAnUnreadableProject(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	home := t.TempDir()
	proj := filepath.Join(home, "p")
	dir := filepath.Dir(writeProject(t, proj, 0o600))
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // #nosec G302 -- a directory TempDir must remove
	if got, err := FindProject(proj, home); err == nil {
		t.Fatalf("unreadable project was ignored: %q", got)
	}
	other := filepath.Join(home, "q")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, ".lambe"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := FindProject(other, home); err != nil || got != "" {
		t.Fatalf("a .lambe file is not a project: %q %v", got, err)
	}
}
