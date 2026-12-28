package resources

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func cargoSpec(t *testing.T, s CargoPackageSpec) *CargoPackageSpec {
	t.Helper()
	if err := s.Normalize(); err != nil {
		t.Fatalf("Normalize(%+v): %v", s, err)
	}
	return &s
}

func TestCargoPackageSpecNormalize(t *testing.T) {
	yes, no := true, false
	const hash = "6085049b3a05c10a6506acbd6c44161931109099"
	hash64 := strings.Repeat("ab", 32)
	for _, c := range []struct {
		in, want CargoPackageSpec
	}{
		{CargoPackageSpec{Name: "ripgrep"}, CargoPackageSpec{Name: "ripgrep", DefaultFeatures: &yes, Locked: &yes}},
		{CargoPackageSpec{Name: "bat", User: "dev", Version: "0.24.0", Locked: &no},
			CargoPackageSpec{Name: "bat", User: "dev", Version: "0.24.0", DefaultFeatures: &yes, Locked: &no}},
		{CargoPackageSpec{Name: "_x", Version: "1.0.0-rc.1+b5"}, CargoPackageSpec{Name: "_x", Version: "1.0.0-rc.1+b5", DefaultFeatures: &yes, Locked: &yes}},
		{CargoPackageSpec{Name: "Foo_bar-1", Git: "https://github.com/o/r.git", Tag: "v1.0.0"},
			CargoPackageSpec{Name: "Foo_bar-1", Git: "https://github.com/o/r.git", Tag: "v1.0.0", DefaultFeatures: &yes, Locked: &yes}},
		{CargoPackageSpec{Name: "x", Git: "ssh://git@github.com/o/r", Rev: strings.ToUpper(hash)},
			CargoPackageSpec{Name: "x", Git: "ssh://git@github.com/o/r", Rev: hash, DefaultFeatures: &yes, Locked: &yes}},
		{CargoPackageSpec{Name: "x", Git: "file:///var/tmp/tend%20cargo", Rev: hash64},
			CargoPackageSpec{Name: "x", Git: "file:///var/tmp/tend%20cargo", Rev: hash64, DefaultFeatures: &yes, Locked: &yes}},
		{CargoPackageSpec{Name: "x", Git: "http://host:8080/r"}, CargoPackageSpec{Name: "x", Git: "http://host:8080/r", DefaultFeatures: &yes, Locked: &yes}},
		{CargoPackageSpec{Name: "x", Git: "git://host/r"}, CargoPackageSpec{Name: "x", Git: "git://host/r", DefaultFeatures: &yes, Locked: &yes}},
		{CargoPackageSpec{Name: "x", Path: "/srv/app dir"}, CargoPackageSpec{Name: "x", Path: "/srv/app dir", DefaultFeatures: &yes, Locked: &yes}},
		{CargoPackageSpec{Name: "x", Features: []string{"pcre2", "serde/std", "a", "pcre2", "B", "c+d.e"}, DefaultFeatures: &no},
			CargoPackageSpec{Name: "x", Features: []string{"B", "a", "c+d.e", "pcre2", "serde/std"}, DefaultFeatures: &no, Locked: &yes}},
		{CargoPackageSpec{Name: "x", Features: []string{}}, CargoPackageSpec{Name: "x", DefaultFeatures: &yes, Locked: &yes}},
	} {
		got := c.in
		if err := got.Normalize(); err != nil {
			t.Errorf("Normalize(%+v): %v", c.in, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("Normalize(%+v) = %+v, want %+v", c.in, got, c.want)
		}
	}

	for _, c := range []struct {
		in   CargoPackageSpec
		want string
	}{
		{CargoPackageSpec{Name: "git@1.1"}, `name "git@1.1" must be a crate name, such as "ripgrep": put the version in version`},
		{CargoPackageSpec{Name: "rg 14"}, `name "rg 14" must be a crate name`},
		{CargoPackageSpec{Name: "1rg"}, `name "1rg" must be a crate name`},
		{CargoPackageSpec{Name: ""}, `name "" must be a crate name`},
		{CargoPackageSpec{Name: "-x"}, `name "-x" must be a crate name`},
		{CargoPackageSpec{Name: "a/b"}, `name "a/b" must be a crate name`},
		{CargoPackageSpec{Name: "x", User: "bad user"}, `user "bad user" must be a user or group name`},
		{CargoPackageSpec{Name: "x", User: "-x"}, `user "-x" must be a user or group name`},
		{CargoPackageSpec{Name: "x", Version: "0.1"}, `version "0.1" must be one exact version, such as "1.2.3"`},
		{CargoPackageSpec{Name: "x", Version: "~0.1"}, `version "~0.1" must be one exact version`},
		{CargoPackageSpec{Name: "x", Version: ">=1.0"}, `version ">=1.0" must be one exact version`},
		{CargoPackageSpec{Name: "x", Version: "latest"}, `version "latest" must be one exact version`},
		{CargoPackageSpec{Name: "x", Version: "v0.1.0"}, `version "v0.1.0" must be one exact version: write it without the "v"`},
		{CargoPackageSpec{Name: "x", Git: "git@github.com:o/r.git"}, `git must be an http, https, ssh, git or file URL without "?" or "#"; write git@host:org/repo as ssh://git@host/org/repo`},
		{CargoPackageSpec{Name: "x", Git: "ftp://h/r"}, `git "ftp://h/r" must be an http, https, ssh, git or file URL without "?" or "#"`},
		{CargoPackageSpec{Name: "x", Git: "git+https://ghp_x@github.com/o/r"}, `git must be an http, https, ssh, git or file URL without "?" or "#"`},
		{CargoPackageSpec{Name: "x", Git: "https://gitlab.com/o/r.git?private_token=x"}, `git must be an http, https, ssh, git or file URL without "?" or "#"`},
		{CargoPackageSpec{Name: "x", Git: "https://github.com/o/r#main"}, `git "https://github.com/o/r#main" must be an http, https, ssh, git or file URL without "?" or "#"`},
		{CargoPackageSpec{Name: "x", Git: "https://github.com/o/r x"}, `must be an http, https, ssh, git or file URL`},
		{CargoPackageSpec{Name: "x", Git: "https://h/%zz"}, `must be an http, https, ssh, git or file URL`},
		{CargoPackageSpec{Name: "x", Git: "https://u:t@github.com/o/r"}, `git holds a password or token, which plans and logs would show: set net.git-fetch-with-cli = true in ~/.cargo/config.toml and use a git credential helper`},
		{CargoPackageSpec{Name: "x", Git: "https://ghp_x@github.com/o/r"}, `git holds a password or token`},
		{CargoPackageSpec{Name: "x", Git: "http://ghp_x@host/r"}, `git holds a password or token`},
		{CargoPackageSpec{Name: "x", Git: "ssh://git:pw@host/r"}, `git holds a password or token`},
		{CargoPackageSpec{Name: "x", Git: "https://h/r", Path: "/srv/r"}, `set git or path, not both`},
		{CargoPackageSpec{Name: "x", Tag: "v1"}, `tag needs git`},
		{CargoPackageSpec{Name: "x", Rev: hash}, `rev needs git`},
		{CargoPackageSpec{Name: "x", Path: "/srv/r", Tag: "v1"}, `tag needs git`},
		{CargoPackageSpec{Name: "x", Git: "https://h/r", Tag: "v1", Rev: hash}, `set tag or rev, not both`},
		{CargoPackageSpec{Name: "x", Git: "https://h/r", Tag: "v 1"}, `tag "v 1" must be a tag name, such as "v1.2.0"`},
		{CargoPackageSpec{Name: "x", Git: "https://h/r", Tag: "-x"}, `tag "-x" must be a tag name`},
		{CargoPackageSpec{Name: "x", Git: "https://h/r", Rev: "3cc5ae3"}, `rev "3cc5ae3" must be a full commit hash: cargo records the full hash`},
		{CargoPackageSpec{Name: "x", Git: "https://h/r", Rev: hash + "0"}, `must be a full commit hash`},
		{CargoPackageSpec{Name: "x", Git: "https://h/r", Rev: "main"}, `must be a full commit hash`},
		{CargoPackageSpec{Name: "x", Path: "srv/r"}, `path "srv/r" must be absolute`},
		{CargoPackageSpec{Name: "x", Path: "/srv/r/"}, `path "/srv/r/" is not clean; write "/srv/r"`},
		{CargoPackageSpec{Name: "x", Features: []string{"a,b"}}, `feature "a,b" must be one feature, such as "pcre2" or "serde/std": list each separately`},
		{CargoPackageSpec{Name: "x", Features: []string{"a b"}}, `feature "a b" must be one feature`},
		{CargoPackageSpec{Name: "x", Features: []string{""}}, `feature "" must be one feature`},
		{CargoPackageSpec{Name: "x", Features: []string{"a/b/c"}}, `feature "a/b/c" must be one feature`},
		{CargoPackageSpec{Name: "x", Features: []string{"dep:x"}}, `feature "dep:x" must be one feature`},
		{CargoPackageSpec{Name: "x", Features: []string{"-x"}}, `feature "-x" must be one feature`},
	} {
		s := c.in
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Normalize(%+v) = %v, want %q", c.in, err, c.want)
		}
	}
}

