package resources

import (
	"debug/elf"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// GemPackageSpec is one version of a Ruby gem, for every user or for one.
type GemPackageSpec struct {
	Name    string `hcl:"name" json:"name" plural:"names,source" doc:"Gem name, such as \"rake\"."`
	Version string `hcl:"version" json:"version" doc:"Exact version, as gem list shows it, such as \"13.2.1\" or \"2.0.0.rc1\". Other versions may be installed beside it, and the gem's commands run the highest; two versions are two resources. Changing it installs the new version, then removes the old one."`
	User    string `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user, running gem as them: in RubyGems' user directory (~/.local/share/gem/ruby/<ruby-version>, or ~/.gem/ruby/<ruby-version> when ~/.gem exists), with its commands in ~/.local/bin. Their home directory must exist. Omit it to install it for every user, as root, with its commands in /usr/local/bin, which on a Mac only root may be able to change: on an Intel Mac with Homebrew, set user."`
	Source  string `hcl:"source,optional" json:"source,omitempty" doc:"Install from this .gem file instead of the gem sources, such as a download resource's path. It must hold this gem at this version; its dependencies come from the sources, or from .gem files beside it. List what makes the file in triggered_by, so that a rebuilt file is installed."`
}

var (
	// gemName is RubyGems' validate_name (3.2 to 4.0), starting with a
	// letter or digit; the name must also hold a letter.
	gemName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	gemLetter = regexp.MustCompile(`[A-Za-z]`)
	// gemVersion is Gem::Version's pattern as gem list shows a version:
	// RubyGems stores "1.0.0-rc1" as "1.0.0.pre.rc1".
	gemVersion = regexp.MustCompile(`^[0-9]+(\.[0-9A-Za-z]+)*$`)
)

func (s *GemPackageSpec) Normalize() error {
	if !gemName.MatchString(s.Name) || !gemLetter.MatchString(s.Name) {
		return fmt.Errorf("name %q must be a gem name, such as \"rake\": put the version in version", s.Name)
	}
	if !gemVersion.MatchString(s.Version) {
		err := fmt.Errorf("version %q must be one exact version, as gem list shows it, such as \"13.2.1\" or \"2.0.0.rc1\"", s.Version)
		if pre := strings.ReplaceAll(s.Version, "-", ".pre."); pre != s.Version && gemVersion.MatchString(pre) {
			return fmt.Errorf("%w: RubyGems writes %q as %q", err, s.Version, pre)
		}
		return err
	}
	if s.User != "" {
		if err := checkAccountName("user", s.User); err != nil {
			return err
		}
	}
	if s.Source != "" {
		if !strings.HasPrefix(s.Source, "/") || !strings.HasSuffix(s.Source, ".gem") {
			return badURL("source", s.Source, "must be the absolute path of a .gem file")
		}
		if err := checkPath(s.Source); err != nil {
			return fmt.Errorf("source: %w", err)
		}
	}
	return nil
}

// gemObserved holds what keeps the installed version from working.
type gemObserved struct {
	Problems []string `json:"problems,omitempty"`
}

type gemImpl struct{}

// GemPackage manages one version of a Ruby gem.
var GemPackage = resource.Define[GemPackageSpec, gemObserved, struct{}]("gem_package",
	"One version of a Ruby gem, installed with the distribution's gem command: for every user, as root, where gem installs as root (/var/lib/gems/<ruby-version> on the Debian family, /usr/local/share/gems on the RHEL family, /Library/Ruby/Gems on a Mac), with its commands in /usr/local/bin; or for one user, as them, in RubyGems' user directory, with its commands in ~/.local/bin. gem reads gemrc, for its sources and proxies: the options of a gem: line there apply too, such as --development, except those that tend sets itself, such as --install-dir, --user-install and --force. On a Mac it is Apple's Ruby: Homebrew leaves its own off PATH. A version that Ruby or a distribution package already provides counts as installed. tend checks that its files and commands are in place and its native extensions are built for the Ruby that runs, and reinstalls it otherwise. Another program at one of its commands' paths is never overwritten or removed: the install fails, and leaves none of the gems it added. A change in triggered_by reinstalls it. Removing it uninstalls that version, unless other gems depend on it; the dependencies gem installed with it stay, as does what Ruby or a distribution package provides.",
	false, gemImpl{})

func (gemImpl) Systems() []string { return linuxAndMacOS }

func (gemImpl) ID(s *GemPackageSpec) string {
	id := s.Name + " " + s.Version
	if s.User != "" {
		id += " (user " + s.User + ")"
	}
	return id
}

// gemProbeScript reads what tend needs from RubyGems itself, run as
// ruby --disable-gems -e gemProbeScript -- <name> <version> <system|user>
// <bin> [<source>], as root or as the user, on Ruby 2.5 to 4.0. It loads
// RubyGems itself, so that a Ruby without it (the RHEL family's rubygems
// package is only recommended) says so instead of failing in Ruby's
// prelude. It prints tab-separated lines tagged tend-, which parseGemProbe
// reads; anything else is skipped.
//
//   - tend-norubygems, alone: Ruby has no RubyGems.
//   - tend-dirs <install> <uninstall dir> <extensions> <libruby soname>:
//     where gem installs in the scope: the user's Gem.user_dir; for every
//     user the RHEL family's local gem_dir (operating_system.rb's
//     default_dirs), else Gem.default_dir; then the same as Gem.path names it
//     (Gem::PathSupport's home). Extensions is where the RHEL family builds
//     the extensions of what it installs there, outside it; empty where they
//     go in it. The soname is empty for a Ruby without libruby.
//   - tend-gem <version> <platform> <in install 0|1> <spec file> <gem dir>
//     <gem dir state> <extensions missing 0|1> <extension dir> [<command>
//     <state>]...: each spec of the gem in the scope, read from its file:
//     the install directory, then Ruby's and the distribution's, which are
//     the other directories of Gem.path and Ruby's default gems, but never
//     another scope's install directory (every user's, or root's user
//     directory). The extension dir is empty without extensions. RubyGems'
//     own lookup (find_all_by_name) is not used: before 3.5 it keeps one
//     spec of a version, the first in Gem.path, and root's user directory
//     comes first; and from 3.0 it resolves the links in Gem.path, so a
//     home reached through a link matches no Gem.user_dir. For a copy in
//     the install directory, the probe checks its files as the scope's
//     owner, links followed: the gem dir is ok, missing or notdir, and each
//     command at <bin>/<command> is ok (the gem's RubyGems wrapper:
//     every one from 2.7 to 4.0 loads it with ('<name>', '<command>',
//     version)), missing, foreign, notfile or unreadable. A FIFO there
//     does not block it. Elsewhere both are -.
//   - tend-dependent <name> <version>: each gem with a runtime dependency
//     that the spec of <version> in <install> satisfies.
//   - tend-source <name> <version>: what the source .gem file holds.
const gemProbeScript = `name, version, scope, bin, source = ARGV
begin
  require "rubygems"
rescue LoadError
  puts "tend-norubygems"
  exit
end
require "rubygems/path_support"
local = Gem.respond_to?(:default_dirs) && Gem.default_dirs[:local]
system = local && !local[:gem_dir].to_s.empty? ? local[:gem_dir] : Gem.default_dir
install = scope == "user" ? Gem.user_dir : system
gone = Gem::PathSupport.new("GEM_HOME" => install).home
exts = Gem.respond_to?(:default_ext_dir_for) && Gem.default_ext_dir_for(install) || ""
so = RbConfig::CONFIG["ENABLE_SHARED"] == "yes" ? RbConfig::CONFIG["LIBRUBY_SONAME"] : ""
puts ["tend-dirs", install, gone, exts, so].join("\t")
specs = lambda { |dir, here| Dir.glob("#{name}-*.gemspec", base: dir).map { |f| [File.join(dir, f), here] } }
found = specs[File.join(install, "specifications"), true]
real = lambda { |d| File.realpath(d) rescue d }
skip = [system, Gem.user_dir].map(&real)
Gem.path.map(&real).uniq.each do |d|
  found += specs[File.join(d, "specifications"), false] unless skip.include?(d)
end
found += specs[Gem.respond_to?(:default_specifications_dir) ? Gem.default_specifications_dir : Gem::Specification.default_specifications_dir, false]
command = lambda do |exe|
  begin
    File.open(File.join(bin, exe), File::RDONLY | File::NONBLOCK | File::NOCTTY) do |f|
      next "notfile" unless f.stat.file?
      (f.read(65536) || "").include?("('#{name}', '#{exe}', version)".b) ? "ok" : "foreign"
    end
  rescue Errno::ENOENT, Errno::ENOTDIR, Errno::ELOOP
    "missing"
  rescue SystemCallError
    "unreadable"
  end
end
found.each do |file, here|
  s = Gem::Specification.load(file)
  next unless s && s.name == name
  ext = s.extensions.empty? ? "" : s.extension_dir
  dir = !here ? "-" : File.directory?(s.full_gem_path) ? "ok" : File.exist?(s.full_gem_path) ? "notdir" : "missing"
  exes = s.executables.flat_map { |e| [e, here ? command[e] : "-"] }
  puts ["tend-gem", s.version, s.platform, here ? 1 : 0, file, s.full_gem_path, dir, s.missing_extensions? ? 1 : 0, ext, *exes].join("\t")
  next unless here && s.version.to_s == version
  s.dependent_gems.each do |d, dep, _|
    puts ["tend-dependent", d.name, d.version].join("\t") if dep.type == :runtime
  end
end
if source && !source.empty?
  require "rubygems/package"
  begin
    spec = Gem::Package.new(source).spec
  rescue StandardError => e
    abort "cannot read #{source}: #{e.message}"
  end
  puts ["tend-source", spec.name, spec.version].join("\t")
end
`

// gemSpec is one installed spec of the gem, as the probe prints it.
type gemSpec struct {
	Version, Platform string
	// Here is whether it is in the install directory, the copy gem
	// manages there.
	Here bool
	// SpecFile is its spec's file and GemDir its files' directory.
	SpecFile, GemDir string
	// Dir is what the probe found at GemDir: ok, missing or notdir; - when
	// not Here.
	Dir string
	// Missing is RubyGems' missing_extensions?.
	Missing bool
	// ExtDir is where its extensions are built; empty without any.
	ExtDir string
	// Commands are its commands, each with what the probe found at its path
	// in the scope's bin.
	Commands []gemCommand
}

// gemCommand is one of a gem's commands and what the probe found at its
// path in the scope's bin: ok (the gem's RubyGems wrapper), missing,
// foreign (another file), notfile or unreadable; - when it did not look.
type gemCommand struct{ Name, State string }

var (
	gemDirStates     = []string{"ok", "missing", "notdir", "-"}
	gemCommandStates = []string{"ok", "missing", "foreign", "notfile", "unreadable", "-"}
)

// gemState is what the probe read.
type gemState struct {
	// Install is where gem installs in the scope, as RubyGems names it.
	// UninstallDir is the same as Gem.path names it: gem uninstall reads the
	// specs from there, and takes those of the directory it is given.
	// RubyGems 3.x resolves the links in Gem.path, and 3.0, Apple's, not
	// those of the directory it is given; RubyGems 2.7 resolves nothing.
	// Extensions is where gem builds their extensions when not in Install
	// (the RHEL family's /usr/local/lib64/gems/ruby); Soname is libruby's
	// soname, empty for a Ruby without libruby.
	Install, UninstallDir, Extensions, Soname string
	// Specs are the installed specs of the gem in the scope.
	Specs []gemSpec
	// Dependents are the gems, as "<name> <version>", that depend on the
	// version in Install, in the probe's order, without repeats.
	Dependents []string
	// Source is what the source .gem file holds, as "<name> <version>".
	Source string
}

// errNoRubyGems is the probe's error when Ruby has no RubyGems.
var errNoRubyGems = errors.New("ruby has no RubyGems")

// parseGemProbe reads the probe's output: its tend- lines; other lines,
// such as a warning RubyGems writes to stdout, are skipped.
func parseGemProbe(out string) (gemState, error) {
	var st gemState
	dirs := false
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\r\n")
		f := strings.Split(line, "\t")
		if !strings.HasPrefix(f[0], "tend-") {
			continue
		}
		ok := true
		switch f[0] {
		case "tend-norubygems":
			return gemState{}, errNoRubyGems
		case "tend-dirs":
			if ok = len(f) == 5; ok {
				st.Install, st.UninstallDir, st.Extensions, st.Soname, dirs = f[1], f[2], f[3], f[4], true
			}
		case "tend-gem":
			// Nine fields, then a state for each command.
			if ok = len(f) >= 9 && len(f)%2 == 1 && slices.Contains(gemDirStates, f[6]); ok {
				sp := gemSpec{
					Version: f[1], Platform: f[2], Here: f[3] == "1", SpecFile: f[4], GemDir: f[5],
					Dir: f[6], Missing: f[7] == "1", ExtDir: f[8],
				}
				for i := 9; ok && i < len(f); i += 2 {
					ok = slices.Contains(gemCommandStates, f[i+1])
					sp.Commands = append(sp.Commands, gemCommand{Name: f[i], State: f[i+1]})
				}
				st.Specs = append(st.Specs, sp)
			}
		case "tend-dependent":
			if ok = len(f) == 3; ok {
				if d := f[1] + " " + f[2]; !slices.Contains(st.Dependents, d) {
					st.Dependents = append(st.Dependents, d)
				}
			}
		case "tend-source":
			if ok = len(f) == 3; ok {
				st.Source = f[1] + " " + f[2]
			}
		}
		if !ok {
			return gemState{}, fmt.Errorf("ruby printed %q, which tend cannot read", line)
		}
	}
	if !dirs || st.Install == "" || st.UninstallDir == "" {
		return gemState{}, fmt.Errorf("ruby printed no gem directory: %q", out)
	}
	return st, nil
}

