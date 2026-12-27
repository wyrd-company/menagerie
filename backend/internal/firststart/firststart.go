// ---
// relationships:
//   implements: [menagerie, controller-and-agents]
//   references: [menagerie-data-loss, provisioning-declaration]
// ---

// Package firststart readies the data of a process that is both the controller and the
// agent of its host, before either runs.
//
// Up to an earlier release one database held what both have now. Such a database, and a
// new one, first takes over what earlier releases keep elsewhere on the host: the
// imports, each once and in one transaction with its mark. Then it is divided. No
// transaction covers two databases, so the division has steps, in this order:
//
//	Step                                                     Database         agent.db.new  agent.db
//	copied      a copy of the database is made beside it     undivided       -             -
//	imported    its schema is raised and the imports run     undivided       -             -
//	written     the agent's part is written to agent.db.new  undivided       whole         -
//	divided     the database loses the agent's part          the controller's  whole       -
//	in place    agent.db.new is renamed to agent.db          the controller's  -           the agent's
//
// While the database is undivided it is the whole truth, and an earlier release can have
// changed it since. So a start that finds it undivided does all steps anew, whatever
// it finds beside it, and one that finds it divided does the last one when
// agent.db.new is still there. A stop at any point therefore loses nothing:
//
//	The process stops             The next start finds           and
//	before or while copying       undivided, an unfinished copy  makes the copy again
//	after the copy                undivided, the copy            keeps the copy, and goes on
//	while it imports              undivided, some marks          runs the imports without a mark
//	while it writes agent.db.new  undivided, a part of it        writes it anew
//	before the division commits   undivided, all of it           writes it anew
//	after the division            divided, agent.db.new          renames it
//	after the last step           divided, agent.db              has nothing to do
//
// An agent.db that stands beside an undivided database is of a division before an
// earlier release was started again. It is kept under another name.
//
// The copy is the way back to the release that wrote the database: stop Menagerie,
// remove menagerie.db with its -wal and -shm files, give the copy its name, and start
// that release.
//
// When one of the two databases is lost, the other keeps its part. Without agent.db the
// names and keys are taken again from the definitions and containers. Without
// menagerie.db a start is a first start.
package firststart

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// The imports. Each has a mark in the data and runs at the first start whose schema has
// it, so a start that finds no database runs every one.
const (
	// markWorkspaces gives each workspace folder its workspace.
	markWorkspaces = 1
	// markProvisioned takes over the container names and Xolotl keys that a
	// host of an earlier release keeps in its retirement records, its
	// definitions and its containers.
	markProvisioned = 2
	// markApplied takes each workspace's applied version from its applied record.
	markApplied = 4
	// markSelections takes what each definition declares of its workspace's selection
	// and key. The agent finishes it with what the binding holds.
	markSelections = 5
)

// Runtime is what the imports read of the devcontainer runtime.
// *devcontainer.Runtime satisfies it.
type Runtime interface {
	Definition(folder string) (devcontainer.Definition, error)
	ContainerHolder(ctx context.Context, name string) (folder string, found bool, err error)
	ContainerNames(ctx context.Context, folder string) ([]string, error)
}

// Workspaces lists the workspace folders under the root. *workspace.Root
// satisfies it.
type Workspaces interface {
	Names() ([]string, error)
	FolderPath(name string) (string, error)
}

// Options compose a Run.
type Options struct {
	// Controller and Agent are the paths of the two databases.
	Controller, Agent string
	Runtime           Runtime
	Workspaces        Workspaces
	// Records are the retirement records of an earlier release.
	Records Records
	// WyrwoodAgent is provisioning.wyrwood.agent, or "" without that section.
	WyrwoodAgent string
	// WorkspaceRepository is the configuration's workspace-repository, "" for none.
	WorkspaceRepository string
	// Logf writes one line to the start log.
	Logf func(format string, args ...any)
	// reached is called after each step of the package documentation: a test's hook, nil
	// otherwise. Its error stops the start there.
	reached func(step string) error
}

// The steps of a division.
const (
	stepCopied   = "copied"
	stepImported = "imported"
	stepWritten  = "written"
	stepDivided  = "divided"
	stepInPlace  = "in place"
)

