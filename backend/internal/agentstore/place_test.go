package agentstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

func TestMain(m *testing.M) {
	WatchEvery = time.Millisecond
	os.Exit(m.Run())
}

// place opens a job's place on the workspace alpha.
func (r *roots) place(removes bool) *Place {
	r.t.Helper()
	p, err := r.s.Place(r.t.Context(), r.root, "alpha", removes)
	must(r.t, err)
	r.t.Cleanup(func() {
		if err := p.Close(); err != nil {
			r.t.Error(err)
		}
	})
	return p
}

// began is a host with the workspace alpha.
func began(t *testing.T) *roots {
	r := newRoots(t)
	r.is("first", "alpha/.git/HEAD", "alpha/file")
	r.looks("the root", false)
	r.has("alpha")
	return r
}

func TestAJobIsWhereItBegan(t *testing.T) {
	for name, c := range map[string]struct {
		removes bool
		does    func(r *roots)
		// lost says that the root went, and text is in the error, "" for none.
		lost bool
		text string
	}{
		"nothing happens": {does: func(*roots) {}},
		"the root is replaced by an empty folder": {does: func(r *roots) { r.is("mountpoint") },
			lost: true, text: "was replaced by another folder meanwhile"},
		"the root is replaced by one of the host's": {does: func(r *roots) { r.is("rebooted", "alpha/.git/HEAD") },
			lost: true, text: "was replaced by another folder meanwhile"},
		"the root is gone": {does: func(r *roots) { must(r.t, os.Remove(r.path)) },
			lost: true, text: "cannot be read any more"},
		"the folder is replaced": {does: func(r *roots) {
			must(r.t, os.Rename(filepath.Join(r.path, "alpha"), filepath.Join(r.path, "beta")), os.Mkdir(filepath.Join(r.path, "alpha"), 0o755))
		}, text: "was replaced by another one"},
		"the folder is removed": {does: func(r *roots) { must(r.t, os.RemoveAll(filepath.Join(r.path, "alpha"))) },
			text: "was removed while the job ran"},
		"the folder is removed by the job": {removes: true, does: func(r *roots) { must(r.t, os.RemoveAll(filepath.Join(r.path, "alpha"))) }},
	} {
		t.Run(name, func(t *testing.T) {
			r := began(t)
			p := r.place(c.removes)
			must(t, p.Here())
			c.does(r)
			err := p.Here()
			if errors.As(err, new(*workspace.Unusable)) != c.lost || (err != nil) != (c.text != "") || err != nil && !strings.Contains(err.Error(), c.text) {
				t.Errorf("the job is told %v", err)
			}
		})
	}
	t.Run("another root than the host's", func(t *testing.T) {
		r := began(t)
		r.is("mountpoint")
		if _, err := r.s.Place(t.Context(), r.root, "alpha", false); !errors.As(err, new(*workspace.Unusable)) {
			t.Errorf("the job has a place: %v", err)
		}
	})
}

// What a job does by its own path is in the folder that it began in, whatever the usual path
// leads to.
func TestAJobWorksInTheFolderThatItBeganIn(t *testing.T) {
	r := began(t)
	p := r.place(false)
	r.is("other", "alpha/")
	must(t, os.WriteFile(filepath.Join(p.Own(), "written"), nil, 0o644))
	if _, err := os.Lstat(filepath.Join(r.dir, "first", "alpha", "written")); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(filepath.Join(r.dir, "other", "alpha", "written")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the other folder has it too: %v", err)
	}
	_, err := os.ReadFile(filepath.Join(p.Own(), "absent"))
	if text := p.Named(err.Error()); text != "open "+filepath.Join(r.path, "alpha", "absent")+": no such file or directory" {
		t.Errorf("the error is %s", text)
	}
}

// A root that was away for a while can have had Docker or the template service work in what was
// there instead. So its return does not make the job right again. While the job waits for an
// answer, nobody works.
func TestAJobKnowsThatItsRootWasAway(t *testing.T) {
	goes := func(r *roots, p *Place, seen bool) {
		r.t.Helper()
		r.is("mountpoint")
		for end := time.Now().Add(10 * time.Second); seen; time.Sleep(time.Millisecond) {
			p.mu.Lock()
			lost := p.lost
			p.mu.Unlock()
			if lost != nil {
				break
			}
			if time.Now().After(end) {
				r.t.Fatal("nobody looked")
			}
		}
		if !seen {
			time.Sleep(20 * WatchEvery)
		}
		r.is("first")
	}
	r := began(t)
	p := r.place(false)
	goes(r, p, true)
	for range 2 {
		if err := p.Here(); !errors.As(err, new(*workspace.Unusable)) {
			t.Errorf("after it came back the job is told %v", err)
		}
	}

	p = r.place(false)
	p.Rest()
	goes(r, p, false)
	must(t, p.Here())
	goes(r, p, true)
	if err := p.Here(); !errors.As(err, new(*workspace.Unusable)) {
		t.Errorf("after the answer the job is told %v", err)
	}
}

