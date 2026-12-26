package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The test binary is also the doctl that the tests find on PATH: it keeps the
// account in the file $FAKE_ACCOUNT.
func TestMain(m *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "doctl":
		fakeDoctl(os.Args[1:])
		return
	case "ssh":
		fakeSSH(os.Args[1:])
		return
	}
	if os.Getenv("TEND_E2E_RUN") != "" {
		fakeTest(os.Args[1:])
		return
	}
	os.Exit(m.Run())
}

func fakeDoctl(args []string) {
	file := os.Getenv("FAKE_ACCOUNT")
	if lock, err := claim(filepath.Dir(file), true); err == nil {
		defer lock.Close()
	}
	var account []droplet
	data, _ := os.ReadFile(file)
	if err := json.Unmarshal(data, &account); err != nil {
		panic(err)
	}
	flags, words := map[string]string{}, []string{}
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--force", strings.Contains(args[i], "="):
		case strings.HasPrefix(args[i], "-"):
			flags[strings.TrimLeft(args[i], "-")] = args[i+1]
			i++
		default:
			words = append(words, args[i])
		}
	}
	tagged := func(d droplet) bool {
		// A real doctl that is given no tag lists them all.
		tag := flags["tag-name"]
		return tag == "" || os.Getenv("FAKE_CARELESS") != "" || slices.Contains(d.Tags, tag)
	}
	fail := func(text string) {
		fmt.Printf(`{"errors":[{"detail":%q}]}`+"\n", text)
		os.Exit(1)
	}
	switch strings.Join(words[1:3], " ") {
	case "droplet list":
		json.NewEncoder(os.Stdout).Encode(slices.DeleteFunc(account, func(d droplet) bool { return !tagged(d) }))
		return
	case "droplet create":
		if limit, err := strconv.Atoi(os.Getenv("FAKE_LIMIT")); err == nil && len(account) >= limit {
			fail("creating this/these droplet(s) will exceed your droplet limit")
		}
		const refused = "POST https://api.digitalocean.com/v2/droplets: 422 (request \"1\") "
		if flags["size"] == os.Getenv("FAKE_SOLD_OUT") {
			fail(refused + "Size is not available in this region.")
		}
		if flags["image"] == "debian-99-x64" {
			fail(refused + "You specified an invalid image for Droplet creation.")
		}
		d := droplet{ID: 1000 + len(account), Name: words[3], Tags: strings.Split(flags["tag-names"], ","), Created: time.Now()}
		d.Image.Slug = flags["image"]
		if d.builder() {
			address := fmt.Sprintf("10.0.0.%d", d.ID-1000)
			if err := os.MkdirAll(filepath.Join(os.Getenv("FAKE_BUILDERS"), address), 0o755); err != nil {
				panic(err)
			}
			if os.Getenv("FAKE_BROKEN") != "" { // cloud-init did not make the user
				os.WriteFile(filepath.Join(os.Getenv("FAKE_BUILDERS"), address, "denied"), nil, 0o644)
			}
			d = at(address, d)
		}
		account = append(account, d)
		json.NewEncoder(os.Stdout).Encode([]droplet{d})
	case "droplet delete":
		wait, _ := time.ParseDuration(os.Getenv("FAKE_DELETE_TAKES"))
		time.Sleep(wait)
		if len(words) == 3 && flags["tag-name"] == "" {
			fail("nothing to delete")
		}
		for _, id := range words[3:] {
			i := slices.IndexFunc(account, func(d droplet) bool { return strconv.Itoa(d.ID) == id || d.Name == id })
			if i < 0 {
				fail("404 not found")
			}
			account = slices.Delete(account, i, i+1)
		}
		if tag := flags["tag-name"]; tag != "" {
			account = slices.DeleteFunc(account, func(d droplet) bool { return slices.Contains(d.Tags, tag) })
		}
	default:
		panic("doctl " + strings.Join(args, " "))
	}
	data, _ = json.Marshal(account)
	if err := os.WriteFile(file, data, 0o644); err != nil {
		panic(err)
	}
}

// cacheIn puts the home, and with it the cache, in dir. The cache has a variable
// of its own on Linux alone.
func cacheIn(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
}