func (o Options) reach(step string) error {
	if o.reached == nil {
		return nil
	}
	return o.reached(step)
}

// Run opens both databases, ready for the controller and the agent.
func Run(ctx context.Context, o Options) (*store.Store, *agentstore.Store, error) {
	if err := o.divided(ctx); err != nil {
		return nil, nil, err
	}
	decided, err := store.Open(o.Controller)
	if err != nil {
		return nil, nil, err
	}
	held, err := OpenAgent(ctx, o)
	if err != nil {
		return nil, nil, errors.Join(err, decided.Close())
	}
	return decided, held, nil
}

// OpenAgent opens the agent's database. A new one takes the names and keys that this
// host's workspaces hold from their definitions and containers.
func OpenAgent(ctx context.Context, o Options) (*agentstore.Store, error) {
	held, err := agentstore.Open(o.Agent)
	if err != nil {
		return nil, err
	}
	if err := o.ready(ctx, held); err != nil {
		return nil, errors.Join(err, held.Close())
	}
	return held, nil
}

func (o Options) ready(ctx context.Context, held *agentstore.Store) error {
	folders, err := o.Workspaces.Names()
	if err != nil {
		return err
	}
	if err := o.importProvisioned(ctx, folders, func(run func(holder) error) (bool, error) {
		return held.Import(ctx, markProvisioned, func(tx *agentstore.Tx) error { return run(tx) })
	}); err != nil {
		return err
	}
	if o.WyrwoodAgent == "" {
		return nil
	}
	n, err := held.RecordAgent(ctx, o.WyrwoodAgent)
	if err == nil && n > 0 {
		o.Logf("menagerie: recorded Wyrwood agent %s on %d imported container names", o.WyrwoodAgent, n)
	}
	return err
}

// divided has the database divided, whatever step an earlier start came to.
func (o Options) divided(ctx context.Context) error {
	undivided, err := store.NeedsDivision(o.Controller)
	if err != nil {
		return err
	}
	unfinished := o.Agent + ".new"
	if undivided {
		if err := o.divide(ctx, unfinished); err != nil {
			return err
		}
		if err := o.reach(stepDivided); err != nil {
			return err
		}
	}
	if _, err := os.Stat(unfinished); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("the agent's data: %w", err)
	}
	if err := o.setAside(); err != nil {
		return err
	}
	if err := store.Settle(unfinished, o.Agent); err != nil {
		return fmt.Errorf("the agent's data: %w", err)
	}
	return o.reach(stepInPlace)
}

func (o Options) divide(ctx context.Context, unfinished string) error {
	copied, err := store.CopyUndivided(ctx, o.Controller)
	if err != nil {
		return err
	}
	if copied != "" {
		o.Logf("menagerie: this release keeps the agent's data in a database of its own; the database of the earlier release is kept as %s, for a return to that release", copied)
	}
	if err := o.reach(stepCopied); err != nil {
		return err
	}
	data, err := store.OpenUndivided(o.Controller)
	if err != nil {
		return err
	}
	if err := o.imports(ctx, data); err != nil {
		return errors.Join(err, data.Close())
	}
	if err := o.reach(stepImported); err != nil {
		return errors.Join(err, data.Close())
	}
	return data.Divide(ctx, func(part store.Divided) error {
		if err := keep(ctx, part, unfinished); err != nil {
			return fmt.Errorf("divide Menagerie's data: %w", err)
		}
		return o.reach(stepWritten)
	})
}

