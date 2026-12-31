// Package resource defines the contract every resource type implements, and
// the type-erased form the engine works with.
package resource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Ctx is passed to every resource operation.
type Ctx struct {
	context.Context
	// DataDir is where a type keeps records of its own that Read needs and
	// its data in state cannot carry, such as archive's manifests. Types make
	// it with os.MkdirAll(c.DataDir, 0o700) and delete their files there in
	// Delete.
	DataDir string
	// Managed holds every path a resource in the graph manages: the IDs of
	// path-claiming types (file, directory, symlink, ...), the paths of
	// FileOwner and PathKeeper types, and the paths of records leaving the
	// config whose removal deletes them. A directory that purges unmanaged
	// entries keeps these. A path that leads through a symlink is in it as
	// written, as resolved (RealEntry), and under each directory that a
	// resource manages by another path; so are those in Leaving. While a
	// record is deleted, the paths of what the plan forgets are in it as well:
	// that removal leaves them.
	Managed map[string]bool
	// Secret holds the paths of files whose content a resource in the
	// config, or the spec a record was last applied with, hides from plans
	// (SecretKeeper), and of those that hold a sensitive value. A change to such a file shows no text diff, whichever
	// resource makes it: the diff's context lines, or the lines it removes,
	// could be the hidden ones.
	Secret map[string]bool
	// Reveal is set while a plan is made for a person who asked to see what is
	// hidden: Secret is then empty, and Preview hides nothing.
	Reveal bool
	// Holds has "<type> <id>" of every resource that was given a sensitive
	// value, by the config or when it was last applied. What a program prints
	// for one is hidden: it can have the value in a spelling of its own.
	Holds map[string]bool
	// HideOutput is set while an operation of such a resource runs: errors of
	// commands have none of what these printed, and Shown gives none.
	HideOutput bool
	// ShowOutput is set in a run for a person who asked to see what is hidden:
	// errors and log lines have the output all the same. What a type observes
	// goes by HideOutput alone, since the state and a saved plan keep it.
	ShowOutput bool
	// Files holds the content that the config gives files (ContentGiver), by
	// their paths: what they have once their resources are applied, which a
	// plan runs before.
	Files map[string][]byte
	// Leaving holds the paths in Managed that only records leaving the
	// config hold: their resource left it, or now has another path. Their
	// removal deletes them, so they keep no directory above them in place. A
	// path whose resource left the config, and whose removal leaves what is
	// there (Deleter), is in Leaving alone when that removal is sure to come
	// before all resources in the config: a directory above it can purge that.
	// While a record is deleted, its path is among them too unless a
	// resource in the config has that path on the host, such as an archive
	// extracted into a directory that leaves the config: then it stays.
	Leaving map[string]bool
	// Absent holds the paths in Managed that resources in the config only
	// keep off the host (Absenter). What is at one is that resource's to
	// delete, so a purge leaves it alone, but it keeps no directory above it in
	// place.
	Absent map[string]bool
	// Declared maps "<type> <id>" of every resource in the config, and of
	// every record that is forgotten, to its decoded spec (a *S of its
	// type). A removal that would take along what one of them keeps leaves
	// it in place, as a user's removal keeps the group of its name that a
	// group resource manages; the spec tells a resource that keeps its
	// object from one that wants it gone (absent). A path-claiming resource
	// is in it by every name its path has in Managed. While the old record of a
	// replaced resource is deleted first (DeleteBeforeReplace), the resource
	// itself is not in it by its ID, but in Replacement.
	Declared map[string]any
	// Forgotten holds the keys of Declared that a forgotten record alone
	// has: what it describes stays on the host, and no apply changes it.
	Forgotten map[string]bool
	// Removing maps "<type> <id>" of every record whose removal deletes what it
	// describes, or the files of a setting (FileOwner), to the decoded spec of
	// its last apply. No resource in the config has it, and what looks for such
	// things (Surveyor) leaves it to that removal.
	Removing map[string]any
	// RemovedLast holds "<type> <id>" of every record the plan deletes only
	// once the resources in the config are applied, such as the old one of a
	// replaced resource: its removal finds them on the host, as
	// RemovalChecker's CheckRemovals must know. A replaced one that goes
	// before what it triggers is in it too, and finds its own replacement but
	// not all that comes later, unless its type is a DeleteUnused or
	// DeleteLast one. It is set for that call.
	RemovedLast map[string]bool
	// Replacement is the decoded spec of the resource that is created right
	// after the record being deleted, or nil: a file_line whose replacement
	// finds its line leaves it where it is.
	Replacement any
	// Applied is, while a resource is updated or the update is previewed, the
	// decoded spec it was last applied with, or nil when that no longer decodes:
	// what tend itself did to the resource, such as locking a file that is now to
	// be deleted.
	Applied any
	// Recorded is, while a resource is updated or the update is previewed, what
	// was observed of it at the last apply, or nil when there was none: it tells
	// what tend brought to the host from what was done there since.
	Recorded map[string]any
	// Cleared is set while a create is previewed when what is at its path now
	// goes first: a resource of another type, which leaves the config, has the
	// path, and its removal deletes that.
	Cleared bool
	// Left is set by a Delete that leaves what the record made to a resource
	// in the config, which goes on with it. The record then stays until the
	// apply has made every resource: a failure before that does not forget
	// that it is tend's, and the next apply runs the Delete again.
	Left bool
	// Unseen is set by a Read that reports the resource absent because it
	// cannot look, as when the server that has it does not run: an earlier
	// resource of the same apply can start that. What Create then finds was
	// there before tend, which adopts it. Unmet.Now says what keeps it from
	// looking.
	Unseen bool
	// Unmet is set by a Read that reports the resource absent when no thing is
	// missing, as when the check of an exec fails, or with Unseen: what tend then
	// says of it. The engine adds the end of what the check printed, or hides
	// that, so it does not go through Shown.
	Unmet Unmet
	// Started is set by an Update, or by a Create that finds the resource
	// there, that began the resource anew after all it depends on: it started
	// the service, or installed the package again. The resource then has what
	// its triggers hold now, and is owed no trigger action. Without it, the
	// action of a trigger that fired runs next, so one that began only a part
	// leaves it unset, and has the action skip that part. A Create that finds
	// nothing there has begun it in any case.
	Started bool
	// Ignored holds, while a resource is updated, the update is previewed or
	// its trigger runs, its attributes that the lifecycle ignores
	// (ignore_changes) and the config did not change, with the values Desired
	// gave when planning: Update and Trigger must leave them as they are, and
	// Preview shows no change to them. One that Desired left out is in it too,
	// as nil, also when the spec does not manage it at all. Update's current
	// has these values too, so an Update that converges what differs between
	// current and the spec leaves them alone. One that reads the host again to
	// know what it wants must look here: an earlier resource of the run can
	// have changed that, as by making a file or upgrading an interpreter. What
	// else differs from the spec by then, an earlier resource of the run
	// changed, or, since Update's current was read, someone else. The Read and
	// Survey of a Surveyor find it too, always: what stays because its attribute is
	// ignored can keep something that another attribute lists.
	Ignored map[string]any
	// Unsettled is set while a change is previewed when the plan also changes
	// something that the resource depends on, directly or not, such as a package:
	// what Preview finds on the host can be another by the time of the change.
	Unsettled bool
	// Ignoring has, by "<type> <id>", what Ignored holds while each resource in
	// the config is updated, once the plan has read that resource: a type that
	// counts on what an earlier resource of the run puts right looks here
	// whether it will. One that is created ignores nothing, and is not in it.
	Ignoring map[string]map[string]any
	// Ephemeral fetches the current resource's command inputs at apply time.
	// Only the forward command of an exec calls it, after its check.
	Ephemeral func() (map[string]string, error)
	// Log reports progress to the person running tend.
	Log    func(msg string)
	once   map[string]error
	kept   map[string]string
	values map[string]any
}