// account puts the fake doctl on PATH, with an account that holds others'
// droplets beside ds. The function it returns lists the names there are.
func account(t *testing.T, ds ...droplet) func() []string {
	t.Helper()
	t.Setenv("TEND_E2E_RUN", "") // these tests may run in an e2e run's shell
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(self, filepath.Join(dir, "doctl")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "account.json")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_ACCOUNT", file)
	cacheIn(t, dir)
	old := time.Now().Add(-72 * time.Hour)
	ds = append([]droplet{
		{ID: 1, Name: "rg-e2e-demo", Tags: []string{"rg-e2e"}, Created: old},
		{ID: 2, Name: "tend-wf-builder1", Tags: []string{"tend-sandbox"}, Created: old},
		{ID: 3, Name: "tend-wf-builder2", Tags: []string{"tend-sandbox"}, Created: old},
		{ID: 4, Name: "untagged", Created: old},
		{ID: 5, Name: "close", Tags: []string{"tend-e2e-runner", "tend-e2"}, Created: old},
	}, ds...)
	data, _ := json.Marshal(ds)
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return func() []string {
		t.Helper()
		var now []droplet
		data, err := os.ReadFile(file)
		if err == nil {
			err = json.Unmarshal(data, &now)
		}
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, d := range now {
			names = append(names, d.Name)
		}
		return names
	}
}

var others = []string{"rg-e2e-demo", "tend-wf-builder1", "tend-wf-builder2", "untagged", "close"}

// No command deletes a droplet that this program did not make, whatever it is
// called, however old it is, and even if doctl lists more than it was asked.
func TestOthersDropletsAreSafe(t *testing.T) {
	for _, careless := range []string{"", "1"} {
		t.Setenv("FAKE_CARELESS", careless)
		old := time.Now().Add(-3 * time.Hour)
		names := account(t,
			droplet{ID: 10, Name: "killed-run", Tags: []string{ownTag, runTag("a")}, Created: old},
			droplet{ID: 11, Name: "live-run", Tags: []string{ownTag, runTag("b")}, Created: time.Now()},
			droplet{ID: 12, Name: "mine", Tags: []string{ownTag}, Created: old},
			// One with the name of somebody else's.
			droplet{ID: 13, Name: "tend-wf-builder1", Tags: []string{ownTag, runTag("b")}, Created: time.Now()},
		)
		if err := reap(time.Now()); err != nil {
			t.Fatal(err)
		}
		if got, want := names(), append(slices.Clone(others), "live-run", "mine", "tend-wf-builder1"); !slices.Equal(got, want) {
			t.Fatalf("after reap: %q, want %q", got, want)
		}
		if err := sweep("b"); err != nil {
			t.Fatal(err)
		}
		if got, want := names(), append(slices.Clone(others), "mine"); !slices.Equal(got, want) {
			t.Fatalf("after a run: %q, want %q", got, want)
		}
		for _, name := range others {
			if err := down(name); err == nil {
				t.Errorf("down %s: no error", name)
			}
			if _, found, err := byHand(name); found || err != nil {
				t.Errorf("%s was found: %v", name, err)
			}
		}
		if err := down("mine"); err != nil {
			t.Fatal(err)
		}
		if got := names(); !slices.Equal(got, others) {
			t.Fatalf("after down: %q, want %q", got, others)
		}
		for i, name := range others {
			if err := destroy(droplet{ID: i + 1, Name: name}); err == nil {
				t.Errorf("destroy %s: no error", name)
			}
		}
		if err := sweep(""); err == nil {
			t.Error("sweep without a run: no error")
		}
		// Two runs at once: each deletes its own.
		if got := names(); !slices.Equal(got, others) {
			t.Fatalf("at the end: %q, want %q", got, others)
		}
	}
}