// keep writes the agent's part to a new database at path: what the host holds, and the
// assignments of its workspaces, which the controller's part gives.
func keep(ctx context.Context, part store.Divided, path string) error {
	for _, of := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(path + of); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	held, err := agentstore.Open(path)
	if err != nil {
		return err
	}
	err = held.Update(ctx, func(tx *agentstore.Tx) error {
		for _, h := range part.Holdings {
			// Whether its folder is there, the first look says.
			if err := errors.Join(tx.HasFolder(h.Workspace), tx.Add(kept(h))); err != nil {
				return err
			}
		}
		for _, id := range part.Imports {
			if err := tx.Imported(id); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && len(part.Holdings) > 0 {
		var revision int64
		var assignments []agentprotocol.Assignment
		if revision, assignments, err = controller.Assignments(part.Tx, store.LocalHost, 0); err == nil {
			_, _, err = held.Assign(ctx, revision, assignments, "")
		}
	}
	// The last connection that closes leaves the whole database in its one file.
	return errors.Join(err, held.Close())
}

// kept is a workspace of an undivided database as the agent keeps it.
func kept(h store.Holding) agentstore.Workspace {
	w := agentstore.Workspace{Name: h.Workspace, Named: agentstore.Named{Key: h.Key, Values: h.Values}, Removing: h.Removing,
		AppliedRevision: h.AppliedRevision, SelectionRevision: h.SelectionRevision}
	for _, n := range h.Names {
		w.Held.Names = append(w.Held.Names, agentstore.Name{Name: n.Name, Agent: n.Agent, Current: n.Current, BindingID: n.BindingID})
	}
	for _, k := range h.Keys {
		w.Held.Keys = append(w.Held.Keys, agentstore.Key(k))
	}
	if h.Failure != nil {
		failure := agentstore.ApplyFailure(*h.Failure)
		w.Failure = &failure
	}
	if !h.Imported {
		w.Declared = &agentstore.Declared{Policies: h.Declared.Policies, Values: h.Declared.Values}
	}
	return w
}

// setAside gives an agent.db of an earlier division another name.
func (o Options) setAside() error {
	if _, err := os.Stat(o.Agent); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("the agent's data: %w", err)
	}
	to := o.Agent + ".replaced"
	for n := 2; ; n++ {
		if _, err := os.Stat(to); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			return fmt.Errorf("the agent's data: %w", err)
		}
		to = fmt.Sprintf("%s.replaced-%d", o.Agent, n)
	}
	// Its log goes first, so that it never stands beside the new database.
	for _, of := range []string{"-shm", "-wal", ""} {
		if err := os.Rename(o.Agent+of, to+of); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("the agent's data: %w", err)
		}
	}
	o.Logf("menagerie: the agent's database of an earlier upgrade is kept as %s; this start made a new one from the database of the earlier release", to)
	return nil
}