// has reports whether version is installed in the scope, in any of its
// directories: a version Ruby or the distribution provides counts.
func (st gemState) has(version string) bool {
	return slices.ContainsFunc(st.Specs, func(g gemSpec) bool { return g.Version == version })
}

// installed is the specs of version in Install, one per platform: the
// copy gem manages there.
func (st gemState) installed(version string) []gemSpec {
	var specs []gemSpec
	for _, g := range st.Specs {
		if g.Version == version && g.Here {
			specs = append(specs, g)
		}
	}
	return specs
}

// versionsIn is the versions of the gem in Install, without repeats.
func (st gemState) versionsIn() []string {
	var versions []string
	for _, g := range st.Specs {
		if g.Here && !slices.Contains(versions, g.Version) {
			versions = append(versions, g.Version)
		}
	}
	return versions
}

// own reports whether path is inside the install or the extension
// directory, where gem puts a copy's files.
func (st gemState) own(path string) bool {
	return gemUnder(path, st.Install) || st.Extensions != "" && gemUnder(path, st.Extensions)
}

// gemScope is the probe's name for sc.
func gemScope(sc scope) string {
	if sc.User != "" {
		return "user"
	}
	return "system"
}

// gemProbe runs the probe for s in sc, as sc's owner from their home,
// reading source too when it is set. A missing Ruby is
// resource.CommandMissing, a Ruby without RubyGems errNoRubyGems.
func gemProbe(c *resource.Ctx, sc scope, s *GemPackageSpec, source string) (gemState, error) {
	out, err := c.Output(sc.command("ruby", []string{"--disable-gems", "-e", gemProbeScript, "--", s.Name, s.Version, gemScope(sc), sc.Bin, source}))
	if err != nil {
		return gemState{}, err
	}
	st, err := parseGemProbe(out)
	return st, c.Misread("ruby", err)
}