// reap removes the build of a run whose process is gone, and leaves its
// results. A run that is going keeps its build, however old it is.
func TestReapRemovesTheBuildsOfDeadRuns(t *testing.T) {
	account(t)
	exists := func(elem ...string) bool {
		dir, err := cacheDir("runs")
		if err != nil {
			t.Fatal(err)
		}
		_, err = os.Stat(filepath.Join(append([]string{dir}, elem...)...))
		return err == nil
	}
	for _, run := range []string{"killed", "live"} {
		bin, err := cacheDir("runs", run, "bin")
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(bin)
		if err := os.WriteFile(filepath.Join(dir, "results.jsonl"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-5 * time.Hour)
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		if run == "live" {
			f, err := claim(dir, true)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
		}
	}
	if err := reap(time.Now()); err != nil {
		t.Fatal(err)
	}
	if exists("killed", "bin") || !exists("killed", "results.jsonl") || !exists("live", "bin") {
		t.Errorf("killed run: build %t, results %t; live run: build %t",
			exists("killed", "bin"), exists("killed", "results.jsonl"), exists("live", "bin"))
	}
}

// Droplets cost money: a cache that cannot be read does not keep them.
func TestReapDeletesDropletsWithoutACache(t *testing.T) {
	names := account(t, droplet{ID: 10, Name: "killed-run", Tags: []string{ownTag, runTag("a")}, Created: time.Now().Add(-3 * time.Hour)})
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cacheIn(t, file)
	if err := reap(time.Now()); err == nil {
		t.Error("no error for a cache that is a file")
	}
	if got := names(); !slices.Equal(got, others) {
		t.Errorf("after reap: %q, want %q", got, others)
	}
}

func TestCreate(t *testing.T) {
	names := account(t)
	t.Setenv("FAKE_SOLD_OUT", sizes[0])
	d, err := create("run-debian-13-1", "debian-13", runTag("run"), "key", "data", sizes)
	if err != nil {
		t.Fatal(err)
	}
	if !d.own() || !d.ofRun() || d.Image.Slug != "debian-13-x64" {
		t.Errorf("made %+v", d)
	}
	if d, err = create("by-hand", "fedora-45", "", "key", "data", sizes); err != nil || !d.own() || d.ofRun() {
		t.Errorf("made %+v, %v", d, err)
	}
	if got := names(); len(got) != len(others)+2 {
		t.Errorf("there are %q", got)
	}
	if _, err := create("typo", "debian-99", runTag("run"), "key", "data", sizes); !errors.Is(err, errRefused) {
		t.Errorf("an image that does not exist: %v", err)
	}
	t.Setenv("FAKE_LIMIT", "3")
	if _, err := create("more", "debian-13", runTag("run"), "key", "data", sizes); !errors.Is(err, errFull) {
		t.Errorf("in a full account: %v", err)
	}
}

// flakyCancel is what a run printed, without most of the subtests that passed. The
// one that failed is not the last that said something.
const flakyCancel = `waited 1767363 us for slot 2
=== RUN   TestCancel
=== PAUSE TestCancel
=== CONT  TestCancel
=== RUN   TestCancel/fedora-45
=== PAUSE TestCancel/fedora-45
=== CONT  TestCancel/fedora-45
=== RUN   TestCancel/fedora-45/docker/connection_lost
    cancel_test.go:400: docker exec has no connection of its own to lose
=== RUN   TestCancel/fedora-45/ssh/connection_lost
    cancel_test.go:422: it stopped after 10.197633588s
=== RUN   TestCancel/fedora-45/ssh/ctrl-c
=== RUN   TestCancel/fedora-45/ssh/wrong_password
    cancel_test.go:619: sudo on op@172.17.0.4: exit status 1: Sorry, try again.
        
        sudo: no password was provided
        sudo: 1 incorrect password attempt
--- FAIL: TestCancel (0.00s)
    --- FAIL: TestCancel/fedora-45 (267.65s)
        --- SKIP: TestCancel/fedora-45/docker/connection_lost (0.53s)
        --- FAIL: TestCancel/fedora-45/ssh/connection_lost (33.89s)
        --- PASS: TestCancel/fedora-45/ssh/ctrl-c (24.48s)
        --- PASS: TestCancel/fedora-45/ssh/wrong_password (5.37s)
FAIL
`

func TestJudge(t *testing.T) {
	exit := errors.New("exit status 1")
	for _, tc := range []struct {
		name, printed string
		err           error
		how           outcome
		why           string
	}{
		{"passes", "=== RUN   TestX\n=== RUN   TestX/droplet\n    x_test.go:1: a log\n--- PASS: TestX (1.00s)\n    --- PASS: TestX/droplet (1.00s)\nPASS\n", nil, passed, ""},
		{"skips itself", "=== RUN   TestX/droplet\n    x_test.go:9: semanage is there\n--- PASS: TestX (1.00s)\n    --- SKIP: TestX/droplet (1.00s)\nPASS\n", nil, skipped, "semanage is there"},
		{"skips itself in a container", "    x_test.go:9: needs a rhel host\n--- PASS: TestX (0.00s)\n    --- SKIP: TestX/debian-13 (1.00s)\nPASS\n", nil, skipped, "needs a rhel host"},
		{"skips a part", "--- PASS: TestX (1.00s)\n    --- PASS: TestX/droplet (1.00s)\n        --- SKIP: TestX/droplet/a (0.00s)\nPASS\n", nil, passed, ""},
		{"fails", "    x_test.go:3: a log\n    x_test.go:9: wrong\n    e2e_test.go:220: remove fixture: rm: exit 1\n--- FAIL: TestX (1.00s)\n", exit, failed, "wrong; remove fixture: rm: exit 1"},
		{"fails with more lines", "    x_test.go:9: apply: snap: exit status 1\n        error: cannot refresh: Post\n               no such host\n--- FAIL: TestX (1.00s)\n    --- FAIL: TestX/droplet (1.00s)\n", exit, failed, "apply: snap: exit status 1 error: cannot refresh: Post no such host"},
		{"fails in a part", flakyCancel, exit, failed, "it stopped after 10.197633588s"},
		{"fails in a part, and its host says more", "=== RUN   TestX/droplet\n=== RUN   TestX/droplet/a\n    x_test.go:9: wrong\n=== NAME  TestX/droplet\n    x_test.go:3: a log\n    e2e_test.go:220: remove fixture: rm: exit 1\n--- FAIL: TestX (1.00s)\n    --- FAIL: TestX/droplet (1.00s)\n        --- FAIL: TestX/droplet/a (1.00s)\n", exit, failed, "wrong; remove fixture: rm: exit 1"},
		{"fails after its parts", "=== RUN   TestX/droplet\n=== RUN   TestX/droplet/a\n    x_test.go:3: a log\n=== NAME  TestX/droplet\n    x_test.go:9: wrong\n=== RUN   TestX/droplet/b\n    x_test.go:3: a log\n--- FAIL: TestX (1.00s)\n    --- FAIL: TestX/droplet (1.00s)\n        --- PASS: TestX/droplet/a (1.00s)\n        --- PASS: TestX/droplet/b (1.00s)\n", exit, failed, "wrong"},
		{"cannot clean up after its parts", "=== RUN   TestX/droplet\n=== RUN   TestX/droplet/a\n    x_test.go:3: a log\n=== NAME  TestX/droplet\n    e2e_test.go:220: remove fixture: rm: exit 1\n--- FAIL: TestX (1.00s)\n    --- FAIL: TestX/droplet (1.00s)\n        --- PASS: TestX/droplet/a (1.00s)\n", exit, failed, "remove fixture: rm: exit 1"},
		{"fails in a part that says nothing", "=== RUN   TestX/a\n    x_test.go:3: a log\n=== RUN   TestX/b\n--- FAIL: TestX (1.00s)\n    --- PASS: TestX/a (1.00s)\n    --- FAIL: TestX/b (1.00s)\n", exit, failed, exit.Error()},
		{"leaves something", "    e2e_test.go:213: remove what the test applied: no\n--- FAIL: TestX (1.00s)\n", exit, failed, "remove what the test applied: no"},
		{"hangs", "    x_test.go:3: a log\npanic: test timed out after 15m0s\n\trunning tests:\n", exit, failed, "test timed out after 15m0s"},
		{"says nothing", "", exit, failed, "exit status 1"},
		{"is not there", "testing: warning: no tests to run\nPASS\n", nil, failed, "the test did not run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if how, why := judge("TestX", tc.printed, tc.err); how != tc.how || why != tc.why {
				t.Errorf("%s, %q, want %s, %q", how, why, tc.how, tc.why)
			}
		})
	}
}

func TestParseList(t *testing.T) {
	out := "onHosts: TestA family=\"\" droplet=false dropletToo=false docker=false mac=true\nonHosts: TestB family=\"rhel\" droplet=true dropletToo=false docker=false mac=false\n" +
		"onHosts: TestD family=\"\" droplet=false dropletToo=false docker=true mac=false\nonHosts: TestE family=\"\" droplet=false dropletToo=true docker=false mac=false\nPASS\n"
	tests, err := parseList(out, []string{"TestA", "TestB", "TestD", "TestE"})
	if want := []test{{name: "TestA", mac: true}, {name: "TestB", family: "rhel", droplet: true}, {name: "TestD", docker: true}, {name: "TestE", dropletToo: true}}; err != nil || !slices.Equal(tests, want) {
		t.Errorf("%+v, %v", tests, err)
	}
	if _, err := parseList(out, []string{"TestA", "TestB", "TestC"}); err == nil || !strings.Contains(err.Error(), "TestC") {
		t.Errorf("a test that does not answer: %v", err)
	}
}
