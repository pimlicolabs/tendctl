package resources

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// SELinuxFileContextSpec is a local SELinux file context: a type for the
// paths a regular expression matches, or an equivalence.
type SELinuxFileContextSpec struct {
	Path  string `hcl:"path" json:"path" doc:"The paths, as semanage's file spec: a regular expression matched against whole paths, such as \"/srv/www(/.*)?\" for /srv/www and everything in it, starting with a fixed directory. It covers the paths it matches and everything in them. Of two local mappings matching a path, the one added last wins: give a more specific mapping inside another's (a longer fixed start, or an exact path) that one in triggered_by, so it comes after it and wins again whenever it changes. Two mappings to different types that match the same path, neither more specific, fail the plan. With equal, a plain absolute path."`
	Type  string `hcl:"type,optional" json:"type,omitempty" doc:"The SELinux type they get, such as \"httpd_sys_content_t\"; \"<<none>>\" makes relabeling leave them alone. Set type or equal."`
	Equal string `hcl:"equal,optional" json:"equal,omitempty" doc:"Label path and everything in it as the same paths under this directory are labeled (semanage fcontext -e), such as \"/var/lib/containers\" for container storage moved to path = \"/data/containers\". No other selinux_file_context can be under path: map the same path under equal instead. Set type or equal."`
}

// selinuxNone is semanage's type for paths relabeling leaves alone.
const selinuxNone = "<<none>>"

func (s *SELinuxFileContextSpec) Normalize() error {
	switch {
	case !strings.HasPrefix(s.Path, "/"):
		return fmt.Errorf("path %q must be absolute", s.Path)
	case strings.ContainsFunc(s.Path, unicode.IsSpace):
		// file_contexts.local separates its fields with blanks.
		return fmt.Errorf("path %q must not contain whitespace", s.Path)
	case s.Path != "/" && strings.HasSuffix(s.Path, "/"):
		return fmt.Errorf("path %q must not end with \"/\"", s.Path)
	case s.Type == "" && s.Equal == "":
		return errors.New(`set type, such as "httpd_sys_content_t", or equal`)
	case s.Type != "" && s.Equal != "":
		return errors.New("set type or equal, not both")
	}
	if s.Type != "" {
		re, err := regexp.Compile(s.Path)
		if err != nil {
			return fmt.Errorf("path %q: %w", s.Path, err)
		}
		// libselinux anchors the spec as "^" + spec + "$", without a group:
		// a "|" outside one would anchor each alternative at one end only,
		// and libselinux 2.9 reads it differently again. The two forms read
		// alike only without one.
		if !sameSyntax("^"+s.Path+"$", "^(?:"+s.Path+")$") {
			return fmt.Errorf("path %q must keep \"|\" inside a group, such as \"/srv/(www|web)(/.*)?\"", s.Path)
		}
		// A spec without a fixed directory, such as "/.*" or "(?i)/x",
		// would walk the whole filesystem.
		prefix, complete := re.LiteralPrefix()
		if len(prefix) <= 1 {
			return fmt.Errorf("path %q must start with a fixed directory, such as \"/srv/www(/.*)?\"", s.Path)
		}
		// libselinux looks up clean paths only, so a fixed part such as
		// "//srv/x" or "/srv/../x" matches nothing.
		if dir := prefix[:strings.LastIndex(prefix, "/")+1]; dir != "/" && filepath.Clean(dir)+"/" != dir || complete && filepath.Clean(prefix) != prefix {
			return fmt.Errorf("path %q must start with a clean path, without \"//\", \".\" or \"..\" components", s.Path)
		}
		if s.Type != selinuxNone && !selinuxTypeName.MatchString(s.Type) {
			return fmt.Errorf("type %q must be an SELinux type, such as \"httpd_sys_content_t\", or \"<<none>>\"", s.Type)
		}
		return nil
	}
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if err := checkPath(s.Equal); err != nil {
		return fmt.Errorf("equal: %w", err)
	}
	switch {
	case s.Path == "/":
		return errors.New(`with equal, path cannot be "/"`)
	case s.Equal == s.Path:
		return fmt.Errorf("equal %q is path itself", s.Equal)
	case strings.ContainsFunc(s.Equal, unicode.IsSpace):
		return fmt.Errorf("equal %q must not contain whitespace", s.Equal)
	case strings.ContainsAny(s.Path, plainPathMeta):
		// Equivalences are literal prefixes; newer libselinux reads a "*"
		// component as a wildcard.
		return fmt.Errorf("with equal, path %q is a plain path, not a regular expression", s.Path)
	case strings.ContainsAny(s.Equal, plainPathMeta):
		// libselinux puts equal in place of path, as is, before matching.
		return fmt.Errorf("equal %q is a plain path, not a regular expression", s.Equal)
	}
	return nil
}

// sameSyntax reports whether two regular expressions parse to the same
// tree; one that does not parse is no match.
func sameSyntax(a, b string) bool {
	x, err := syntax.Parse(a, syntax.Perl)
	if err != nil {
		return false
	}
	y, err := syntax.Parse(b, syntax.Perl)
	return err == nil && x.Equal(y)
}