// gemMissing reports whether err says that Ruby or RubyGems is missing.
func gemMissing(err error) bool {
	return resource.CommandMissing(err) || errors.Is(err, errNoRubyGems)
}

var (
	rubyTool = languageTool{Name: "ruby", Linux: anyLinuxPackage}
	// RubyGems comes with Ruby on the Debian family, and in the rubygems
	// package, which ruby only recommends, on the RHEL family.
	gemTool = languageTool{Name: "gem", Linux: linuxPackages("ruby", "rubygems")}
)

// rubyMissing is the error for a ruby or RubyGems that user, who runs it, does
// not have, else err.
func rubyMissing(err error, user string) error {
	switch {
	case errors.Is(err, errNoRubyGems):
		return gemTool.missing(user)
	case resource.CommandMissing(err):
		return rubyTool.missing(user)
	}
	return err
}

// gemSharedObjects lists the regular files named *.so under dir, links not
// followed; nil when dir cannot be read.
func gemSharedObjects(dir string) []string {
	var found []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.HasSuffix(p, ".so") {
			found = append(found, p)
		}
		return nil
	})
	return found
}

// gemLibraries lists the shared libraries the ELF file at path needs; nil
// when it is not one.
func gemLibraries(path string) []string {
	f, err := openText(path)
	if err != nil || f == nil {
		return nil
	}
	defer f.Close()
	e, err := elf.NewFile(f)
	if err != nil {
		return nil
	}
	libs, _ := e.ImportedLibraries()
	return libs
}