// Unmet says in what way a resource is absent, for messages: "exec.x: <text>".
type Unmet struct {
	// Now is said of one that was there at the last apply, in place of "was
	// deleted". With Ctx.Unseen it follows "could not be read: ", such as
	// "crontab is not installed".
	Now string
	// Still is said when Create has just made it, in place of "does not exist
	// after apply".
	Still string
	// Printed is what the check printed.
	Printed string
}

// Once runs fn the first time key is seen in this run and returns its
// result every time after, for work such as refreshing the apt cache.
func (c *Ctx) Once(key string, fn func() error) error {
	if c.once == nil {
		c.once = map[string]error{}
	}
	if err, ok := c.once[key]; ok {
		return err
	}
	err := fn()
	c.once[key] = err
	return err
}

// Keep returns the value fn gave for key the first time it succeeded in
// this run; until then every call runs fn. Unlike Once it keeps no
// failure, so a later call sees what the run changed meanwhile, such as a
// tool that an earlier resource of the apply installed.
func (c *Ctx) Keep(key string, fn func() (string, error)) (string, error) {
	if v, ok := c.kept[key]; ok {
		return v, nil
	}
	v, err := fn()
	if err != nil {
		return v, err
	}
	if c.kept == nil {
		c.kept = map[string]string{}
	}
	c.kept[key] = v
	return v, nil
}

// RunValue returns the value of type T that this run keeps under key, the
// zero value until an operation changes it: what one resource's operation
// leaves for another's later in the same run, such as the packages a
// removal kept because others leaving after it still needed them.
func RunValue[T any](c *Ctx, key string) *T {
	if v, ok := c.values[key].(*T); ok {
		return v
	}
	if c.values == nil {
		c.values = map[string]any{}
	}
	v := new(T)
	c.values[key] = v
	return v
}

// Logf reports progress.
func (c *Ctx) Logf(format string, args ...any) {
	if c.Log != nil {
		c.Log(fmt.Sprintf(format, args...))
	}
}

// Impl is what a resource type implements. S is its spec (what the config
// says), O what it observes on the host, D the data it keeps in state for
// Delete: only what deleting tend's own work needs and the spec does not
// say, such as whether tend made a mount point's directory. It never holds
// what was on the host before: tend does not put that back.
//
// A type finds what it manages by a stable ID, such as a path or a name, so
// a resource that is already there is adopted. A type for which that does
// not hold is a Setting or a Matcher.
//
// The engine compares Read with Desired to decide whether to update, and
// Read with the observation recorded at the last apply to detect manual
// changes, so O must contain exactly the attributes the resource manages.
type Impl[S, O, D any] interface {
	// ID is the resource's identity on the host, such as a path or a unit
	// name. A changed ID means the resource is replaced (but see
	// KnownByAddress).
	ID(s *S) string
	// Read observes the live resource; exists is false when it is absent.
	Read(c *Ctx, s *S) (o O, exists bool, err error)
	// Desired is what Read returns once the resource has converged. An error
	// means the desired state cannot be known, and fails the plan.
	Desired(c *Ctx, s *S) (O, error)
	// Create makes the resource exist as specified. existing is what Read
	// found there before, or nil: Create then converges it.
	Create(c *Ctx, s *S, existing *O) (D, error)
	// Update converges an existing resource to its spec, from current: what
	// Read returns, except that an attribute the lifecycle ignores
	// (ignore_changes) and the config did not change shows its desired
	// value. Update changes only what differs from current, so it leaves
	// such an attribute as it is, also while it converges others. Where it has
	// to write one along with them, it takes what the host has only for those
	// in c.Ignored: anything else that is not as current says was changed
	// since, perhaps by a user the resource is being taken from.
	Update(c *Ctx, s *S, current O, data D) error
	// Delete deletes the resource, whether tend created it or adopted it:
	// the engine calls it only once that is decided. A Setting has nothing
	// to delete, unless a Deleter says so: it leaves the value, and deletes
	// the files tend wrote for it. Delete works from state alone: s is the
	// spec as of the last apply.
	Delete(c *Ctx, s *S, data D) error
}

// Portable is implemented by types that do not work on Linux alone.
//
// Systems returns every system the type works on, by Go's names: "linux",
// "darwin". On another one the engine refuses its resources, and asks the type
// nothing.
type Portable interface{ Systems() []string }

// linuxAlone is what a type works on that is not Portable.
var linuxAlone = []string{"linux"}

// SystemNames are the systems a type can work on, by Go's names, as people
// write them.
var SystemNames = map[string]string{"linux": "Linux", "darwin": "macOS"}

// Setting is implemented by types that set a value the host always has,
// such as its hostname, or that change text found by a pattern, rather than
// manage a thing that is there or not. There is nothing to adopt or to
// delete, so removing one never needs a decision; see Impl.Delete, and Deleter
// for one whose removal does delete something.
//
// Setting reports whether s is one. A spec that keeps something off the host
// is one whatever the type (Absenter).
type Setting[S any] interface {
	Setting(c *Ctx, s *S) bool
}

// Deleter is implemented by types whose spec does not say whether Delete deletes
// what the ID names: a Setting that deletes it when tend made it, as file_line
// does a line that it added, or a type that leaves it when it was there before,
// as archive and git_repo do their directory. Without it, the removal of a Setting
// does not, and any other does.
//
// Deletes reports whether Delete would delete it now, and changes nothing. A
// removal that deletes is planned as one, also of a Setting, and prevent_destroy
// refuses it. The path of a removal that leaves it is then free for a directory
// that purges (Ctx.Leaving). The plan asks a type that claims its path before
// c.Managed is complete, so such a type goes by s and data alone.
type Deleter[S, D any] interface {
	Deletes(c *Ctx, s *S, data D) (bool, error)
}

// Absenter is implemented by types whose spec can keep what is at its paths
// off the host (absent), rather than manage what is there.
//
// Such a spec is a Setting. Its Read always reports that it exists, with what
// is there as the observation, and Desired is that of nothing there. Create
// and Update delete it, and Delete does nothing. When a resource it depends on
// brings the thing back during an apply, the engine updates it in that apply,
// although the plan had nothing to do, unless the type is a TreeDeleter. The plan
// fails when the config manages
// something at or under the paths, or sets prevent_destroy.
type Absenter[S any] interface {
	Absent(s *S) bool
}

