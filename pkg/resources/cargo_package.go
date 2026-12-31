package resources

import (
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unicode"

	modsemver "golang.org/x/mod/semver"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// CargoPackageSpec is a Rust program cargo install builds, for every user
// or for one.
type CargoPackageSpec struct {
	Name            string   `hcl:"name" json:"name" plural:"names,git,path" doc:"Crate name, exactly as published, such as \"ripgrep\": case and \"-\" or \"_\" matter. With git or path, the package to build from that source."`
	User            string   `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user, running cargo as them: into ~/.local, with its executables in ~/.local/bin. Their home directory must exist. When ~/.local or ~/.cargo is a link, it must not lead out of the home: tend does not follow it there. Omit it to install it for every user, as root: into /usr/local, with its executables in /usr/local/bin."`
	Version         string   `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, such as \"14.1.1\". Omit it to accept any version, so upgrades are not drift. With git or path, the version the source must hold. Build metadata, \"+...\", is ignored, as cargo ignores it."`
	Git             string   `hcl:"git,optional" json:"git,omitempty" doc:"Build from this git repository instead of crates.io: an https://, ssh:// or file:// URL. Without tag or rev, the default branch as it is when tend installs; later commits are not drift."`
	Tag             string   `hcl:"tag,optional" json:"tag,omitempty" doc:"With git: the tag to build, such as \"v1.2.0\"."`
	Rev             string   `hcl:"rev,optional" json:"rev,omitempty" doc:"With git: the commit to build, as a full hash."`
	Path            string   `hcl:"path,optional" json:"path,omitempty" doc:"Build from this local source directory instead of crates.io, such as a git_repo's path. List what changes it in triggered_by, so that it is rebuilt."`
	Features        []string `hcl:"features,optional" json:"features,omitempty" doc:"Features to enable, such as [\"pcre2\"]: exactly these, besides the default ones."`
	DefaultFeatures *bool    `hcl:"default_features,optional" json:"default_features,omitempty" doc:"Enable the crate's default features. Default true."`
	Locked          *bool    `hcl:"locked,optional" json:"locked,omitempty" doc:"Build with the dependency versions of the crate's Cargo.lock, as its authors tested them (cargo install --locked). Only used when tend builds it. Default true."`
}

var (
	crateName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	cargoGitURL  = regexp.MustCompile(`^(https?|ssh|git|file)://[^\s?#]+$`)
	cargoRev     = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	cargoFeature = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_+.-]*(/[A-Za-z0-9_][A-Za-z0-9_+.-]*)?$`)
)

func (s *CargoPackageSpec) Normalize() error {
	if !crateName.MatchString(s.Name) {
		return fmt.Errorf("name %q must be a crate name, such as \"ripgrep\": put the version in version", s.Name)
	}
	if s.User != "" {
		if err := checkAccountName("user", s.User); err != nil {
			return err
		}
	}
	if s.Version != "" {
		if err := checkSemver(s.Version); err != nil {
			return err
		}
	}
	if s.Git != "" {
		if s.Path != "" {
			return errors.New("set git or path, not both")
		}
		u, err := url.Parse(s.Git)
		if err != nil || !cargoGitURL.MatchString(s.Git) {
			return badURL("git", s.Git, "must be an http, https, ssh, git or file URL without \"?\" or \"#\"; write git@host:org/repo as ssh://git@host/org/repo")
		}
		if hasCredentials(u) {
			return loginError("git", "set net.git-fetch-with-cli = true in ~/.cargo/config.toml and use a git credential helper")
		}
	}
	for _, attr := range [][2]string{{"tag", s.Tag}, {"rev", s.Rev}} {
		if attr[1] != "" && s.Git == "" {
			return fmt.Errorf("%s needs git", attr[0])
		}
	}
	if s.Tag != "" && s.Rev != "" {
		return errors.New("set tag or rev, not both")
	}
	if s.Tag != "" && (strings.ContainsFunc(s.Tag, unicode.IsSpace) || strings.HasPrefix(s.Tag, "-")) {
		return fmt.Errorf("tag %q must be a tag name, such as \"v1.2.0\"", s.Tag)
	}
	if s.Rev != "" {
		if !cargoRev.MatchString(strings.ToLower(s.Rev)) {
			return fmt.Errorf("rev %q must be a full commit hash: cargo records the full hash", s.Rev)
		}
		s.Rev = strings.ToLower(s.Rev)
	}
	if s.Path != "" {
		if err := checkPath(s.Path); err != nil {
			return err
		}
	}
	for _, f := range s.Features {
		if !cargoFeature.MatchString(f) {
			return fmt.Errorf("feature %q must be one feature, such as \"pcre2\" or \"serde/std\": list each separately", f)
		}
	}
	// In byte order, as cargo's record keeps them (a BTreeSet).
	s.Features = slices.Compact(slices.Sorted(slices.Values(s.Features)))
	if len(s.Features) == 0 {
		s.Features = nil
	}
	t := true
	if s.DefaultFeatures == nil {
		s.DefaultFeatures = &t
	}
	if s.Locked == nil {
		s.Locked = &t
	}
	return nil
}

// cargoObserved is a crate as cargo recorded its install. Version is
// observed only when the spec pins one. AllFeatures is a build with every
// feature on (cargo install --all-features), which features, "exactly
// these", never asks for.
type cargoObserved struct {
	Version         string   `json:"version,omitempty"`
	Source          string   `json:"source"`
	Features        []string `json:"features,omitempty"`
	DefaultFeatures bool     `json:"default_features"`
	AllFeatures     bool     `json:"all_features,omitempty"`
	Problems        []string `json:"problems,omitempty"`
}

// cargoRecord is a crate's install as cargo's tracker, .crates2.json,
// records it.
type cargoRecord struct {
	Version           string
	SourceID          string
	Features          []string
	NoDefaultFeatures bool
	AllFeatures       bool
	// Bins are the executables cargo installed for it, sorted.
	Bins []string
}

// key is the record's key in the tracker: "<name> <version> (<source id>)".
func (r cargoRecord) key(name string) string {
	return name + " " + r.Version + " (" + r.SourceID + ")"
}

// observe is r as Read under s shows it, without problems.
func (r cargoRecord) observe(s *CargoPackageSpec) cargoObserved {
	o := cargoObserved{
		Source:          parseCrateSource(r.SourceID).observed(s),
		Features:        r.Features,
		DefaultFeatures: !r.NoDefaultFeatures,
		AllFeatures:     r.AllFeatures,
	}
	if len(o.Features) == 0 {
		o.Features = nil
	}
	if s.Version != "" {
		o.Version = cargoVersion(r.Version)
	}
	return o
}

// cargoVersion is version v without build metadata ("+..."), which cargo
// ignores when it matches a version: helloworld-yliu@0.1.1+meta installs
// and records 0.1.1, and a crate published as 0.16.2+1.7.2 is what @0.16.2
// installs.
func cargoVersion(v string) string {
	core, _, _ := strings.Cut(v, "+")
	return core
}

type cargoImpl struct{}

// CargoPackage manages a Rust program cargo install builds.
var CargoPackage = resource.Define[CargoPackageSpec, cargoObserved, struct{}]("cargo_package",
	"A Rust program installed with cargo install, built from crates.io, a git repository or a local directory: for every user, as root, into /usr/local, with its executables in /usr/local/bin; or for one user, as them, into ~/.local, with its executables in ~/.local/bin. cargo must be installed first: the user's rustup cargo when there is one, else the one on PATH. On a Mac, set user: root does not run what Homebrew installs, and no shell has ~/.local/bin on PATH by itself. tend manages its version when set, its source, its features, and that its executables are in place, reading cargo's own records, so plans work before cargo is installed. A change in triggered_by rebuilds it. A script or a link that someone put at the path of one of its executables is a problem the plan shows: a change that would overwrite it fails, and removing the resource leaves it. Another compiled program there cannot be told from the crate's. Removing it uninstalls the crate.",
	false, cargoImpl{})

func (cargoImpl) Systems() []string { return linuxAndMacOS }

func (cargoImpl) ID(s *CargoPackageSpec) string {
	if s.User != "" {
		return s.Name + " (user " + s.User + ")"
	}
	return s.Name
}

// cratesFile is cargo's tracker in an install root, since cargo 1.41.
const cratesFile = ".crates2.json"

// cratesJSON is the part of .crates2.json tend reads.
type cratesJSON struct {
	Installs map[string]struct {
		Bins              []string `json:"bins"`
		Features          []string `json:"features"`
		AllFeatures       bool     `json:"all_features"`
		NoDefaultFeatures bool     `json:"no_default_features"`
	} `json:"installs"`
}

// parseCrates reads the installs of the crate name from the content of the
// tracker at path, in key order. cargo records more than one when a version
// replaced none of the executables of the one there before: it drops an
// install's record only with the last of its executables. An empty tracker
// has none, as cargo reads it: cargo leaves one when the first install into
// a root fails. Credentials in a source's URL are left out (cargoSourceID).
func parseCrates(path string, content []byte, name string) ([]cargoRecord, error) {
	if len(content) == 0 {
		return nil, nil
	}
	var tracker cratesJSON
	if err := json.Unmarshal(content, &tracker); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var installs []cargoRecord
	for _, key := range slices.Sorted(maps.Keys(tracker.Installs)) {
		// "<name> <version> (<source id>)"
		n, rest, _ := strings.Cut(key, " ")
		if n != name {
			continue
		}
		version, id, _ := strings.Cut(rest, " ")
		if version == "" || len(id) < 3 || id[0] != '(' || id[len(id)-1] != ')' {
			return nil, fmt.Errorf("%s: cannot read the key %q", path, key)
		}
		in := tracker.Installs[key]
		rec := cargoRecord{
			Version:           version,
			SourceID:          cargoSourceID(id[1 : len(id)-1]),
			Features:          slices.Sorted(slices.Values(in.Features)),
			NoDefaultFeatures: in.NoDefaultFeatures,
			AllFeatures:       in.AllFeatures,
			Bins:              slices.Sorted(slices.Values(in.Bins)),
		}
		if len(rec.Features) == 0 {
			rec.Features = nil
		}
		if len(rec.Bins) == 0 {
			rec.Bins = nil
		}
		for _, b := range rec.Bins {
			if b == "" || b == "." || b == ".." || strings.Contains(b, "/") {
				return nil, fmt.Errorf("%s: %s has an executable named %q", path, rec.key(name), b)
			}
		}
		installs = append(installs, rec)
	}
	return installs, nil
}

// cargoSourceID is the source id id without the credentials its URL may
// hold, those hasCredentials finds: the user of an http or https URL,
// another's password. A person may install from such a URL by hand
// (https://<token>@host/repo), and cargo records it as given; tend's plans,
// state and logs never show a secret, and tend builds from the
// URL without it, as it builds from a spec's.
func cargoSourceID(id string) string {
	kind, raw, ref, ok := splitSourceID(id)
	u, err := url.Parse(raw)
	if !ok || err != nil || !hasCredentials(u) {
		return id
	}
	if s := strings.ToLower(u.Scheme); strings.HasSuffix(s, "http") || strings.HasSuffix(s, "https") {
		u.User = nil
	} else {
		u.User = url.User(u.User.Username())
	}
	return kind + "+" + u.String() + ref
}

// splitSourceID splits a source id into its kind, its URL and, for git,
// what cargo writes after the URL, verbatim: "?tag=<tag>", "?rev=<rev>" or
// "?branch=<branch>", then "#<commit>". cargo writes the reference without
// encoding it ("?tag=v1.0.0+b", "?tag=a&b=c", "?tag=h#x#<commit>"), so it is
// no URL query: the commit is after the last "#", the reference after the
// last "?" before it, which git refuses in a reference.
func splitSourceID(id string) (kind, rawURL, ref string, ok bool) {
	kind, rest, ok := strings.Cut(id, "+")
	if !ok || kind != "git" {
		return kind, rest, "", ok
	}
	end := len(rest)
	if i := strings.LastIndexByte(rest, '#'); i >= 0 {
		end = i
	}
	if i := strings.LastIndexByte(rest[:end], '?'); i >= 0 {
		switch k, _, _ := strings.Cut(rest[i+1:end], "="); k {
		case "tag", "rev", "branch":
			end = i
		}
	}
	return kind, rest[:end], rest[end:], true
}

// readCrate reads the installs of name in sc's root from cargo's tracker.
// A user's is read inside their home, without leaving it.
func readCrate(sc scope, name string) ([]cargoRecord, error) {
	path := filepath.Join(sc.Prefix, cratesFile)
	var content []byte
	var exists bool
	var err error
	if sc.User == "" {
		content, exists, err = readText(path)
	} else {
		r, home, herr := openHome(sc.Owner)
		if herr != nil || !home {
			return nil, herr
		}
		defer r.Close()
		content, exists, err = readFileIn(r, filepath.Join(".local", cratesFile))
	}
	if err != nil || !exists {
		return nil, err
	}
	return parseCrates(path, content, name)
}

// cargoPick picks, of installs, all cargo records for a crate's name (one
// at least), the one tend manages: one Read under s shows as want, problems
// aside, when there is one; of those, or else of all, the highest version,
// the first in key order on a tie. others are the rest: what cargo left of
// versions installed before.
func cargoPick(installs []cargoRecord, s *CargoPackageSpec, want cargoObserved) (in cargoRecord, others []cargoRecord) {
	want.Problems = nil
	matches := func(in cargoRecord) bool { return cargoMismatch("", in.observe(s), want) == nil }
	best := 0
	for i := 1; i < len(installs); i++ {
		a, b := installs[i], installs[best]
		if ma, mb := matches(a), matches(b); ma != mb {
			if ma {
				best = i
			}
			continue
		}
		if modsemver.Compare("v"+a.Version, "v"+b.Version) > 0 {
			best = i
		}
	}
	return installs[best], slices.Delete(slices.Clone(installs), best, best+1)
}

// cargoRead reads s's crate in sc's root: the install tend manages, as
// cargoPick picks it for want, and the others. ok is false when cargo
// records none.
func cargoRead(sc scope, s *CargoPackageSpec, want cargoObserved) (in cargoRecord, others []cargoRecord, ok bool, err error) {
	installs, err := readCrate(sc, s.Name)
	if err != nil || len(installs) == 0 {
		return cargoRecord{}, nil, false, err
	}
	in, others = cargoPick(installs, s, want)
	return in, others, true, nil
}

// cargoExecutables looks for the executables bins of an install in sc's
// Bin, and gives the names of those missing and of those at whose path
// something else is.
func cargoExecutables(sc scope, bins []string) (missing, foreign []string, err error) {
	b, err := sc.openBin()
	if err != nil {
		return nil, nil, err
	}
	if b == nil {
		return bins, nil, nil
	}
	defer b.Close()
	for _, name := range bins {
		switch there, own, err := cargoExecutable(b, name); {
		case err != nil:
			return nil, nil, err
		case !there:
			missing = append(missing, name)
		case !own:
			foreign = append(foreign, name)
		}
	}
	return missing, foreign, nil
}

// cargoExecutable reports whether anything is at name in b, and whether cargo
// may have built it: a regular, compiled program. cargo records no checksum,
// so another compiled program cannot be told apart. An empty file counts as
// nothing: a killed cargoUninstall leaves its placeholders.
func cargoExecutable(b *os.Root, name string) (there, own bool, err error) {
	f, err := openNoFollowIn(b, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, false, nil
	case errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO): // a link, a socket
		return true, false, nil
	case err != nil:
		return false, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return true, false, err
	}
	if fi.Size() == 0 {
		return false, false, nil
	}
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, false, err
	}
	return true, compiledProgram(runtime.GOOS, magic), nil
}

// compiledProgram reports whether a file that starts with magic, four bytes,
// is a program a compiler builds for the system goos: ELF, or a Mac's
// Mach-O for one 64-bit processor, all cargo builds.
func compiledProgram(goos string, magic []byte) bool {
	if goos == "darwin" {
		return binary.LittleEndian.Uint32(magic) == macho.Magic64
	}
	return string(magic) == elf.ELFMAG
}

// cargoProblems lists the executables bins of the crate name that are
// missing from sc's Bin, and those at whose path something else is, sorted.
func cargoProblems(sc scope, name string, bins []string) ([]string, error) {
	missing, foreign, err := cargoExecutables(sc, bins)
	if err != nil {
		return nil, err
	}
	var problems []string
	for _, b := range missing {
		problems = append(problems, filepath.Join(sc.Bin, b)+" is missing")
	}
	for _, b := range foreign {
		problems = append(problems, cargoForeign(sc, name, b))
	}
	slices.Sort(problems)
	return problems, nil
}

// cargoForeign is the problem of something else at the path of the
// executable bin of the crate name.
func cargoForeign(sc scope, name, bin string) string {
	return filepath.Join(sc.Bin, bin) + " is not " + name + "'s executable"
}

// cargoRefuse is the error for a build of the crate name over its install
// cur when someone else's program is at the path of one of its executables:
// cargo takes the file for its own, and would overwrite it.
func cargoRefuse(sc scope, name string, cur cargoRecord) error {
	_, foreign, err := cargoExecutables(sc, cur.Bins)
	if err != nil || len(foreign) == 0 {
		return err
	}
	for i, b := range foreign {
		foreign[i] = cargoForeign(sc, name, b)
	}
	return fmt.Errorf("%s: cargo would overwrite it, so move it elsewhere first", strings.Join(foreign, "; "))
}

// cargoMissing reports whether p, one of the problems Read observes, is a
// missing executable.
func cargoMissing(p string) bool {
	return strings.HasSuffix(p, " is missing")
}

// cargoObserve is Read's observation of in, the install of s's crate tend
// manages, with others, the other installs cargo records for its name, as
// problems: an update uninstalls them.
func cargoObserve(sc scope, s *CargoPackageSpec, in cargoRecord, others []cargoRecord) (cargoObserved, error) {
	o := in.observe(s)
	problems, err := cargoProblems(sc, s.Name, in.Bins)
	if err != nil {
		return cargoObserved{}, err
	}
	for _, other := range others {
		problems = append(problems, other.key(s.Name)+" is installed too")
	}
	slices.Sort(problems)
	o.Problems = problems
	return o, nil
}

func (cargoImpl) Read(c *resource.Ctx, s *CargoPackageSpec) (cargoObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return cargoObserved{}, false, err
	}
	want, _ := cargoImpl{}.Desired(c, s)
	in, others, ok, err := cargoRead(sc, s, want)
	if err != nil || !ok {
		return cargoObserved{}, false, err
	}
	o, err := cargoObserve(sc, s, in, others)
	if err != nil {
		return cargoObserved{}, false, err
	}
	return o, true, nil
}

func (cargoImpl) Desired(c *resource.Ctx, s *CargoPackageSpec) (cargoObserved, error) {
	return cargoObserved{
		Version:         cargoVersion(s.Version),
		Source:          desiredSource(s),
		Features:        s.Features,
		DefaultFeatures: *s.DefaultFeatures,
	}, nil
}

// crateSource is a package's source as cargo writes it in a package id:
// "<kind>+<url>", with git's reference in the query and its commit in the
// fragment.
type crateSource struct {
	// Kind is "registry", "sparse", "git" or "path"; empty for an id tend
	// does not know, which is then Raw.
	Kind string
	Raw  string
	// URL is the source's URL without git's query and fragment.
	URL              *url.URL
	Tag, Rev, Branch string
	Commit           string
}

// parseCrateSource reads a source id, such as
// "git+https://github.com/o/r?tag=v1#<commit>".
func parseCrateSource(id string) crateSource {
	src := crateSource{Raw: id}
	kind, raw, ref, ok := splitSourceID(id)
	u, err := url.Parse(raw)
	if !ok || err != nil {
		return src
	}
	switch kind {
	case "registry", "sparse", "path":
	case "git":
		if i := strings.LastIndexByte(ref, '#'); i >= 0 {
			ref, src.Commit = ref[:i], ref[i+1:]
		}
		switch k, v, _ := strings.Cut(strings.TrimPrefix(ref, "?"), "="); k {
		case "tag":
			src.Tag = v
		case "rev":
			src.Rev = v
		case "branch":
			src.Branch = v
		}
	default:
		return src
	}
	src.Kind, src.URL = kind, u
	return src
}

// cratesIO reports whether src is crates.io, whose index cargo names
// alike whatever protocol it uses.
func (src crateSource) cratesIO() bool {
	switch src.Kind {
	case "registry":
		return src.URL.String() == "https://github.com/rust-lang/crates.io-index"
	case "sparse":
		return strings.TrimSuffix(src.URL.String(), "/") == "https://index.crates.io"
	}
	return false
}

// base is the source without git's reference: "crates.io", "registry
// <url>", "git <canonical url>" or "path <dir>"; an unknown id as it is.
func (src crateSource) base() string {
	switch {
	case src.cratesIO():
		return "crates.io"
	case src.Kind == "registry":
		return "registry " + src.URL.String()
	case src.Kind == "sparse":
		return "registry sparse+" + src.URL.String()
	case src.Kind == "git":
		return "git " + canonGit(src.URL.String())
	case src.Kind == "path":
		return "path " + src.URL.Path
	}
	return src.Raw
}

// observed is the source as Read under s shows it: git's tag when s sets
// one and cargo recorded one, git's commit when s sets rev. Without them,
// any reference of the repository is the source.
func (src crateSource) observed(s *CargoPackageSpec) string {
	o := src.base()
	if src.Kind == "git" {
		if s.Tag != "" && src.Tag != "" {
			o += " tag " + src.Tag
		}
		if s.Rev != "" {
			o += " rev " + src.Commit
		}
	}
	return o
}

// desiredSource is the source s asks for, as observed shows it.
func desiredSource(s *CargoPackageSpec) string {
	switch {
	case s.Path != "":
		return "path " + s.Path
	case s.Git != "":
		src := "git " + canonGit(s.Git)
		if s.Tag != "" {
			src += " tag " + s.Tag
		}
		if s.Rev != "" {
			src += " rev " + s.Rev
		}
		return src
	}
	return "crates.io"
}

// canonGit is a git URL as cargo compares repositories, so that a URL and
// the one cargo records for it agree. First what the url crate, which
// writes the URL cargo records, makes of it: "." and ".." resolved, an
// empty port, http's 80 and https's 443 dropped, and file's "localhost"
// and the slashes that start a file path but one ("file://localhost/r" and
// "file:////r", as "file:///${dir}" makes it, are recorded as
// "file:///r"); hosts in lower case.
// Then cargo's CanonicalUrl: one trailing "/" and then ".git" dropped, and
// on github.com https and a lower-case path.
func canonGit(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u = u.ResolveReference(&url.URL{})
	u.Host = strings.TrimSuffix(strings.ToLower(u.Host), ":")
	switch u.Scheme {
	case "http":
		u.Host = strings.TrimSuffix(u.Host, ":80")
	case "https":
		u.Host = strings.TrimSuffix(u.Host, ":443")
	case "file":
		if u.Host == "localhost" {
			u.Host = ""
		}
		if u.Host == "" {
			u.Path = "/" + strings.TrimLeft(u.Path, "/")
		}
	}
	p := strings.TrimSuffix(u.Path, "/")
	if u.Hostname() == "github.com" {
		u.Scheme = "https"
		p = strings.ToLower(p)
	}
	u.Path, u.RawPath = strings.TrimSuffix(p, ".git"), ""
	return u.String()
}

// cargoBuild is what one cargo install builds.
type cargoBuild struct {
	// Source is where from: crates.io or another registry, a directory, or
	// a git repository at Tag or Rev, or else its default branch.
	Source            crateSource
	Version           string // "" for what the source holds: the latest, from a registry
	Features          []string
	NoDefaultFeatures bool
	AllFeatures       bool
	// Bins are the executables to build; empty for all of the crate's.
	Bins []string
	// Examples are examples of the crate to build too, which cargo installs
	// when it is asked to (--example).
	Examples []string
	// Force overwrites whatever is at the executables' paths, and builds
	// even what cargo holds up to date.
	Force bool
}

// cratesIOSource is crates.io, by the name cargo records for it.
var cratesIOSource = crateSource{Kind: "registry", URL: &url.URL{Scheme: "https", Host: "github.com", Path: "/rust-lang/crates.io-index"}}

// specBuild is the build s asks for.
func specBuild(s *CargoPackageSpec) cargoBuild {
	b := cargoBuild{Source: cratesIOSource, Version: s.Version, Features: s.Features, NoDefaultFeatures: !*s.DefaultFeatures}
	switch {
	case s.Path != "":
		b.Source = crateSource{Kind: "path", URL: &url.URL{Scheme: "file", Path: s.Path}}
	case s.Git != "":
		u, _ := url.Parse(s.Git) // Normalize checked it
		b.Source = crateSource{Kind: "git", URL: u, Tag: s.Tag, Rev: s.Rev}
	}
	return b
}

// recordBuild is the build that makes r again: a git source at its tag,
// else at its commit. ok is false for a source tend does not know.
func recordBuild(r cargoRecord) (b cargoBuild, ok bool) {
	src := parseCrateSource(r.SourceID)
	if src.Kind == "" {
		return cargoBuild{}, false
	}
	if src.Kind == "git" && src.Tag == "" {
		src.Rev = src.Commit
	}
	src.Branch = ""
	return cargoBuild{Source: src, Version: r.Version, Features: r.Features, NoDefaultFeatures: r.NoDefaultFeatures, AllFeatures: r.AllFeatures}, true
}

// args are cargo install's arguments for b: name into root.
func (b cargoBuild) args(name, root string, locked bool) []string {
	args := []string{"install", "--root", root}
	if locked {
		args = append(args, "--locked")
	}
	if b.NoDefaultFeatures {
		args = append(args, "--no-default-features")
	}
	if b.AllFeatures {
		args = append(args, "--all-features")
	}
	if len(b.Features) > 0 {
		args = append(args, "--features", strings.Join(b.Features, ","))
	}
	switch src := b.Source; {
	case src.Kind == "git":
		args = append(args, "--git", src.URL.String())
		switch {
		case src.Tag != "":
			args = append(args, "--tag", src.Tag)
		case src.Rev != "":
			args = append(args, "--rev", src.Rev)
		}
	case src.Kind == "path":
		args = append(args, "--path", src.URL.Path)
	case src.Kind == "sparse" && !src.cratesIO():
		args = append(args, "--index", "sparse+"+src.URL.String())
	case src.Kind == "registry" && !src.cratesIO():
		args = append(args, "--index", src.URL.String())
	}
	for _, bin := range b.Bins {
		args = append(args, "--bin", bin)
	}
	for _, example := range b.Examples {
		args = append(args, "--example", example)
	}
	if b.Force {
		args = append(args, "--force")
	}
	return append(args, crateTarget(name, b.Version))
}

// again is b, which makes the install cur as it is, for cargo to build
// although cargo holds cur up to date: with --force, and then only the
// executables cur has, since --force overwrites any file, also a person's
// program at the path of one that was never installed. A directory may hold
// other executables by now, so all of its are built, without --force: cargo
// always builds a directory again, and refuses to overwrite what is not the
// crate's.
func (b cargoBuild) again(cur *cargoRecord) cargoBuild {
	if b.Source.Kind != "path" {
		b.Bins, b.Force = cur.Bins, true
	}
	return b
}

// run runs cargo install for b: name into sc's root. cargo records an
// example it installed among the executables, without saying what it is, and
// refuses it as a --bin before it builds anything: b is then run again with
// it as an example.
func (b cargoBuild) run(c *resource.Ctx, sc scope, cargo, name string, locked bool) error {
	err := cargoRun(c, sc, cargo, b.args(name, sc.Prefix, locked))
	for i, bin := range b.Bins {
		if !cargoNoTarget(err, "bin", bin) {
			continue
		}
		b.Bins = slices.Delete(slices.Clone(b.Bins), i, i+1)
		b.Examples = append(slices.Clone(b.Examples), bin)
		if eerr := b.run(c, sc, cargo, name, locked); !cargoNoTarget(eerr, "example", bin) {
			return eerr
		}
		return err // the crate has neither any more
	}
	return err
}

// cargoNoTarget reports whether err is cargo's for a crate that has no
// target of the kind ("bin", "example") called name.
func cargoNoTarget(err error, kind, name string) bool {
	return strings.Contains(resource.Printed(err), "no "+kind+" target named `"+name+"`")
}

// crateTarget is name, or name@version.
func crateTarget(name, version string) string {
	if version == "" {
		return name
	}
	return name + "@" + version
}

// cargoConverge is the build that brings the install to s, and expect,
// what Read shows after it. cur is the install there now (nil: none), and
// current Read's observation of it, with what ignore_changes keeps shown
// as desired. What current shows converged is built as cur has it: a
// repair keeps a crate's version, which a bare name would upgrade, and a
// repository's commit. The rest comes from s, and so does what s does not
// manage: tend builds for release, as cargo install does, whatever profile
// a build by hand used, and all of the crate's executables, but
// for one that only builds cur again (cargoBuild.again).
func cargoConverge(s *CargoPackageSpec, current cargoObserved, cur *cargoRecord) (b cargoBuild, expect cargoObserved) {
	spec := specBuild(s)
	want, _ := cargoImpl{}.Desired(nil, s)
	if cur == nil {
		return spec, want
	}
	b, ok := recordBuild(*cur)
	if !ok {
		return spec, want
	}
	expect = cur.observe(s)
	switch {
	case current.Source != want.Source:
		b.Source, b.Version = spec.Source, spec.Version
		expect.Source, expect.Version = want.Source, want.Version
	case current.Version != want.Version:
		// Another version from the same source: at s's tag or rev, if any.
		b.Source.Tag, b.Source.Rev, b.Version = spec.Source.Tag, spec.Source.Rev, spec.Version
		expect.Version = want.Version
	case b.Source.Kind == "git":
		if s.Tag == "" {
			b.Source.Tag, b.Source.Rev = "", parseCrateSource(cur.SourceID).Commit
		}
		b.Version = "" // the tag or rev holds it
	case b.Source.Kind == "path":
		b.Version = expect.Version // without a pin, what the directory holds now
	}
	if !slices.Equal(current.Features, want.Features) {
		b.Features, expect.Features = spec.Features, want.Features
	}
	if current.DefaultFeatures != want.DefaultFeatures {
		b.NoDefaultFeatures, expect.DefaultFeatures = spec.NoDefaultFeatures, want.DefaultFeatures
	}
	if current.AllFeatures != want.AllFeatures {
		b.AllFeatures, expect.AllFeatures = spec.AllFeatures, want.AllFeatures
	}
	return b, expect
}

var cargoTool = languageTool{Name: "cargo", Linux: anyLinuxPackage, Formula: "rust"}

// findCargo finds the cargo sc's owner runs: rustup's in their
// ~/.cargo/bin first, then their PATH.
func findCargo(sc scope) (string, error) {
	cargo, ok := sc.lookTool("cargo", filepath.Join(sc.Owner.Home, ".cargo", "bin", "cargo"))
	if !ok {
		return "", cargoTool.missing(sc.Owner.Name)
	}
	return cargo, nil
}

// lockfileV4 is what cargo before 1.78 prints for a Cargo.lock of version
// 4, which cargo writes since 1.83.
const lockfileV4 = "lock file version 4 requires"

// cargoError is the error of a cargo install that failed, with the way out
// when its cargo is too old for the crate's Cargo.lock.
func cargoError(cargo string, err error) error {
	if !strings.Contains(resource.Printed(err), lockfileV4) {
		return err
	}
	return fmt.Errorf("%s is too old for this crate's Cargo.lock (it needs cargo 1.78 or later): link a newer cargo into /usr/local/bin with a symlink resource, such as Ubuntu's /usr/bin/cargo-1.91, with its rustc-1.91 as /usr/local/bin/rustc, or use rustup\n%w", cargo, err)
}

// cargoDir is a directory tend makes cargo's files in, by names relative
// to it. A user's home is an *os.Root, which follows no link out of it:
// the user owns the links, and tend runs as root. Every user's are root's
// own directories, a linkedDir.
type cargoDir interface {
	Name() string
	Mkdir(name string, perm fs.FileMode) error
	OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error)
	RemoveAll(name string) error
	Close() error
}

// linkedDir is one of root's directories, such as /root or /usr/local, as
// a cargoDir: links in it are followed, as cargo follows them, since only
// root makes them there (/root/.cargo linked to a larger disk).
type linkedDir string

func (d linkedDir) Name() string                              { return string(d) }
func (d linkedDir) path(name string) string                   { return filepath.Join(string(d), name) }
func (d linkedDir) Mkdir(name string, perm fs.FileMode) error { return os.Mkdir(d.path(name), perm) }
func (d linkedDir) RemoveAll(name string) error               { return os.RemoveAll(d.path(name)) }
func (d linkedDir) Close() error                              { return nil }
func (d linkedDir) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	return os.OpenFile(d.path(name), flag, perm)
}

// mkdirIn makes the directory name in d, with mode perm less the umask, its
// owner's. The owner is set through the directory itself: by name, the user
// whose directory it is in could have something else there by then.
func mkdirIn(d cargoDir, name string, perm fs.FileMode, owner account) error {
	if err := d.Mkdir(name, perm); err != nil {
		return err
	}
	f, err := d.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := justMade(f, filepath.Join(d.Name(), name), os.Geteuid()); err != nil {
		return err
	}
	return f.Chown(owner.UID, owner.GID)
}

// cargoBuildDir makes a fresh directory for cargo to build in, tend-build
// in the runner's ~/.cargo, which it makes too when missing, both the
// runner's: not /tmp, which is often a small tmpfs or noexec, nor a path
// source's target/, which the runner may not write. What a killed build
// left there, often large, goes first. A user's are made inside their home,
// never through a link out of it; root's ~/.cargo may link anywhere. remove
// deletes the directory.
func cargoBuildDir(sc scope) (dir string, remove func() error, err error) {
	a := sc.Owner
	var d cargoDir = linkedDir(a.Home)
	if sc.User != "" {
		r, ok, err := openHome(a)
		if err != nil {
			return "", nil, err
		}
		if !ok {
			return "", nil, fmt.Errorf("home directory %s of %s does not exist: create it first, with a directory resource in depends_on", a.Home, a.Name)
		}
		d = r
	}
	if err := mkdirIn(d, ".cargo", 0o755, a); err != nil && !errors.Is(err, fs.ErrExist) {
		d.Close()
		return "", nil, err
	}
	name := filepath.Join(".cargo", "tend-build")
	remove = func() error {
		defer d.Close()
		return d.RemoveAll(name)
	}
	if err := d.RemoveAll(name); err != nil {
		d.Close()
		return "", nil, err
	}
	if err := mkdirIn(d, name, 0o700, a); err != nil {
		remove()
		return "", nil, err
	}
	return filepath.Join(d.Name(), name), remove, nil
}

// cargoRun runs cargo install with args, "install --root <root> ...", as
// sc's owner, building in a fresh directory removed afterwards: its
// --target-dir follows the root. It logs the command but for the build
// directory.
func cargoRun(c *resource.Ctx, sc scope, cargo string, args []string) error {
	build, remove, err := cargoBuildDir(sc)
	if err != nil {
		return err
	}
	defer func() {
		if err := remove(); err != nil {
			c.Logf("removing %s: %v", build, err)
		}
	}()
	c.Logf("%s %s", cargo, strings.Join(args, " "))
	run := slices.Concat(args[:3], []string{"--target-dir", build}, args[3:])
	if _, err := c.Run(sc.command(cargo, run)); err != nil {
		return cargoError(cargo, err)
	}
	return nil
}

// cargoInstalled checks what cargo installed for s: the install Read
// picks for expect must show as expect, and the others cargo records for
// its name are uninstalled, as cargo leaves them when a version replaces
// none of their executables: tend keeps one install of a crate. Then the
// executables get the labels the policy assigns: cargo moves them out of
// the build directory with its label.
func cargoInstalled(c *resource.Ctx, sc scope, cargo string, s *CargoPackageSpec, expect cargoObserved) error {
	in, others, ok, err := cargoRead(sc, s, expect)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("cargo installed no %s in %s", s.Name, filepath.Join(sc.Prefix, cratesFile))
	}
	key := in.key(s.Name)
	got := in.observe(s)
	if err := cargoMismatch(key, got, expect); err != nil {
		return c.Conceal("cargo installed "+key+", but not as the settings say", err)
	}
	for _, other := range others {
		if err := cargoUninstall(c, sc, cargo, crateTarget(s.Name, other.Version), other.Bins); err != nil {
			return err
		}
	}
	if got.Problems, err = cargoProblems(sc, s.Name, in.Bins); err != nil {
		return err
	}
	if err := cargoMismatch(key, got, expect); err != nil {
		return c.Conceal("cargo installed "+key+", but not as the settings say", err)
	}
	paths := make([]string, len(in.Bins))
	for i, b := range in.Bins {
		paths[i] = filepath.Join(sc.Bin, b)
	}
	return labelNew(c, paths...)
}

// cargoMismatch is the error for an install observed as got where want
// was asked for, nil when they agree.
func cargoMismatch(key string, got, want cargoObserved) error {
	switch {
	case got.Version != want.Version:
		return fmt.Errorf("cargo installed %s, but version is %q, not %q", key, got.Version, want.Version)
	case got.Source != want.Source:
		return fmt.Errorf("cargo installed %s, but source is %q, not %q", key, got.Source, want.Source)
	case !slices.Equal(got.Features, want.Features):
		return fmt.Errorf("cargo installed %s, but features is %q, not %q", key, got.Features, want.Features)
	case got.DefaultFeatures != want.DefaultFeatures:
		return fmt.Errorf("cargo installed %s, but default_features is %t, not %t", key, got.DefaultFeatures, want.DefaultFeatures)
	case got.AllFeatures != want.AllFeatures:
		return fmt.Errorf("cargo installed %s, but all_features is %t, not %t", key, got.AllFeatures, want.AllFeatures)
	case len(got.Problems) > 0:
		return fmt.Errorf("cargo installed %s, but %s", key, strings.Join(got.Problems, "; "))
	}
	return nil
}

// cargoInstall installs s over cur, the install there now or nil, as Read
// showed it (current), and checks the result. Missing executables alone,
// which cargo does not see, make it build cur again: any other difference
// makes cargo build, and without --force it never overwrites another
// crate's executable or a file that is no crate's. Other installs of the
// crate alone build nothing: cargoInstalled uninstalls them.
func cargoInstall(c *resource.Ctx, sc scope, cargo string, s *CargoPackageSpec, current cargoObserved, cur *cargoRecord) error {
	want, _ := cargoImpl{}.Desired(c, s)
	missing := slices.ContainsFunc(current.Problems, cargoMissing)
	current.Problems = nil
	converged := cur != nil && cargoMismatch("", current, want) == nil
	b, expect := cargoConverge(s, current, cur)
	if converged && !missing {
		return cargoInstalled(c, sc, cargo, s, expect)
	}
	if converged {
		b = b.again(cur)
	}
	return cargoBuildOver(c, sc, cargo, s, b, expect, cur)
}

// cargoBuildOver runs cargo install for b over cur, the install of s's
// crate there before (nil: none), and checks that cargo installed expect.
// cargo leaves the root as it was when a build fails, but a build that
// succeeds may install what the check refuses: that is uninstalled when
// nothing was there before, so that the next plan does not adopt it.
func cargoBuildOver(c *resource.Ctx, sc scope, cargo string, s *CargoPackageSpec, b cargoBuild, expect cargoObserved, cur *cargoRecord) error {
	err := b.run(c, sc, cargo, s.Name, *s.Locked)
	if err == nil {
		err = cargoInstalled(c, sc, cargo, s, expect)
	}
	if err != nil && cur == nil {
		installs, uerr := readCrate(sc, s.Name)
		if uerr == nil {
			uerr = cargoUninstallAll(c, sc, cargo, s.Name, installs)
		}
		if uerr != nil {
			return fmt.Errorf("%w\nremoving what it left: %v", err, uerr)
		}
	}
	return err
}

func (cargoImpl) Create(c *resource.Ctx, s *CargoPackageSpec, existing *cargoObserved) (struct{}, error) {
	var current cargoObserved
	if existing != nil {
		current = *existing
		want, _ := cargoImpl{}.Desired(c, s)
		if cargoMismatch("", current, want) == nil {
			return struct{}{}, nil
		}
	}
	return struct{}{}, cargoImpl{}.Update(c, s, current, struct{}{})
}

func (cargoImpl) Update(c *resource.Ctx, s *CargoPackageSpec, current cargoObserved, _ struct{}) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	cargo, err := findCargo(sc)
	if err != nil {
		return err
	}
	if err := cargoPutBack(sc); err != nil {
		return err
	}
	want, _ := cargoImpl{}.Desired(c, s)
	in, _, ok, err := cargoRead(sc, s, want)
	if err != nil {
		return err
	}
	var cur *cargoRecord
	if ok {
		if err := cargoRefuse(sc, s.Name, in); err != nil {
			return err
		}
		cur = &in
	}
	return cargoInstall(c, sc, cargo, s, current, cur)
}

// Trigger rebuilds the crate as it is, in a fresh build directory: a path
// source after its checkout moved, or a crate after a library it links
// changed. Nothing is done while it is not installed.
func (cargoImpl) Trigger(c *resource.Ctx, s *CargoPackageSpec) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	want, _ := cargoImpl{}.Desired(c, s)
	in, _, ok, err := cargoRead(sc, s, want)
	if err != nil || !ok {
		return err
	}
	cargo, err := findCargo(sc)
	if err != nil {
		return err
	}
	if err := cargoRefuse(sc, s.Name, in); err != nil {
		return err
	}
	// As it is: whatever ignore_changes keeps stays.
	b, expect := cargoConverge(s, want, &in)
	return cargoBuildOver(c, sc, cargo, s, b.again(&in), expect, &in)
}

// cargoUninstall uninstalls target, name or name@version, whose
// executables are bins, from sc's root. cargo deletes whatever is at their
// paths: what it did not build waits aside meanwhile. An executable that is
// not there gets an empty file in its place first: cargo uninstall stops at
// it, as corrupt metadata.
func cargoUninstall(c *resource.Ctx, sc scope, cargo, target string, bins []string) (err error) {
	b, err := cargoBin(sc)
	if err != nil {
		return err
	}
	defer b.Close()
	if err := putBackKept(b); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, putBackKept(b)) }()
	missing, foreign, err := cargoExecutables(sc, bins)
	if err != nil {
		return err
	}
	for _, name := range foreign {
		if err := setAside(b, sc.Bin, name); err != nil {
			return err
		}
	}
	if err := cargoPlaceholders(b, sc.Owner, slices.Concat(missing, foreign)); err != nil {
		return err
	}
	args := []string{"uninstall", "--root", sc.Prefix, target}
	c.Logf("%s %s", cargo, strings.Join(args, " "))
	_, err = c.Run(sc.command(cargo, args))
	return err
}

// cargoUninstallAll uninstalls installs, all cargo records for name in
// sc's root: by name and version when there are several, which name alone
// would not tell apart for cargo.
func cargoUninstallAll(c *resource.Ctx, sc scope, cargo, name string, installs []cargoRecord) error {
	for _, in := range installs {
		target := name
		if len(installs) > 1 {
			target = crateTarget(name, in.Version)
		}
		if err := cargoUninstall(c, sc, cargo, target, in.Bins); err != nil {
			return err
		}
	}
	return nil
}

// cargoBin opens sc's directory of commands, as sc.openBin does, and makes
// it, its owner's, when it is missing.
func cargoBin(sc scope) (*os.Root, error) {
	within, err := sc.within()
	if err != nil {
		return nil, err
	}
	bin, err := sc.resolve(within, sc.Bin)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(within, bin)
	if err != nil {
		return nil, err
	}
	r, err := openRoot(within)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if err := mkdirIn(r, rel, 0o755, sc.Owner); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return r.OpenRoot(rel)
}

// cargoPlaceholders makes an empty file, owner's, in b for each of bins
// that is not there.
func cargoPlaceholders(b *os.Root, owner account, bins []string) error {
	for _, name := range bins {
		f, err := b.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		err = f.Chown(owner.UID, owner.GID)
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// cargoPutBack gives the programs a killed cargoUninstall left aside their
// names back.
func cargoPutBack(sc scope) error {
	b, err := sc.openBin()
	if err != nil || b == nil {
		return err
	}
	defer b.Close()
	return putBackKept(b)
}

func (cargoImpl) Delete(c *resource.Ctx, s *CargoPackageSpec, _ struct{}) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	installs, err := readCrate(sc, s.Name)
	if err != nil {
		return err
	}
	if len(installs) == 0 {
		return cargoPutBack(sc) // killed once cargo had uninstalled it
	}
	cargo, err := findCargo(sc)
	if err != nil {
		return fmt.Errorf("cargo is needed to remove cargo_package %q: remove it before cargo (depends_on), or forget it with a removed block (on_remove = \"forget\")", cargoImpl{}.ID(s))
	}
	return cargoUninstallAll(c, sc, cargo, s.Name, installs)
}