func TestCargoPackageID(t *testing.T) {
	for _, c := range []struct {
		s    CargoPackageSpec
		want string
	}{
		{CargoPackageSpec{Name: "ripgrep"}, "ripgrep"},
		{CargoPackageSpec{Name: "bat", User: "dev"}, "bat (user dev)"},
	} {
		if got := (cargoImpl{}).ID(&c.s); got != c.want {
			t.Errorf("ID(%+v) = %q, want %q", c.s, got, c.want)
		}
	}
}

// Records as cargo 1.75 (Ubuntu 24.04) and 1.100 (Fedora 45) wrote them,
// with rustc's description shortened.
const (
	crates175 = `{"installs":{"helloworld-yliu 0.1.0 (registry+https://github.com/rust-lang/crates.io-index)":{"version_req":"=0.1.0","bins":["helloworld-yliu"],"features":[],"all_features":false,"no_default_features":false,"profile":"release","target":"x86_64-unknown-linux-gnu","rustc":"rustc 1.75.0"},` +
		`"tend-cargo-test 2.0.0 (path+file:///var/tmp/tend-cargo)":{"version_req":null,"bins":["tct","tct2"],"features":[],"all_features":false,"no_default_features":false,"profile":"dev","target":"x86_64-unknown-linux-gnu","rustc":"rustc 1.75.0"},` +
		`"tend-cargo-git 1.0.0 (git+file:///var/tmp/tend-cargo/?tag=v1.0.0#00e36437b153d03a0ea6d6983ac7020bf3b3f836)":{"version_req":null,"bins":["tct","tct2"],"features":["base","extra"],"all_features":false,"no_default_features":true,"profile":"release","target":"x86_64-unknown-linux-gnu","rustc":"rustc 1.75.0"}}}`
	crates1100 = `{"installs":{"helloworld-yliu 0.1.1 (registry+https://github.com/rust-lang/crates.io-index)":{"version_req":null,"bins":["helloworld-yliu"],"features":[],"all_features":false,"no_default_features":false,"profile":"release","target":"x86_64-unknown-linux-gnu","rustc":"rustc 1.100.1"},` +
		`"tend-cargo-test 2.0.0 (path+file:///var/tmp/tend%20cargo)":{"version_req":null,"bins":["tct","tct2"],"features":[],"all_features":true,"no_default_features":false,"profile":"release","target":"x86_64-unknown-linux-gnu","rustc":"rustc 1.100.1"},` +
		`"tend-cargo-rev 1.0.0 (git+file:///var/tmp/tend-cargo?rev=6085049b3a05c10a6506acbd6c44161931109099#6085049b3a05c10a6506acbd6c44161931109099)":{"version_req":null,"bins":["tct"],"features":["extra","base"],"all_features":false,"no_default_features":false,"profile":"release","target":"x86_64-unknown-linux-gnu","rustc":"rustc 1.100.1"}}}`
)

func TestParseCratesJSON(t *testing.T) {
	for _, c := range []struct {
		content, name string
		rec           cargoRecord
		bins          []string
		ok            bool
	}{
		{crates175, "helloworld-yliu", cargoRecord{Version: "0.1.0", SourceID: "registry+https://github.com/rust-lang/crates.io-index"}, []string{"helloworld-yliu"}, true},
		{crates175, "tend-cargo-test", cargoRecord{Version: "2.0.0", SourceID: "path+file:///var/tmp/tend-cargo"}, []string{"tct", "tct2"}, true},
		{crates175, "tend-cargo-git", cargoRecord{Version: "1.0.0", SourceID: "git+file:///var/tmp/tend-cargo/?tag=v1.0.0#00e36437b153d03a0ea6d6983ac7020bf3b3f836",
			Features: []string{"base", "extra"}, NoDefaultFeatures: true}, []string{"tct", "tct2"}, true},
		{crates1100, "helloworld-yliu", cargoRecord{Version: "0.1.1", SourceID: "registry+https://github.com/rust-lang/crates.io-index"}, []string{"helloworld-yliu"}, true},
		{crates1100, "tend-cargo-test", cargoRecord{Version: "2.0.0", SourceID: "path+file:///var/tmp/tend%20cargo", AllFeatures: true}, []string{"tct", "tct2"}, true},
		{crates1100, "tend-cargo-rev", cargoRecord{Version: "1.0.0", SourceID: "git+file:///var/tmp/tend-cargo?rev=6085049b3a05c10a6506acbd6c44161931109099#6085049b3a05c10a6506acbd6c44161931109099",
			Features: []string{"base", "extra"}}, []string{"tct"}, true},
		// A URL with a token, as a person may give it: left out.
		{`{"installs":{"t 1.0.0 (git+http://tend:s3cret@127.0.0.1:18999/r.git?tag=v1.0.0#6085049b3a05c10a6506acbd6c44161931109099)":{"bins":["tct"]}}}`, "t",
			cargoRecord{Version: "1.0.0", SourceID: "git+http://127.0.0.1:18999/r.git?tag=v1.0.0#6085049b3a05c10a6506acbd6c44161931109099"}, []string{"tct"}, true},
		// Executables sorted, as cargo keeps them; a tag as cargo writes
		// it, unencoded.
		{`{"installs":{"t 1.0.0 (git+file:///r?tag=v1.0.0+b#a)":{"bins":["tct2","tct"]}}}`, "t",
			cargoRecord{Version: "1.0.0", SourceID: "git+file:///r?tag=v1.0.0+b#a"}, []string{"tct", "tct2"}, true},
		// Names match exactly: not by prefix, case or "_" for "-".
		{crates175, "helloworld", cargoRecord{}, nil, false},
		{crates175, "Helloworld-yliu", cargoRecord{}, nil, false},
		{crates175, "helloworld_yliu", cargoRecord{}, nil, false},
		{`{"installs":{}}`, "x", cargoRecord{}, nil, false},
		{``, "x", cargoRecord{}, nil, false},
		{`{}`, "x", cargoRecord{}, nil, false},
	} {
		installs, err := parseCrates("/r/.crates2.json", []byte(c.content), c.name)
		want := []cargoRecord(nil)
		if c.ok {
			c.rec.Bins = c.bins
			want = []cargoRecord{c.rec}
		}
		if err != nil || !reflect.DeepEqual(installs, want) {
			t.Errorf("parseCrates(%s) = %+v, %v, want %+v", c.name, installs, err, want)
		}
	}

	// A version that replaced none of the executables of the one before:
	// cargo keeps both, and so they are read, in key order.
	twice := `{"installs":{"x 3.0.0 (git+file:///r?tag=v3.0.0#b)":{"bins":["x3"]},"x 1.0.0 (git+file:///r?tag=v1.0.0#a)":{"bins":["x","x2"]},"y 1.0.0 (a)":{"bins":["y"]}}}`
	installs, err := parseCrates("/r/.crates2.json", []byte(twice), "x")
	want := []cargoRecord{
		{Version: "1.0.0", SourceID: "git+file:///r?tag=v1.0.0#a", Bins: []string{"x", "x2"}},
		{Version: "3.0.0", SourceID: "git+file:///r?tag=v3.0.0#b", Bins: []string{"x3"}},
	}
	if err != nil || !reflect.DeepEqual(installs, want) {
		t.Errorf("parseCrates(twice) = %+v, %v, want %+v", installs, err, want)
	}

	for _, c := range []struct{ content, want string }{
		{`{"installs":`, "/r/.crates2.json: unexpected end of JSON input"},
		{" ", "/r/.crates2.json: unexpected end of JSON input"},
		{`{"installs":{"x":{}}}`, `/r/.crates2.json: cannot read the key "x"`},
		{`{"installs":{"x 1.0.0":{}}}`, `/r/.crates2.json: cannot read the key "x 1.0.0"`},
		{`{"installs":{"x 1.0.0 registry":{}}}`, `cannot read the key`},
		{`{"installs":{"x 1.0.0 (a)":{"bins":["../../etc/x"]}}}`, `/r/.crates2.json: x 1.0.0 (a) has an executable named "../../etc/x"`},
		{`{"installs":{"x 1.0.0 (a)":{"bins":[".."]}}}`, `has an executable named ".."`},
		{`{"installs":{"x 1.0.0 (a)":{"bins":[""]}}}`, `has an executable named ""`},
		{`{"installs":{"x 1.0.0 (a)":{"bins":["x"]},"x 2.0.0 (b)":{"bins":["a/b"]}}}`, `x 2.0.0 (b) has an executable named "a/b"`},
		{`{"installs":{"x 1.0.0 (git+https://ghp_tok@h/r#a)":{"bins":["a/b"]}}}`, `/r/.crates2.json: x 1.0.0 (git+https://h/r#a) has an executable named "a/b"`},
		{`{"installs":{"x 1.0.0 (a)":{"bins":"x"}}}`, `/r/.crates2.json: json: cannot unmarshal`},
	} {
		if _, err := parseCrates("/r/.crates2.json", []byte(c.content), "x"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("parseCrates(%s) = %v, want %q", c.content, err, c.want)
		}
	}
}