// plainPathMeta are the characters an equivalence's paths must not hold:
// they would make them read as regular expressions or wildcards.
const plainPathMeta = `()[]{}*+?|^$\`

// fcontextLocal is a path's local customization.
type fcontextLocal struct {
	// Type is path's local mapping for all files: a type, "<<none>>", or
	// empty.
	Type string `json:"type,omitempty"`
	// Equal is path's local equivalence, or empty.
	Equal string `json:"equal,omitempty"`
}

type selinuxFileContextObserved struct {
	fcontextLocal
	// Shadowed is set when a path the mapping matches gets another type:
	// from a local mapping added after it, or an exact path in the policy.
	Shadowed bool `json:"shadowed"`
	// Mislabeled counts covered paths whose label restorecon would change.
	Mislabeled int `json:"mislabeled"`
}

type selinuxFileContextImpl struct{}

// SELinuxFileContext maps paths to an SELinux type, or to the labels of
// another directory, and relabels them.
var SELinuxFileContext = resource.Define[SELinuxFileContextSpec, selinuxFileContextObserved, struct{}]("selinux_file_context",
	"An SELinux file context (semanage fcontext): the type of the paths a regular expression matches, or a directory whose labels a path and everything in it share; the paths that exist are relabeled to it (restorecon). Plans count the covered paths whose label is not the policy's, and applies relabel them. A path made later takes its directory's label: list the resources that make covered paths in triggered_by, so their changes are relabeled. Needs SELinux enabled, and semanage (policycoreutils-python-utils) installed first. Removing it deletes the mapping and relabels the paths as the policy says.",
	false, selinuxFileContextImpl{})

func (selinuxFileContextImpl) ID(s *SELinuxFileContextSpec) string { return s.Path }

// Read observes path's local customization in the files restorecon uses,
// so it needs no semanage: the same apply may install it. A spec the
// policy alone defines is absent: the resource is the local
// customization.
func (selinuxFileContextImpl) Read(c *resource.Ctx, s *SELinuxFileContextSpec) (selinuxFileContextObserved, bool, error) {
	var o selinuxFileContextObserved
	if err := selinuxEnabled("selinux_file_context"); err != nil {
		return o, false, err
	}
	local, err := readFcontextLocal(s.Path)
	if err != nil || local == (fcontextLocal{}) {
		return o, false, err
	}
	o.fcontextLocal = local
	roots, err := s.covered()
	if err != nil {
		return o, false, err
	}
	out, err := restorecon(c, roots, true)
	if err != nil {
		return o, false, err
	}
	o.Mislabeled = len(relabelLines(out, "Would relabel "))
	if s.Type != "" && local.Type != "" {
		probe, err := s.shadowProbe(roots)
		if err != nil {
			return o, false, err
		}
		p, _, err := shadowedPath(c, probe, local.Type)
		if err != nil {
			return o, false, err
		}
		o.Shadowed = p != ""
	}
	return o, true, nil
}

// Follows: the loaded policy says which type an alias is.
func (selinuxFileContextImpl) Follows() map[string][]string {
	return map[string][]string{"type": {"type"}}
}

// Desired is the spec's mapping, with an alias resolved to the type it
// names, as semanage stores it. A path under one of the policy's
// equivalences fails the plan, as semanage would fail the apply: the
// equivalence is substituted before matching, so the mapping would never
// match.
func (selinuxFileContextImpl) Desired(c *resource.Ctx, s *SELinuxFileContextSpec) (selinuxFileContextObserved, error) {
	eq, err := readEquivalences()
	if err != nil {
		return selinuxFileContextObserved{}, err
	}
	// The policy's equivalences stay, and so do those of the other resources.
	// The rest are checked when applying: a record leaving the config may
	// remove one first.
	if err := aliasedPath(s.Path, s.Equal != "", eq.dist); err != nil {
		return selinuxFileContextObserved{}, err
	}
	others := s.others(c)
	if err := s.equivalentToAnother(others); err != nil {
		return selinuxFileContextObserved{}, err
	}
	want, err := s.want(c)
	if err != nil {
		return selinuxFileContextObserved{}, err
	}
	if s.Type != "" {
		if err := s.checkRivals(c, others, want.Type, eq); err != nil {
			return selinuxFileContextObserved{}, err
		}
	}
	return selinuxFileContextObserved{fcontextLocal: want}, nil
}

func (selinuxFileContextImpl) Create(c *resource.Ctx, s *SELinuxFileContextSpec, existing *selinuxFileContextObserved) (struct{}, error) {
	var cur fcontextLocal
	if existing != nil {
		cur = existing.fcontextLocal
	}
	return struct{}{}, s.converge(c, cur)
}

func (selinuxFileContextImpl) Update(c *resource.Ctx, s *SELinuxFileContextSpec, cur selinuxFileContextObserved, _ struct{}) error {
	return s.converge(c, cur.fcontextLocal)
}

// Delete deletes path's local mapping and equivalence, so a policy mapping
// of the spec applies again, and relabels the paths. With SELinux disabled,
// semanage still changes the policy store, and nothing is relabeled: the
// labels follow when SELinux is enabled again, which relabels every file.
func (selinuxFileContextImpl) Delete(c *resource.Ctx, s *SELinuxFileContextSpec, _ struct{}) error {
	running, err := selinuxRunning()
	if err != nil {
		return err
	}
	var own fcontextLocal
	if running {
		if own, err = s.want(c); err != nil {
			return err
		}
	}
	err = s.remap(c, fcontextLocal{}, own.Type, running)
	if errors.Is(err, errSemanageMissing) {
		return fmt.Errorf("semanage is needed to remove selinux_file_context %q: remove it before policycoreutils-python-utils (depends_on), or forget it with a removed block (on_remove = \"forget\")", s.Path)
	}
	return err
}

// Trigger relabels the covered paths, such as those a resource in
// triggered_by made after the mapping, which took their directory's label.
// First it adds the mapping again if one added since shadows it: a mapping
// in triggered_by that was created or replaced is the newest, and wins.
func (selinuxFileContextImpl) Trigger(c *resource.Ctx, s *SELinuxFileContextSpec) error {
	roots, err := s.covered()
	if err != nil {
		return err
	}
	kept, err := fromFileContexts(c, roots, "")
	if err != nil {
		return err
	}
	if s.Type != "" {
		local, err := readFcontextLocal(s.Path)
		if err != nil {
			return err
		}
		if local.Type != "" {
			if err := s.unshadow(c, local.Type, roots); err != nil {
				return err
			}
		}
	}
	return relabel(c, roots, kept)
}

// want is the local customization the spec asks for, its type canonical.
func (s *SELinuxFileContextSpec) want(c *resource.Ctx) (fcontextLocal, error) {
	t := s.Type
	if t != "" && t != selinuxNone {
		var err error
		if t, err = selinuxCanonicalType(c, t); err != nil {
			return fcontextLocal{}, err
		}
	}
	return fcontextLocal{Type: t, Equal: s.Equal}, nil
}

// converge takes path's customization from cur to the spec's and relabels
// the covered paths. A failure puts back cur, and the labels if relabeling
// had begun. The next plan would take a mapping left by a failed Create for
// one that was there before tend, and a customizable type left by a mapping
// already changed for one set by hand (fromFileContexts).
func (s *SELinuxFileContextSpec) converge(c *resource.Ctx, cur fcontextLocal) error {
	want, err := s.want(c)
	if err != nil {
		return err
	}
	if err := s.localConflict(); err != nil {
		return err
	}
	roots, err := s.covered()
	if err != nil {
		return err
	}
	kept, err := fromFileContexts(c, roots, "")
	if err != nil {
		return err
	}
	if err := runSemanage(c, fcontextCommands(s.Path, cur, want)); err != nil {
		return s.putBack(c, cur, want, err, false)
	}
	// The covered paths are found again after the commands: an equivalence
	// of path they remove no longer takes them elsewhere.
	roots, err = s.covered()
	if err == nil && want.Type != "" {
		err = s.unshadow(c, want.Type, roots)
	}
	if err != nil {
		return s.putBack(c, cur, want, err, false)
	}
	if err := relabel(c, roots, kept); err != nil {
		return s.putBack(c, cur, want, err, true)
	}
	c.Started = true // it did all that Trigger does
	return nil
}

// localConflict fails when a local equivalence would keep the spec from
// applying: path is under one, or with equal, holds one or a local mapping.
// These are checked when applying, after the records leaving the config,
// which may have made them, are removed.
func (s *SELinuxFileContextSpec) localConflict() error {
	eq, err := readEquivalences()
	if err != nil {
		return err
	}
	if err := localEquivalence(s.Path, s.Equal != "", eq.local); err != nil {
		return err
	}
	if s.Equal == "" {
		return nil
	}
	specs, err := readLocalSpecs()
	if err != nil {
		return err
	}
	return mappingUnder(s.Path, specs)
}

// unshadow adds path's mapping, of type typ, again when a local one added
// after it shadows it, so it is the newest: semanage modifies an entry in
// place, keeping its age. roots are the covered paths.
func (s *SELinuxFileContextSpec) unshadow(c *resource.Ctx, typ string, roots []string) error {
	probe, err := s.shadowProbe(roots)
	if err != nil {
		return err
	}
	p, _, err := shadowedPath(c, probe, typ)
	if err != nil || p == "" {
		return err
	}
	if err := runSemanage(c, [][]string{{"fcontext", "-d", s.Path}, {"fcontext", "-a", "-t", typ, s.Path}}); err != nil {
		return err
	}
	p, got, err := shadowedPath(c, probe, typ)
	if err != nil || p == "" {
		return err
	}
	return fmt.Errorf("%s gets type %s from an exact path, which wins over any regular expression: map that path", p, got)
}

// putBack undoes converge's change after err: path gets the customization
// cur again, and the covered paths their labels when relabeling to want had
// begun. It returns err, with what failed while putting back.
func (s *SELinuxFileContextSpec) putBack(c *resource.Ctx, cur, want fcontextLocal, err error, labels bool) error {
	if rerr := s.remap(c, cur, want.Type, labels); rerr != nil {
		return fmt.Errorf("%w\nputting back what was there failed too: %v", err, rerr)
	}
	return err
}

// remap takes path's customization from what it is now to want and, with
// labels, relabels the covered paths. own is the type of the mapping that
// goes, whose labels follow also on a retry after a failed relabel, when it
// is gone already.
func (s *SELinuxFileContextSpec) remap(c *resource.Ctx, want fcontextLocal, own string, labels bool) error {
	now, err := readFcontextLocal(s.Path)
	if err != nil {
		return err
	}
	var kept []labeledPath
	if labels {
		roots, err := s.covered()
		if err == nil {
			kept, err = fromFileContexts(c, roots, own)
		}
		if err != nil {
			return err
		}
	}
	if err := runSemanage(c, fcontextCommands(s.Path, now, want)); err != nil || !labels {
		return err
	}
	roots, err := s.covered()
	if err != nil {
		return err
	}
	return relabel(c, roots, kept)
}

// fcontextCommands are the semanage arguments that take path's
// customization from cur to want. Adding comes first, so a rejected type
// changes nothing. semanage fcontext -d removes a path's equivalence
// before its type mapping, so a mapping under an equivalence is deleted
// after it, and the equivalence added again.
func fcontextCommands(path string, cur, want fcontextLocal) [][]string {
	var cmds [][]string
	if want.Type != "" && cur.Type != want.Type {
		// Adds, or modifies keeping the user and range.
		cmds = append(cmds, []string{"fcontext", "-a", "-t", want.Type, path})
	}
	dropEqual := cur.Equal != "" && (cur.Equal != want.Equal || cur.Type != "" && want.Type == "")
	if dropEqual {
		cmds = append(cmds, []string{"fcontext", "-d", path})
	}
	if cur.Type != "" && want.Type == "" {
		cmds = append(cmds, []string{"fcontext", "-d", path})
	}
	if want.Equal != "" && (cur.Equal != want.Equal || dropEqual) {
		cmds = append(cmds, []string{"fcontext", "-a", "-e", want.Equal, path})
	}
	return cmds
}

// runSemanage runs each command, logged, and stops at the first failure.
func runSemanage(c *resource.Ctx, cmds [][]string) error {
	for _, args := range cmds {
		c.Logf("semanage %s", strings.Join(args, " "))
		if _, err := semanage(c, args...); err != nil {
			return err
		}
	}
	return nil
}

// fcontextDir holds the file contexts the loaded policy's tools read.
func fcontextDir() string {
	return filepath.Join("/etc/selinux", selinuxType(), "contexts", "files")
}

// readFcontextLocal reads path's local mapping and equivalence from the
// files semanage writes on every commit and restorecon reads.
func readFcontextLocal(path string) (fcontextLocal, error) {
	var l fcontextLocal
	dir := fcontextDir()
	b, err := readOptional(filepath.Join(dir, "file_contexts.local"))
	if err != nil {
		return l, err
	}
	if l.Type, err = localType(string(b), path); err != nil {
		return l, err
	}
	b, err = readOptional(filepath.Join(dir, "file_contexts.subs"))
	if err != nil {
		return l, err
	}
	for _, e := range parseSubs(string(b)) {
		if e[0] == path {
			l.Equal = e[1]
		}
	}
	return l, nil
}

// readOptional reads a file; a missing one is empty.
func readOptional(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// localType finds spec's mapping for all files in file_contexts.local:
// "<spec> <context>" or "<spec> <<none>>". Lines with a file type,
// "<spec> -d <context>", are other mappings.
func localType(content, spec string) (string, error) {
	t := ""
	for _, line := range strings.Split(content, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || f[0] != spec {
			continue
		}
		if f[1] == selinuxNone {
			t = selinuxNone
			continue
		}
		parts := strings.SplitN(f[1], ":", 4)
		if len(parts) < 3 || parts[2] == "" {
			return "", fmt.Errorf("file_contexts.local: unexpected context %q for %s", f[1], spec)
		}
		t = parts[2]
	}
	return t, nil
}

// parseSubs reads a file_contexts.subs or .subs_dist file: "<path>
// <substitute>" lines, blanks around them, # comments.
func parseSubs(content string) [][2]string {
	var subs [][2]string
	for _, line := range strings.Split(content, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || strings.HasPrefix(f[0], "#") {
			continue
		}
		subs = append(subs, [2]string{f[0], f[1]})
	}
	return subs
}

// fcEquivalences are the equivalences libselinux applies before matching,
// each "<path> <substitute>", in file order: the policy's
// (file_contexts.subs_dist) and the local ones semanage writes
// (file_contexts.subs).
type fcEquivalences struct {
	dist, local [][2]string
}

// readEquivalences reads the policy's equivalences and the local ones.
func readEquivalences() (fcEquivalences, error) {
	var eq fcEquivalences
	for name, subs := range map[string]*[][2]string{"file_contexts.subs_dist": &eq.dist, "file_contexts.subs": &eq.local} {
		b, err := readOptional(filepath.Join(fcontextDir(), name))
		if err != nil {
			return eq, err
		}
		*subs = parseSubs(string(b))
	}
	return eq, nil
}

// key is the path libselinux matches the specs against for the file p, as
// selabel_sub_key makes it: p with the local equivalence it is under put in
// its substitute's place, then the policy's.
func (eq fcEquivalences) key(p string) string {
	p, _ = substitute(eq.local, p)
	p, _ = substitute(eq.dist, p)
	return p
}

// substitute applies the first equivalence p is under, trying the last line
// first, as libselinux does: p's start, the equivalence's path, is replaced
// by its substitute.
func substitute(subs [][2]string, p string) (string, bool) {
	for i := len(subs) - 1; i >= 0; i-- {
		src, dst := subs[i][0], subs[i][1]
		n, ok := equivalenceMatch(src, p)
		if !ok {
			continue
		}
		if dst == "/" && n < len(p) {
			n++ // the "/" after src
		}
		return dst + p[n:], true
	}
	return p, false
}

// equivalenceMatch reports whether p is src or under it, and the length of
// p's part that src matches. A "*" component of src matches one component
// of p, and one that ends src needs more of p after it (libselinux 3.9).
func equivalenceMatch(src, p string) (int, bool) {
	i, j, trailing := 0, 0, false
	for i < len(src) {
		if src[i] == '*' && (i == 0 || src[i-1] == '/') && (i+1 == len(src) || src[i+1] == '/') {
			if j == len(p) || p[j] == '/' {
				return 0, false
			}
			for j < len(p) && p[j] != '/' {
				j++
			}
			i++
			trailing = i == len(src)
			continue
		}
		if j == len(p) || src[i] != p[j] {
			return 0, false
		}
		i, j, trailing = i+1, j+1, false
	}
	if j < len(p) && p[j] != '/' || trailing && j == len(p) {
		return 0, false
	}
	return j, true
}

// equivalenceConflict finds the equivalence in subs that path is under:
// libselinux substitutes it before matching, so a spec under it would never
// match, and semanage's validate refuses it. With equal, path also may not
// hold another equivalence.
func equivalenceConflict(path string, equal bool, subs [][2]string) (e [2]string, under, found bool) {
	for _, e := range subs {
		if strings.HasPrefix(path, e[0]+"/") {
			return e, true, true
		}
		if equal && strings.HasPrefix(e[0], path+"/") {
			return e, false, true
		}
	}
	return e, false, false
}

// aliasedPath fails when path is under one of the policy's equivalences,
// with the path to write instead: the policy's equivalent directories, such
// as /run and /var/run, are one tree.
func aliasedPath(path string, equal bool, dist [][2]string) error {
	e, under, found := equivalenceConflict(path, equal, dist)
	switch {
	case under:
		return fmt.Errorf("%s is under %s, which SELinux labels as %s: write %q", path, e[0], e[1], e[1]+path[len(e[0]):])
	case found:
		return fmt.Errorf("%s would contain the equivalence %s %s", path, e[0], e[1])
	}
	return nil
}

// localEquivalence fails when path is under a local equivalence, or holds
// one with equal. Such an equivalence is checked when applying, after the
// records leaving the config, which may have made it, are removed. Its
// substitute is another tree, so the error names no path to write.
func localEquivalence(path string, equal bool, local [][2]string) error {
	e, under, found := equivalenceConflict(path, equal, local)
	switch {
	case under:
		return fmt.Errorf("%s is under %s, which a local equivalence labels as %s, so a mapping there never applies: remove that equivalence first, in an apply before this one", path, e[0], e[1])
	case found:
		return fmt.Errorf("%s would contain the local equivalence %s %s: remove that equivalence first, in an apply before this one", path, e[0], e[1])
	}
	return nil
}

// others are the other selinux_file_contexts on the host after the apply,
// those in the config and those forgotten, by path.
func (s *SELinuxFileContextSpec) others(c *resource.Ctx) []*SELinuxFileContextSpec {
	var out []*SELinuxFileContextSpec
	for _, spec := range c.Declared {
		if o, ok := spec.(*SELinuxFileContextSpec); ok && o.Path != s.Path {
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(a, b *SELinuxFileContextSpec) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// equivalentToAnother fails when s is under the equivalence of one of others,
// or is one that holds the path of one of them: whichever is applied second
// would fail (localConflict).
func (s *SELinuxFileContextSpec) equivalentToAnother(others []*SELinuxFileContextSpec) error {
	for _, o := range others {
		for _, pair := range [][2]*SELinuxFileContextSpec{{s, o}, {o, s}} {
			outer, inner := pair[0], pair[1]
			rest, under := strings.CutPrefix(inner.Path, outer.Path+"/")
			if outer.Equal == "" || !under {
				continue
			}
			if inner.Equal != "" {
				return fmt.Errorf("%s is under %s, which another selinux_file_context labels as %s, and SELinux allows no equivalence inside another: drop one of them", inner.Path, outer.Path, outer.Equal)
			}
			return fmt.Errorf("%s is under %s, which another selinux_file_context labels as %s, so a mapping there never applies: write %q, or drop one of them",
				inner.Path, outer.Path, outer.Equal, strings.TrimSuffix(outer.Equal, "/")+"/"+rest)
		}
	}
	return nil
}

// checkRivals fails when s, whose canonical type is typ, and a mapping of
// others to another type would take turns winning. Neither is more specific,
// so each counts as shadowed at a path both label from the top (heads) while
// the other is the newest (Read), and is added again. A forgotten mapping is
// no rival: nothing adds it again.
func (s *SELinuxFileContextSpec) checkRivals(c *resource.Ctx, others []*SELinuxFileContextSpec, typ string, eq fcEquivalences) error {
	var rivals []*SELinuxFileContextSpec
	prefix, _ := regexp.MustCompile(s.Path).LiteralPrefix()
	for _, o := range others {
		if o.Type == "" || o.Type == s.Type || c.Forgotten[SELinuxFileContext.Name+" "+o.Path] || slices.Compare(fcSpecificity(o.Path, false), fcSpecificity(s.Path, false)) != 0 {
			continue
		}
		// Of two fixed starts, one starts the other, or no path has both.
		if p, _ := regexp.MustCompile(o.Path).LiteralPrefix(); !strings.HasPrefix(p, prefix) && !strings.HasPrefix(prefix, p) {
			continue
		}
		want, err := o.want(c)
		if err != nil {
			return err
		}
		if want.Type != typ {
			rivals = append(rivals, o)
		}
	}
	if len(rivals) == 0 {
		return nil
	}
	paths, err := s.covered()
	if err != nil {
		return err
	}
	local, err := readLocalSpecs()
	if err != nil {
		return err
	}
	return s.contested(c, paths, rivals, others, local, eq)
}

// contested fails when one of rivals labels one of s's paths from the top as
// s does: those that exist, covered, and those the resources in the config
// make. Paths a more specific mapping matches, of others or local, are that
// one's.
func (s *SELinuxFileContextSpec) contested(c *resource.Ctx, covered []string, rivals, others []*SELinuxFileContextSpec, local []fcSpec, eq fcEquivalences) error {
	paths := slices.Clone(covered)
	for _, p := range slices.Sorted(maps.Keys(c.Managed)) {
		if staying(c, p) && s.heads(p, eq) && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	specs := slices.Clone(local)
	for _, o := range others {
		if o.Type != "" {
			specs = append(specs, fcSpec{spec: o.Path})
		}
	}
	for _, p := range s.probePaths(paths, s.innerMappings(specs), eq) {
		for _, o := range rivals {
			if o.heads(p, eq) {
				return fmt.Errorf("%s and %s both match %s, and neither is more specific: SELinux gives it the type of the one added last, so each apply would add the other again; make one more specific (a longer fixed start), or split the paths", s.Path, o.Path, p)
			}
		}
	}
	return nil
}

// heads reports whether the spec matches p and no directory p is in: p is
// one of the paths covered would return, if it were there.
func (s *SELinuxFileContextSpec) heads(p string, eq fcEquivalences) bool {
	re := s.anchored()
	if !re.MatchString(eq.key(p)) {
		return false
	}
	for d := filepath.Dir(p); d != p; p, d = d, filepath.Dir(d) {
		if re.MatchString(eq.key(d)) {
			return false
		}
	}
	return true
}

// covered are the paths the spec labels, each with everything in it: for
// equal, path; for type, the existing paths the spec matches, found
// without following links.
func (s *SELinuxFileContextSpec) covered() ([]string, error) {
	if s.Equal != "" {
		if _, err := os.Lstat(s.Path); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		return []string{s.Path}, nil
	}
	eq, err := readEquivalences()
	if err != nil {
		return nil, err
	}
	prefix, _ := regexp.MustCompile(s.Path).LiteralPrefix()
	return matchingPaths(s.anchored(), prefix, eq)
}

// anchored is the spec as libselinux matches it: against whole paths, with
// "." matching a newline too (PCRE2_DOTALL).
func (s *SELinuxFileContextSpec) anchored() *regexp.Regexp {
	return regexp.MustCompile(`(?s)^(?:` + s.Path + `)$`)
}

// matchingPaths returns the existing paths whose key, the path libselinux
// matches for them (fcEquivalences.key), re matches. It walks from
// prefix's directory, and from each equivalence's path whose substitute
// may hold prefix, such as /run for "/var/run/app(/.*)?" where the policy
// labels /run as /var/run; links are not followed, as restorecon resolves
// them. A match is not entered: relabeling recurses into it. Another
// directory is entered only when its key may hold a match: it is on the
// way to prefix, or starts with it.
func matchingPaths(re *regexp.Regexp, prefix string, eq fcEquivalences) ([]string, error) {
	start := prefix[:strings.LastIndex(prefix, "/")]
	if start == "" {
		start = "/"
	}
	starts := []string{start}
	for _, e := range slices.Concat(eq.local, eq.dist) {
		srcs := []string{e[0]}
		if strings.Contains(e[0], "*") {
			var err error
			if srcs, err = filepath.Glob(globEscape(e[0], "*")); err != nil {
				return nil, err
			}
		}
		for _, src := range srcs {
			// The key of what src holds: a "*" that ends src needs more.
			k := eq.key(src + "/")
			if dir := strings.TrimSuffix(k, "/"); k != src+"/" && mayHold(prefix, cmp.Or(dir, "/")) {
				starts = append(starts, src)
			}
		}
	}
	var paths []string
	seen := map[string]bool{}
	for _, start := range starts {
		err := filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			k := eq.key(p)
			if re.MatchString(k) {
				if !seen[p] {
					seen[p] = true
					paths = append(paths, p)
				}
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() && p != start && !mayHold(prefix, k) {
				return fs.SkipDir
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	// A walk from an equivalence's path may find a path inside another
	// walk's match, which relabeling covers already.
	return slices.DeleteFunc(paths, func(p string) bool {
		for d := filepath.Dir(p); d != p; p, d = d, filepath.Dir(d) {
			if seen[d] {
				return true
			}
		}
		return false
	}), nil
}

// mayHold reports whether the directory dir may hold a path that starts
// with prefix: dir is the root or on the way to prefix, or is under or
// beside it with prefix as the start of its path.
func mayHold(prefix, dir string) bool {
	return dir == "/" || strings.HasPrefix(prefix, dir+"/") || strings.HasPrefix(dir+"/", prefix)
}

// fcSpec is a spec in file_contexts.local, and whether it is for one file
// type only ("<spec> -d <context>").
type fcSpec struct {
	spec     string
	fileType bool
}

// readLocalSpecs reads the specs in file_contexts.local.
func readLocalSpecs() ([]fcSpec, error) {
	b, err := readOptional(filepath.Join(fcontextDir(), "file_contexts.local"))
	return parseLocalSpecs(string(b)), err
}

// parseLocalSpecs reads file_contexts.local's "<spec> [<file type>]
// <context>" lines.
func parseLocalSpecs(content string) []fcSpec {
	var specs []fcSpec
	for _, line := range strings.Split(content, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || strings.HasPrefix(f[0], "#") {
			continue
		}
		specs = append(specs, fcSpec{spec: f[0], fileType: len(f) > 2})
	}
	return specs
}

// mappingUnder fails when one of the local specs is under path: an
// equivalence of path would be substituted before matching, so it would
// never apply. semanage does not check this; it checks the reverse.
func mappingUnder(path string, specs []fcSpec) error {
	for _, l := range specs {
		if strings.HasPrefix(l.spec, path+"/") {
			return fmt.Errorf("%s would contain the local mapping %s, which never applies under an equivalence: remove that mapping first, in an apply before this one", path, l.spec)
		}
	}
	return nil
}

// fcSpecificity is how specific SELinux's fc_sort takes a spec to be, as
// numbers compared in order: an exact path (no regular expression
// character) first, then a longer fixed start (the part before the first
// such character), a longer spec (an escape counting once), and a spec for
// one file type.
func fcSpecificity(spec string, fileType bool) []int {
	meta, stem, n := false, 0, 0
	for i := 0; i < len(spec); i++ {
		switch spec[i] {
		case '.', '^', '$', '?', '*', '+', '|', '[', '(', '{':
			meta = true
		case '\\':
			i++
		}
		if !meta {
			stem++
		}
		n++
	}
	flag := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	return []int{flag(!meta), stem, n, flag(fileType)}
}

// innerMappings are the local mappings more specific than the spec, as
// fc_sort orders specs, each compiled as libselinux matches it; one Go
// cannot compile is left out. Such a mapping is meant to win where it
// matches, as uploads inside a web root do, or a directory's own type
// beside the tree under it; libselinux lets it when it was added after.
func (s *SELinuxFileContextSpec) innerMappings(specs []fcSpec) []*regexp.Regexp {
	own := fcSpecificity(s.Path, false)
	var inner []*regexp.Regexp
	for _, l := range specs {
		if slices.Compare(fcSpecificity(l.spec, l.fileType), own) <= 0 {
			continue
		}
		if re, err := regexp.Compile(`(?s)^(?:` + l.spec + `)$`); err == nil {
			inner = append(inner, re)
		}
	}
	return inner
}

// probePaths are the paths whose type shows whether the mapping is
// shadowed: the covered roots, and the spec's literal prefix when the spec
// matches it, whether or not it exists. A prefix that is not a clean path,
// such as "/srv/www/" for "/srv/www/.*", is no file's path: libselinux
// looks it up without the "/". Paths an inner mapping matches, through the
// equivalences, are left out: it is meant to win there.
func (s *SELinuxFileContextSpec) probePaths(roots []string, inner []*regexp.Regexp, eq fcEquivalences) []string {
	paths := slices.Clone(roots)
	prefix, _ := regexp.MustCompile(s.Path).LiteralPrefix()
	if prefix == filepath.Clean(prefix) && s.anchored().MatchString(prefix) && !slices.Contains(roots, prefix) {
		paths = append(paths, prefix)
	}
	return slices.DeleteFunc(paths, func(p string) bool {
		k := eq.key(p)
		return slices.ContainsFunc(inner, func(re *regexp.Regexp) bool { return re.MatchString(k) })
	})
}

// shadowProbe is probePaths with the host's local mappings and
// equivalences.
func (s *SELinuxFileContextSpec) shadowProbe(roots []string) ([]string, error) {
	specs, err := readLocalSpecs()
	if err != nil {
		return nil, err
	}
	eq, err := readEquivalences()
	if err != nil {
		return nil, err
	}
	return s.probePaths(roots, s.innerMappings(specs), eq), nil
}

// shadowedPath returns the first of paths whose type in the file contexts
// is not typ, and that type; "" when there is none.
func shadowedPath(c *resource.Ctx, paths []string, typ string) (path, got string, err error) {
	types, err := defaultTypes(c, paths)
	if err != nil {
		return "", "", err
	}
	for i, t := range types {
		if t != "" && t != typ {
			return paths[i], t, nil
		}
	}
	return "", "", nil
}

// defaultTypes are the types the file contexts give paths, as matchpathcon
// looks them up, by each existing path's file type: "<<none>>" for a
// mapping relabeling leaves alone, and "" for a path holding a newline,
// which matchpathcon's lines cannot show. matchpathcon is a new process, so
// it reads the files semanage just wrote.
func defaultTypes(c *resource.Ctx, paths []string) ([]string, error) {
	const batch = 200
	types := make([]string, len(paths))
	var probe []int
	for i, p := range paths {
		if !strings.Contains(p, "\n") {
			probe = append(probe, i)
		}
	}
	for len(probe) > 0 {
		n := min(batch, len(probe))
		args := make([]string, n)
		for j, i := range probe[:n] {
			args[j] = paths[i]
		}
		out, err := c.Exec("matchpathcon", args...)
		if err != nil {
			return nil, err
		}
		contexts, err := parseMatchpathcon(out, args)
		err = c.Misread("matchpathcon", err)
		if err != nil {
			return nil, err
		}
		for j, ctx := range contexts {
			t := ctx
			if ctx != selinuxNone {
				if t, err = contextType(ctx); err != nil {
					return nil, fmt.Errorf("matchpathcon %s: %w", args[j], err)
				}
			}
			types[probe[j]] = t
		}
		probe = probe[n:]
	}
	return types, nil
}

// parseMatchpathcon reads matchpathcon's "<path>\t<context>" lines for
// paths, in order; other lines, such as warnings, are skipped.
func parseMatchpathcon(out string, paths []string) ([]string, error) {
	contexts := make([]string, 0, len(paths))
	for _, line := range strings.Split(out, "\n") {
		if len(contexts) == len(paths) {
			break
		}
		if ctx, ok := strings.CutPrefix(line, paths[len(contexts)]+"\t"); ok {
			contexts = append(contexts, strings.TrimSpace(ctx))
		}
	}
	if len(contexts) != len(paths) {
		return nil, fmt.Errorf("matchpathcon printed no context for %s:\n%s", paths[len(contexts)], out)
	}
	return contexts, nil
}

// restorecon runs restorecon -R over roots, a dry run with dryRun, and
// returns its output; nothing to do gives "".
func restorecon(c *resource.Ctx, roots []string, dryRun bool) (string, error) {
	args := []string{"-R", "-i", "-v"}
	if dryRun {
		args = append([]string{"-n"}, args...)
	}
	return runRestorecon(c, roots, args...)
}

// labeledPath is a path and the type of its label.
type labeledPath struct{ path, typ string }

// fromFileContexts returns the paths in roots, and in everything in them,
// not following links, whose label's type is customizable
// (customizable_types, such as container_file_t or httpd_user_content_t)
// and came from the file contexts: it is the type they give the path now,
// or own, the type of the resource's own mapping, which a removal that
// failed to relabel may have deleted already. restorecon leaves a
// customizable type as an admin set it; these follow a change of the file
// contexts (relabel). One set by hand to another type stays.
func fromFileContexts(c *resource.Ctx, roots []string, own string) ([]labeledPath, error) {
	b, err := readOptional(filepath.Join("/etc/selinux", selinuxType(), "contexts", "customizable_types"))
	if err != nil {
		return nil, err
	}
	return customFromFileContexts(c, roots, strings.Fields(string(b)), own)
}

// customFromFileContexts is fromFileContexts with the customizable types.
func customFromFileContexts(c *resource.Ctx, roots, custom []string, own string) ([]labeledPath, error) {
	if len(custom) == 0 {
		return nil, nil
	}
	labeled, err := labeledWith(roots, custom)
	if err != nil {
		return nil, err
	}
	defaults, err := defaultTypes(c, labeledPaths(labeled))
	if err != nil {
		return nil, err
	}
	var kept []labeledPath
	for i, l := range labeled {
		if l.typ == defaults[i] || l.typ == own {
			kept = append(kept, l)
		}
	}
	return kept, nil
}

// labeledWith returns the paths in roots, and in everything in them, not
// following links, whose label's type is one of types.
func labeledWith(roots, types []string) ([]labeledPath, error) {
	var labeled []labeledPath
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			label, err := linkLabel(p)
			if err != nil {
				return err
			}
			if t, err := contextType(label); err == nil && slices.Contains(types, t) {
				labeled = append(labeled, labeledPath{p, t})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return labeled, nil
}

func labeledPaths(l []labeledPath) []string {
	paths := make([]string, len(l))
	for i, p := range l {
		paths[i] = p.path
	}
	return paths
}

// relabel relabels roots and everything in them, and logs what changed.
// kept are paths whose customizable type came from the file contexts
// before they changed (fromFileContexts): those the file contexts now give
// another type are relabeled with restorecon -F, as plain restorecon leaves
// them; their whole context is the file contexts' then.
func relabel(c *resource.Ctx, roots []string, kept []labeledPath) error {
	defaults, err := defaultTypes(c, labeledPaths(kept))
	if err != nil {
		return err
	}
	var forced []string
	for i, l := range kept {
		if defaults[i] != "" && defaults[i] != l.typ {
			forced = append(forced, l.path)
		}
	}
	out, err := runRestorecon(c, forced, "-F", "-i", "-v")
	if err != nil {
		return err
	}
	lines := relabelLines(out, "Relabeled ")
	if out, err = restorecon(c, roots, false); err != nil {
		return err
	}
	lines = append(lines, relabelLines(out, "Relabeled ")...)
	if len(lines) == 0 {
		return nil
	}
	c.Logf("relabeled %d paths", len(lines))
	if c.HidesOutput() {
		return nil
	}
	for _, l := range lines[:min(10, len(lines))] {
		c.Logf("%s", l)
	}
	return nil
}

// relabelLines are restorecon -v's lines that start with prefix: "Would
// relabel " in a dry run, "Relabeled " otherwise. Customized types it
// leaves ("not reset as customized by admin") and warnings are not
// counted.
func relabelLines(out, prefix string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			lines = append(lines, l)
		}
	}
	return lines
}

// globEscape escapes what glob(3) with GLOB_BRACE, and filepath.Glob,
// read in a path, but the characters in keep.
func globEscape(p, keep string) string {
	var b strings.Builder
	for _, r := range p {
		if strings.ContainsRune(`\*?[]{}`, r) && !strings.ContainsRune(keep, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
