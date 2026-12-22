package oops

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// hold opens p the way a virus scanner may: nobody else can open it until
// it is released a moment later.
func hold(t *testing.T, p string) {
	t.Helper()
	w, err := syscall.UTF16PtrFromString(p)
	must(t, err)
	h, err := syscall.CreateFile(w, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, 0, 0)
	must(t, err)
	done := make(chan struct{})
	go func() {
		time.Sleep(200 * time.Millisecond)
		syscall.CloseHandle(h)
		close(done)
	}()
	t.Cleanup(func() { <-done })
}

func TestFilesInUseForAMoment(t *testing.T) {
	d := realPath(t.TempDir())
	write(t, d+"/a.txt", "one")
	id := save(t, d).ID
	s, err := openStore(false)
	must(t, err)
	defer s.close()
	m, err := s.byID(id)
	must(t, err)
	es, err := s.readEntries(m)
	must(t, err)

	hold(t, m.path)
	if _, err := s.snaps(d); err != nil {
		t.Errorf("listing snapshots: %v", err)
	}
	hold(t, m.path)
	if _, err := s.readEntries(m); err != nil {
		t.Errorf("reading a snapshot: %v", err)
	}
	for _, e := range es {
		if e.Kind == kindFile {
			hold(t, s.objPath(e.Hash))
			f, err := s.open(e.Hash)
			if err != nil {
				t.Fatalf("opening a stored file: %v", err)
			}
			f.Close()
		}
	}

	_, err = doProtect(d, false, big)
	must(t, err)
	defer doProtect(d, true, big)
	hold(t, protectedFile())
	if len(protectedList()) == 0 {
		t.Error("the list of protected folders looked empty")
	}

	must(t, s.addStep(Step{Session: "busy", ID: "1", Phase: "pre"}))
	j := filepath.Join(s.dir, "steps", journalName("busy"))
	hold(t, j)
	if len(readJournal(j)) != 1 {
		t.Error("the session's steps were not found")
	}
	hold(t, j)
	if err := s.addStep(Step{Session: "busy", ID: "1", Phase: "post"}); err != nil {
		t.Errorf("recording a step: %v", err)
	}
}