// TreeDeleter is implemented by Absenter types that delete whatever is under
// their path. The engine has them delete only what a plan has shown: a tree that
// comes during an apply, where the plan found nothing, waits for the next plan.
type TreeDeleter interface{ DeletesTree() }

// Matcher is implemented by types whose resources have no ID on the host
// until tend gives them one, such as a cron job, which is a line of a
// crontab. Read finds only what carries that ID. What merely looks like the
// resource could be anyone's, so it is taken over only by an import, and is
// tend's own from then on.
type Matcher[S, O any] interface {
	// Match observes what on the host looks like s and carries no ID, or
	// returns nil. Without an import (imp is nil) it is what would do the
	// same as s beside it. An import can match more loosely, or name what
	// to take over; more than one match is then an error.
	Match(c *Ctx, s *S, imp *Import) (*O, error)
	// Claim gives what Match finds for imp the ID of s, so Read finds it,
	// and changes nothing else.
	Claim(c *Ctx, s *S, imp *Import) error
}

// Import says that what is on the host already is to be tend's own.
type Import struct {
	// ID names what to take over, for a Matcher type; empty means what
	// looks like the resource.
	ID string
}

// Batcher is implemented by types that make several resources in one go much
// faster than one by one, such as packages one apt-get run installs.
//
// The engine calls CreateBatch before it creates the resource of specs[0].
// specs are those of the resources that it creates from there on, in order,
// with nothing else in between that changes the host; none of them was there
// when the plan was made, and none depends on another. CreateBatch makes the first n of them, or fewer than
// two (n is 0) when specs[0] cannot share the work. The Create of each still
// runs in its turn: it finds the resource there, says so, and does the rest.
//
// With an error, some of the n may be there and some not, and the Create of
// each makes what is missing by itself, so that the resource at fault is the
// one that fails. The error ends the apply only when the run was stopped, so
// CreateBatch logs one that a Create may not meet again. An apply that ends before the turn
// of a resource that is there by then records it without data (D).
type Batcher[S any] interface {
	CreateBatch(c *Ctx, specs []*S) (n int, err error)
}

// Triggered is implemented by resource types whose one trigger action needs no
// name: what they do when a resource listed in their triggered_by changes, such
// as running a command again.
type Triggered[S any] interface {
	Trigger(c *Ctx, s *S) error
}

// NamedTriggers is implemented instead by types that name their trigger
// actions: those with several, such as reloading a service and restarting it,
// and one that a config calls the same as such a type's, as a service that can
// only restart.
//
// TriggerActions declares them, the weakest first: each does everything that
// those before it do. Of those that fire together, only the last in this
// order runs. Two of which neither covers the other cannot both be actions of
// one type. Trigger runs the one with the name.
type NamedTriggers[S any] interface {
	TriggerActions() []TriggerAction
	Trigger(c *Ctx, s *S, action string) error
}

// KnownByAddress marks a type whose resources are no thing on the host that has a
// name, as a command that ran is none. Such a resource is known by its address in
// the config: it is the same one whatever its attributes say, so it is never
// replaced, plans show which of them changed, and two can have the same ones. When
// what it is now to be is not there (Read), Create makes it.
//
// Its ID stands for what Read asks. It tells that a resource at a new address is one
// that was renamed: the one with the same ID whose address left the config. Nothing
// shows it.
type KnownByAddress interface{ KnownByAddress() }

// DeleteBeforeReplace marks a type whose old and new identities can overlap
// on the host. When its ID changes, the old record is removed before the new
// resource is created.
type DeleteBeforeReplace interface{ DeleteBeforeReplace() }

// DeleteLast marks a type whose removal fails while what was made through
// it remains, such as a flatpak remote with refs installed from it. A
// record of it that leaves the config is removed after the resources in the
// config are applied, as a replaced record is, instead of before them: a
// resource that used it, such as a package that moves to another remote,
// lets go of it first. What it depends on, leaving the config too, such as
// its user, waits with it. A record that a resource's triggered_by lists is
// still removed before that resource is applied, so the trigger reacts to
// its removal, and so is one that a record which must go by then waits for.
// A replaced record waits for the resources also when one lists it
// (DeleteUnused).
type DeleteLast interface{ DeleteLast() }

// DeleteUnused marks a type whose removal fails, or leaves a part, while
// something uses what it manages, such as a user who runs a process, a
// filesystem with an open file, or a directory in which a service writes, or
// while there is no other, such as the last key that logs root in. A replaced
// record is otherwise removed before a resource whose triggered_by lists it is
// applied, so that the trigger's action does not find the old beside the new.
// One of this type, or of a DeleteLast type, is removed after the resources in
// the config are applied and all actions have run, and what it depends on after
// it: that action can be the restart that lets go of it, and a later resource the
// other one.
type DeleteUnused interface{ DeleteUnused() }

// NeedsSystemd marks a type none of whose resources can be applied where
// systemd does not run, as in most containers. One that only tells systemd what
// it changed, where it runs, is not such a type.
type NeedsSystemd interface{ NeedsSystemd() }

// Refiller marks a type that claims its path and has content of its own under
// it that another resource can take, such as an archive one of whose entries
// a file resource writes: when that resource's path leaves, Read misses the
// entry and Update puts it back. A replaced record whose path is under one's
// is therefore removed before that resource is applied, not after them all, so
// one apply does both.
type Refiller interface{ Refills() }

// Redirector marks a type that claims its path and leads from it to another
// one, as a symlink does. A record that leaves the host and whose path passes
// through it is removed before the config makes it lead elsewhere: after
// that, the path is another file's.
type Redirector interface{ Redirects() }

// Needer is implemented by types whose resource needs an object another
// resource type manages without naming it in an attribute, as a user needs
// the group of its name, its primary group. When the config manages that
// object too, the plan fails unless a reference or depends_on, direct or
// not, orders its resource first: they alone order resources, and removal
// goes in reverse. In the other order the object can still come into being,
// made by the needing resource (useradd makes the group), for the other
// resource to take over; but removing both then fails, the object first.
type Needer[S any] interface {
	Needs(s *S) []Need
}

// Need is an object a resource needs: the type and ID of a resource that
// would manage it, and what it is to the resource, such as "its primary
// group", for the plan's error.
type Need struct {
	Type, ID, What string
}

// FileOwner is implemented by types that write whole files, at their ID or
// at other paths: files, links, drop-ins, unit files, programs. Two resources
// of the config that write one file would rewrite each other on every apply,
// so the plan refuses them; a type that edits part of a file is a PathKeeper,
// which can share the file.
//
// OwnedFiles returns paths as PathKeeper's ManagedPaths does, and they are
// managed paths too: a type names a path in one of the two.
type FileOwner[S any] interface {
	OwnedFiles(c *Ctx, s *S) ([]string, error)
}