// A check that has found the root gone is not taken back by the next one, whoever looks at the
// path between the two.
func TestAJobThatWasToldThatItsRootWentStaysTold(t *testing.T) {
	every := WatchEvery
	WatchEvery = time.Hour
	defer func() { WatchEvery = every }()
	r := began(t)
	p := r.place(false)
	r.is("mountpoint")
	if err := p.Here(); !errors.As(err, new(*workspace.Unusable)) {
		t.Errorf("the job is told %v", err)
	}
	r.is("first")
	if err := p.Here(); !errors.As(err, new(*workspace.Unusable)) {
		t.Errorf("after it came back the job is told %v", err)
	}
	p.Rest()
	must(t, p.Here())
}

func TestACreateMakesTheFolderInTheHostsRootOnly(t *testing.T) {
	holds := func(r *roots, root string, there bool) {
		r.t.Helper()
		if _, err := os.Lstat(filepath.Join(r.dir, root, "alpha")); err != nil == there {
			r.t.Errorf("the folder alpha in %s: %v", root, err)
		}
	}
	known := func(r *roots, there bool) {
		r.t.Helper()
		if known, err := r.s.Known(r.t.Context()); err != nil || (len(known.Folders) == 1) != there {
			r.t.Errorf("known is %+v, %v", known, err)
		}
	}
	begin := func(t *testing.T) (*roots, *Place) {
		r := newRoots(t)
		return r, r.place(false)
	}
	t.Run("it does", func(t *testing.T) {
		r, p := begin(t)
		must(t, p.Make(t.Context(), "one"), p.Here())
		holds(r, "first", true)
		h, err := r.s.Holding(t.Context(), "alpha")
		if err != nil || h.Folder != (Folder{There: true, ID: "one"}) {
			t.Errorf("the folder is %+v, %v", h.Folder, err)
		}
	})
	t.Run("somebody else did", func(t *testing.T) {
		r, p := begin(t)
		must(t, os.Mkdir(filepath.Join(r.path, "alpha"), 0o755))
		if err := p.Make(t.Context(), "one"); !errors.Is(err, os.ErrExist) {
			t.Errorf("the job is told %v", err)
		}
		holds(r, "first", true)
		known(r, false)
	})
	t.Run("the root went", func(t *testing.T) {
		r, p := begin(t)
		r.is("mountpoint")
		if err := p.Make(t.Context(), "one"); !errors.As(err, new(*workspace.Unusable)) {
			t.Errorf("the job is told %v", err)
		}
		holds(r, "first", false)
		holds(r, "mountpoint", false)
		known(r, false)
	})
	// The path leads to the root of the job, and the data have another one since.
	t.Run("another root is the host's", func(t *testing.T) {
		r, p := begin(t)
		p.Rest()
		r.is("other")
		r.looks("the other root", false)
		r.is("first")
		must(t, p.Here())
		if err := p.Make(t.Context(), "one"); !errors.As(err, new(*workspace.Unusable)) {
			t.Errorf("the job is told %v", err)
		}
		holds(r, "first", false)
		known(r, false)
	})
}

// What was made in another folder than the root is named, for nobody else will look for it.
func TestAJobNamesWhatTheOtherFolderHas(t *testing.T) {
	r := began(t)
	p := r.place(false)
	r.is("mountpoint")
	if text := p.Elsewhere(); text != "" {
		t.Errorf("of an empty folder it says %s", text)
	}
	r.is("mountpoint", "alpha/")
	if text := p.Elsewhere(); !strings.Contains(text, "the other folder has a folder alpha") {
		t.Errorf("of a folder with one of the name it says %q", text)
	}
	r.is("first")
	if text := p.Elsewhere(); !strings.Contains(text, "the workspace root is back by now") {
		t.Errorf("of the root that is back it says %q", text)
	}
}