// staleLibruby is the first libruby in libs other than soname, the
// libruby of the Ruby that runs; ok is false when there is none.
func staleLibruby(libs []string, soname string) (lib string, ok bool) {
	for _, l := range libs {
		if strings.HasPrefix(l, "libruby") && l != soname {
			return l, true
		}
	}
	return "", false
}

// gemProblems lists what keeps specs, the copies of the gem name in its
// install directory, from working, sorted: what the probe found of their
// files and of their commands in bin, extensions not built, and, for every
// user (every), extensions built for another libruby. A user's extensions
// are in a directory named for Ruby's API version, whose libruby is always
// soname: only every user's on the RHEL family (/usr/local/lib64/gems/ruby)
// outlive a change of Ruby. So tend itself reads no file in a user's home,
// where the user may link anything: the probe checked those as the user.
func gemProblems(bin, name, soname string, every bool, specs []gemSpec) []string {
	var problems []string
	add := func(p string) {
		if !slices.Contains(problems, p) {
			problems = append(problems, p)
		}
	}
	for _, sp := range specs {
		switch sp.Dir {
		case "missing":
			add(sp.GemDir + " is missing")
		case "notdir":
			add(sp.GemDir + " is not a directory")
		}
		if sp.Missing {
			add("extensions are not built")
		} else if every && sp.ExtDir != "" {
			for _, so := range gemSharedObjects(sp.ExtDir) {
				if lib, ok := staleLibruby(gemLibraries(so), soname); ok {
					want := soname
					if want == "" {
						want = "this Ruby"
					}
					add("extensions built for " + lib + ", not " + want)
				}
			}
		}
		for _, cmd := range sp.Commands {
			path := filepath.Join(bin, cmd.Name)
			switch cmd.State {
			case "missing":
				add(path + " is missing")
			case "foreign":
				add(path + " is not " + name + "'s command")
			case "notfile":
				add(path + " is not a regular file")
			case "unreadable":
				add(path + " cannot be read")
			}
		}
	}
	slices.Sort(problems)
	return problems
}

// gemCheck lists the problems of the copies of s's version in st's
// install directory.
func gemCheck(sc scope, s *GemPackageSpec, st gemState) []string {
	return gemProblems(sc.Bin, s.Name, st.Soname, sc.User == "", st.installed(s.Version))
}

func (gemImpl) Read(c *resource.Ctx, s *GemPackageSpec) (gemObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return gemObserved{}, false, err
	}
	st, err := gemProbe(c, sc, s, "")
	if gemMissing(err) {
		c.Unseen, c.Unmet.Now = true, "ruby is not installed" // the same apply may install it
		if errors.Is(err, errNoRubyGems) {
			c.Unmet.Now = errNoRubyGems.Error()
		}
		return gemObserved{}, false, nil
	}
	if err != nil || !st.has(s.Version) {
		return gemObserved{}, false, err
	}
	return gemObserved{Problems: gemCheck(sc, s, st)}, true, nil
}

func (gemImpl) Desired(c *resource.Ctx, s *GemPackageSpec) (gemObserved, error) {
	return gemObserved{}, nil
}

