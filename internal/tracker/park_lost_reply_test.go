package tracker

import (
	"os"
	"path/filepath"
	"testing"
)

// A park whose write lands but whose reply is lost must not be reported as
// refused: the guarded blocked fallback would lose the race against itself.
func TestLocalParkWithALostReply(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bd")
	script := `#!/bin/sh
cd "` + dir + `" || exit 1
case " $* " in
*" update "*) if [ -e landed ]; then exit 13; fi; : >landed; exit 1 ;;
*" show "*)
	if [ -e landed ]; then
		echo '[{"id":"t-1","status":"needs-human","metadata":{"lambe_action_receipt":"r1"}}]'
	else
		echo '[{"id":"t-1","status":"open"}]'
	fi ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	shell := NewShellTransport(bin, dir, "a")
	l := &Local{Beads: &Beads{t: shell, actor: "a"}, shell: shell}
	if err := l.Park(t.Context(), "t-1", "stop", "r1"); err != nil {
		t.Fatalf("park = %v, want success", err)
	}
}