// ContentGiver is implemented by types whose ID is the path of a file that
// they write whole, for those that read the file: see Ctx.Files.
//
// GivesContent returns what the file will hold, and the observed attribute that
// stands for it, or "" when no file is to be there.
type ContentGiver[S any] interface {
	GivesContent(s *S) (content []byte, attr string)
}

// FileHider is implemented by FileOwner types whose file can hide another one
// that gives the host the resource as well, as a unit file does a package's.
//
// HidesFile reports whether it does, or may: the resource was then on the host
// before its file, whoever wrote that.
type FileHider[S any] interface {
	HidesFile(c *Ctx, s *S) (bool, error)
}

// FileChecker is implemented by FileOwner types whose ID is a name, not the path, and
// that observe more than their files, such as whether the service runs that a file
// describes. A Setting is never asked: its file can have been there before.
//
// FilesUnchanged reports whether the files are still those that the last apply left,
// when it observed was. A link that someone put in the place of one is another file,
// whatever it leads to. Of a type without this, all that it observes has to be as it
// was. A resource of another type that takes over an unchanged file has it as tend's
// own, so its removal deletes the file unasked. An error counts as a change.
type FileChecker[S, O any] interface {
	FilesUnchanged(c *Ctx, s *S, was O) (bool, error)
}

// FileEditor is implemented by types that edit part of the file at a path in
// their spec, following a symlink there, and whose ID starts with that path.
// Several resources can edit one file, a FileOwner's too, as long as they
// write its path the same way: the plan compares their IDs, and could not
// tell that two edits are one.
type FileEditor[S any] interface {
	EditedFile(s *S) string
}

// Placed is implemented by the data (D) of types that record where on the
// host they made the resource, and delete it there even when a symlink on the
// way to its path was moved since, such as file.
//
// MadeAt returns that path, with no symlink on the way, or "" when the data
// does not say. The engine takes it for the path of the record, in place of
// what the path in its spec leads to now.
type Placed interface{ MadeAt() string }

// PathKeeper is implemented by types whose ID is not a path but which edit
// or keep what is at host paths: edited files, mount points.
//
// ManagedPaths returns absolute, clean paths, or nil when a path cannot be
// known yet, such as one in the home of a user who does not exist: it is
// then protected from the next run on. It runs while the plan decodes the
// config, before anything is read, so it must not read c.Managed. It also
// runs on the last applied spec of a record leaving the config, whose paths
// order its removal before the directories holding them, but do not go in
// c.Managed.
type PathKeeper[S any] interface {
	ManagedPaths(c *Ctx, s *S) ([]string, error)
}

// RemovalChecker is implemented by types whose removal can be refused, or
// takes other things along, in ways the plan can see.
type RemovalChecker[S any] interface {
	// CheckRemovals checks the removal of every resource of the type that the
	// plan deletes, together: specs are theirs as of the last apply. It
	// returns one RemovalCheck per spec, in their order, and changes nothing.
	// The types are asked in the order of their names, so one can leave
	// another what it needs to know (RunValue).
	CheckRemovals(c *Ctx, specs []*S) ([]RemovalCheck, error)
}

// RemovalCheck is what a planned removal comes to beyond the resource itself.
type RemovalCheck struct {
	// Problem says why the removal cannot go ahead and what to change in the
	// config, or is empty. The plan then fails, and nothing is applied.
	Problem string
	// OrForget is set when forgetting the resource settles Problem as well:
	// the plan then says how.
	OrForget bool
	// Loses says what the removal loses for good, such as "the volume pgdata
	// holds data", or is empty. The plan then fails unless the config says
	// what happens to the resource (on_remove).
	Loses string
	// Takes names what the removal takes along, such as packages installed
	// only for this one. The plan lists it under the removal.
	Takes []string
}

// Surveyor is implemented by types whose Read looks for things on the host that
// no resource in the config declares (Ctx.Declared), other than by their paths,
// as homebrew does for packages.
//
// Survey returns what a person should know of those that an apply leaves there,
// a line each: the plan shows them as notes, which are no change. The drift of
// such a type is read with the resources that the last apply had: one that has
// left the config since is no change outside tend.
type Surveyor[S any] interface {
	Survey(c *Ctx, s *S) ([]string, error)
}

// Follower is implemented by types whose Desired takes a value from outside the
// config, such as the latest commit of a branch or the version of an interpreter.
// That value can change while the config stays the same.
//
// Follows maps each observed attribute with such a value to the attributes of the
// spec that say what it follows. Under ignore_changes, the attribute then stays as
// the host has it until the config changes one of those. Any other stays until its
// desired value changes.
type Follower interface{ Follows() map[string][]string }

// SecretKeeper is implemented by types whose spec can hide part of a file's
// content from plans, such as file_block's sensitive.
//
// SecretPaths returns the absolute paths of the files whose content s
// hides, or nil, and for a path that is a symlink or passes through one
// also the paths it leads to. The engine gathers them in Ctx.Secret before
// any Read, from the config and from every record's stored spec: content
// written while a spec hid it is on the host until the next apply, also
// when the record leaves the config, is replaced or stops hiding it. So it
// must not read Ctx.Secret.
type SecretKeeper[S any] interface {
	SecretPaths(c *Ctx, s *S) []string
}

// Concealer is implemented by types that observe values a plan may have to
// hide: their own spec says so, as file_line's sensitive does, or they are
// text of a file another resource hides (Ctx.Secret).
//
// Conceal returns o, observed under the spec from, as a plan may show it to
// a person whose config has the spec to. Every observation passes through it
// on its way into a plan, and only then: the engine compares and records what
// Read returns, so a resource that starts or stops hiding the file changes
// nothing. from differs from to in the drift since the last apply, which is
// read under that apply's spec: turning sensitive on never shows a value the
// last apply observed in clear.
type Concealer[S, O any] interface {
	Conceal(c *Ctx, from, to *S, o O) O
}

// IDConcealer is implemented by types whose ID can hold text of the file they
// edit, such as a file_line found by its text.
//
// ConcealID is ID as a plan shows it for a resource that is replaced or leaves
// the config: with a digest of that text when a resource hides the file
// (Ctx.Secret). The ID of a resource in the config is shown as it is, since
// its config says it in clear.
type IDConcealer[S any] interface {
	ConcealID(c *Ctx, s *S) string
}

// Preview is what a person reviews before a create or an update, beyond
// the changed attributes.
type Preview struct {
	// TextDiff is a unified diff of the content the change writes, empty
	// when the content does not change or is not text.
	TextDiff string
	// Edits is set when TextDiff changes a part of a file that is there, and is
	// not the whole of a new one. The plan of a create then prints it.
	Edits bool
	// Sensitive is set when the content must not be shown.
	Sensitive bool
	// Takes names what the change deletes along with the resource, such as
	// what is in a directory that is to be absent.
	Takes []string
}

// Previewer is implemented by resource types whose changes have content
// worth reviewing, such as a file's text. Preview shows what Update or Create
// will write: no change to an attribute in c.Ignored. An error fails the plan, as
// for a change that they would refuse.
type Previewer[S any] interface {
	Preview(c *Ctx, s *S) (Preview, error)
}