// gemRunScript runs gem as the distribution's gem command does, as ruby -e
// gemRunScript -- <bin> <gem's arguments>, but for two things. bin, where
// tend puts the scope's commands, counts as RubyGems' own directory for
// commands. RubyGems refuses to overwrite another program only there
// (elsewhere: "somebody has written to RubyGems' directory, overwrite, too
// bad", installer.rb from 2.7 to 4.0), and only once it has extracted and
// built the gem: a pre-install hook runs that check of each command first,
// so that a refused gem, a dependency included, leaves none of its files.
// And gem install always installs the dependencies: it has no
// --no-ignore-dependencies to override gemrc's --ignore-dependencies with.
const gemRunScript = `bin, *args = ARGV
require "rubygems"
require "rubygems/gem_runner"
require "rubygems/exceptions"
require "rubygems/commands/install_command"
bin = File.expand_path(bin)
Gem.singleton_class.send(:define_method, :default_bindir) { bin }
Gem.pre_install do |installer|
  installer.spec.executables.each { |e| installer.check_executable_overwrite(e) }
  nil
end
Gem::Commands::InstallCommand.prepend(Module.new do
  def execute
    options[:ignore_dependencies] = false
    super
  end
end)
begin
  Gem::GemRunner.new.run args
rescue Gem::SystemExitException => e
  exit e.exit_code
end
`

// gemRun is gem with args, run in sc through gemRunScript.
func gemRun(sc scope, args ...string) resource.Command {
	return sc.command("ruby", append([]string{"-e", gemRunScript, "--", sc.Bin}, args...))
}

// gemFlags place what gem installs or uninstalls: in dir with its
// commands in sc's bin, named as the gem names them, whatever
// operating_system.rb (the RHEL family's --user-install for users) or
// gemrc (--format-executable, which names gist gist3.2 on the Debian
// family) injects; --no-user-install spares root's own user directory,
// where Debian 13 installs by default; and --no-force keeps the checks
// gemrc's --force turns off: of dependencies, and of other programs at
// the commands' paths.
func gemFlags(sc scope, dir string) []string {
	return []string{"--no-user-install", "--install-dir", dir, "--bindir", sc.Bin, "--no-format-executable", "--no-force"}
}

// gemInstallCommand is the gem install of s in sc: the version from the
// gem sources (--remote, so that a .gem file in the working directory is
// not taken), or the source file from its own directory, so that the .gem
// files beside it serve its dependencies. --wrappers writes the RubyGems
// wrapper tend checks for each command, where gemrc's --no-wrappers would
// link the gem's own script.
func gemInstallCommand(sc scope, st gemState, s *GemPackageSpec) resource.Command {
	args := append([]string{"install", "--no-suggestions"}, gemFlags(sc, st.Install)...)
	args = append(args, "--wrappers", "--no-document")
	if s.Source != "" {
		cmd := gemRun(sc, append(args, s.Source)...)
		cmd.Dir = filepath.Dir(s.Source)
		return cmd
	}
	return gemRun(sc, append(args, "--remote", "--version", s.Version, s.Name)...)
}

// gemUninstallCommand uninstalls every platform of version, and no other
// version, from st's install directory. It names the directory as Gem.path
// does: in a home reached through a link, RubyGems 3.x finds nothing to
// uninstall otherwise. With undo, for a version a failed install added, it
// breaks the gems that depend on it, which go too, and leaves the commands to
// gemUndo. Otherwise it takes the commands no other version has, and fails
// rather than break a gem that depends on the version, also when gemrc says
// --ignore-dependencies.
func gemUninstallCommand(sc scope, st gemState, name, version string, undo bool) resource.Command {
	args := append([]string{"uninstall"}, gemFlags(sc, st.UninstallDir)...)
	if undo {
		args = append(args, "--ignore-dependencies", "--no-executables")
	} else {
		args = append(args, "--no-ignore-dependencies", "--abort-on-dependent", "--executables")
	}
	return gemRun(sc, append(args, "--all", "--version", version, name)...)
}

// gemInstall installs s's version in sc, then checks that it is in the
// install directory and works. gem deletes the files of a version it
// installs again before it builds its extensions, so the copy already there
// waits aside. An install that fails leaves the gems as they were: that copy
// is put back, and what gem added, dependencies included, is removed.
func gemInstall(c *resource.Ctx, sc scope, s *GemPackageSpec) error {
	// On an Intel Mac /usr/local/bin is Homebrew's, whose user could lead root's
	// writes elsewhere. On Linux root runs programs from it whoever may write it.
	if runtime.GOOS == "darwin" {
		if err := refuseRootWork(sc.Bin, sc.Owner.UID); err != nil {
			return err
		}
	}
	before, err := gemProbe(c, sc, s, s.Source)
	if err != nil {
		return rubyMissing(err, sc.Owner.Name)
	}
	if s.Source != "" && before.Source != s.Name+" "+s.Version {
		return fmt.Errorf("source %s holds %s, not %s %s", s.Source, before.Source, s.Name, s.Version)
	}
	entries, err := gemEntries(c, sc, before)
	if err != nil {
		return err
	}
	// RubyGems 2.7 makes the bin directory without its parents.
	if _, err := c.Run(sc.command("mkdir", []string{"-p", "--", sc.Bin})); err != nil {
		return err
	}
	aside, err := gemAside(c, sc, gemCopy(before, s.Version))
	if err == nil {
		err = gemPut(c, sc, s, before)
	}
	if err != nil {
		if len(aside) > 0 {
			c.Logf("putting %s %s back as it was", s.Name, s.Version)
		}
		if perr := gemPutBack(c, sc, aside); perr != nil {
			err = fmt.Errorf("%w\nputting %s %s back failed: %v", err, s.Name, s.Version, perr)
		}
		if uerr := gemUndo(c, sc, s, entries); uerr != nil {
			err = fmt.Errorf("%w\nremoving what it left: %v", err, uerr)
		}
		return err
	}
	gemDropAside(c, sc, aside)
	return nil
}

