package watch

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/jssblck/akari/internal/client/discover"
)

// A Grok 2 session has no transcript of its own to watch: a change to what it is
// made from has to start a discovery pass.
func TestGrokStoreChangeSchedulesRefresh(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "0000aaaa")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fsw.Close() })
	w := New([]discover.Root{{Agent: "grok", Dir: root}}, nil, Options{})
	for name, want := range map[string]bool{
		"session.sqlite":      true,
		"session.sqlite-wal":  true,
		"usage.json":          true,
		"session.sqlite-shm":  false, // written by readers too
		"grok-last-active-at": false,
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		sr := &storeRefresh{}
		w.handleEvent(fsw, fsnotify.Event{Name: path, Op: fsnotify.Write}, map[discover.File]fileMeta{}, map[discover.File]time.Time{}, sr)
		if sr.pending != want {
			t.Errorf("%s: refresh pending = %v, want %v", name, sr.pending, want)
		}
	}
}