// Normalizer is implemented by specs that set defaults and check themselves
// after decoding.
type Normalizer interface {
	Normalize() error
}

// HostDefaulter is implemented by specs with a default that not every host has
// in common. Normalize cannot set it: it does not know the host, and a config
// is read on the machine that tend is started on.
//
// HostDefaults sets it where the config sets nothing, before Normalize, for a
// host of the family that host.os.family says. It is not called while a config
// is only checked, without a host.
type HostDefaulter interface {
	HostDefaults(family string)
}

// Retirer is implemented by specs that lost attributes an earlier tend had.
//
// Retired returns what a config says instead of each. A config that sets one
// fails with that. The state of a host can have it until the next apply: Decode
// leaves it out, so that a record from before can still be read and deleted.
type Retirer interface {
	Retired() map[string]string
}

// Type is a resource type in the form the engine uses.
type Type struct {
	Name string
	Doc  string
	// ClaimsPath is true for types whose ID is a filesystem path that they
	// manage (file, directory, symlink).
	ClaimsPath bool
	// Systems are those the type works on, by Go's names (Portable).
	Systems []string
	// SpecType is the spec struct; its fields carry hcl and doc tags.
	SpecType reflect.Type
	// Plural is the list shorthand a config can use, or nil.
	Plural *Plural
	// ObservedType is the struct the type observes the live resource as;
	// plans compare, and ignore_changes names, its attributes.
	ObservedType reflect.Type
	// Provider is the SHA-256 of the provider binary that runs the type on
	// this host, or "" for one of tend's own.
	Provider string

	decode  func(raw json.RawMessage) (any, error)
	id      func(spec any) string
	read    func(c *Ctx, spec any) (map[string]any, bool, error)
	desired func(c *Ctx, spec any) (map[string]any, error)
	create  func(c *Ctx, spec any) (data json.RawMessage, before map[string]any, err error)
	update  func(c *Ctx, spec any, data json.RawMessage, settled map[string]any) error
	delete  func(c *Ctx, rec *state.Record) error
	// createBatch is set for Batcher types.
	createBatch func(c *Ctx, specs []any) (int, error)
	trigger     func(c *Ctx, spec any, action string) error
	triggered   bool
	// triggerActions is set for NamedTriggers types, retired for Retirer
	// specs.
	triggerActions []TriggerAction
	retired        map[string]string
	preview        func(c *Ctx, spec any) (Preview, error)
	// survey is set for Surveyor types.
	survey func(c *Ctx, spec any) ([]string, error)
	// setting is set for Setting types, deletes for Deleter types, match and
	// claim for Matcher types.
	setting func(c *Ctx, spec any) bool
	deletes func(c *Ctx, spec any, data json.RawMessage) (bool, error)
	// absent is set for Absenter types.
	absent      func(spec any) bool
	deletesTree bool
	match       func(c *Ctx, spec any, imp *Import) (map[string]any, error)
	claim       func(c *Ctx, spec any, imp *Import) error
	// managedPaths is set for PathKeeper types, ownedFiles for FileOwner
	// types.
	managedPaths        func(c *Ctx, spec any) ([]string, error)
	ownedFiles          func(c *Ctx, spec any) ([]string, error)
	hidesFile           func(c *Ctx, spec any) (bool, error)
	filesUnchanged      func(c *Ctx, spec any, was map[string]any) (bool, error)
	editedFile          func(spec any) string
	madeAt              func(data json.RawMessage) string
	secretPaths         func(c *Ctx, spec any) []string
	givesContent        func(spec any) ([]byte, string)
	needs               func(spec any) []Need
	knownByAddress      bool
	deleteBeforeReplace bool
	deleteLast          bool
	deleteUnused        bool
	needsSystemd        bool
	refills             bool
	redirects           bool
	// stored and hasSecret are set for External types.
	stored    func(c *Ctx, raw json.RawMessage) (json.RawMessage, error)
	hasSecret func(raw json.RawMessage) bool
	// follows is set for Follower types: the indices of the spec's fields.
	follows map[string][]int
	// checkRemovals is set for RemovalChecker types.
	checkRemovals func(c *Ctx, recs []*state.Record) ([]RemovalCheck, error)
	// conceal is set for Concealer types, concealID for IDConcealer types.
	conceal   func(c *Ctx, from, to any, o map[string]any) (map[string]any, error)
	concealID func(c *Ctx, spec any) string
}

