package resources

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"

	modsemver "golang.org/x/mod/semver"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// CargoPackageSpec is a Rust program cargo install builds, for every user
// or for one.
type CargoPackageSpec struct {
	Name            string   `hcl:"name" json:"name" doc:"Crate name, exactly as published, such as \"ripgrep\": case and \"-\" or \"_\" matter. With git or path, the package to build from that source."`
	User            string   `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user, running cargo as them: into ~/.local, with its executables in ~/.local/bin. Their home directory must exist, with ~/.local and ~/.cargo in it: tend follows no link that leads out of the home. Omit it to install it for every user, as root: into /usr/local, with its executables in /usr/local/bin."`
	Version         string   `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, such as \"14.1.1\". Omit it to accept any version, so upgrades are not drift. With git or path, the version the source must hold. Build metadata, \"+...\", is ignored, as cargo ignores it."`
	Git             string   `hcl:"git,optional" json:"git,omitempty" doc:"Build from this git repository instead of crates.io: an https://, ssh:// or file:// URL. Without tag or rev, the default branch as it is when tend installs; later commits are not drift."`
	Tag             string   `hcl:"tag,optional" json:"tag,omitempty" doc:"With git: the tag to build, such as \"v1.2.0\"."`
	Rev             string   `hcl:"rev,optional" json:"rev,omitempty" doc:"With git: the commit to build, as a full hash."`
	Path            string   `hcl:"path,optional" json:"path,omitempty" doc:"Build from this local source directory instead of crates.io, such as a git_repo's path. List what changes it in triggers, so that it is rebuilt."`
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
			return fmt.Errorf("git %q must be a URL; write git@host:org/repo as ssh://git@host/org/repo", s.Git)
		}
		if hasCredentials(u) {
			return fmt.Errorf("git %q holds credentials, which plans and state would show: set net.git-fetch-with-cli = true in ~/.cargo/config.toml and use a git credential helper", s.Git)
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

// cargoData is the undo data: empty for a crate tend installed.
type cargoData struct {
	// Original is an adopted crate as cargo recorded it when tend took it on.
	Original *cargoRecord `json:"original,omitempty"`
}

// cargoRecord is a crate's install as cargo's tracker, .crates2.json,
// records it.
type cargoRecord struct {
	Version           string   `json:"version"`
	SourceID          string   `json:"source_id"`
	Features          []string `json:"features,omitempty"`
	NoDefaultFeatures bool     `json:"no_default_features,omitempty"`
	AllFeatures       bool     `json:"all_features,omitempty"`
	Profile           string   `json:"profile,omitempty"`
	// Bins are the executables cargo installed for it, sorted: some of the
	// crate's only when it was built with --bin.
	Bins []string `json:"bins,omitempty"`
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
var CargoPackage = resource.Define[CargoPackageSpec, cargoObserved, cargoData]("cargo_package",
	"A Rust program installed with cargo install, built from crates.io, a git repository or a local directory: for every user, as root, into /usr/local, with its executables in /usr/local/bin; or for one user, as them, into ~/.local, with its executables in ~/.local/bin. cargo must be installed first: the user's rustup cargo when there is one, else the one on PATH. tend manages its version when set, its source, its features, and that its executables are in place, reading cargo's own records, so plans work before cargo is installed. Removing a crate tend installed uninstalls it; removing an adopted one rebuilds it as cargo had recorded it, if tend changed it. A change in triggers rebuilds it.",
	false, cargoImpl{})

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
		Profile           string   `json:"profile"`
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
			Profile:           in.Profile,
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
// state and logs never show it (conventions 3.8), and tend builds from the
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

// cargoProblems lists the executables of the install missing from bin,
// sorted.
func cargoProblems(bin string, bins []string) ([]string, error) {
	var problems []string
	for _, b := range bins {
		p := filepath.Join(bin, b)
		fi, err := lstat(p)
		if err != nil {
			return nil, err
		}
		if fi == nil {
			problems = append(problems, p+" is missing")
		}
	}
	slices.Sort(problems)
	return problems, nil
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
	problems, err := cargoProblems(sc.Bin, in.Bins)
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
	Profile           string
	// Bins are the executables to install (--bin), all when empty.
	Bins []string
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

// recordBuild is the build that makes r again, with its executables alone:
// a git source at its tag, else at its commit. ok is false for a source
// tend does not know.
func recordBuild(r cargoRecord) (b cargoBuild, ok bool) {
	src := parseCrateSource(r.SourceID)
	if src.Kind == "" {
		return cargoBuild{}, false
	}
	if src.Kind == "git" && src.Tag == "" {
		src.Rev = src.Commit
	}
	src.Branch = ""
	return cargoBuild{Source: src, Version: r.Version, Features: r.Features, NoDefaultFeatures: r.NoDefaultFeatures,
		AllFeatures: r.AllFeatures, Profile: r.Profile, Bins: r.Bins}, true
}

// args are cargo install's arguments for b: name into root. force makes
// cargo build even what it holds up to date.
func (b cargoBuild) args(name, root string, locked, force bool) []string {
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
	if b.Profile != "" && b.Profile != "release" {
		args = append(args, "--profile", b.Profile)
	}
	for _, bin := range b.Bins {
		args = append(args, "--bin", bin)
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
	if force {
		args = append(args, "--force")
	}
	return append(args, crateTarget(name, b.Version))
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
// a build by hand used, and all of the crate's executables.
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
	b.Profile, b.Bins = spec.Profile, nil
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

// cargoRestoreBuild is the build that makes o, an adopted crate as cargo
// recorded it, again over cur, the install there now: its source,
// features, profile and executables, and its version when s, the last
// applied spec, pins one. Without a pin, the version or commit cur has
// from o's source stays, with its executables: tend did not change it
// (conventions 3.5).
func cargoRestoreBuild(o, cur cargoRecord, s *CargoPackageSpec) (cargoBuild, error) {
	b, ok := recordBuild(o)
	if !ok {
		return cargoBuild{}, fmt.Errorf("cargo cannot install from source %s", o.SourceID)
	}
	now := parseCrateSource(cur.SourceID)
	keep := s.Version == "" && b.Source.base() == now.base() && !(b.Source.Kind == "git" && (s.Tag != "" || s.Rev != ""))
	switch b.Source.Kind {
	case "git":
		if keep {
			b.Source.Tag, b.Source.Rev, b.Version, b.Bins = "", now.Commit, cur.Version, cur.Bins
		}
	case "path":
		if s.Version == "" {
			b.Version = "" // what the directory holds now
		}
	default:
		if keep {
			b.Version, b.Bins = cur.Version, cur.Bins
		}
	}
	return b, nil
}

// findCargo finds the cargo sc's owner runs: rustup's in their
// ~/.cargo/bin first, then the agent's PATH (E8).
func findCargo(sc scope) (string, error) {
	cargo, ok := sc.lookTool("cargo", filepath.Join(sc.Owner.Home, ".cargo", "bin", "cargo"))
	if !ok {
		return "", errors.New("cargo is not installed: install it first, with an apt_package or dnf_package in depends_on")
	}
	return cargo, nil
}

// lockfileV4 is what cargo before 1.78 prints for a Cargo.lock of version
// 4, which cargo writes since 1.83.
const lockfileV4 = "lock file version 4 requires"

// cargoError is the error of a cargo install that failed, with the way out
// when its cargo is too old for the crate's Cargo.lock.
func cargoError(cargo string, err error) error {
	if !strings.Contains(err.Error(), lockfileV4) {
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
	Lchown(name string, uid, gid int) error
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
func (d linkedDir) Lchown(name string, uid, gid int) error    { return os.Lchown(d.path(name), uid, gid) }
func (d linkedDir) RemoveAll(name string) error               { return os.RemoveAll(d.path(name)) }
func (d linkedDir) Close() error                              { return nil }
func (d linkedDir) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	return os.OpenFile(d.path(name), flag, perm)
}

// mkdirIn makes the directory name in d, its owner's, unless it is there.
func mkdirIn(d cargoDir, name string, owner account) error {
	switch err := d.Mkdir(name, 0o755); {
	case err == nil:
		return d.Lchown(name, owner.UID, owner.GID)
	case errors.Is(err, fs.ErrExist):
		return nil
	default:
		return err
	}
}

// cargoBuildDir makes a fresh directory for cargo to build in,
// tend-build-<random> in the runner's ~/.cargo, which it makes too when
// missing, both the runner's: not /tmp, which is often a small tmpfs or
// noexec, nor a path source's target/, which the runner may not write. A
// user's are made inside their home, never through a link out of it;
// root's ~/.cargo may link anywhere. remove deletes the directory.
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
	if err := mkdirIn(d, ".cargo", a); err != nil {
		d.Close()
		return "", nil, err
	}
	var nonce [8]byte
	rand.Read(nonce[:])
	name := filepath.Join(".cargo", "tend-build-"+hex.EncodeToString(nonce[:]))
	if err := d.Mkdir(name, 0o700); err != nil {
		d.Close()
		return "", nil, err
	}
	remove = func() error {
		defer d.Close()
		return d.RemoveAll(name)
	}
	if err := d.Lchown(name, a.UID, a.GID); err != nil {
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
// none of their executables: tend keeps one install of a crate. bins, when
// set, are the executables the install keeps: cargo adds those of a build
// to the ones recorded for the same version and source, and the others
// are uninstalled. Then the executables get the labels the policy assigns:
// cargo moves them out of the build directory with its label.
func cargoInstalled(c *resource.Ctx, sc scope, cargo string, s *CargoPackageSpec, expect cargoObserved, bins []string) error {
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
		return err
	}
	for _, other := range others {
		if err := cargoUninstall(c, sc, cargo, crateTarget(s.Name, other.Version), other.Bins, false); err != nil {
			return err
		}
	}
	if bins != nil {
		extra := slices.DeleteFunc(slices.Clone(in.Bins), func(b string) bool { return slices.Contains(bins, b) })
		if len(extra) > 0 {
			if err := cargoUninstall(c, sc, cargo, crateTarget(s.Name, in.Version), extra, true); err != nil {
				return err
			}
			in.Bins = slices.DeleteFunc(in.Bins, func(b string) bool { return slices.Contains(extra, b) })
		}
	}
	if got.Problems, err = cargoProblems(sc.Bin, in.Bins); err != nil {
		return err
	}
	if err := cargoMismatch(key, got, expect); err != nil {
		return err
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
// showed it (current), and checks the result. Only missing executables,
// which cargo does not see, make it pass --force: any other difference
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
		return cargoInstalled(c, sc, cargo, s, expect, nil)
	}
	return cargoBuildOver(c, sc, cargo, s, b.args(s.Name, sc.Prefix, *s.Locked, converged), expect, cur)
}

// cargoBuildOver runs cargo install with args over cur, the install of s's
// crate there before (nil: none), and checks that cargo installed expect.
// When the build or the check fails, what cargo changed is put back
// (conventions 3.11): cargo itself leaves the root as it was when a build
// fails, but a build that succeeds may install what the check refuses.
func cargoBuildOver(c *resource.Ctx, sc scope, cargo string, s *CargoPackageSpec, args []string, expect cargoObserved, cur *cargoRecord) error {
	before, err := readCrate(sc, s.Name)
	if err != nil {
		return err
	}
	err = cargoRun(c, sc, cargo, args)
	if err == nil {
		err = cargoInstalled(c, sc, cargo, s, expect, nil)
	}
	if err == nil {
		return nil
	}
	if perr := cargoPutBack(c, sc, cargo, s, before, cur); perr != nil {
		return fmt.Errorf("%w\nputting back what was there: %v", err, perr)
	}
	return err
}

// cargoPutBack puts s's crate back as it was before a build tend ran:
// before are cargo's records of it then, cur the one tend manages, nil
// when there was none. Unchanged since, nothing is done. Else what the
// build installed is uninstalled when there was none, or cur rebuilt as
// cargo recorded it, so that the next plan never adopts tend's build as
// the original. --force rebuilds it even when tend's build left cargo the
// same record (a trigger's): its executables were cur's a moment ago.
func cargoPutBack(c *resource.Ctx, sc scope, cargo string, s *CargoPackageSpec, before []cargoRecord, cur *cargoRecord) error {
	after, err := readCrate(sc, s.Name)
	if err != nil || reflect.DeepEqual(after, before) {
		return err
	}
	if cur == nil {
		return cargoUninstallAll(c, sc, cargo, s.Name, after)
	}
	b, ok := recordBuild(*cur)
	if !ok {
		return fmt.Errorf("cargo cannot install from source %s", cur.SourceID)
	}
	return cargoRebuild(c, sc, cargo, s, b, *cur, true)
}

func (cargoImpl) Create(c *resource.Ctx, s *CargoPackageSpec, existing *cargoObserved) (cargoData, error) {
	sc, err := needScope(c, s.User)
	if err != nil {
		return cargoData{}, err
	}
	want, _ := cargoImpl{}.Desired(c, s)
	var d cargoData
	var current cargoObserved
	if existing != nil {
		in, _, ok, err := cargoRead(sc, s, want)
		if err != nil {
			return cargoData{}, err
		}
		if !ok {
			return cargoData{}, fmt.Errorf("%s disappeared from %s", s.Name, filepath.Join(sc.Prefix, cratesFile))
		}
		d.Original, current = &in, *existing
		if cargoMismatch("", current, want) == nil {
			return d, nil
		}
	}
	cargo, err := findCargo(sc)
	if err != nil {
		return cargoData{}, err
	}
	if err := cargoInstall(c, sc, cargo, s, current, d.Original); err != nil {
		return cargoData{}, err
	}
	return d, nil
}

func (cargoImpl) Update(c *resource.Ctx, s *CargoPackageSpec, current cargoObserved, _ cargoData) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	cargo, err := findCargo(sc)
	if err != nil {
		return err
	}
	want, _ := cargoImpl{}.Desired(c, s)
	in, _, ok, err := cargoRead(sc, s, want)
	if err != nil {
		return err
	}
	var cur *cargoRecord
	if ok {
		cur = &in
	}
	return cargoInstall(c, sc, cargo, s, current, cur)
}

// Trigger rebuilds the crate as it is, with --force, in a fresh build
// directory: a path source after its checkout moved, or a crate after a
// library it links changed. Nothing is done while it is not installed.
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
	// As it is: whatever ignore_changes keeps stays.
	b, expect := cargoConverge(s, want, &in)
	return cargoBuildOver(c, sc, cargo, s, b.args(s.Name, sc.Prefix, *s.Locked, true), expect, &in)
}

// cargoUninstall uninstalls target, name or name@version, from sc's root:
// all of it, whose executables are bins, or with only, the executables
// bins alone (--bin). An executable deleted by hand gets an empty file in
// its place first: cargo uninstall stops at it, as corrupt metadata.
func cargoUninstall(c *resource.Ctx, sc scope, cargo, target string, bins []string, only bool) error {
	if err := cargoPlaceholders(sc, bins); err != nil {
		return err
	}
	args := []string{"uninstall", "--root", sc.Prefix}
	if only {
		for _, b := range bins {
			args = append(args, "--bin", b)
		}
	}
	args = append(args, target)
	c.Logf("%s %s", cargo, strings.Join(args, " "))
	_, err := c.Run(sc.command(cargo, args))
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
		if err := cargoUninstall(c, sc, cargo, target, in.Bins, false); err != nil {
			return err
		}
	}
	return nil
}

// cargoPlaceholders makes an empty file, sc's owner's, for each of bins
// missing from sc.Bin, and sc.Bin itself when it is missing. A user's are
// made inside their home, never through a link out of it.
func cargoPlaceholders(sc scope, bins []string) error {
	problems, err := cargoProblems(sc.Bin, bins)
	if err != nil || len(problems) == 0 {
		return err
	}
	var d cargoDir = linkedDir(sc.Prefix)
	bin := "bin"
	if sc.User != "" {
		r, err := os.OpenRoot(sc.Owner.Home)
		if err != nil {
			return err
		}
		d, bin = r, filepath.Join(".local", "bin")
	}
	defer d.Close()
	if err := mkdirIn(d, bin, sc.Owner); err != nil {
		return err
	}
	for _, b := range bins {
		name := filepath.Join(bin, b)
		f, err := d.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		f.Close()
		if err := d.Lchown(name, sc.Owner.UID, sc.Owner.GID); err != nil {
			return err
		}
	}
	return nil
}

// cargoRemoving is the error when cargo is needed to remove s and is gone.
func cargoRemoving(s *CargoPackageSpec) error {
	return fmt.Errorf("cargo is needed to remove cargo_package %q: remove it before cargo (depends_on), or set lifecycle { on_remove = \"forget\" }", cargoImpl{}.ID(s))
}

func (cargoImpl) Delete(c *resource.Ctx, s *CargoPackageSpec, d cargoData) error {
	own := state.Owned // TODO(ownership): remove
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	installs, err := readCrate(sc, s.Name)
	if err != nil || len(installs) == 0 {
		return err
	}
	if own == state.Owned {
		cargo, err := findCargo(sc)
		if err != nil {
			return cargoRemoving(s)
		}
		return cargoUninstallAll(c, sc, cargo, s.Name, installs)
	}
	want, _ := cargoImpl{}.Desired(c, s)
	cur, _ := cargoPick(installs, s, want)
	o := d.Original
	if o == nil || !cargoRestoreNeeded(*o, cur, s) {
		return nil
	}
	cargo, err := findCargo(sc)
	if err != nil {
		return cargoRemoving(s)
	}
	b, err := cargoRestoreBuild(*o, cur, s)
	if err == nil {
		err = cargoRebuild(c, sc, cargo, s, b, *o, false)
	}
	if err != nil {
		return fmt.Errorf("cannot restore %s: %w; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", s.Name, err)
	}
	return nil
}

// cargoRestoreNeeded reports whether cur, the install there now, differs
// from o, an adopted install, in what s, the last applied spec, manages:
// source, features, default features, and the version when s pins one.
func cargoRestoreNeeded(o, cur cargoRecord, s *CargoPackageSpec) bool {
	return cargoMismatch("", cur.observe(s), o.observe(s)) != nil
}

// cargoRebuild runs b, which makes o, a crate as cargo recorded it, again,
// and checks it as cargoInstalled does, with b's executables alone: what
// tend's own install left beside them is uninstalled.
func cargoRebuild(c *resource.Ctx, sc scope, cargo string, s *CargoPackageSpec, b cargoBuild, o cargoRecord, force bool) error {
	if b.Source.Kind == "path" {
		if fi, err := os.Stat(b.Source.URL.Path); err != nil || !fi.IsDir() {
			return fmt.Errorf("%s no longer exists", b.Source.URL.Path)
		}
	}
	if err := cargoRun(c, sc, cargo, b.args(s.Name, sc.Prefix, *s.Locked, force)); err != nil {
		return err
	}
	return cargoInstalled(c, sc, cargo, s, o.observe(s), b.Bins)
}