// gemPut runs gem install for s in sc, relabels what it installed for
// every user, and checks that the version is in the install directory and
// works.
func gemPut(c *resource.Ctx, sc scope, s *GemPackageSpec, before gemState) error {
	if s.Source != "" {
		c.Logf("gem install %s", s.Source)
	} else {
		c.Logf("gem install %s %s", s.Name, s.Version)
	}
	if _, err := c.Run(gemInstallCommand(sc, before, s)); err != nil {
		return rubyMissing(err, sc.Owner.Name)
	}
	// gem builds extensions elsewhere and moves them in, with the build
	// directory's label: every user's are relabelled by policy. A user's
	// keep the labels they get running gem themselves.
	if sc.User == "" {
		trees := []string{before.Install}
		if before.Extensions != "" {
			trees = append(trees, before.Extensions)
		}
		if err := labelTree(c, trees...); err != nil {
			return err
		}
	}
	after, err := gemProbe(c, sc, s, "")
	if err != nil {
		return err
	}
	if len(after.installed(s.Version)) == 0 {
		if added := gemAdded(before, after); len(added) > 0 {
			return fmt.Errorf("gem installed %s %s, not %s: write version as gem list shows it", s.Name, strings.Join(added, ", "), s.Version)
		}
		return fmt.Errorf("gem install left no %s %s in %s", s.Name, s.Version, after.Install)
	}
	if problems := gemCheck(sc, s, after); len(problems) > 0 {
		return fmt.Errorf("gem install left %s %s broken: %s", s.Name, s.Version, strings.Join(problems, "; "))
	}
	return nil
}

// gemCopy is the paths of the copies of version in st's install
// directory: each spec file, files' directory and extension directory,
// those under the install or extension directory alone, without repeats.
func gemCopy(st gemState, version string) []string {
	var paths []string
	for _, sp := range st.installed(version) {
		for _, p := range []string{sp.SpecFile, sp.GemDir, sp.ExtDir} {
			if p != "" && !slices.Contains(paths, p) && st.own(p) {
				paths = append(paths, p)
			}
		}
	}
	return paths
}