// Define wraps an implementation into a Type. name is what configs call the
// type, and doc is its description, which the reference and tend schema show.
// claimsPath is Type.ClaimsPath: true for a type whose ID is a path in the
// file system that it manages, as a file's is. What S, O and D are is at
// Impl.
//
// Define panics when S has an invalid plural tag or uses a meta-argument name, and
// when the systems that the implementation names (Portable) are not all in
// SystemNames.
func Define[S, O, D any](name, doc string, claimsPath bool, impl Impl[S, O, D]) *Type {
	t := &Type{
		Name:       name,
		Doc:        doc,
		ClaimsPath: claimsPath,
		Systems:    linuxAlone,
		SpecType:   reflect.TypeFor[S](),

		ObservedType: reflect.TypeFor[O](),
	}
	t.Plural = pluralOf(t.SpecType)
	if p, ok := impl.(Portable); ok {
		t.Systems = p.Systems()
		for _, goos := range t.Systems {
			if SystemNames[goos] == "" {
				panic(fmt.Sprintf("type %s: works on %q, which is none of SystemNames", name, goos))
			}
		}
	}
	if r, ok := any(new(S)).(Retirer); ok {
		t.retired = r.Retired()
		if t.Plural != nil {
			if _, retired := t.retired[t.Plural.Name]; retired {
				panic(fmt.Sprintf("type %s: %s is retired", name, t.Plural.Name))
			}
		}
	}
	t.decode = func(raw json.RawMessage) (any, error) {
		s := new(S)
		raw = without(raw, t.retired)
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		dec.UseNumber() // a field of type any keeps a number as it is
		if err := dec.Decode(s); err != nil {
			return nil, fmt.Errorf("decode %s spec: %w", name, err)
		}
		if n, ok := any(s).(Normalizer); ok {
			if err := n.Normalize(); err != nil {
				return nil, err
			}
		}
		return s, nil
	}
	decodeData := func(raw json.RawMessage) (d D, err error) {
		if len(raw) > 0 {
			if err = json.Unmarshal(raw, &d); err != nil {
				err = fmt.Errorf("decode %s state data: %w", name, err)
			}
		}
		return d, err
	}
	t.id = func(spec any) string { return impl.ID(spec.(*S)) }
	t.read = func(c *Ctx, spec any) (map[string]any, bool, error) {
		o, ok, err := impl.Read(c, spec.(*S))
		if err != nil || !ok {
			return nil, ok, err
		}
		m, err := toMap(o)
		return m, true, err
	}
	t.desired = func(c *Ctx, spec any) (map[string]any, error) {
		o, err := impl.Desired(c, spec.(*S))
		if err != nil {
			return nil, err
		}
		return toMap(o)
	}
	t.create = func(c *Ctx, spec any) (json.RawMessage, map[string]any, error) {
		s := spec.(*S)
		o, exists, err := impl.Read(c, s)
		if err != nil {
			return nil, nil, err
		}
		var existing *O
		var before map[string]any
		if exists {
			existing = &o
			if before, err = toMap(o); err != nil {
				return nil, nil, err
			}
		}
		d, err := impl.Create(c, s, existing)
		if err != nil {
			return nil, nil, err
		}
		raw, err := json.Marshal(d)
		return raw, before, err
	}
	t.update = func(c *Ctx, spec any, data json.RawMessage, settled map[string]any) error {
		s := spec.(*S)
		if len(settled) > 0 {
			c.Ignored = settled
			defer func() { c.Ignored = nil }()
		}
		o, exists, err := impl.Read(c, s)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%s %s %w", name, impl.ID(s), ErrDisappeared)
		}
		if len(settled) > 0 {
			if o, err = settle(o, settled); err != nil {
				return fmt.Errorf("%s %s: %w", name, impl.ID(s), err)
			}
		}
		d, err := decodeData(data)
		if err != nil {
			return err
		}
		return impl.Update(c, s, o, d)
	}
	t.delete = func(c *Ctx, rec *state.Record) error {
		spec, err := t.decode(rec.Spec)
		if err != nil {
			return err
		}
		d, err := decodeData(rec.Data)
		if err != nil {
			return err
		}
		return impl.Delete(c, spec.(*S), d)
	}
	if b, ok := impl.(Batcher[S]); ok {
		t.createBatch = func(c *Ctx, specs []any) (int, error) {
			typed := make([]*S, len(specs))
			for i, spec := range specs {
				typed[i] = spec.(*S)
			}
			return b.CreateBatch(c, typed)
		}
	}
	if st, ok := impl.(Setting[S]); ok {
		t.setting = func(c *Ctx, spec any) bool { return st.Setting(c, spec.(*S)) }
	}
	if dl, ok := impl.(Deleter[S, D]); ok {
		t.deletes = func(c *Ctx, spec any, data json.RawMessage) (bool, error) {
			d, err := decodeData(data)
			if err != nil {
				return false, err
			}
			return dl.Deletes(c, spec.(*S), d)
		}
	}
	if a, ok := impl.(Absenter[S]); ok {
		t.absent = func(spec any) bool { return a.Absent(spec.(*S)) }
	}
	if m, ok := impl.(Matcher[S, O]); ok {
		t.match = func(c *Ctx, spec any, imp *Import) (map[string]any, error) {
			o, err := m.Match(c, spec.(*S), imp)
			if err != nil || o == nil {
				return nil, err
			}
			return toMap(o)
		}
		t.claim = func(c *Ctx, spec any, imp *Import) error { return m.Claim(c, spec.(*S), imp) }
	}
	if pv, ok := impl.(Previewer[S]); ok {
		t.preview = func(c *Ctx, spec any) (Preview, error) { return pv.Preview(c, spec.(*S)) }
	}
	if sv, ok := impl.(Surveyor[S]); ok {
		t.survey = func(c *Ctx, spec any) ([]string, error) { return sv.Survey(c, spec.(*S)) }
	}
	if tr, ok := impl.(Triggered[S]); ok {
		t.triggered = true
		t.trigger = func(c *Ctx, spec any, _ string) error { return tr.Trigger(c, spec.(*S)) }
	}
	if tr, ok := impl.(NamedTriggers[S]); ok {
		t.triggered, t.triggerActions = true, tr.TriggerActions()
		t.trigger = func(c *Ctx, spec any, action string) error { return tr.Trigger(c, spec.(*S), action) }
		if err := CheckTriggerActions(t.SpecType, t.triggerActions); err != nil {
			panic(fmt.Sprintf("type %s: %v", name, err))
		}
	}
	if pk, ok := impl.(PathKeeper[S]); ok {
		t.managedPaths = func(c *Ctx, spec any) ([]string, error) { return pk.ManagedPaths(c, spec.(*S)) }
	}
	if fo, ok := impl.(FileOwner[S]); ok {
		t.ownedFiles = func(c *Ctx, spec any) ([]string, error) { return fo.OwnedFiles(c, spec.(*S)) }
	}
	if fh, ok := impl.(FileHider[S]); ok {
		t.hidesFile = func(c *Ctx, spec any) (bool, error) { return fh.HidesFile(c, spec.(*S)) }
	}
	if fc, ok := impl.(FileChecker[S, O]); ok {
		t.filesUnchanged = func(c *Ctx, spec any, was map[string]any) (bool, error) {
			o, err := fromMap[O](was)
			if err != nil {
				return false, err
			}
			return fc.FilesUnchanged(c, spec.(*S), o)
		}
	}
	if fe, ok := impl.(FileEditor[S]); ok {
		t.editedFile = func(spec any) string { return fe.EditedFile(spec.(*S)) }
	}
	if _, ok := any(*new(D)).(Placed); ok {
		t.madeAt = func(data json.RawMessage) string {
			var d D
			if json.Unmarshal(data, &d) != nil {
				return ""
			}
			return any(d).(Placed).MadeAt()
		}
	}
	if sk, ok := impl.(SecretKeeper[S]); ok {
		t.secretPaths = func(c *Ctx, spec any) []string { return sk.SecretPaths(c, spec.(*S)) }
	}
	if cg, ok := impl.(ContentGiver[S]); ok {
		t.givesContent = func(spec any) ([]byte, string) { return cg.GivesContent(spec.(*S)) }
	}
	if nd, ok := impl.(Needer[S]); ok {
		t.needs = func(spec any) []Need { return nd.Needs(spec.(*S)) }
	}
	if fl, ok := impl.(Follower); ok {
		t.follows = t.followed(fl.Follows())
	}
	_, t.knownByAddress = impl.(KnownByAddress)
	_, t.deleteBeforeReplace = impl.(DeleteBeforeReplace)
	_, t.deleteLast = impl.(DeleteLast)
	_, t.deleteUnused = impl.(DeleteUnused)
	_, t.needsSystemd = impl.(NeedsSystemd)
	_, t.deletesTree = impl.(TreeDeleter)
	_, t.refills = impl.(Refiller)
	_, t.redirects = impl.(Redirector)
	if rc, ok := impl.(RemovalChecker[S]); ok {
		t.checkRemovals = func(c *Ctx, recs []*state.Record) ([]RemovalCheck, error) {
			specs := make([]*S, len(recs))
			for i, rec := range recs {
				spec, err := t.decode(rec.Spec)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", rec.Address, err)
				}
				specs[i] = spec.(*S)
			}
			checks, err := rc.CheckRemovals(c, specs)
			if err == nil && len(checks) != len(recs) {
				err = fmt.Errorf("got %d checks for %d removals", len(checks), len(recs))
			}
			if err != nil {
				return nil, fmt.Errorf("check the removals of %s: %w", name, err)
			}
			return checks, nil
		}
	}
	if cc, ok := impl.(Concealer[S, O]); ok {
		t.conceal = func(c *Ctx, from, to any, m map[string]any) (map[string]any, error) {
			o, err := fromMap[O](m)
			if err != nil {
				return nil, err
			}
			return toMap(cc.Conceal(c, from.(*S), to.(*S), o))
		}
	}
	if ic, ok := impl.(IDConcealer[S]); ok {
		t.concealID = func(c *Ctx, spec any) string { return ic.ConcealID(c, spec.(*S)) }
	}
	return t
}