func TestCargoSourceID(t *testing.T) {
	const commit = "6085049b3a05c10a6506acbd6c44161931109099"
	for id, want := range map[string]string{
		"git+http://tend:s3cret@127.0.0.1:18999/r.git?tag=v1.0.0#" + commit: "git+http://127.0.0.1:18999/r.git?tag=v1.0.0#" + commit,
		"git+https://ghp_tok@github.com/o/r#" + commit:                      "git+https://github.com/o/r#" + commit,
		"git+https://x-access-token:t@github.com/o/r?branch=main#" + commit: "git+https://github.com/o/r?branch=main#" + commit,
		"git+ssh://git:pw@host/r#" + commit:                                 "git+ssh://git@host/r#" + commit,
		// The reference as cargo writes it, unencoded, stays as it is.
		"git+https://t@h/r?tag=v1.0.0+b#" + commit: "git+https://h/r?tag=v1.0.0+b#" + commit,
		"git+https://t@h/r?tag=a&b=%41#" + commit:  "git+https://h/r?tag=a&b=%41#" + commit,
		"git+https://t@h/r?tag=h#x#" + commit:      "git+https://h/r?tag=h#x#" + commit,
		"git+https://t@h/r?branch=a;b#" + commit:   "git+https://h/r?branch=a;b#" + commit,
		"sparse+https://u:t@my.reg/index/":         "sparse+https://my.reg/index/",
		"registry+https://u:t@my.reg/index":        "registry+https://my.reg/index",
		// Nothing to leave out: as it is.
		"git+ssh://git@github.com/o/r#" + commit:                 "git+ssh://git@github.com/o/r#" + commit,
		"git+file:///var/tmp/tend%20cargo/?tag=v1.0.0#" + commit: "git+file:///var/tmp/tend%20cargo/?tag=v1.0.0#" + commit,
		"registry+https://github.com/rust-lang/crates.io-index":  "registry+https://github.com/rust-lang/crates.io-index",
		"path+file:///var/tmp/tend-cargo":                        "path+file:///var/tmp/tend-cargo",
		"nothing":                                                "nothing",
	} {
		if got := cargoSourceID(id); got != want {
			t.Errorf("cargoSourceID(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestCargoPick(t *testing.T) {
	install := func(v, ref string, bins ...string) cargoRecord {
		return cargoRecord{Version: v, SourceID: "git+file:///r" + ref + "#c" + v, Bins: bins}
	}
	v1, v3, v10 := install("1.0.0", "?tag=v1.0.0", "x", "x2"), install("3.0.0", "?tag=v3.0.0", "x3"), install("10.0.0", "?tag=v10.0.0", "x10")
	v3b := install("3.0.0", "", "x3b")
	unpinned := &CargoPackageSpec{Name: "x", Git: "file:///r"}
	for _, c := range []struct {
		name     string
		installs []cargoRecord
		s        CargoPackageSpec
		want     cargoRecord
	}{
		{"one", []cargoRecord{v1}, CargoPackageSpec{Name: "x", Git: "file:///r", Tag: "v3.0.0"}, v1},
		{"the one the spec asks for", []cargoRecord{v1, v3, v10}, CargoPackageSpec{Name: "x", Git: "file:///r", Tag: "v3.0.0"}, v3},
		{"by its version", []cargoRecord{v1, v3, v10}, CargoPackageSpec{Name: "x", Git: "file:///r", Version: "1.0.0"}, v1},
		// None or all match: the highest version, not the last key.
		{"none matches", []cargoRecord{v1, v3, v10}, CargoPackageSpec{Name: "x", Git: "file:///r", Tag: "v2.0.0"}, v10},
		{"all match", []cargoRecord{v10, v1, v3}, *unpinned, v10},
		{"a tie, in key order", []cargoRecord{v3b, v3}, *unpinned, v3b},
	} {
		s := cargoSpec(t, c.s)
		want, _ := cargoImpl{}.Desired(nil, s)
		got, others := cargoPick(c.installs, s, want)
		if !reflect.DeepEqual(got, c.want) || len(others) != len(c.installs)-1 || slices.ContainsFunc(others, func(o cargoRecord) bool { return reflect.DeepEqual(o, c.want) }) {
			t.Errorf("%s: cargoPick = %+v, %+v, want %+v", c.name, got, others, c.want)
		}
	}
}

func TestCargoSource(t *testing.T) {
	for raw, want := range map[string]string{
		"http://github.com/O/R.git/":     "https://github.com/o/r",
		"https://github.com/O/R":         "https://github.com/o/r",
		"https://GitHub.com/O/R.git":     "https://github.com/o/r",
		"ssh://git@github.com/O/R.git":   "https://git@github.com/o/r",
		"https://gitlab.com/O/R.git":     "https://gitlab.com/O/R",
		"https://GitLab.com/O/R.git/":    "https://gitlab.com/O/R",
		"https://host:8443/r.git":        "https://host:8443/r",
		"file:///var/tmp/r/":             "file:///var/tmp/r",
		"file:///var/tmp/r":              "file:///var/tmp/r",
		"file:///var/tmp/r.git":          "file:///var/tmp/r",
		"file:///var/tmp/tend%20cargo/":  "file:///var/tmp/tend%20cargo",
		"file:///var/tmp/tend%2Dcargo":   "file:///var/tmp/tend-cargo",
		"ssh://git@host.example/org/r//": "ssh://git@host.example/org/r/",
		// As the url crate writes what cargo records: default ports and
		// file's localhost dropped, "." and ".." resolved.
		"file://localhost/var/tmp/r":       "file:///var/tmp/r",
		"file://LocalHost/var/tmp/r.git/":  "file:///var/tmp/r",
		"https://gitlab.com:443/o/r":       "https://gitlab.com/o/r",
		"https://GitLab.com:/o/r":          "https://gitlab.com/o/r",
		"http://host:80/r":                 "http://host/r",
		"http://host:8080/r":               "http://host:8080/r",
		"https://host:80/r":                "https://host:80/r",
		"http://[::1]:80/r":                "http://[::1]/r",
		"https://[::1]:8443/r":             "https://[::1]:8443/r",
		"ssh://git@host:22/r":              "ssh://git@host:22/r",
		"http://localhost/r":               "http://localhost/r",
		"file:///var/tmp/./a/../r/":        "file:///var/tmp/r",
		"https://github.com:443/O/x/../R/": "https://github.com/o/r",
		// A file path's leading slashes, as "file:///${dir}" doubles them,
		// are one; those inside it stay (checked, cargo 1.75 and 1.100).
		"file:////var/tmp/r":          "file:///var/tmp/r",
		"file://///var/tmp/r/":        "file:///var/tmp/r",
		"file://localhost//var/tmp/r": "file:///var/tmp/r",
		"file:///var/tmp//r":          "file:///var/tmp//r",
		"file:////var//tmp/r.git":     "file:///var//tmp/r",
	} {
		if got := canonGit(raw); got != want {
			t.Errorf("canonGit(%q) = %q, want %q", raw, got, want)
		}
	}

	const commit = "6085049b3a05c10a6506acbd6c44161931109099"
	plain := &CargoPackageSpec{Name: "x"}
	tag := &CargoPackageSpec{Name: "x", Git: "file:///var/tmp/tend-cargo", Tag: "v1.0.0"}
	rev := &CargoPackageSpec{Name: "x", Git: "file:///var/tmp/tend-cargo", Rev: commit}
	for _, c := range []struct {
		id   string
		s    *CargoPackageSpec
		want string
	}{
		{"registry+https://github.com/rust-lang/crates.io-index", plain, "crates.io"},
		{"sparse+https://index.crates.io/", plain, "crates.io"},
		{"sparse+https://index.crates.io", plain, "crates.io"},
		{"registry+https://my.reg/index", plain, "registry https://my.reg/index"},
		{"sparse+https://my.reg/index/", plain, "registry sparse+https://my.reg/index/"},
		{"git+file:///var/tmp/tend-cargo/?tag=v1.0.0#" + commit, plain, "git file:///var/tmp/tend-cargo"},
		{"git+file:///var/tmp/tend-cargo/?tag=v1.0.0#" + commit, tag, "git file:///var/tmp/tend-cargo tag v1.0.0"},
		{"git+file:///var/tmp/tend-cargo/?tag=v1.0.0#" + commit, rev, "git file:///var/tmp/tend-cargo rev " + commit},
		{"git+file:///var/tmp/tend-cargo?rev=" + commit + "#" + commit, tag, "git file:///var/tmp/tend-cargo"},
		{"git+file:///var/tmp/tend-cargo?rev=" + commit + "#" + commit, rev, "git file:///var/tmp/tend-cargo rev " + commit},
		{"git+https://github.com/O/R.git?branch=main#" + commit, tag, "git https://github.com/o/r"},
		{"git+file:///var/tmp/tend%20cargo#" + commit, plain, "git file:///var/tmp/tend%20cargo"},
		{"path+file:///var/tmp/tend%20cargo", plain, "path /var/tmp/tend cargo"},
		{"path+file:///var/tmp/tend-cargo", plain, "path /var/tmp/tend-cargo"},
		{"directory+file:///x", plain, "directory+file:///x"},
		{"nothing", plain, "nothing"},
	} {
		if got := parseCrateSource(c.id).observed(c.s); got != c.want {
			t.Errorf("observed(%q, %+v) = %q, want %q", c.id, c.s, got, c.want)
		}
	}

	// cargo writes the reference raw, not as a URL query (checked, cargo
	// 1.75 and 1.100): Read observes the tag the spec names, and a rebuild
	// from the record asks cargo for it.
	for _, ref := range []string{"v1.0.0+b", "a&b=c", "x%41", "v1;2", "h#x", "rel/1.0", "a=b"} {
		s := cargoSpec(t, CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo", Tag: ref})
		want, _ := cargoImpl{}.Desired(nil, s)
		id := "git+file:///var/tmp/tend-cargo?tag=" + ref + "#" + commit
		if got := parseCrateSource(id).observed(s); got != want.Source {
			t.Errorf("tag %q: observed %q, want %q", ref, got, want.Source)
		}
		b, _ := recordBuild(cargoRecord{Version: "1.0.0", SourceID: id})
		if got := strings.Join(b.args("t", "/r", false), " "); got != "install --root /r --git file:///var/tmp/tend-cargo --tag "+ref+" t@1.0.0" {
			t.Errorf("tag %q: rebuilt with %q", ref, got)
		}
		if got := parseCrateSource("git+file:///r?branch=" + ref + "#" + commit).Branch; got != ref {
			t.Errorf("branch %q read as %q", ref, got)
		}
		if got := parseCrateSource("git+file:///r?rev=" + ref + "#" + commit).Rev; got != ref {
			t.Errorf("rev %q read as %q", ref, got)
		}
	}
	if src := parseCrateSource("git+file:///r?tag=h#x#" + commit); src.Tag != "h#x" || src.Commit != commit || src.URL.String() != "file:///r" {
		t.Errorf("a tag with #: %+v", src)
	}

	for _, c := range []struct {
		s    CargoPackageSpec
		want string
	}{
		{CargoPackageSpec{Name: "x"}, "crates.io"},
		{CargoPackageSpec{Name: "x", Path: "/var/tmp/tend cargo"}, "path /var/tmp/tend cargo"},
		{CargoPackageSpec{Name: "x", Git: "http://github.com/O/R.git/"}, "git https://github.com/o/r"},
		{CargoPackageSpec{Name: "x", Git: "file:///var/tmp/tend-cargo/", Tag: "v1.0.0"}, "git file:///var/tmp/tend-cargo tag v1.0.0"},
		{CargoPackageSpec{Name: "x", Git: "file:///var/tmp/tend-cargo", Rev: commit}, "git file:///var/tmp/tend-cargo rev " + commit},
	} {
		if got := desiredSource(&c.s); got != c.want {
			t.Errorf("desiredSource(%+v) = %q, want %q", c.s, got, c.want)
		}
	}
}

func TestCargoBuildArgs(t *testing.T) {
	const c1 = "6085049b3a05c10a6506acbd6c44161931109099"
	for _, c := range []struct {
		b      cargoBuild
		locked bool
		want   string
	}{
		{cargoBuild{Source: cratesIOSource}, true, "install --root /r --locked hw"},
		{cargoBuild{Source: parseCrateSource("sparse+https://index.crates.io/"), Version: "0.1.0", Force: true}, false, "install --root /r --force hw@0.1.0"},
		{cargoBuild{Source: parseCrateSource("registry+https://my.reg/index"), Version: "1.0.0", Features: []string{"a", "b/c"}, NoDefaultFeatures: true},
			true, "install --root /r --locked --no-default-features --features a,b/c --index https://my.reg/index hw@1.0.0"},
		{cargoBuild{Source: parseCrateSource("sparse+https://my.reg/index/"), AllFeatures: true},
			true, "install --root /r --locked --all-features --index sparse+https://my.reg/index/ hw"},
		{cargoBuild{Source: parseCrateSource("git+file:///var/tmp/tend-cargo/?tag=v1.0.0#" + c1)}, true,
			"install --root /r --locked --git file:///var/tmp/tend-cargo/ --tag v1.0.0 hw"},
		{cargoBuild{Source: crateSource{Kind: "git", URL: parseCrateSource("git+file:///var/tmp/tend-cargo").URL, Rev: c1}, Version: "1.0.0"}, true,
			"install --root /r --locked --git file:///var/tmp/tend-cargo --rev " + c1 + " hw@1.0.0"},
		{cargoBuild{Source: parseCrateSource("path+file:///var/tmp/tend%20cargo")}, true, "install --root /r --locked --path /var/tmp/tend cargo hw"},
		{cargoBuild{Source: cratesIOSource, Version: "0.1.0", Bins: []string{"a", "b"}, Force: true}, true, "install --root /r --locked --bin a --bin b --force hw@0.1.0"},
	} {
		if got := strings.Join(c.b.args("hw", "/r", c.locked), " "); got != c.want {
			t.Errorf("args(%+v) =\n%q, want\n%q", c.b, got, c.want)
		}
	}
}

// The same install once more: the executables it has, by force; all of a
// directory's, never by force.
func TestCargoBuildAgain(t *testing.T) {
	for id, want := range map[string]string{
		"registry+https://github.com/rust-lang/crates.io-index": "install --root /r --locked --bin a --force hw@1.0.0",
		"git+file:///r.git?tag=v1#0123":                         "install --root /r --locked --git file:///r.git --tag v1 --bin a --force hw@1.0.0",
		"path+file:///src":                                      "install --root /r --locked --path /src hw@1.0.0",
	} {
		cur := cargoRecord{Version: "1.0.0", SourceID: id, Bins: []string{"a"}}
		b, _ := recordBuild(cur)
		if got := strings.Join(b.again(&cur).args("hw", "/r", true), " "); got != want {
			t.Errorf("%s: args =\n%q, want\n%q", id, got, want)
		}
	}
}

// cargo records an example it installed like any executable, and takes it
// as an --example only.
func TestCargoBuildExamples(t *testing.T) {
	home := realTempDir(t)
	goFakeUser(t, goCurrentUser(t), home)
	sc := cargoUserScope(home)
	sc.Owner.Name = goCurrentUser(t)
	tools := t.TempDir()
	log := fakeTool(t, tools, "cargo", `case "$*" in
*"--bin e1"*) echo 'error: no bin target named `+"`e1`"+`' >&2; exit 101 ;;
*"--bin e2"*) echo 'error: no bin target named `+"`e2` in `x` package"+`' >&2; exit 101 ;;
*"--bin gone"*) echo 'error: no bin target named `+"`gone`"+`' >&2; exit 101 ;;
*"--example gone"*) echo 'error: no example target named `+"`gone`"+`' >&2; exit 101 ;;
esac`)
	c := &resource.Ctx{Context: context.Background()}
	src := crateSource{Kind: "git", URL: &url.URL{Scheme: "file", Path: "/r"}}
	b := cargoBuild{Source: src, Bins: []string{"a", "e1", "e2"}, Force: true}
	if err := b.run(c, sc, tools+"/cargo", "x", true); err != nil {
		t.Fatal(err)
	}
	runs := readLines(t, log)
	if last := runs[len(runs)-1]; len(runs) != 3 || !strings.HasSuffix(last, " --bin a --example e1 --example e2 --force x") {
		t.Errorf("cargo ran %q", runs)
	}
	b.Bins = []string{"a", "gone"}
	if err := b.run(c, sc, tools+"/cargo", "x", true); err == nil || !strings.Contains(err.Error(), "no bin target named `gone`") {
		t.Errorf("an executable the crate has no more: %v", err)
	}
}

func TestCargoConverge(t *testing.T) {
	const c1 = "6085049b3a05c10a6506acbd6c44161931109099"
	const c2 = "c9f75243fbc75f8ce5fde7728c7b9d3a8cc275ef"
	no := false
	registry := cargoRecord{Version: "0.1.0", SourceID: "registry+https://github.com/rust-lang/crates.io-index"}
	sparse := cargoRecord{Version: "0.1.0", SourceID: "sparse+https://index.crates.io/", Features: []string{"a"}}
	other := cargoRecord{Version: "0.1.0", SourceID: "registry+https://my.reg/index"}
	repo := cargoRecord{Version: "1.0.0", SourceID: "git+file:///var/tmp/tend-cargo/?tag=v1.0.0#" + c1}
	elsewhere := cargoRecord{Version: "1.0.0", SourceID: "git+file:///var/tmp/other#" + c1}
	path := cargoRecord{Version: "1.0.0", SourceID: "path+file:///var/tmp/tend%20cargo"}
	allFeatures := cargoRecord{Version: "1.0.0", SourceID: "git+file:///var/tmp/tend-cargo/?tag=v1.0.0#" + c1, AllFeatures: true}
	someBins := cargoRecord{Version: "0.1.0", SourceID: "registry+https://github.com/rust-lang/crates.io-index", Bins: []string{"a"}}
	for _, c := range []struct {
		name string
		s    CargoPackageSpec
		cur  *cargoRecord
		// settle shows these of current as desired, as ignore_changes does.
		settle []string
		want   string
		expect cargoObserved
	}{
		{name: "new", s: CargoPackageSpec{Name: "hw"},
			want: "install --root /r --locked hw", expect: cargoObserved{Source: "crates.io", DefaultFeatures: true}},
		{name: "new, from a directory", s: CargoPackageSpec{Name: "hw", Path: "/var/tmp/tend cargo", Version: "2.0.0", Locked: &no, DefaultFeatures: &no, Features: []string{"a", "b/c"}},
			want:   "install --root /r --no-default-features --features a,b/c --path /var/tmp/tend cargo hw@2.0.0",
			expect: cargoObserved{Version: "2.0.0", Source: "path /var/tmp/tend cargo", Features: []string{"a", "b/c"}}},
		{name: "another version", s: CargoPackageSpec{Name: "hw", Version: "0.1.1"}, cur: &registry,
			want: "install --root /r --locked hw@0.1.1", expect: cargoObserved{Version: "0.1.1", Source: "crates.io", DefaultFeatures: true}},
		// A bare name would upgrade it.
		{name: "a repair keeps the version", s: CargoPackageSpec{Name: "hw"}, cur: &registry,
			want: "install --root /r --locked hw@0.1.0", expect: cargoObserved{Source: "crates.io", DefaultFeatures: true}},
		{name: "features keep the version", s: CargoPackageSpec{Name: "hw"}, cur: &sparse,
			want: "install --root /r --locked hw@0.1.0", expect: cargoObserved{Source: "crates.io", DefaultFeatures: true}},
		{name: "an ignored version stays", s: CargoPackageSpec{Name: "hw", Version: "0.2.0", Features: []string{"x"}}, cur: &registry, settle: []string{"version"},
			want: "install --root /r --locked --features x hw@0.1.0", expect: cargoObserved{Version: "0.1.0", Source: "crates.io", Features: []string{"x"}, DefaultFeatures: true}},
		{name: "ignored features stay", s: CargoPackageSpec{Name: "hw", Version: "0.2.0", DefaultFeatures: &no}, cur: &sparse, settle: []string{"features"},
			want:   "install --root /r --locked --no-default-features --features a hw@0.2.0",
			expect: cargoObserved{Version: "0.2.0", Source: "crates.io", Features: []string{"a"}}},
		{name: "from crates.io, out of another registry", s: CargoPackageSpec{Name: "hw"}, cur: &other,
			want: "install --root /r --locked hw", expect: cargoObserved{Source: "crates.io", DefaultFeatures: true}},
		{name: "to a tag", s: CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo", Tag: "v2.0.0"}, cur: &repo,
			want: "install --root /r --locked --git file:///var/tmp/tend-cargo --tag v2.0.0 t", expect: cargoObserved{Source: "git file:///var/tmp/tend-cargo tag v2.0.0", DefaultFeatures: true}},
		{name: "to a rev", s: CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo", Rev: c2}, cur: &repo,
			want: "install --root /r --locked --git file:///var/tmp/tend-cargo --rev " + c2 + " t", expect: cargoObserved{Source: "git file:///var/tmp/tend-cargo rev " + c2, DefaultFeatures: true}},
		// The same repository without tag or rev keeps its commit, however
		// the URL is written.
		{name: "the same repository", s: CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo.git", Features: []string{"extra"}}, cur: &repo,
			want:   "install --root /r --locked --features extra --git file:///var/tmp/tend-cargo/ --rev " + c1 + " t",
			expect: cargoObserved{Source: "git file:///var/tmp/tend-cargo", Features: []string{"extra"}, DefaultFeatures: true}},
		{name: "the same tag", s: CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo", Tag: "v1.0.0", DefaultFeatures: &no}, cur: &repo,
			want:   "install --root /r --locked --no-default-features --git file:///var/tmp/tend-cargo/ --tag v1.0.0 t",
			expect: cargoObserved{Source: "git file:///var/tmp/tend-cargo tag v1.0.0"}},
		{name: "the same commit, by rev", s: CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo", Rev: c1, Version: "1.0.0", DefaultFeatures: &no}, cur: &repo,
			want:   "install --root /r --locked --no-default-features --git file:///var/tmp/tend-cargo/ --rev " + c1 + " t",
			expect: cargoObserved{Version: "1.0.0", Source: "git file:///var/tmp/tend-cargo rev " + c1}},
		{name: "another version of the repository", s: CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo", Version: "2.0.0"}, cur: &repo,
			want: "install --root /r --locked --git file:///var/tmp/tend-cargo/ t@2.0.0", expect: cargoObserved{Version: "2.0.0", Source: "git file:///var/tmp/tend-cargo", DefaultFeatures: true}},
		{name: "another repository", s: CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo"}, cur: &elsewhere,
			want: "install --root /r --locked --git file:///var/tmp/tend-cargo t", expect: cargoObserved{Source: "git file:///var/tmp/tend-cargo", DefaultFeatures: true}},
		// A build by hand's profile, which s does not manage, goes: tend
		// builds for release.
		{name: "a directory", s: CargoPackageSpec{Name: "t", Path: "/var/tmp/tend cargo", Features: []string{"a"}}, cur: &path,
			want: "install --root /r --locked --features a --path /var/tmp/tend cargo t", expect: cargoObserved{Source: "path /var/tmp/tend cargo", Features: []string{"a"}, DefaultFeatures: true}},
		{name: "a directory, pinned", s: CargoPackageSpec{Name: "t", Path: "/var/tmp/tend cargo", Version: "1.0.0", Features: []string{"a"}}, cur: &path,
			want:   "install --root /r --locked --features a --path /var/tmp/tend cargo t@1.0.0",
			expect: cargoObserved{Version: "1.0.0", Source: "path /var/tmp/tend cargo", Features: []string{"a"}, DefaultFeatures: true}},
		// Every feature on is not "exactly these": not kept through a
		// rebuild, unless ignore_changes keeps it.
		{name: "all features, another tag", s: CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo", Tag: "v2.0.0"}, cur: &allFeatures,
			want: "install --root /r --locked --git file:///var/tmp/tend-cargo --tag v2.0.0 t", expect: cargoObserved{Source: "git file:///var/tmp/tend-cargo tag v2.0.0", DefaultFeatures: true}},
		{name: "all features alone", s: CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo", Tag: "v1.0.0"}, cur: &allFeatures,
			want: "install --root /r --locked --git file:///var/tmp/tend-cargo/ --tag v1.0.0 t", expect: cargoObserved{Source: "git file:///var/tmp/tend-cargo tag v1.0.0", DefaultFeatures: true}},
		{name: "all features, ignored", s: CargoPackageSpec{Name: "t", Git: "file:///var/tmp/tend-cargo", Tag: "v1.0.0", Features: []string{"x"}}, cur: &allFeatures, settle: []string{"all_features"},
			want:   "install --root /r --locked --all-features --features x --git file:///var/tmp/tend-cargo/ --tag v1.0.0 t",
			expect: cargoObserved{Source: "git file:///var/tmp/tend-cargo tag v1.0.0", Features: []string{"x"}, DefaultFeatures: true, AllFeatures: true}},
		// Built with some of its executables (--bin): a change builds them all.
		{name: "some executables", s: CargoPackageSpec{Name: "hw", Features: []string{"x"}}, cur: &someBins,
			want: "install --root /r --locked --features x hw@0.1.0", expect: cargoObserved{Source: "crates.io", Features: []string{"x"}, DefaultFeatures: true}},
		// Build metadata: cargo matches 0.1.1+meta with 0.1.1, and records
		// what it installed.
		{name: "build metadata", s: CargoPackageSpec{Name: "hw", Version: "0.1.1+meta"}, cur: &registry,
			want: "install --root /r --locked hw@0.1.1+meta", expect: cargoObserved{Version: "0.1.1", Source: "crates.io", DefaultFeatures: true}},
	} {
		s := cargoSpec(t, c.s)
		current := cargoObserved{}
		if c.cur != nil {
			current = c.cur.observe(s)
		}
		want, _ := cargoImpl{}.Desired(nil, s)
		for _, attr := range c.settle {
			switch attr {
			case "version":
				current.Version = want.Version
			case "features":
				current.Features = want.Features
			case "all_features":
				current.AllFeatures = want.AllFeatures
			}
		}
		b, expect := cargoConverge(s, current, c.cur)
		if got := strings.Join(b.args(s.Name, "/r", *s.Locked), " "); got != c.want {
			t.Errorf("%s: args =\n%q, want\n%q", c.name, got, c.want)
		}
		if !reflect.DeepEqual(expect, c.expect) {
			t.Errorf("%s: expect = %+v, want %+v", c.name, expect, c.expect)
		}
	}
}

// cargoProgram writes a file that starts as an executable cargo builds on
// this system does.
func cargoProgram(t *testing.T, path string) {
	t.Helper()
	magic := "\x7fELF\x02\x01"
	if runtime.GOOS == "darwin" {
		magic = "\xcf\xfa\xed\xfe\x0c\x00"
	}
	if err := os.WriteFile(path, []byte(magic), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestCargoProblems(t *testing.T) {
	home := realTempDir(t)
	for _, sc := range []scope{cargoUserScope(home), rootScope(home)} {
		if err := os.MkdirAll(filepath.Join(sc.Bin, "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		cargoProgram(t, filepath.Join(sc.Bin, "a"))
		for name, content := range map[string]string{"script": "#!/bin/sh\necho mine\n", "short": "x", "empty": ""} {
			if err := os.WriteFile(filepath.Join(sc.Bin, name), []byte(content), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		// A link is not cargo's, even to an executable of its own.
		for name, target := range map[string]string{"dangling": "/nonexistent", "link": "a"} {
			if err := os.Symlink(target, filepath.Join(sc.Bin, name)); err != nil {
				t.Fatal(err)
			}
		}
		got, err := cargoProblems(sc, "x", []string{"short", "script", "none", "link", "empty", "dir", "dangling", "a"})
		var want []string
		for _, p := range []string{"dangling is not x's executable", "dir is not x's executable", "empty is missing", "link is not x's executable", "none is missing", "script is not x's executable", "short is not x's executable"} {
			want = append(want, sc.Bin+"/"+p)
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("cargoProblems =\n%q, %v, want\n%q", got, err, want)
		}
		if got, err := cargoProblems(sc, "x", []string{"a"}); err != nil || got != nil {
			t.Errorf("cargoProblems = %q, %v, want none", got, err)
		}
		if err := cargoRefuse(sc, "x", cargoRecord{Bins: []string{"a", "none", "script"}}); err == nil || err.Error() != sc.Bin+"/script is not x's executable: cargo would overwrite it, so move it elsewhere first" {
			t.Errorf("cargoRefuse = %v", err)
		}
		if err := cargoRefuse(sc, "x", cargoRecord{Bins: []string{"a", "none"}}); err != nil {
			t.Errorf("cargoRefuse = %v, want nil", err)
		}
	}
	// A missing bin directory, or a file in its place.
	file := realTempDir(t)
	if err := os.Mkdir(filepath.Join(file, ".local"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(file, ".local", "bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, home := range []string{realTempDir(t), file} {
		sc := cargoUserScope(home)
		got, err := cargoProblems(sc, "x", []string{"x"})
		if want := []string{sc.Bin + "/x is missing"}; err != nil || !slices.Equal(got, want) {
			t.Errorf("cargoProblems(%s) = %q, %v, want %q", sc.Bin, got, err, want)
		}
	}
}

// cargo uninstall, which stops at a missing executable, finds a file for
// each, and what it did not build is back when it is done, or fails. So is
// what a killed run left aside. ~/.local/bin may be a link in the home.
func TestCargoUninstall(t *testing.T) {
	home := realTempDir(t)
	goFakeUser(t, goCurrentUser(t), home)
	sc := cargoUserScope(home)
	sc.Owner.Name = goCurrentUser(t)
	tools := t.TempDir()
	fakeTool(t, tools, "cargo", `cd `+sc.Bin+` && for b in a script gone killed; do test -f $b || exit 101; grep -q mine $b && exit 102; done
test ! -e `+tools+`/fail || exit 1
rm a script gone killed`)
	c := &resource.Ctx{Context: context.Background()}
	for _, dir := range []string{home + "/bin", sc.Prefix} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(home+"/bin", sc.Bin); err != nil {
		t.Fatal(err)
	}
	for _, fail := range []bool{true, false} {
		os.Remove(tools + "/fail")
		if fail {
			npmWriteFile(t, tools+"/fail", "")
		}
		cargoProgram(t, sc.Bin+"/a")
		npmWriteFile(t, sc.Bin+"/script", "mine")
		npmWriteFile(t, sc.Bin+"/killed", "")
		npmWriteFile(t, sc.Bin+"/.tend-kept-killed", "mine too")
		err := cargoUninstall(c, sc, filepath.Join(tools, "cargo"), "x", []string{"a", "script", "gone", "killed"})
		if (err != nil) != fail || err != nil && !strings.Contains(err.Error(), "exit status 1") {
			t.Errorf("cargoUninstall: %v, want an error: %v", err, fail)
		}
		for name, want := range map[string]string{"script": "mine", "killed": "mine too"} {
			if b, err := os.ReadFile(filepath.Join(sc.Bin, name)); string(b) != want {
				t.Errorf("%s: %q, %v, want %q", name, b, err, want)
			}
			if exists(filepath.Join(sc.Bin, keptPrefix+name)) {
				t.Errorf("%s left aside", name)
			}
		}
		if exists(sc.Bin+"/a") != fail {
			t.Errorf("a there: %v", !fail)
		}
	}

	// Killed once cargo had dropped its record: removal still puts it back.
	os.Remove(sc.Bin + "/script")
	npmWriteFile(t, sc.Bin+"/.tend-kept-script", "mine")
	s := cargoSpec(t, CargoPackageSpec{Name: "x", User: sc.Owner.Name})
	if err := (cargoImpl{}).Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(sc.Bin + "/script"); string(b) != "mine" {
		t.Errorf("after cargo dropped its record: %q, %v", b, err)
	}

	// One that waits is never overwritten by another.
	npmWriteFile(t, sc.Bin+"/.tend-kept-script", "old")
	if err := cargoUninstall(c, sc, filepath.Join(tools, "cargo"), "x", []string{"script"}); err == nil || !strings.Contains(err.Error(), "move one of them elsewhere first") {
		t.Errorf("a program aside and another at its name: %v", err)
	}
	for name, want := range map[string]string{"script": "mine", ".tend-kept-script": "old"} {
		if b, err := os.ReadFile(filepath.Join(sc.Bin, name)); string(b) != want {
			t.Errorf("%s: %q, %v, want %q", name, b, err, want)
		}
	}
}

// cargo installs and records 0.1.1 for helloworld-yliu@0.1.1+meta (checked,
// cargo 1.75 and 1.100), and 0.16.2+1.7.2 for x@0.16.2 when that is what
// was published: build metadata is compared as cargo compares it, ignored.
func TestCargoVersionMetadata(t *testing.T) {
	const crates = "registry+https://github.com/rust-lang/crates.io-index"
	for _, c := range []struct {
		spec, recorded string
		same           bool
	}{
		{"0.1.1+meta", "0.1.1", true},
		{"0.16.2", "0.16.2+1.7.2", true},
		{"0.16.2+1.7.2", "0.16.2+1.7.2", true},
		{"1.0.0-rc.1+b5", "1.0.0-rc.1", true},
		{"0.1.1+meta", "0.1.0", false},
		{"1.0.0-rc.1", "1.0.0", false},
	} {
		s := cargoSpec(t, CargoPackageSpec{Name: "hw", Version: c.spec})
		want, _ := cargoImpl{}.Desired(nil, s)
		got := cargoRecord{Version: c.recorded, SourceID: crates}.observe(s)
		if err := cargoMismatch("hw", got, want); (err == nil) != c.same {
			t.Errorf("version %q, recorded %q: %v", c.spec, c.recorded, err)
		}
	}
}

func TestCargoMismatch(t *testing.T) {
	want := cargoObserved{Version: "1.0.0", Source: "crates.io", Features: []string{"a"}, DefaultFeatures: true}
	const key = "x 1.0.0 (registry+https://github.com/rust-lang/crates.io-index)"
	for _, c := range []struct {
		got  cargoObserved
		want string
	}{
		{want, ""},
		{cargoObserved{Version: "0.9.0", Source: "crates.io", Features: []string{"a"}, DefaultFeatures: true}, `cargo installed ` + key + `, but version is "0.9.0", not "1.0.0"`},
		{cargoObserved{Version: "1.0.0", Source: "path /x", Features: []string{"a"}, DefaultFeatures: true}, `cargo installed ` + key + `, but source is "path /x", not "crates.io"`},
		{cargoObserved{Version: "1.0.0", Source: "crates.io", DefaultFeatures: true}, `cargo installed ` + key + `, but features is [], not ["a"]`},
		{cargoObserved{Version: "1.0.0", Source: "crates.io", Features: []string{"a"}}, `cargo installed ` + key + `, but default_features is false, not true`},
		{cargoObserved{Version: "1.0.0", Source: "crates.io", Features: []string{"a"}, DefaultFeatures: true, AllFeatures: true}, `cargo installed ` + key + `, but all_features is true, not false`},
		{cargoObserved{Version: "1.0.0", Source: "crates.io", Features: []string{"a"}, DefaultFeatures: true, Problems: []string{"/b/x is missing", "/b/y is missing"}},
			`cargo installed ` + key + `, but /b/x is missing; /b/y is missing`},
	} {
		err := cargoMismatch(key, c.got, want)
		if (err == nil) != (c.want == "") || err != nil && err.Error() != c.want {
			t.Errorf("cargoMismatch(%+v) = %v, want %q", c.got, err, c.want)
		}
	}
}

func TestCargoLockfileHint(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	_, cause := c.Exec("sh", "-c", `printf 'error: failed to parse lock file at: /root/.cargo/registry/src/x/Cargo.lock\n\nCaused by:\n  lock file version 4 requires -Znext-lockfile-bump'; exit 101`)
	err := cargoError("/usr/bin/cargo", cause)
	const hint = "/usr/bin/cargo is too old for this crate's Cargo.lock (it needs cargo 1.78 or later): link a newer cargo into /usr/local/bin with a symlink resource, such as Ubuntu's /usr/bin/cargo-1.91, with its rustc-1.91 as /usr/local/bin/rustc, or use rustup\n"
	if !errors.Is(err, cause) || err.Error() != hint+cause.Error() {
		t.Errorf("cargoError = %v", err)
	}
	other := errors.New("cargo: exit status 101\nerror: could not find `x` in registry `crates-io`")
	if err := cargoError("/usr/bin/cargo", other); err != other {
		t.Errorf("cargoError = %v, want it unchanged", err)
	}
}

// testAccount is the current user with home as their home.
func testAccount(home string) account {
	return account{Name: "dev", Home: home, UID: os.Getuid(), GID: os.Getgid()}
}

func TestCargoBuildDir(t *testing.T) {
	home := t.TempDir()
	a := cargoUserScope(home)
	dir, remove, err := cargoBuildDir(a)
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(home, ".cargo", "tend-build") {
		t.Errorf("dir %s", dir)
	}
	for p, mode := range map[string]os.FileMode{filepath.Join(home, ".cargo"): 0o755, dir: 0o700} {
		if fi, err := os.Lstat(p); err != nil || !fi.IsDir() || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, %v", p, fi.Mode(), err)
		}
	}
	// The build leaves files; remove takes them all, and ~/.cargo stays.
	if err := os.MkdirAll(filepath.Join(dir, "release", "deps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(dir, "release", "etc")); err != nil {
		t.Fatal(err)
	}
	// Killed before that, a build leaves it to the next one, which starts
	// afresh.
	dir, remove, err = cargoBuildDir(a)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("a killed build's files: %v, %v", entries, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := remove(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Join(home, ".cargo")); err != nil || len(entries) != 0 {
		t.Errorf("~/.cargo: %v, %v", entries, err)
	}

	// ~/.cargo a file, or a link out of the home: nothing made.
	file := t.TempDir()
	if err := os.WriteFile(filepath.Join(file, ".cargo"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cargoBuildDir(cargoUserScope(file)); err == nil {
		t.Error("~/.cargo a file: no error")
	}
	linked, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(linked, ".cargo")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cargoBuildDir(cargoUserScope(linked)); err == nil {
		t.Error("~/.cargo a link out of the home: no error")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("made outside the home: %v", entries)
	}
	missing := filepath.Join(home, "missing")
	if _, _, err := cargoBuildDir(cargoUserScope(missing)); err == nil || err.Error() != "home directory "+missing+" of dev does not exist: create it first, with a directory resource in depends_on" {
		t.Errorf("missing home: %v", err)
	}

	// Every user's: root's ~/.cargo may link anywhere, as cargo follows it
	// (only root makes links in /root).
	dir, remove, err = cargoBuildDir(rootScope(linked))
	if err != nil {
		t.Fatalf("root's ~/.cargo a link: %v", err)
	}
	if filepath.Dir(dir) != filepath.Join(linked, ".cargo") {
		t.Errorf("dir %s", dir)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 || entries[0].Name() != "tend-build" {
		t.Errorf("in the link's target: %v", entries)
	}
	if err := remove(); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("left: %v", entries)
	}
	// Made when missing, as a user's.
	fresh := t.TempDir()
	dir, remove, err = cargoBuildDir(rootScope(fresh))
	if err != nil || filepath.Dir(dir) != filepath.Join(fresh, ".cargo") {
		t.Fatalf("dir %s: %v", dir, err)
	}
	remove()
}

// cargoUserScope is the scope of the user dev whose home is home, run by
// the current user.
func cargoUserScope(home string) scope {
	return scope{User: "dev", Owner: testAccount(home), Prefix: filepath.Join(home, ".local"), Bin: filepath.Join(home, ".local", "bin")}
}

// rootScope is everyUser with home for /root and home/local for
// /usr/local, run by the current user.
func rootScope(home string) scope {
	local := filepath.Join(home, "local")
	return scope{Owner: testAccount(home), Prefix: local, Bin: filepath.Join(local, "bin")}
}

func TestCargoPlaceholders(t *testing.T) {
	place := func(sc scope, bins ...string) error {
		b, err := cargoBin(sc)
		if err != nil {
			return err
		}
		defer b.Close()
		return cargoPlaceholders(b, sc.Owner, bins)
	}
	home := realTempDir(t)
	sc := cargoUserScope(home)
	if err := os.MkdirAll(sc.Prefix, 0o755); err != nil {
		t.Fatal(err)
	}
	// ~/.local/bin is missing: it comes back, with the executables.
	if err := place(sc, "a", "b"); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"a", "b"} {
		if fi, err := os.Lstat(filepath.Join(sc.Bin, b)); err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
			t.Errorf("%s: %v", b, err)
		}
	}
	// What is there stays as it is.
	if err := os.WriteFile(filepath.Join(sc.Bin, "a"), []byte("real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := place(sc, "a", "b"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(sc.Bin, "a")); err != nil || string(b) != "real" {
		t.Errorf("a: %q, %v", b, err)
	}

	// ~/.local/bin a link out of the home: nothing made there.
	linked, outside := realTempDir(t), realTempDir(t)
	sc = cargoUserScope(linked)
	if err := os.MkdirAll(sc.Prefix, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, sc.Bin); err != nil {
		t.Fatal(err)
	}
	if err := place(sc, "x"); err == nil {
		t.Error("a link out of the home: no error")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("made outside the home: %v", entries)
	}

	// ~/.local/bin a file: an error.
	os.Remove(sc.Bin)
	npmWriteFile(t, sc.Bin, "")
	if err := place(sc, "x"); err == nil {
		t.Error("a file: no error")
	}

	// Every user's /usr/local/bin may link anywhere: root's.
	sc = rootScope(linked)
	if err := os.MkdirAll(sc.Prefix, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, sc.Bin); err != nil {
		t.Fatal(err)
	}
	if err := place(sc, "x"); err != nil {
		t.Errorf("every user's bin a link: %v", err)
	}
	if !exists(filepath.Join(outside, "x")) {
		t.Error("x not made in the link's target")
	}
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func TestReadCrate(t *testing.T) {
	home := t.TempDir()
	sc := cargoUserScope(home)
	if installs, err := readCrate(sc, "tend-cargo-git"); installs != nil || err != nil {
		t.Errorf("no ~/.local: %+v, %v", installs, err)
	}
	if err := os.MkdirAll(sc.Prefix, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sc.Prefix, cratesFile), []byte(crates175), 0o644); err != nil {
		t.Fatal(err)
	}
	installs, err := readCrate(sc, "tend-cargo-git")
	if err != nil || len(installs) != 1 || installs[0].Version != "1.0.0" || !slices.Equal(installs[0].Bins, []string{"tct", "tct2"}) {
		t.Errorf("readCrate = %+v, %v", installs, err)
	}
	if installs, err := readCrate(sc, "other"); installs != nil || err != nil {
		t.Errorf("another crate: %+v, %v", installs, err)
	}

	// Read as Read sees it, under a spec.
	s := cargoSpec(t, CargoPackageSpec{Name: "tend-cargo-git", User: "dev", Git: "file:///var/tmp/tend-cargo", Tag: "v1.0.0", Version: "1.0.0"})
	o, err := cargoObserve(sc, s, installs[0], nil)
	want := cargoObserved{Version: "1.0.0", Source: "git file:///var/tmp/tend-cargo tag v1.0.0", Features: []string{"base", "extra"},
		Problems: []string{sc.Bin + "/tct is missing", sc.Bin + "/tct2 is missing"}}
	if err != nil || !reflect.DeepEqual(o, want) {
		t.Errorf("observed %+v, %v, want %+v", o, err, want)
	}

	// Two installs of a crate: the one the spec asks for, and the other as
	// a problem.
	twice := `{"installs":{"x 3.0.0 (git+file:///r?tag=v3.0.0#b)":{"bins":["x3"]},"x 1.0.0 (git+file:///r?tag=v1.0.0#a)":{"bins":["x","x2"]}}}`
	if err := os.MkdirAll(sc.Bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"x", "x2", "x3"} {
		cargoProgram(t, filepath.Join(sc.Bin, b))
	}
	if err := os.WriteFile(filepath.Join(sc.Prefix, cratesFile), []byte(twice), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tag  string
		want cargoObserved
	}{
		{"v3.0.0", cargoObserved{Source: "git file:///r tag v3.0.0", DefaultFeatures: true, Problems: []string{"x 1.0.0 (git+file:///r?tag=v1.0.0#a) is installed too"}}},
		{"v1.0.0", cargoObserved{Source: "git file:///r tag v1.0.0", DefaultFeatures: true, Problems: []string{"x 3.0.0 (git+file:///r?tag=v3.0.0#b) is installed too"}}},
	} {
		s := cargoSpec(t, CargoPackageSpec{Name: "x", User: "dev", Git: "file:///r", Tag: c.tag})
		want, _ := cargoImpl{}.Desired(nil, s)
		in, others, ok, err := cargoRead(sc, s, want)
		if err != nil || !ok {
			t.Fatalf("cargoRead: %v, %v", ok, err)
		}
		if o, err := cargoObserve(sc, s, in, others); err != nil || !reflect.DeepEqual(o, c.want) {
			t.Errorf("tag %s: observed %+v, %v, want %+v", c.tag, o, err, c.want)
		}
	}

	// The tracker through a link out of the home is refused.
	linked, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, cratesFile), []byte(crates175), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(linked, ".local")); err != nil {
		t.Fatal(err)
	}
	if _, err := readCrate(cargoUserScope(linked), "tend-cargo-git"); err == nil || !strings.Contains(err.Error(), "leads outside") {
		t.Errorf("a link out of the home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sc.Prefix, cratesFile), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readCrate(sc, "x"); err == nil || !strings.HasPrefix(err.Error(), filepath.Join(sc.Prefix, cratesFile)+": ") {
		t.Errorf("a broken tracker: %v", err)
	}
}

func TestCompiledProgram(t *testing.T) {
	const elf, macho, script = "\x7fELF", "\xcf\xfa\xed\xfe", "#!/b"
	for _, tc := range []struct {
		goos, magic string
		want        bool
	}{
		{"linux", elf, true}, {"linux", macho, false}, {"linux", script, false},
		{"darwin", macho, true}, {"darwin", elf, false}, {"darwin", script, false},
	} {
		if got := compiledProgram(tc.goos, []byte(tc.magic)); got != tc.want {
			t.Errorf("compiledProgram(%s, %q) = %v", tc.goos, tc.magic, got)
		}
	}
}