// imports takes over what earlier releases keep elsewhere on the host, in this order.
func (o Options) imports(ctx context.Context, data *store.Undivided) error {
	folders, err := o.Workspaces.Names()
	if err != nil {
		return err
	}
	ran, err := data.Import(ctx, markWorkspaces, func(tx store.UndividedTx) error {
		for _, name := range folders {
			if err := tx.AddWorkspace(name); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("import the workspaces: %w", err)
	}
	if ran {
		o.Logf("menagerie: imported %d workspaces into Menagerie's data", len(folders))
	}
	if err := o.importProvisioned(ctx, folders, func(run func(holder) error) (bool, error) {
		return data.Import(ctx, markProvisioned, func(tx store.UndividedTx) error { return run(undividedHolder{tx}) })
	}); err != nil {
		return err
	}
	if err := o.importApplied(ctx, data); err != nil {
		return fmt.Errorf("import the applied versions: %w", err)
	}
	if err := o.importBackups(ctx, data, folders); err != nil {
		return fmt.Errorf("import the backup repository: %w", err)
	}
	if err := o.importSelections(ctx, data); err != nil {
		return fmt.Errorf("import the policy selections: %w", err)
	}
	return nil
}

// markApplied takes over the version last applied to each workspace that has a
// registered template and whose applied version and commit the data do not know, from
// its applied record, by the one rule of applied.Reading. A workspace with no template
// takes its version when it joins one.
func (o Options) importApplied(ctx context.Context, data *store.Undivided) error {
	known := 0
	ran, err := data.Import(ctx, markApplied, func(tx store.UndividedTx) error {
		names, err := tx.Workspaces()
		if err != nil {
			return err
		}
		for _, name := range names {
			current, err := tx.AppliedVersion(name)
			if err != nil {
				return err
			}
			id, err := tx.WorkspaceTemplate(name)
			if err != nil {
				return err
			}
			if current != (store.AppliedVersion{}) || id == "" {
				continue
			}
			read, err := o.readRecord(tx, name, id)
			if err != nil {
				return err
			}
			if read {
				known++
			}
		}
		return nil
	})
	if ran {
		o.Logf("menagerie: imported the applied versions of %d workspaces from their applied records", known)
	}
	return err
}

// readRecord gives a workspace the applied version that its record gives the template,
// and says whether it gives one.
func (o Options) readRecord(tx store.UndividedTx, name, template string) (bool, error) {
	folder, err := o.Workspaces.FolderPath(name)
	if err != nil {
		return false, nil
	}
	record, err := applied.Read(folder)
	if err != nil {
		return false, nil
	}
	tpl, err := tx.Template(template)
	if err != nil {
		return false, err
	}
	version := applied.Reading(record, tpl.ForRecord())
	return version != (store.AppliedVersion{}), tx.SetAppliedVersion(name, version)
}

// importBackups takes over the configuration's workspace-repository. That start, and no
// other, first gives each workspace folder that has no data its workspace, joined to the
// template its applied record names, so that a folder that was restored since an
// earlier release's first start takes the repository too. A workspace whose folder is
// away keeps its data.
func (o Options) importBackups(ctx context.Context, data *store.Undivided, folders []string) error {
	return backuprepos.Import(func(id int, fn func(*store.Tx) error) (bool, error) {
		return data.Import(ctx, id, func(tx store.UndividedTx) error {
			if o.WorkspaceRepository != "" {
				if err := o.addFolders(tx, folders); err != nil {
					return err
				}
			}
			return fn(tx.Tx)
		})
	}, o.WorkspaceRepository, o.Logf)
}

func (o Options) addFolders(tx store.UndividedTx, folders []string) error {
	templates, err := tx.Templates()
	if err != nil {
		return err
	}
	for _, name := range folders {
		exists, err := tx.Exists(name)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if err := tx.AddWorkspace(name); err != nil {
			return err
		}
		folder, err := o.Workspaces.FolderPath(name)
		if err != nil {
			return err
		}
		source := applied.Source(folder)
		i := slices.IndexFunc(templates, func(t store.Template) bool { return t.Source == source })
		if i < 0 {
			continue
		}
		if err := tx.SetWorkspaceTemplate(name, templates[i].ID); err != nil {
			return err
		}
		if _, err := o.readRecord(tx, name, templates[i].ID); err != nil {
			return err
		}
	}
	return nil
}

// markSelections takes what each workspace's definition declares. It asks Wyrwood for
// nothing: a workspace whose current name is the declared one waits for its agent to
// read the binding.
func (o Options) importSelections(ctx context.Context, data *store.Undivided) error {
	_, err := data.Import(ctx, markSelections, func(tx store.UndividedTx) error {
		names, err := tx.Workspaces()
		if err != nil {
			return err
		}
		for _, name := range names {
			folder, err := o.Workspaces.FolderPath(name)
			if err != nil {
				return err
			}
			def, _ := o.Runtime.Definition(folder)
			holding, err := tx.Holding(name)
			if err != nil {
				return err
			}
			var declared store.Declared
			var key *provisioning.Key
			declared.Policies, declared.Values, key = provisioning.DeclaredSelection(def)
			if key != nil {
				declared.Key = (*store.HeldKey)(key)
			}
			bound := def.Block != nil && def.ContainerName != "" &&
				slices.ContainsFunc(holding.Names, func(n store.HeldName) bool { return n.Current && n.Name == def.ContainerName })
			if err := tx.ImportSelection(name, declared, bound); err != nil {
				return err
			}
			if !bound {
				o.reportValues(name, declared.Values)
			}
		}
		return nil
	})
	return err
}

// reportValues names each imported value that is not the workspace's name, so that an
// operator sees a workspace whose values reach past its own key.
func (o Options) reportValues(name string, values map[string]string) {
	for _, value := range slices.Sorted(maps.Keys(values)) {
		if values[value] != name {
			o.Logf("menagerie: imported value %s=%s of workspace %s differs from its name", value, values[value], name)
		}
	}
}