// followed is what Follows of a Follower returned, with the spec's attributes as
// the indices of their fields. It panics on an attribute that the type does not have.
func (t *Type) followed(names map[string][]string) map[string][]int {
	observed, fields := t.ObservedAttributes(), Fields(t.SpecType)
	out := map[string][]int{}
	for attr, settings := range names {
		if !slices.Contains(observed, attr) {
			panic(fmt.Sprintf("type %s: Follows has %q, which it does not observe", t.Name, attr))
		}
		for _, name := range settings {
			i := slices.IndexFunc(fields, func(f Field) bool { return f.Name == name })
			if i < 0 {
				panic(fmt.Sprintf("type %s: Follows has %q for %s, which its spec does not have", t.Name, name, attr))
			}
			out[attr] = append(out[attr], fields[i].Index)
		}
	}
	return out
}

// Followed returns what a decoded spec says that the observed attribute attr
// follows outside the config (Follower). ok is false for one that follows nothing.
func (t *Type) Followed(attr string, spec any) (settings []any, ok bool) {
	fields, ok := t.follows[attr]
	for _, i := range fields {
		settings = append(settings, reflect.ValueOf(spec).Elem().Field(i).Interface())
	}
	return settings, ok
}

// Preview describes the content a create or update of spec writes. Types
// without content to review return the zero Preview.
func (t *Type) Preview(c *Ctx, spec any) (Preview, error) {
	if t.preview == nil {
		return Preview{}, nil
	}
	defer t.hiding(c, spec)()
	return t.preview(c, spec)
}

// Surveys reports whether the type is a Surveyor.
func (t *Type) Surveys() bool { return t.survey != nil }

// Survey returns the notes of a Surveyor type, nil for the others.
func (t *Type) Survey(c *Ctx, spec any) ([]string, error) {
	if t.survey == nil {
		return nil, nil
	}
	defer t.hiding(c, spec)()
	return t.survey(c, spec)
}

// Stored returns raw, a spec from the config, as the state keeps it.
func (t *Type) Stored(c *Ctx, raw json.RawMessage) (json.RawMessage, error) {
	if t.stored == nil {
		return raw, nil
	}
	return t.stored(c, raw)
}

// Decode parses and normalizes a spec.
func (t *Type) Decode(raw json.RawMessage) (any, error) { return t.decode(raw) }

// ID returns the identity of a decoded spec, but for a KnownByAddress type.
func (t *Type) ID(spec any) string { return t.id(spec) }

// Read observes the live resource.
func (t *Type) Read(c *Ctx, spec any) (map[string]any, bool, error) {
	defer t.hiding(c, spec)()
	c.Unseen, c.Unmet = false, Unmet{}
	return t.read(c, spec)
}

// Desired returns the observation a converged resource has.
func (t *Type) Desired(c *Ctx, spec any) (map[string]any, error) {
	defer t.hiding(c, spec)()
	return t.desired(c, spec)
}

// Create makes the resource exist; it returns the data to keep in state, and
// what Read found there before, or nil. It sets c.Started when it began the
// resource anew.
func (t *Type) Create(c *Ctx, spec any) (data json.RawMessage, before map[string]any, err error) {
	defer t.hiding(c, spec)()
	c.Started = false
	data, before, err = t.create(c, spec)
	c.Started = c.Started || before == nil
	return data, before, err
}

// Batches reports whether the type makes several resources in one go
// (Batcher).
func (t *Type) Batches() bool { return t.createBatch != nil }

// CreateBatch makes the resources of the first n specs in one go, ahead of
// the Create of each, for a Batcher type.
func (t *Type) CreateBatch(c *Ctx, specs []any) (n int, err error) {
	defer t.hiding(c, specs...)()
	return t.createBatch(c, specs)
}

// WorksOn reports whether the type works on a system, by Go's name (Portable).
func (t *Type) WorksOn(goos string) bool { return slices.Contains(t.Systems, goos) }

// IsSetting reports whether spec sets a value the host always has (Setting),
// or keeps something off it (Absenter).
func (t *Type) IsSetting(c *Ctx, spec any) bool {
	if t.IsAbsent(spec) || t.setting == nil {
		return t.IsAbsent(spec)
	}
	defer t.hiding(c, spec)()
	return t.setting(c, spec)
}

// Deletes reports whether the removal of rec would now delete what its ID names
// (Deleter).
func (t *Type) Deletes(c *Ctx, rec *state.Record) (bool, error) {
	spec, err := t.decode(rec.Spec)
	if err != nil {
		return false, err
	}
	if t.deletes == nil {
		return !t.IsSetting(c, spec), nil
	}
	defer t.hidingRecords(c, rec)()
	return t.deletes(c, spec, rec.Data)
}

// IsAbsent reports whether spec keeps what is at its paths off the host
// (Absenter).
func (t *Type) IsAbsent(spec any) bool { return t.absent != nil && t.absent(spec) }

// NeedsImport reports whether what is on the host already is only taken
// over by an import (Matcher).
func (t *Type) NeedsImport() bool { return t.match != nil }

// CheckImport reports why imp cannot be an import of the type.
func (t *Type) CheckImport(imp Import) error {
	if imp.ID != "" && !t.NeedsImport() {
		return fmt.Errorf("a %s is found by its own attributes, so its import takes no id", t.Name)
	}
	return nil
}

// Match observes what looks like spec without its ID, for a Matcher type;
// nil when there is nothing, and for other types.
func (t *Type) Match(c *Ctx, spec any, imp *Import) (map[string]any, error) {
	if t.match == nil {
		return nil, nil
	}
	defer t.hiding(c, spec)()
	return t.match(c, spec, imp)
}

// Claim gives what Match finds the ID of spec.
func (t *Type) Claim(c *Ctx, spec any, imp *Import) error {
	defer t.hiding(c, spec)()
	return t.claim(c, spec, imp)
}

// ErrDisappeared is what Type.Update's error wraps when the resource is no
// longer there: nothing was changed.
var ErrDisappeared = errors.New("disappeared during apply")

// Update converges an existing resource. settled holds the attributes it
// must leave as they are, those the lifecycle ignores and the config did
// not change, with their desired values: Update sees them as converged. A
// nil value is an attribute Desired leaves out. It sets c.Started when it began
// the resource anew.
func (t *Type) Update(c *Ctx, spec any, data json.RawMessage, settled map[string]any) error {
	defer t.hiding(c, spec)()
	c.Started = false
	return t.update(c, spec, data, settled)
}