// gemUnder reports whether path is inside dir, not dir itself.
func gemUnder(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

// gemAsidePath is where path waits while gem installs again: beside it,
// under a name RubyGems never reads.
func gemAsidePath(path string) string {
	return filepath.Join(filepath.Dir(path), ".tend-replaced-"+filepath.Base(path))
}

// gemAsideScript moves $1, when it is there, to $2, after removing what an
// earlier run left at $2; gemPutBackScript puts $2, when it is there,
// back at $1, after removing what a failed install left at $1.
const (
	gemAsideScript   = `rm -rf -- "$2" && if [ -e "$1" ] || [ -L "$1" ]; then mv -- "$1" "$2"; fi`
	gemPutBackScript = `rm -rf -- "$1" && if [ -e "$2" ] || [ -L "$2" ]; then mv -- "$2" "$1"; fi`
)

// gemAside moves paths aside, as sc's owner, while gem changes what is at
// them. It returns the paths it handled, those it moved and those that
// were not there, also when it fails.
func gemAside(c *resource.Ctx, sc scope, paths []string) ([]string, error) {
	var done []string
	for _, p := range paths {
		if _, err := c.Run(sc.command("sh", []string{"-c", gemAsideScript, "sh", p, gemAsidePath(p)})); err != nil {
			return done, err
		}
		done = append(done, p)
	}
	return done, nil
}

// gemPutBack puts paths, which gemAside handled, back as they were: what
// was there comes back, and what was not is removed.
func gemPutBack(c *resource.Ctx, sc scope, paths []string) error {
	var errs []error
	for _, p := range paths {
		if _, err := c.Run(sc.command("sh", []string{"-c", gemPutBackScript, "sh", p, gemAsidePath(p)})); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// gemDropAside removes what waits aside for paths once the install
// worked.
func gemDropAside(c *resource.Ctx, sc scope, paths []string) {
	if len(paths) == 0 {
		return
	}
	args := []string{"-rf", "--"}
	for _, p := range paths {
		args = append(args, gemAsidePath(p))
	}
	if _, err := c.Run(sc.command("rm", args)); err != nil {
		c.Logf("cannot remove what the reinstall replaced: %v", err)
	}
}

// gemAdded is the versions of the gem in the install directory after that
// were not there before.
func gemAdded(before, after gemState) []string {
	var added []string
	for _, v := range after.versionsIn() {
		if !slices.Contains(before.versionsIn(), v) {
			added = append(added, v)
		}
	}
	return added
}

// gemEntry is something gem install makes: a gem's spec file, files'
// directory, extension directory, downloaded .gem, or the wrapper of one of
// its commands. Name and Version are the gem's, for a spec file.
type gemEntry struct{ Path, Name, Version string }

// gemEntriesScript prints the entries of every gem in the directories, run
// as ruby --disable-gems -e gemEntriesScript -- <install> <extensions> <bin>,
// the first two those of tend-dirs, one a line: tend-entry <path> [<name>
// <version>]. In bin, which other programs share, only RubyGems' wrappers
// count: each says so in its first lines, from 2.7 to 4.0. A FIFO there does
// not block it.
const gemEntriesScript = `install, exts, bin = ARGV
require "rubygems"
exts = File.join(install, "extensions", Gem::Platform.local.to_s, Gem.extension_api_version) if exts.empty?
specs = File.join(install, "specifications")
[specs, File.join(install, "gems"), File.join(install, "cache"), exts].each do |dir|
  Dir.glob("*", base: dir).each do |f|
    s = dir == specs && f.end_with?(".gemspec") && Gem::Specification.load(File.join(dir, f))
    puts ["tend-entry", File.join(dir, f), *(s ? [s.name, s.version] : [])].join("\t")
  end
end
Dir.glob("*", base: bin).each do |f|
  path = File.join(bin, f)
  begin
    wrapper = File.open(path, File::RDONLY | File::NONBLOCK | File::NOCTTY) do |io|
      io.stat.file? && (io.read(1024) || "").include?("# This file was generated by RubyGems.".b)
    end
    puts ["tend-entry", path].join("\t") if wrapper
  rescue SystemCallError
  end
end
`

// gemEntries lists the entries of every gem in st's directories and sc's bin,
// as sc's owner.
func gemEntries(c *resource.Ctx, sc scope, st gemState) ([]gemEntry, error) {
	out, err := c.Output(sc.command("ruby", []string{"--disable-gems", "-e", gemEntriesScript, "--", st.Install, st.Extensions, sc.Bin}))
	if err != nil {
		return nil, err
	}
	entries, err := parseGemEntries(out)
	return entries, c.Misread("ruby", err)
}

// parseGemEntries reads gemEntriesScript's output, skipping lines that are
// not its own.
func parseGemEntries(out string) ([]gemEntry, error) {
	var entries []gemEntry
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimRight(line, "\n"), "\t")
		switch {
		case f[0] != "tend-entry":
		case len(f) == 2 && f[1] != "":
			entries = append(entries, gemEntry{Path: f[1]})
		case len(f) == 4 && f[1] != "":
			entries = append(entries, gemEntry{Path: f[1], Name: f[2], Version: f[3]})
		default:
			return nil, fmt.Errorf("ruby printed %q, which tend cannot read", line)
		}
	}
	return entries, nil
}

// gemNew is what after has and before had not: the versions of gems, each
// once, and the paths of all entries. A version that was there for another
// platform is not among the versions, as uninstalling it takes both.
func gemNew(before, after []gemEntry) (gems []gemEntry, paths []string) {
	for _, e := range after {
		if slices.ContainsFunc(before, func(b gemEntry) bool { return b.Path == e.Path }) {
			continue
		}
		paths = append(paths, e.Path)
		same := func(o gemEntry) bool { return o.Name == e.Name && o.Version == e.Version }
		if e.Name != "" && !slices.ContainsFunc(before, same) && !slices.ContainsFunc(gems, same) {
			gems = append(gems, e)
		}
	}
	return gems, paths
}

// gemUndo removes what a failed install of s added to before, the entries
// that were there: the gems it installed, dependencies too, their commands,
// and what has no spec, as gem keeps a gem whose extensions failed to build
// "for inspection", and the .gem files it downloaded. gem uninstall would not
// take every command: RubyGems 2.7 and 3.2 (EL 8 and 9) leave one that a
// version in another directory, such as the distribution's, has too.
func gemUndo(c *resource.Ctx, sc scope, s *GemPackageSpec, before []gemEntry) error {
	st, err := gemProbe(c, sc, s, "")
	if err != nil {
		return err
	}
	after, err := gemEntries(c, sc, st)
	if err != nil {
		return err
	}
	gems, paths := gemNew(before, after)
	var errs []error
	for _, g := range gems {
		if _, err := c.Run(gemUninstallCommand(sc, st, g.Name, g.Version, true)); err != nil {
			errs = append(errs, err)
		}
	}
	if len(paths) > 0 {
		if _, err := c.Run(sc.command("rm", append([]string{"-rf", "--"}, paths...))); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (g gemImpl) Create(c *resource.Ctx, s *GemPackageSpec, existing *gemObserved) (struct{}, error) {
	if existing != nil {
		if len(existing.Problems) == 0 {
			return struct{}{}, nil
		}
		return struct{}{}, g.Update(c, s, *existing, struct{}{})
	}
	sc, err := needScope(c, s.User)
	if err != nil {
		return struct{}{}, err
	}
	return struct{}{}, gemInstall(c, sc, s)
}

// Update installs the version again: Read found problems.
func (gemImpl) Update(c *resource.Ctx, s *GemPackageSpec, _ gemObserved, _ struct{}) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	c.Started = true
	return gemInstall(c, sc, s)
}

// Trigger installs the version again, for a rebuilt .gem file or for
// extensions after a library they link changed, unless Ruby or the
// distribution provides it.
func (gemImpl) Trigger(c *resource.Ctx, s *GemPackageSpec) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	st, err := gemProbe(c, sc, s, "")
	if err != nil {
		return rubyMissing(err, sc.Owner.Name)
	}
	if st.has(s.Version) && len(st.installed(s.Version)) == 0 {
		c.Logf("%s %s belongs to Ruby or the distribution: nothing to reinstall", s.Name, s.Version)
		return nil
	}
	return gemInstall(c, sc, s)
}

// gemKeepLog is the log line for a version gem keeps for its dependents.
func gemKeepLog(name, version string, dependents []string) string {
	who := "another installed gem"
	if len(dependents) > 0 {
		who = strings.Join(dependents, ", ")
	}
	return fmt.Sprintf("keeping %s %s: %s needs it", name, version, who)
}

// gemForeign is the paths in bin of specs' commands that hold something
// other than the gem's command.
func gemForeign(bin string, specs []gemSpec) []string {
	var paths []string
	for _, sp := range specs {
		for _, cmd := range sp.Commands {
			p := filepath.Join(bin, cmd.Name)
			if (cmd.State == "foreign" || cmd.State == "notfile" || cmd.State == "unreadable") && !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
		}
	}
	return paths
}

// gemOnly is the commands of version's copies in st's install directory
// that no other version there has.
func gemOnly(st gemState, version string) []string {
	var only []string
	for _, sp := range st.installed(version) {
		for _, cmd := range sp.Commands {
			other := slices.ContainsFunc(st.Specs, func(g gemSpec) bool {
				return g.Here && g.Version != version && slices.ContainsFunc(g.Commands, func(o gemCommand) bool { return o.Name == cmd.Name })
			})
			if !other && !slices.Contains(only, cmd.Name) {
				only = append(only, cmd.Name)
			}
		}
	}
	return only
}

// gemRemoveOwn removes the commands exes of the gem name that gem uninstall
// leaves. In sc's bin, RubyGems 2.7 and 3.2 (EL 8 and 9) leave one that a
// version in another directory, such as the distribution's, has too. For a
// user, gem uninstall, told sc's bin, leaves those where their own gem install
// puts them: bin in their gem directory (the Debian family) and ~/bin (the
// RHEL family). A file there that is not the gem's command stays.
func gemRemoveOwn(c *resource.Ctx, sc scope, install, name string, exes []string) error {
	dirs := []string{sc.Bin}
	if sc.User != "" {
		dirs = append(dirs, filepath.Join(install, "bin"), filepath.Join(sc.Owner.Home, "bin"))
	}
	args := []string{"-f", "--"}
	for _, dir := range dirs {
		for _, exe := range exes {
			p := filepath.Join(dir, exe)
			content, ok, err := sc.readFile(c, p)
			if err == nil && ok && strings.Contains(string(content), fmt.Sprintf("('%s', '%s', version)", name, exe)) {
				args = append(args, p)
			}
		}
	}
	if len(args) == 2 {
		return nil
	}
	_, err := c.Run(sc.command("rm", args))
	return err
}

// Delete uninstalls the version from the install directory, unless other
// gems depend on it. A copy Ruby or the distribution provides is not
// gem's to uninstall. Without the user or their home it is gone; without
// Ruby or RubyGems, tend cannot tell where it is.
func (gemImpl) Delete(c *resource.Ctx, s *GemPackageSpec, _ struct{}) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	st, err := gemProbe(c, sc, s, "")
	if gemMissing(err) {
		c.Logf("%v: %s %s is left if it is still there", err, s.Name, s.Version)
		return nil
	}
	if err != nil {
		return err
	}
	specs := st.installed(s.Version)
	if len(specs) == 0 {
		if st.has(s.Version) {
			c.Logf("keeping %s %s: it belongs to Ruby or the distribution", s.Name, s.Version)
		}
		return nil
	}
	// gem uninstall --executables deletes whatever is at a command's path:
	// another program there waits aside meanwhile.
	moved, err := gemAside(c, sc, gemForeign(sc.Bin, specs))
	if err == nil {
		c.Logf("gem uninstall %s %s", s.Name, s.Version)
		_, err = c.Run(gemUninstallCommand(sc, st, s.Name, s.Version, false))
		if err != nil && strings.Contains(resource.Printed(err), "Gem::DependencyRemovalException") {
			c.Logf("%s", gemKeepLog(s.Name, s.Version, st.Dependents))
			err = nil
		} else if err == nil {
			err = gemRemoveOwn(c, sc, st.Install, s.Name, gemOnly(st, s.Version))
		}
	}
	if perr := gemPutBack(c, sc, moved); perr != nil {
		err = errors.Join(err, perr)
	}
	return err
}
