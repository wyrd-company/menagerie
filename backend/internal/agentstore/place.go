// ---
// relationships:
//   implements: [controller-and-agents]
//   references: [workspace-root, workspace]
// ---

package agentstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// Place is where a job works: the folder of its workspace, in the workspace root of this host,
// which it holds open for as long as the job runs. What this process does itself it does in
// that root, whatever is at the path of the root by then. What the job has others do at that
// path, Docker or the template service, stands between two calls of Here.
//
// The other one can have worked in a root that has gone again by then. So the path is looked
// at all the time as well, and once it has led to another folder, Here fails also when it
// leads to the right one again.
type Place struct {
	data *Store
	root *workspace.Opened
	name string
	// folder is the identity of the workspace's folder, "" when it is not there. removes
	// says that the job removes it.
	folder  string
	removes bool

	closed  chan struct{}
	watched sync.WaitGroup
	mu      sync.Mutex
	// lost is why the path has led to another folder since the job began or rested.
	// resting says that nobody works there now.
	lost    error
	resting bool
}

// hereWait is how long the workspace root may take to answer Here.
const hereWait = 10 * time.Second

// WatchEvery is how often the path of the workspace root is looked at while a job runs. A disk
// that goes away and comes back takes longer. Only a test changes it, before any job.
var WatchEvery = 500 * time.Millisecond

// Place opens the workspace root for a job on a workspace, and refuses one that is not this
// host's; see Open. removes says that the job is to remove the workspace's folder.
func (s *Store) Place(ctx context.Context, root *workspace.Root, name string, removes bool) (*Place, error) {
	opened, err := s.Open(ctx, root)
	if err != nil {
		return nil, err
	}
	folder, err := opened.Folder(name)
	if err != nil {
		return nil, errors.Join(err, opened.Close())
	}
	p := &Place{data: s, root: opened, name: name, folder: folder, removes: removes, closed: make(chan struct{})}
	ticker := time.NewTicker(WatchEvery)
	p.watched.Go(func() { p.watch(ticker) })
	return p, nil
}

// watch looks at the path of the workspace root until the place is closed.
func (p *Place) watch(ticker *time.Ticker) {
	defer ticker.Stop()
	for {
		select {
		case <-p.closed:
			return
		case <-ticker.C:
		}
		err := p.root.AtItsPath()
		p.mu.Lock()
		if !p.resting {
			p.loses(err)
		}
		p.mu.Unlock()
	}
}

// loses remembers the first loss of the root. p.mu is held.
func (p *Place) loses(err error) {
	if p.lost == nil {
		p.lost = err
	}
}

// Rest says that nobody works in the workspace until the next call of Here, as while a job
// waits for an answer. A root that goes away and comes back meanwhile is none of its concern.
func (p *Place) Rest() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resting, p.lost = true, nil
}

// Here fails when the path of the workspace root no longer leads to the root that the job
// began in, as a *workspace.Unusable, or that of the workspace not to its folder. It is
// os.ErrExist when there was no folder, and somebody else has made one. A root that does not
// answer is not there.
func (p *Place) Here() error {
	p.mu.Lock()
	lost := p.lost
	p.resting = false
	p.mu.Unlock()
	if lost != nil {
		return lost
	}
	found := make(chan error, 1)
	was := p.folder
	go func() { found <- p.here(was) }()
	timer := time.NewTimer(hereWait)
	defer timer.Stop()
	select {
	case err := <-found:
		return err
	case <-timer.C:
		return &workspace.Unusable{Message: "the workspace root does not answer any more"}
	}
}

func (p *Place) here(was string) error {
	if err := p.root.AtItsPath(); err != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.loses(err)
		return err
	}
	folder, err := p.root.Folder(p.name)
	switch {
	case err != nil:
		return err
	case folder == was, folder == "" && p.removes:
		return nil
	case was == "":
		return fmt.Errorf("a folder %s came into the workspace root while the job ran, which the job did not make: %w", p.name, os.ErrExist)
	case folder == "":
		return fmt.Errorf("the folder of workspace %s was removed while the job ran", p.name)
	}
	return fmt.Errorf("the folder of workspace %s was replaced by another one while the job ran", p.name)
}

// Make makes the folder of the workspace that a create is for, which its assignment gives
// this ID. It is os.ErrExist when there is one.
func (p *Place) Make(ctx context.Context, id string) error {
	if err := p.Here(); err != nil {
		return err
	}
	folder, err := p.root.Make(p.name)
	if err != nil {
		return err
	}
	p.folder = folder
	recorded, err := p.data.made(ctx, p.name, id, p.root.Identity())
	if err == nil && !recorded {
		err = &workspace.Unusable{Message: "the workspace root was replaced by another folder meanwhile"}
	}
	if err != nil {
		// Nobody knows of it, and nothing is in it.
		if removed := p.root.Unmake(p.name); removed != nil {
			return errors.Join(err, removed)
		}
		p.folder = ""
		return err
	}
	return nil
}

// Elsewhere is what a job that lost its place has to say of the folder that was there instead: it
// can have a folder of the workspace's name, which the job had Docker or the template service
// make, or which one of them made by itself.
func (p *Place) Elsewhere() string {
	if p.root.AtItsPath() == nil {
		return "the workspace root is back by now; what Docker or the template service did meanwhile, they did in the other folder"
	}
	if _, err := os.Lstat(p.root.Path(p.name)); err == nil {
		return fmt.Sprintf("the other folder has a folder %s, which is not the workspace, and which holds what this job or Docker made there", p.name)
	}
	return ""
}

// Own is a path of the workspace's folder for what this process does itself.
func (p *Place) Own() string { return p.root.Own(p.name) }

// Named is a text in which Own has the path that everyone knows.
func (p *Place) Named(text string) string {
	return strings.ReplaceAll(text, p.root.OwnRoot(), p.root.Path("")+"/")
}

// Close ends the use of what Own gave.
func (p *Place) Close() error {
	close(p.closed)
	p.watched.Wait()
	return p.root.Close()
}