// Delete deletes a resource from its state record.
func (t *Type) Delete(c *Ctx, rec *state.Record) error {
	defer t.hidingRecords(c, rec)()
	return t.delete(c, rec)
}

// CheckRemovals checks the planned deletes of recs, all of the type, for a
// RemovalChecker type: one RemovalCheck per record. Other types return nil.
func (t *Type) CheckRemovals(c *Ctx, recs []*state.Record) ([]RemovalCheck, error) {
	if t.checkRemovals == nil {
		return nil, nil
	}
	defer t.hidingRecords(c, recs...)()
	return t.checkRemovals(c, recs)
}

// Trigger runs the type's trigger action: the one with the name, for a type
// with several.
func (t *Type) Trigger(c *Ctx, spec any, action string) error {
	defer t.hiding(c, spec)()
	return t.trigger(c, spec, action)
}

// KnownByAddress reports whether a resource of the type is known by its address in
// the config, not by its ID (KnownByAddress).
func (t *Type) KnownByAddress() bool { return t.knownByAddress }

// DeletesBeforeReplace reports whether a replace removes the old record
// before the new resource is created (DeleteBeforeReplace).
func (t *Type) DeletesBeforeReplace() bool { return t.deleteBeforeReplace }

// DeletesTree reports whether an absent resource of the type deletes whatever
// is under its path (TreeDeleter).
func (t *Type) DeletesTree() bool { return t.deletesTree }

// DeletesLast reports whether a record leaving the config is removed after
// the resources in the config are applied (DeleteLast).
func (t *Type) DeletesLast() bool { return t.deleteLast }

// DeletesUnused reports whether a replaced record is removed after the
// resources in the config are applied, also when one lists it in triggered_by
// (DeleteUnused).
func (t *Type) DeletesUnused() bool { return t.deleteUnused }

// NeedsSystemd reports whether no resource of the type can be applied where
// systemd does not run (NeedsSystemd).
func (t *Type) NeedsSystemd() bool { return t.needsSystemd }

// Refills reports whether the type puts back content of its own under its
// path once another resource's leaves it (Refiller).
func (t *Type) Refills() bool { return t.refills }

// Redirects reports whether the type leads from its path to another
// (Redirector).
func (t *Type) Redirects() bool { return t.redirects }

// Needs returns the objects of other resources a Needer type's spec needs,
// and nil for other types.
func (t *Type) Needs(spec any) []Need {
	if t.needs == nil {
		return nil
	}
	return t.needs(spec)
}

// GivesContent returns what the file at the ID of a ContentGiver type's spec
// will hold, with the attribute that stands for it, which is "" when there is
// to be none and for other types.
func (t *Type) GivesContent(spec any) ([]byte, string) {
	if t.givesContent == nil {
		return nil, ""
	}
	return t.givesContent(spec)
}

// ManagedPaths returns the host paths a PathKeeper or FileOwner type has for
// spec, and nil for other types.
func (t *Type) ManagedPaths(c *Ctx, spec any) ([]string, error) {
	defer t.hiding(c, spec)()
	paths, err := t.OwnedFiles(c, spec)
	if err != nil || t.managedPaths == nil {
		return paths, err
	}
	kept, err := t.managedPaths(c, spec)
	return append(paths, kept...), err
}

// OwnedFiles returns the paths of the files a FileOwner type writes whole for
// spec, and nil for other types.
func (t *Type) OwnedFiles(c *Ctx, spec any) ([]string, error) {
	if t.ownedFiles == nil {
		return nil, nil
	}
	defer t.hiding(c, spec)()
	return t.ownedFiles(c, spec)
}

// HidesFile reports whether the file a FileHider type writes for spec hides
// another that gives the resource, and false for other types.
func (t *Type) HidesFile(c *Ctx, spec any) (bool, error) {
	if t.hidesFile == nil {
		return false, nil
	}
	defer t.hiding(c, spec)()
	return t.hidesFile(c, spec)
}

// ChecksFiles reports whether the type is a FileChecker.
func (t *Type) ChecksFiles() bool { return t.filesUnchanged != nil }

// FilesUnchanged reports whether the files that a FileChecker type wrote for spec are
// still as the last apply left them, which observed was.
func (t *Type) FilesUnchanged(c *Ctx, spec any, was map[string]any) (bool, error) {
	defer t.hiding(c, spec)()
	return t.filesUnchanged(c, spec, was)
}

// EditedFile returns the path of the file a FileEditor type's spec edits, and
// "" for other types.
func (t *Type) EditedFile(spec any) string {
	if t.editedFile == nil {
		return ""
	}
	return t.editedFile(spec)
}

// MadeAt returns the path at which the data of a record says the resource was
// made (Placed), and "" for other types and a record that does not say.
func (t *Type) MadeAt(data json.RawMessage) string {
	if t.madeAt == nil {
		return ""
	}
	return t.madeAt(data)
}

// SecretPaths returns the paths of the files whose content a SecretKeeper
// type's spec hides from plans, and nil for other types.
func (t *Type) SecretPaths(c *Ctx, spec any) []string {
	if t.secretPaths == nil {
		return nil
	}
	return t.secretPaths(c, spec)
}

// Conceal returns o, observed under the decoded spec from, as a plan for the
// decoded spec to may show it (Concealer). Other types, and an o that is not
// the type's observation, such as one recorded by an older tend, are
// returned unchanged.
func (t *Type) Conceal(c *Ctx, from, to any, o map[string]any) map[string]any {
	if t.conceal == nil || o == nil {
		return o
	}
	shown, err := t.conceal(c, from, to, o)
	if err != nil {
		return o
	}
	return shown
}

// ConcealID returns the ID of the record rec as a plan may show it once the
// config no longer has it (IDConcealer).
func (t *Type) ConcealID(c *Ctx, rec *state.Record) string {
	if t.concealID == nil {
		return rec.ID
	}
	spec, err := t.decode(rec.Spec)
	if err != nil {
		return rec.ID
	}
	return t.concealID(c, spec)
}

// settle returns o with the attributes in settled set to their values
// there; nil leaves an attribute at its zero value. The other attributes go
// through as JSON, unchanged, numbers included.
func settle[O any](o O, settled map[string]any) (O, error) {
	var out O
	raw, err := json.Marshal(o)
	if err != nil {
		return out, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return out, err
	}
	for attr, v := range settled {
		if m[attr], err = json.Marshal(v); err != nil {
			return out, err
		}
	}
	if raw, err = json.Marshal(m); err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	return out, err
}

// toMap turns an observation into the generic form stored in state, so a
// fresh observation and a stored one compare equal when they are equal.
func toMap(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// fromMap is the observation of which toMap made m.
func fromMap[O any](m map[string]any) (O, error) {
	var o O
	raw, err := json.Marshal(m)
	if err == nil {
		err = json.Unmarshal(raw, &o)
	}
	return o, err
}

// Registry holds the resource types tend knows, by name.
type Registry map[string]*Type

// NewRegistry builds a registry from types.
func NewRegistry(types ...*Type) Registry {
	r := make(Registry, len(types))
	for _, t := range types {
		r[t.Name] = t
	}
	return r
}
