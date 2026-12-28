package e2e

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// Public keys made with ssh-keygen; akEd25519's fingerprint is
// SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis.
const (
	akEd25519 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIIcBZLkUtWYH/wAfDxSV4KVs6zaBcYhCyhoZR8isnTnq"
	akECDSA   = "ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBD4GxnD5FsUhip6c2c4NPd+nz272WUh4SPyUiRXs4dIxWNY3BKnJUvwP5elba2e6pLQTIE0gpFFa9xa9LApDCXM="
	akRSA     = "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQCpqZ3rSAnPobCbSis1Ezou4A0Gjsfm7I9VLC3fbWUtZ/coEM/f1z7OoHUvrPOhr7xTs8x995QEFS1fvkW6zam/0isQDQghVB7vBzatzg7uU5VInS+22KWvAewzs0WBOj5kJcCkT01GmEvv/XRLZQlHRbTT3KsLE9g2Mvw7/LJbqU2ngS+nAStsB68tuU7ClklvemMp25qY23y8O5Hn4KUBEwR4HOzaWKHp/4dSXXN6SWHJc1XLm42webaiQ9Y5NuVpPy1ezHxIBTjmWzbljKoSbGwSiLrgbgozccerU7ZXzBxqi6RToA5hOPNaMQP8nun5swd3gWDfUxA4sIfsjqQx"
)

// akKeys is the path of user's authorized_keys.
func akKeys(user string) string { return "/home/" + user + "/.ssh/authorized_keys" }

// akWrite writes content to path, byte for byte, owned by user with mode,
// as a fixture; the directories on the way are made the user's, 0700.
func akWrite(h *host, user, path, content, mode string) {
	h.t.Helper()
	dir := path[:strings.LastIndex(path, "/")]
	h.fixture(fmt.Sprintf("install -d -m 0700 -o %[1]s -g %[1]s %[2]s && echo '%[3]s' | base64 -d > %[4]s && chown %[1]s:%[1]s %[4]s && chmod %[5]s %[4]s",
		user, dir, base64.StdEncoding.EncodeToString([]byte(content)), path, mode), "rm -f "+path)
}

// akSet rewrites path's content in place, as a person editing it would.
func akSet(h *host, path, content string) {
	h.t.Helper()
	h.sh("echo '" + base64.StdEncoding.EncodeToString([]byte(content)) + "' | base64 -d > " + path)
}

// akApplyErr plans and applies g, and returns the apply's error.
func akApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// akDiff is a change's or drift's diff as "attr: old -> new" lines.
func akDiff(d []engine.FieldDiff) string {
	var out []string
	for _, f := range d {
		out = append(out, fmt.Sprintf("%s: %v -> %v", f.Attr, f.Old, f.New))
	}
	return strings.Join(out, "\n")
}

func TestAuthorizedKeyLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.user("tend-ak")
		keys := akKeys("tend-ak")
		cfg := func(attrs string) *graph.Graph {
			return h.graph(`
authorized_key "alice" {
  user = "tend-ak"
  key  = "` + akEd25519 + ` alice@example\n"
  ` + attrs + `
}`)
		}
		content := func(want string) {
			t.Helper()
			if got := h.sh("cat " + keys); got != want {
				t.Fatalf("authorized_keys: %q, want %q", got, want)
			}
		}

		p := h.apply(cfg(`options = ["no-pty"]`))
		if got := summary(p); got != "authorized_key.alice:create" {
			t.Fatalf("got %s", got)
		}
		if id := p.Changes[0].ID; id != "tend-ak: SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis" {
			t.Fatalf("id %q", id)
		}
		if got := h.sh("stat -c '%a %U %G' /home/tend-ak/.ssh " + keys); got != "700 tend-ak tend-ak\n600 tend-ak tend-ak\n" {
			t.Fatalf("modes: %q", got)
		}
		content("no-pty " + akEd25519 + " alice@example\n")

		// Other options rewrite the line in place.
		restricted := `options = ["restrict", "command=\"echo hi\""]`
		p = h.apply(cfg(restricted))
		if got := summary(p); got != "authorized_key.alice:update" || akDiff(p.Changes[0].Diff) != `options: [no-pty] -> [restrict command="echo hi"]` {
			t.Fatalf("got %s %s", got, akDiff(p.Changes[0].Diff))
		}
		const line = `restrict,command="echo hi" ` + akEd25519 + " alice@example\n"
		content(line)

		// Options changed by hand are drift, and set back.
		akSet(h, keys, "no-pty "+akEd25519+" alice@example\n")
		p = h.plan(cfg(restricted))
		if len(p.Drift) != 1 || akDiff(p.Drift[0].Diff) != `options: [restrict command="echo hi"] -> [no-pty]` || summary(p) != "authorized_key.alice:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg(restricted))
		content(line)

		// A copy added by hand is drift, and deleted.
		h.sh("echo '" + akEd25519 + " copy' >> " + keys)
		p = h.plan(cfg(restricted))
		if len(p.Drift) != 1 || akDiff(p.Drift[0].Diff) != "lines: 1 -> 2" || summary(p) != "authorized_key.alice:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg(restricted))
		content(line)

		// A line deleted by hand is gone, and added again.
		akSet(h, keys, "")
		p = h.plan(cfg(restricted))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "authorized_key.alice:create" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg(restricted))
		content(line)

		// absent deletes it: an update.
		p = h.apply(cfg("absent = true"))
		if got := summary(p); got != "authorized_key.alice:update" || !strings.Contains(akDiff(p.Changes[0].Diff), "lines: 1 -> 0") {
			t.Fatalf("got %s %s", got, akDiff(p.Changes[0].Diff))
		}
		content("")

		// Removing it deletes the file and ~/.ssh tend created.
		if got := summary(h.apply(h.graph(""))); got != "authorized_key.alice:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists("/home/tend-ak/.ssh") {
			t.Fatalf("~/.ssh left: %s", h.sh("ls -la /home/tend-ak/.ssh"))
		}
	})
}

func TestAuthorizedKeyAdopted(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.user("tend-ak")
		keys := akKeys("tend-ak")
		// Ansible's existing_authorized_keys, another key, the key with
		// another comment, and again with options, without a final
		// newline.
		const theirs = "# I like candy\nssh-rsa somekeydata somekeyalias\n# It is a very pleasant temperature outside today.\nssh-rsa otherkeydata otherkeyalias\n" + akRSA + " other@host\n"
		akWrite(h, "tend-ak", keys, theirs+akEd25519+" old\n"+`from="10.9.9.9" `+akEd25519, "0644")
		h.sh("chmod 0755 /home/tend-ak/.ssh")
		meta := func() string { return h.sh("stat -c '%a %U %G' /home/tend-ak/.ssh " + keys) }
		label := func() string {
			if h.selinux() {
				return h.sh("stat -c %C /home/tend-ak/.ssh " + keys)
			}
			return ""
		}
		beforeMeta, beforeLabel := meta(), label()
		if beforeMeta != "755 tend-ak tend-ak\n644 tend-ak tend-ak\n" {
			t.Fatalf("fixture: %q", beforeMeta)
		}
		kept := func() {
			t.Helper()
			if got := meta(); got != beforeMeta {
				t.Fatalf("modes: %q, want %q", got, beforeMeta)
			}
			if got := label(); got != beforeLabel {
				t.Fatalf("labels: %q, want %q", got, beforeLabel)
			}
		}

		g := h.graph(`
authorized_key "alice" {
  user    = "tend-ak"
  key     = "` + akEd25519 + ` alice@example"
  options = ["from=\"10.0.0.0/8\""]
}`)
		p := h.apply(g)
		if got := summary(p); got != "authorized_key.alice:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := akDiff(p.Changes[0].Diff); got != "comment: old -> alice@example\nlines: 2 -> 1\noptions: [] -> [from=\"10.0.0.0/8\"]" {
			t.Fatalf("diff:\n%s", got)
		}
		content := func(want string) {
			t.Helper()
			if got := h.sh("cat " + keys); got != want {
				t.Fatalf("authorized_keys: %q, want %q", got, want)
			}
			kept()
		}
		const line = `from="10.0.0.0/8" ` + akEd25519 + " alice@example\n"
		content(theirs + line)

		h.undecided(h.graph(""), "authorized_key.alice")
		h.apply(h.graph(removed("authorized_key.alice", "forget")))
		content(theirs + line)

		if got := summary(h.apply(g)); got != "authorized_key.alice:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("authorized_key.alice", "delete")))
		content(theirs)
	})
}

// The last key that logs root in is not deleted.
func TestAuthorizedKeyLastOfRootStays(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const keys = "/root/.ssh/authorized_keys"
		h.fixture("mkdir -p -m 0700 /root/.ssh && if [ -e "+keys+" ]; then mv "+keys+" "+keys+".tend-saved; fi && echo '# keys\n"+akEd25519+" root' > "+keys,
			"rm -f "+keys+"; if [ -e "+keys+".tend-saved ]; then mv "+keys+".tend-saved "+keys+"; fi")
		h.apply(h.graph(`
authorized_key "root" {
  user = "root"
  key  = "` + akEd25519 + ` root"
}`))
		before := h.sh("cat " + keys)
		gone := h.graph(removed("authorized_key.root", "delete"))
		refused := func() {
			t.Helper()
			p := h.undecided(gone, "authorized_key.root")
			if !strings.Contains(p.Problems[0].Message, "deleting the last key that logs in from "+keys+" could lock root out of the host") {
				t.Fatalf("problem: %s", p.Problems[0].Message)
			}
		}
		refused()
		if got := h.sh("cat " + keys); got != before {
			t.Fatalf("authorized_keys: %q, want %q", got, before)
		}
		// With another key there, it goes, but not for one that only runs a
		// command.
		h.sh("echo 'command=\"/bin/true\" " + akECDSA + "' >> " + keys)
		refused()
		h.sh("sed -i '$d' " + keys + " && echo '" + akRSA + " other' >> " + keys)
		h.apply(gone)
		if got := h.sh("cat " + keys); got != strings.Replace(before, akEd25519+" root\n", "", 1)+akRSA+" other\n" {
			t.Fatalf("authorized_keys: %q", got)
		}
	})
}

// Swapping the last key that logs root in fails the plan, whichever way the
// config does it, and takes two applies; a block whose key changes adds the
// new one first, and needs one.
func TestAuthorizedKeySwapOfTheLastKey(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const keys = "/root/.ssh/authorized_keys"
		h.fixture("mkdir -p -m 0700 /root/.ssh && if [ -e "+keys+" ]; then mv "+keys+" "+keys+".tend-saved; fi",
			"rm -f "+keys+"; if [ -e "+keys+".tend-saved ]; then mv "+keys+".tend-saved "+keys+"; fi")
		// other is applied with the keys: a refused plan leaves it out too.
		const other = `
file "other" {
  path    = "/root/tend-ak-other"
  content = "x"
}
`
		block := func(name, key, more string) string {
			return "authorized_key \"" + name + "\" {\n  user = \"root\"\n  key  = \"" + key + "\"\n" + more + "}\n"
		}
		each := func(ks ...string) string {
			return `
authorized_key "root" {
  for_each = toset(["` + strings.Join(ks, `", "`) + `"])
  user     = "root"
  key      = each.value
}
`
		}
		at := func(key string) string { return `authorized_key.root["` + key + `"]` }
		refused := func(src, addr string) {
			t.Helper()
			before := h.sh("cat " + keys)
			p := h.undecided(h.graph(src+other), addr)
			for _, want := range []string{"could lock root out of the host", "take two applies"} {
				if !strings.Contains(p.Problems[0].Message, want) {
					t.Fatalf("problem without %q: %s", want, p.Problems[0].Message)
				}
			}
			if got := h.sh("cat " + keys); got != before || h.exists("/root/tend-ak-other") {
				t.Fatalf("the refused plan was applied: %q, was %q", got, before)
			}
		}
		holds := func(want string) {
			t.Helper()
			if got := h.sh("cat " + keys); got != want {
				t.Fatalf("authorized_keys: %q, want %q", got, want)
			}
		}

		// Through for_each, then through another block.
		h.apply(h.graph(each(akEd25519)))
		refused(each(akECDSA), at(akEd25519))
		h.apply(h.graph(each(akEd25519, akECDSA)))
		h.apply(h.graph(each(akECDSA)))
		holds(akECDSA + "\n")
		refused(block("one", akEd25519, ""), at(akECDSA))

		// Several at once: only the one that would be the last is refused, and
		// a key the file holds without tend lets them all go.
		h.apply(h.graph(each(akECDSA, akEd25519)))
		p := h.plan(h.graph(each(akRSA)))
		if len(p.Problems) != 1 || p.Count("delete") != 2 {
			t.Fatalf("got %s, problems %+v", summary(p), p.Problems)
		}
		h.sh("echo '" + akRSA + " by hand' >> " + keys)
		h.apply(h.graph(""))
		holds(akRSA + " by hand\n")

		// absent leaves the config with no line changed.
		h.apply(h.graph(block("gone", akECDSA, "  absent = true\n")))
		h.apply(h.graph(""))
		holds(akRSA + " by hand\n")

		// One block: the new key is there when the old one goes.
		h.sh("rm " + keys)
		h.apply(h.graph(block("one", akEd25519, "")))
		if got := summary(h.apply(h.graph(block("one", akECDSA, "")))); got != "authorized_key.one:replace" {
			t.Fatalf("got %s", got)
		}
		holds(akECDSA + "\n")
		// But not when the new one only runs a command.
		h.undecided(h.graph(block("one", akEd25519, "  options = [\"command=\\\"/bin/true\\\"\"]\n")), "authorized_key.one")
		holds(akECDSA + "\n")

		// Forgotten, the old key stays beside the new one. A file resource
		// that then has the whole file ends it.
		h.apply(h.graph(block("new", akEd25519, "") + removed("authorized_key.one", "forget")))
		holds(akECDSA + "\n" + akEd25519 + "\n")
		// What the file resource holds counts as it is on the host.
		file := func(content string) string {
			return "file \"keys\" {\n  path = \"" + keys + "\"\n  content = \"" + content + "\\n\"\n  mode = \"0600\"\n  lifecycle {\n    on_remove = \"delete\"\n  }\n}\n"
		}
		h.sh("echo '" + akEd25519 + "' > " + keys)
		refused(file(akRSA), "authorized_key.new")
		h.apply(h.graph(file(akRSA) + removed("authorized_key.new", "forget")))
		holds(akRSA + "\n")
	})
}

// Nor does absent delete the last key that logs root in, or a change of its
// options make it one that only runs a command or signs certificates: the plan
// fails. Only the keys that log in before the apply count, so a swap takes two.
func TestAuthorizedKeyLastOfRootAbsent(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const keys = "/root/.ssh/authorized_keys"
		h.fixture("mkdir -p -m 0700 /root/.ssh && if [ -e "+keys+" ]; then mv "+keys+" "+keys+".tend-saved; fi",
			"rm -f "+keys+"; if [ -e "+keys+".tend-saved ]; then mv "+keys+".tend-saved "+keys+"; fi")
		block := func(name, key, more string) string {
			return "authorized_key \"" + name + "\" {\n  user = \"root\"\n  key  = \"" + key + "\"\n" + more + "}\n"
		}
		const (
			absent  = "  absent = true\n"
			command = "  options = [\"command=\\\"/bin/true\\\"\"]\n"
			ca      = "  options = [\"cert-authority\"]\n"
			lockout = " the last key that logs in from " + keys + " could lock root out of the host: add another key first, in an apply of its own"
		)
		holds := func(want string) {
			t.Helper()
			if got := h.sh("cat " + keys); got != want {
				t.Fatalf("authorized_keys: %q, want %q", got, want)
			}
		}
		refused := func(src, want string) {
			t.Helper()
			before := h.sh("cat " + keys)
			g := h.graph(src)
			h.refused(g, want)
			h.fails(g, want)
			holds(before)
		}

		// By absent, by an option, and swapped for a new key.
		h.sh("echo '" + akEd25519 + " old' > " + keys)
		refused(block("old", akEd25519, absent), "authorized_key.old: preview: deleting"+lockout)
		refused(block("old", akEd25519, command), "authorized_key.old: preview: setting command on"+lockout)
		refused(block("old", akEd25519, ca), "authorized_key.old: preview: changing cert-authority on"+lockout)
		refused(block("new", akECDSA, "")+block("old", akEd25519, absent), "authorized_key.old: preview: deleting"+lockout)
		// The swap takes two applies. A key that is not there loses nothing.
		h.apply(h.graph(block("new", akECDSA, "") + block("never", akRSA, absent)))
		h.apply(h.graph(block("new", akECDSA, "") + block("old", akEd25519, absent)))
		holds(akECDSA + "\n")

		// Two at once: each would leave the other.
		h.sh("echo '" + akEd25519 + "' >> " + keys)
		refused(block("a", akECDSA, absent)+block("b", akEd25519, command), "could lock root out of the host")
		// One leaves the config, and is deleted before the other one is.
		both := block("new", akECDSA, "") + block("old", akEd25519, "")
		h.sh("rm " + keys)
		h.apply(h.graph(both))
		p := h.undecided(h.graph(block("old", akEd25519, absent)), "authorized_key.new")
		if !strings.Contains(p.Problems[0].Message, "deleting the last key that logs in from "+keys) {
			t.Fatalf("problem: %s", p.Problems[0].Message)
		}
		holds(akECDSA + "\n" + akEd25519 + "\n")
		// Forgotten, it stays, and the other one can go.
		h.apply(h.graph(block("old", akEd25519, absent) + removed("authorized_key.new", "forget")))
		holds(akECDSA + "\n")

		// The file can change after the plan: here an earlier resource of the
		// apply takes the other key.
		h.sh("echo '" + akEd25519 + "' >> " + keys)
		dir := h.scratch("ak-last")
		h.fails(h.graph(`
exec "other" {
  command = "sed -i /ecdsa/d `+keys+` && touch `+dir+`/done"
  creates = "`+dir+`/done"

  irreversible = true
}
`+block("old", akEd25519, absent+"  depends_on = [exec.other]\n")), "authorized_key.old", "deleting"+lockout)
		holds(akEd25519 + "\n")

		// Options that ignore_changes lists stay as someone changed them, so
		// that nothing is lost.
		ignoring := func(comment string) *graph.Graph {
			return h.graph(block("old", akEd25519+" "+comment, command+"  lifecycle {\n    ignore_changes = [\"options\"]\n  }\n"))
		}
		h.sh("rm " + keys)
		h.apply(ignoring("a"))
		h.sh("echo '" + akEd25519 + " a' > " + keys)
		if p := h.plan(ignoring("a")); !p.Empty() {
			t.Fatalf("got %s", summary(p))
		}
		h.apply(ignoring("b"))
		holds(akEd25519 + " b\n")

		// Whoever wants no key at all says so of the file, in place of the keys
		// that tend manages.
		refused(block("old", akEd25519+" b", absent), "replace this resource with a file that has absent = true and this path")
		gone := "file \"keys\" {\n  path   = \"" + keys + "\"\n  absent = true\n"
		// The keys stay until it is the file's turn, also when what it depends on
		// fails.
		h.fails(h.graph("file \"first\" {\n  path    = \""+dir+"/none/x\"\n  content = \"x\"\n}\n"+gone+"  depends_on = [file.first]\n}\n"),
			"file.first", "the parent directory of")
		holds(akEd25519 + " b\n")
		h.apply(h.graph(gone + "}\n"))
		if h.exists(keys) {
			t.Fatal("authorized_keys not deleted")
		}
	})
}

// A block that held root's only key gets another user, and root another key,
// which comes after what the block triggers: the old key goes once that is there.
func TestAuthorizedKeyLastOfRootMoves(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const keys = "/root/.ssh/authorized_keys"
		h.user("tend-ak")
		h.fixture("mkdir -p -m 0700 /root/.ssh && if [ -e "+keys+" ]; then mv "+keys+" "+keys+".tend-saved; fi",
			"rm -f "+keys+"; if [ -e "+keys+".tend-saved ]; then mv "+keys+".tend-saved "+keys+"; fi")
		ran := h.scratch("moves") + "/ran"
		cfg := func(user, more string) *graph.Graph {
			return h.graph(`
authorized_key "k" {
  user = "` + user + `"
  key  = "` + akEd25519 + `"
}
exec "note" {
  command      = "touch ` + ran + `"
  creates      = "` + ran + `"
  undo         = "rm -f ` + ran + `"
  triggered_by = authorized_key.k
}
` + more)
		}
		h.apply(cfg("root", ""))
		p := h.apply(cfg("tend-ak", `
authorized_key "root" {
  user       = "root"
  key        = "`+akECDSA+`"
  depends_on = exec.note
}`))
		want(t, "the plan", summary(p), "authorized_key.k:replace exec.note:trigger authorized_key.root:create")
		want(t, "root's keys", h.sh("cat "+keys), akECDSA+"\n")
		want(t, "the user's keys", h.sh("cat "+akKeys("tend-ak")), akEd25519+"\n")
	})
}

// Nor is the last key of the user tend connects as.
func TestAuthorizedKeyOfTheLoginUserStays(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		login := strings.TrimSpace(h.sh("echo $SUDO_USER"))
		keys := strings.TrimSpace(h.sh("getent passwd "+login+" | cut -d: -f6")) + "/.ssh/authorized_keys"
		before := h.sh("cat " + keys)
		key := strings.TrimSpace(before)
		if strings.Contains(key, "\n") {
			t.Skipf("%s holds more than one line", keys)
		}
		h.apply(h.graph(fmt.Sprintf("authorized_key \"login\" {\n  user = %q\n  key  = %q\n}", login, key)))
		// Without a word, and swapped for a new one.
		for _, src := range []string{
			removed("authorized_key.login", "delete"),
			fmt.Sprintf("authorized_key \"new\" {\n  user = %q\n  key  = %q\n}\n", login, akEd25519) + removed("authorized_key.login", "delete"),
		} {
			p := h.undecided(h.graph(src), "authorized_key.login")
			if !strings.Contains(p.Problems[0].Message, "could lock "+login+" out of the host") {
				t.Fatalf("problem: %s", p.Problems[0].Message)
			}
		}
		// Nor by absent, by an option, or beside a new one.
		for _, tc := range []struct{ more, what string }{
			{"  absent = true\n}\n", "deleting"},
			{"  options = [\"command=\\\"/bin/true\\\"\"]\n}\n", "setting command on"},
			{"  options = [\"cert-authority\"]\n}\n", "changing cert-authority on"},
			{fmt.Sprintf("  absent = true\n}\nauthorized_key \"new\" {\n  user = %q\n  key  = %q\n}\n", login, akEd25519), "deleting"},
		} {
			h.refused(h.graph(fmt.Sprintf("authorized_key \"login\" {\n  user = %q\n  key  = %q\n", login, key)+tc.more),
				tc.what+" the last key that logs in from "+keys+" could lock "+login+" out of the host")
		}
		if got := h.sh("cat " + keys); got != before {
			t.Fatalf("authorized_keys: %q, want %q", got, before)
		}
		h.apply(h.graph(removed("authorized_key.login", "forget")))
	})
}

func TestAuthorizedKeyAbsent(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.user("tend-ak")
		h.user("tend-ak-nossh")
		keys := akKeys("tend-ak")
		const rest = akRSA + " other\n# a comment\n"
		akWrite(h, "tend-ak", keys, akRSA+" other\n"+akEd25519+" old\n# a comment\nno-pty "+akEd25519+"\n", "0600")
		// The key is revoked for a user without ~/.ssh, and for one who
		// does not exist.
		g := h.graph(`
authorized_key "revoked" {
  for_each = toset(["tend-ak", "tend-ak-nossh", "tend-ak-nobody"])
  user     = each.key
  key      = "` + akEd25519 + ` departed@example"
  absent   = true
}`)
		p := h.apply(g)
		if got := summary(p); got != `authorized_key.revoked["tend-ak"]:create authorized_key.revoked["tend-ak-nobody"]:create authorized_key.revoked["tend-ak-nossh"]:create` {
			t.Fatalf("got %s", got)
		}
		for _, c := range p.Changes {
			want := ""
			if c.Address == `authorized_key.revoked["tend-ak"]` {
				want = "lines: 2 -> 0"
			}
			if got := akDiff(c.Diff); got != want {
				t.Fatalf("%s: diff %q, want %q", c.Address, got, want)
			}
		}
		if got := h.sh("cat " + keys); got != rest {
			t.Fatalf("authorized_keys: %q", got)
		}
		if h.exists("/home/tend-ak-nossh/.ssh") {
			t.Fatal("~/.ssh created for an absent key")
		}

		// A key that comes back is drift, and deleted again.
		h.sh("echo '" + akEd25519 + " again' >> " + keys)
		p = h.plan(g)
		if len(p.Drift) != 1 || akDiff(p.Drift[0].Diff) != "lines: 0 -> 1" || summary(p) != `authorized_key.revoked["tend-ak"]:update` {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(g)
		if got := h.sh("cat " + keys); got != rest {
			t.Fatalf("authorized_keys: %q", got)
		}

		// Removing it needs no decision, and leaves the file as it is.
		h.apply(h.graph(""))
		if got := h.sh("cat " + keys); got != rest {
			t.Fatalf("authorized_keys: %q", got)
		}
		if h.exists("/home/tend-ak-nossh/.ssh") {
			t.Fatal("~/.ssh created at removal")
		}
	})
}

// A key goes from adopted to revoked (absent, a setting) and back: added
// again by tend, it is tend's own.
func TestAuthorizedKeyRevokedAndBack(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.user("tend-ak")
		keys := akKeys("tend-ak")
		akWrite(h, "tend-ak", keys, akRSA+" other\n"+akEd25519+"\n", "0600")
		cfg := func(absent bool) *graph.Graph {
			return h.graph(fmt.Sprintf(`
authorized_key "k" {
  user   = "tend-ak"
  key    = %q
  absent = %v
}`, akEd25519, absent))
		}
		step := func(g *graph.Graph, plan, want string) {
			t.Helper()
			if got := summary(h.apply(g)); got != plan {
				t.Fatalf("got %s, want %s", got, plan)
			}
			if got := h.sh("cat " + keys); got != want {
				t.Fatalf("authorized_keys: %q, want %q", got, want)
			}
		}
		step(cfg(false), "authorized_key.k:create(adopt)", akRSA+" other\n"+akEd25519+"\n")
		h.undecided(h.graph(""), "authorized_key.k")
		step(cfg(true), "authorized_key.k:update", akRSA+" other\n")
		step(cfg(false), "authorized_key.k:update", akRSA+" other\n"+akEd25519+"\n")
		// Deleted by hand, it is made again, and still tend's own.
		akSet(h, keys, akRSA+" other\n")
		step(cfg(false), "authorized_key.k:create", akRSA+" other\n"+akEd25519+"\n")
		step(h.graph(""), "authorized_key.k:delete", akRSA+" other\n")
	})
}

// Changing one attribute keeps what was done by hand to another one that
// ignore_changes lists, though both are on one line.
func TestAuthorizedKeyKeepsIgnoredAttributes(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.user("tend-ak")
		keys := akKeys("tend-ak")
		cfg := func(ignored, option, comment string) *graph.Graph {
			return h.graph(`
authorized_key "k" {
  user    = "tend-ak"
  key     = "` + akEd25519 + " " + comment + `"
  options = ["` + option + `"]
  lifecycle {
    ignore_changes = [` + ignored + `]
  }
}`)
		}
		for _, tc := range []struct{ ignored, byHand, option, comment, diff, want string }{
			{`"options"`, "restrict,pty " + akEd25519 + " a\n", "no-pty", "b", "comment: a -> b",
				"restrict,pty " + akEd25519 + " b\n"},
			{`"comment"`, "no-pty " + akEd25519 + " by hand\n", "restrict", "a", "options: [no-pty] -> [restrict]",
				"restrict " + akEd25519 + " by hand\n"},
			{`"lines"`, "no-pty " + akEd25519 + " a\n" + akRSA + "\n" + akEd25519 + " copy\n", "no-pty", "b", "comment: a -> b",
				"no-pty " + akEd25519 + " b\n" + akRSA + "\n" + akEd25519 + " copy\n"},
			// Not the copies, when only the options are ignored.
			{`"options"`, "restrict " + akEd25519 + " a\n" + akEd25519 + " copy\n", "no-pty", "a", "lines: 2 -> 1",
				"restrict " + akEd25519 + " a\n"},
		} {
			h.apply(cfg(tc.ignored, "no-pty", "a"))
			akSet(h, keys, tc.byHand)
			g := cfg(tc.ignored, tc.option, tc.comment)
			p := h.apply(g)
			if got := summary(p); got != "authorized_key.k:update" || akDiff(p.Changes[0].Diff) != tc.diff {
				t.Errorf("ignored %s: got %s %s", tc.ignored, got, akDiff(p.Changes[0].Diff))
			}
			if got := h.sh("cat " + keys); got != tc.want {
				t.Errorf("ignored %s: authorized_keys %q, want %q", tc.ignored, got, tc.want)
			}
			h.apply(h.graph(""))
		}
	})
}

func TestAuthorizedKeyInputs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const k, other = akEd25519, akRSA + " bob"
		const candy = "# I like candy\nssh-rsa somekeydata somekeyalias\n"
		inputs := []struct {
			name, orig, key, options, want string
			adopt                          bool
			// removed is the file after removal.
			removed string
		}{
			// Ansible's.
			{"quoted", candy, k + " root@testing", `["command=\"echo foo 'bar baz'\""]`, candy + `command="echo foo 'bar baz'" ` + k + " root@testing\n", false, candy},
			{"command", "", k + " root@testing", `["no-port-forwarding", "command=\"/bin/true\""]`, `no-port-forwarding,command="/bin/true" ` + k + " root@testing\n", false, ""},
			{"permitopen", "no-pty " + k + " root@testing\n", k + " root@testing", `["permitopen=\"a:1\"", "permitopen=\"b:2\""]`, `permitopen="a:1",permitopen="b:2" ` + k + " root@testing\n", true, ""},
			{"comment", k + " root@testing foo bar baz\n", k + " root@testing foo bar baz", "[]", k + " root@testing foo bar baz\n", true, ""},
			// pyinfra's: present already; no final newline.
			{"present", k + " alice\n" + other + "\n", k + " alice", "[]", k + " alice\n" + other + "\n", true, other + "\n"},
			{"noeol", other, k + " alice", "[]", other + "\n" + k + " alice\n", false, other + "\n"},
			// CRLF, blanks and tabs; a key in a comment is no key.
			{"crlf", other + "\r\n\t# " + k + "\r\n \t" + k + "\told\r\n", k + " new", "[]", other + "\r\n\t# " + k + "\r\n" + k + " new\r\n", true, other + "\r\n\t# " + k + "\r\n"},
		}
		var cfg strings.Builder
		for _, in := range inputs {
			user := "tend-ak-" + in.name
			h.user(user)
			akWrite(h, user, akKeys(user), in.orig, "0600")
			fmt.Fprintf(&cfg, "authorized_key %q {\n  user    = %q\n  key     = %q\n  options = %s\n}\n", in.name, user, in.key, in.options)
		}
		p := h.apply(h.graph(cfg.String()))
		actions := map[string]bool{}
		for _, c := range p.Changes {
			actions[strings.TrimPrefix(c.Address, "authorized_key.")] = c.Adopt
		}
		for _, in := range inputs {
			if adopt, ok := actions[in.name]; !ok || adopt != in.adopt {
				t.Errorf("%s: planned %v, adopt %v: %s", in.name, ok, adopt, summary(p))
			}
			if got := h.sh("cat " + akKeys("tend-ak-"+in.name)); got != in.want {
				t.Errorf("%s: %q, want %q", in.name, got, in.want)
			}
		}

		var gone strings.Builder
		for _, in := range inputs {
			if in.adopt {
				gone.WriteString(removed("authorized_key."+in.name, "delete"))
			}
		}
		h.apply(h.graph(gone.String()))
		for _, in := range inputs {
			if got := h.sh("cat " + akKeys("tend-ak-"+in.name)); got != in.removed {
				t.Errorf("%s: removed %q, want %q", in.name, got, in.removed)
			}
		}
	})
}

// Lines that hold the key's data but that sshd reads as another key's, or
// as no key, are not the key's: absent leaves them, and the key is added
// after them. A signature algorithm before the RSA key's data is that key,
// for sshd and for tend.
func TestAuthorizedKeyLinesOfOtherKeys(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		ed, rsa := strings.Fields(akEd25519)[1], strings.Fields(akRSA)[1]
		// The RSA key's line, whose forced command holds the ed25519 data;
		// then lines sshd skips: the data without its type, or with
		// another type or a short name.
		others := `command="/usr/local/bin/audit ` + ed + ` --strict" ` + akRSA + " rsa-owner\nno-pty " + ed + " alice\nrestrict " + ed + "\nssh-rsa " + ed + "\nED25519 " + ed + "\n"
		const alias = "rsa-sha2-512 "
		files := map[string]string{"tend-ak": others, "tend-ak-2": others, "tend-ak-alias": alias + rsa + " alias\n"}
		for u, content := range files {
			h.user(u)
			akWrite(h, u, akKeys(u), content, "0600")
		}
		p := h.apply(h.graph(`
authorized_key "revoked" {
  user   = "tend-ak"
  key    = "` + akEd25519 + `"
  absent = true
}

authorized_key "added" {
  user = "tend-ak-2"
  key  = "` + akEd25519 + ` added"
}

authorized_key "alias" {
  user = "tend-ak-alias"
  key  = "` + akRSA + ` alias"
}`))
		changes := map[string]string{}
		for _, c := range p.Changes {
			changes[c.Address] = fmt.Sprintf("%s adopt=%v [%s]", c.Action, c.Adopt, akDiff(c.Diff))
		}
		for addr, want := range map[string]string{
			"authorized_key.revoked": "create adopt=false []",
			"authorized_key.alias":   "create adopt=true []",
		} {
			if changes[addr] != want {
				t.Errorf("%s: %s, want %s", addr, changes[addr], want)
			}
		}
		if got := changes["authorized_key.added"]; !strings.HasPrefix(got, "create adopt=false") {
			t.Errorf("added: %s, want a new create", got)
		}
		check := func(added string) {
			t.Helper()
			for u, content := range files {
				if u == "tend-ak-2" {
					content += added
				}
				if got := h.sh("cat " + akKeys(u)); got != content {
					t.Errorf("%s: %q, want %q", u, got, content)
				}
			}
		}
		check(akEd25519 + " added\n")
		h.apply(h.graph(removed("authorized_key.alias", "delete")))
		files["tend-ak-alias"] = ""
		check("")
	})
}

// Option values sshd refuses, so that the key would log nobody in: the
// config fails to load, naming the option. The from= addresses are in
// forms glibc's getaddrinfo reads (127.1 is 127.0.0.1, 010 is 8, 0x7f is
// 127), or have a zone glibc resolves, or a mask sshd reads as /8: each
// leaves host bits set, and sshd fails every login with "invalid from
// criteria", the valid pattern beside it included.
func TestAuthorizedKeyOptionValuesSshdRefuses(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cfg := func(key, options string) string {
			return `
authorized_key "k" {
  user    = "tend-ak"
  key     = "` + key + `"
  options = [` + options + `]
}`
		}
		for _, o := range []string{
			`expiry-time="2030-01-01"`, `expiry-time="20300101Z"`, `tunnel="tun0"`, `permitopen="db.internal"`,
			`permitlisten="localhost"`, `environment="DEBUG"`, `from="10.0.0.1/8"`,
			`from="127.1/8"`, `from="10.1/16,127.0.0.0/8"`, `from="010.0.0.1/8,127.0.0.0/8"`, `from="0x7f.0.0.1/8"`,
			`from="fe80::1%lo/64,127.0.0.0/8"`, `from="127.0.0.1/+8,127.0.0.0/8"`,
		} {
			err := fileBlockLoadErr(h, cfg(akEd25519, strconv.Quote(o)))
			if want := "authorized_key.k: options: " + strconv.Quote(o) + ": "; !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %v, want %q", o, err, want)
			}
		}
		// sshd denies a key with principals that is not a CA ("principals
		// on non-CA key").
		err := fileBlockLoadErr(h, cfg(akEd25519, `"no-pty", "principals=\"tend\""`))
		if want := "authorized_key.k: options: principals needs cert-authority"; !strings.Contains(err.Error(), want) {
			t.Errorf("principals: err = %v, want %q", err, want)
		}
	})
}

// akRSAKey is an ssh-rsa public key whose modulus has the given bits:
// 2^(bits-1)+1, no real key, but one that parsers read like any other.
func akRSAKey(t *testing.T, bits int) string {
	n := new(big.Int).Lsh(big.NewInt(1), uint(bits-1))
	pub, err := ssh.NewPublicKey(&rsa.PublicKey{N: n.Or(n, big.NewInt(1)), E: 65537})
	if err != nil {
		t.Fatal(err)
	}
	return pub.Type() + " " + base64.StdEncoding.EncodeToString(pub.Marshal())
}

// OpenSSH reads no RSA key under 1024 bits: sshd skips its line, which
// would be pinned and do nothing. The host's own parser (ssh-keygen -l
// uses sshkey_read, as sshd does) refuses those the config cannot load,
// and reads the smallest one the config takes, as tend writes it.
func TestAuthorizedKeyRSASizes(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.family == "debian" {
			h.install("openssh-client")
		} else {
			h.install("openssh-clients")
		}
		h.user("tend-ak")
		h.fixture("true", "rm -f /root/tend-ak-rsa.pub")
		cfg := func(key string) string {
			return `
authorized_key "k" {
  user = "tend-ak"
  key  = "` + key + `"
}`
		}
		for _, bits := range []int{768, 1023} {
			key := akRSAKey(t, bits)
			h.sh("echo '" + key + "' > /root/tend-ak-rsa.pub")
			if out, err := h.try("ssh-keygen -lf /root/tend-ak-rsa.pub"); err == nil {
				t.Errorf("%d bits: ssh-keygen -l read it: %s", bits, out)
			}
			err := fileBlockLoadErr(h, cfg(key))
			if want := fmt.Sprintf("authorized_key.k: key: invalid ssh-rsa key: its modulus has %d bits", bits); !strings.Contains(err.Error(), want) {
				t.Errorf("%d bits: err = %v, want %q", bits, err, want)
			}
		}
		if got := summary(h.apply(h.graph(cfg(akRSAKey(t, 1024))))); got != "authorized_key.k:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("ssh-keygen -lf " + akKeys("tend-ak")); !strings.HasPrefix(got, "1024 SHA256:TmSdNd3srqMNoW9o0wUlDDpp95ZqXdroNK3QuD6eWjI ") {
			t.Fatalf("ssh-keygen -l: %q", got)
		}
		h.apply(h.graph(""))
	})
}

func TestAuthorizedKeyLogsIn(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		port := "22"
		if h.family == "debian" {
			h.install("openssh-server", "openssh-client")
		} else {
			h.install("openssh-server", "openssh-clients")
		}
		if !h.shared {
			// Containers run no init: sshd by hand, without PAM, whose
			// sessions fail in the RHEL images.
			port = "2222"
			h.sh("ssh-keygen -A >/dev/null && mkdir -p /run/sshd && /usr/sbin/sshd -p 2222 -o UsePAM=no")
		}
		h.user("tend-ak-login")
		// A login on a droplet starts the user's systemd instance, which
		// outlives the session for a while: end it before the user goes.
		h.fixture("true", "loginctl terminate-user tend-ak-login 2>/dev/null; for i in $(seq 50); do pgrep -u tend-ak-login >/dev/null || exit 0; sleep 0.2; done; pkill -KILL -u tend-ak-login; sleep 1")
		// An account with no password, which sshd without PAM refuses as
		// locked otherwise.
		h.sh("usermod -p '*' tend-ak-login")
		h.fixture("ssh-keygen -q -t ed25519 -N '' -C tend-ak-login -f /root/tend-ak-id", "rm -f /root/tend-ak-id /root/tend-ak-id.pub")
		pub := strings.TrimSpace(h.sh("cat /root/tend-ak-id.pub"))

		cfg := `
authorized_key "login" {
  user    = "tend-ak-login"
  key     = "` + pub + `"
  options = ["command=\"echo via-tend\""]
}
`
		if got := summary(h.apply(h.graph(cfg))); got != "authorized_key.login:create" {
			t.Fatalf("got %s", got)
		}
		login := func(id string) string {
			t.Helper()
			cmd := "ssh -i " + id + " -p " + port + " -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR tend-ak-login@127.0.0.1 echo in"
			var out string
			var err error
			for range 20 { // sshd starting
				if out, err = h.try(cmd); err == nil || strings.Contains(out, "Permission denied") {
					break
				}
				time.Sleep(500 * time.Millisecond)
			}
			if err != nil {
				t.Errorf("login with %s: %v: %s", id, err, out)
			}
			return out
		}
		if out := login("/root/tend-ak-id"); out != "via-tend\n" {
			t.Fatalf("login: %q", out)
		}

		// Values at the edges of what Normalize takes are taken by sshd:
		// a key with each logs in.
		values := []string{
			`expiry-time="20991231"`, `expiry-time="209912312359"`, `expiry-time="20991231235959"`,
			`tunnel="any"`, `tunnel="2147483645"`,
			`permitopen="[::1]:5432"`, `permitopen="db.internal:*"`, `permitopen="db/5432"`,
			`permitlisten="8080"`, `permitlisten="*"`,
			`environment="TEND_1=a b"`,
			`from="127.0.0.0/8,!10.0.0.1,*.example.com"`,
			// inet_aton's forms, read by glibc: 127.0.0.0/8 and 127.0.0.1.
			`from="127.0/8"`, `from="0x7f.0.0.1"`,
			`from="fe80::%lo/64,127.0.0.0/8"`,
		}
		h.fixture(fmt.Sprintf("for i in $(seq 0 %d); do ssh-keygen -q -t ed25519 -N '' -f /root/tend-ak-v$i; done", len(values)-1), "rm -f /root/tend-ak-v*")
		for i, v := range values {
			pub := strings.TrimSpace(h.sh(fmt.Sprintf("cat /root/tend-ak-v%d.pub", i)))
			cfg += fmt.Sprintf("\nauthorized_key \"v%d\" {\n  user    = \"tend-ak-login\"\n  key     = %q\n  options = [%s]\n}\n", i, pub, strconv.Quote(v))
		}
		// principals beside cert-authority: a certificate the CA key
		// signed for the user logs in (ssh loads tend-ak-c-cert.pub).
		h.fixture("ssh-keygen -q -t ed25519 -N '' -f /root/tend-ak-ca && ssh-keygen -q -t ed25519 -N '' -f /root/tend-ak-c && ssh-keygen -q -s /root/tend-ak-ca -I tend -n tend-ak-login /root/tend-ak-c.pub",
			"rm -f /root/tend-ak-ca /root/tend-ak-ca.pub /root/tend-ak-c /root/tend-ak-c.pub /root/tend-ak-c-cert.pub")
		cfg += fmt.Sprintf("\nauthorized_key \"ca\" {\n  user    = \"tend-ak-login\"\n  key     = %q\n  options = [\"cert-authority\", \"principals=\\\"tend-ak-login\\\"\"]\n}\n", strings.TrimSpace(h.sh("cat /root/tend-ak-ca.pub")))
		h.apply(h.graph(cfg))
		for i, v := range values {
			if out := login(fmt.Sprintf("/root/tend-ak-v%d", i)); out != "in\n" {
				t.Errorf("%s: %q", v, out)
			}
		}
		if out := login("/root/tend-ak-c"); out != "in\n" {
			t.Errorf("certificate: %q", out)
		}
		if h.selinux() {
			got := h.sh("stat -c %C /home/tend-ak-login/.ssh " + akKeys("tend-ak-login"))
			if strings.Count(got, ":ssh_home_t:") != 2 {
				t.Fatalf("labels: %s", got)
			}
			t.Logf("labels: %s", got)
		}
	})
}

func TestAuthorizedKeyStaysInTheHome(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("printf 'root only\\n' > /etc/tend-ak-target && chmod 0600 /etc/tend-ak-target && mkdir -p /etc/tend-ak-dir && cp /etc/tend-ak-target /etc/tend-ak-dir/authorized_keys",
			"rm -rf /etc/tend-ak-target /etc/tend-ak-dir")
		targets := h.sh("sha256sum /etc/tend-ak-target /etc/tend-ak-dir/authorized_keys; stat -c '%a %U' /etc/tend-ak-target /etc/tend-ak-dir/authorized_keys")
		cfg := func(user string) *graph.Graph {
			return h.graph(`
authorized_key "k" {
  user = "` + user + `"
  key  = "` + akEd25519 + `"
}`)
		}
		// Each home leads out of itself in its own way; planning fails,
		// and nothing is written.
		for user, prepare := range map[string]string{
			"tend-ak-abs": "install -d -o tend-ak-abs /home/tend-ak-abs/.ssh && ln -s /etc/tend-ak-target /home/tend-ak-abs/.ssh/authorized_keys",
			"tend-ak-dir": "ln -s /etc/tend-ak-dir /home/tend-ak-dir/.ssh",
			"tend-ak-rel": "install -d -o tend-ak-rel /home/tend-ak-rel/.ssh && ln -s ../../../etc/tend-ak-target /home/tend-ak-rel/.ssh/authorized_keys",
			// Absolute, though inside the home: relative links are the fix.
			"tend-ak-in": "install -d -o tend-ak-in /home/tend-ak-in/.ssh && touch /home/tend-ak-in/ak && ln -s /home/tend-ak-in/ak /home/tend-ak-in/.ssh/authorized_keys",
		} {
			h.user(user)
			h.sh(prepare)
			if _, err := h.target.Plan(context.Background(), cfg(user)); err == nil || !strings.Contains(err.Error(), "leads outside /home/"+user+": tend follows only relative links inside the home") {
				t.Fatalf("%s: err = %v", user, err)
			}
		}
		if got := h.sh("sha256sum /etc/tend-ak-target /etc/tend-ak-dir/authorized_keys; stat -c '%a %U' /etc/tend-ak-target /etc/tend-ak-dir/authorized_keys"); got != targets {
			t.Fatalf("targets changed: %s", got)
		}
		if got := h.sh("cat /home/tend-ak-in/ak"); got != "" {
			t.Fatalf("absolute link followed: %q", got)
		}

		// A FIFO fails at once.
		h.user("tend-ak-fifo")
		h.sh("install -d -o tend-ak-fifo /home/tend-ak-fifo/.ssh && mkfifo /home/tend-ak-fifo/.ssh/authorized_keys")
		start := time.Now()
		if _, err := h.target.Plan(context.Background(), cfg("tend-ak-fifo")); err == nil || !strings.Contains(err.Error(), "/home/tend-ak-fifo/.ssh/authorized_keys is not a regular file") {
			t.Fatalf("fifo: err = %v", err)
		}
		if d := time.Since(start); d > 30*time.Second {
			t.Fatalf("fifo: %s", d)
		}

		// Relative links inside the home are followed, and stay links.
		h.user("tend-ak-dot")
		h.sh("install -d -o tend-ak-dot /home/tend-ak-dot/dotfiles /home/tend-ak-dot/dotfiles/ssh && ln -s dotfiles/ssh /home/tend-ak-dot/.ssh")
		if got := summary(h.apply(cfg("tend-ak-dot"))); got != "authorized_key.k:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("readlink /home/tend-ak-dot/.ssh; cat /home/tend-ak-dot/dotfiles/ssh/authorized_keys"); got != "dotfiles/ssh\n"+akEd25519+"\n" {
			t.Fatalf("dotfiles: %q", got)
		}
		h.apply(h.graph(""))
		if got := h.sh("readlink /home/tend-ak-dot/.ssh; ls -A /home/tend-ak-dot/dotfiles/ssh"); got != "dotfiles/ssh\n" {
			t.Fatalf("after removal: %q", got)
		}
	})
}

func TestAuthorizedKeyRotation(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.user("tend-ak")
		h.user("tend-ak-2")
		cfg := func(user, key string) *graph.Graph {
			return h.graph(`
authorized_key "k" {
  user = "` + user + `"
  key  = "` + key + ` deploy"
}`)
		}
		h.apply(cfg("tend-ak", akEd25519))
		// A new key replaces the old one, which goes after the new one is
		// written.
		if got := summary(h.apply(cfg("tend-ak", akECDSA))); got != "authorized_key.k:replace" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + akKeys("tend-ak")); got != akECDSA+" deploy\n" {
			t.Fatalf("authorized_keys: %q", got)
		}
		// Another user: the key moves, and what tend created for the first
		// user goes.
		if got := summary(h.apply(cfg("tend-ak-2", akECDSA))); got != "authorized_key.k:replace" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + akKeys("tend-ak-2")); got != akECDSA+" deploy\n" {
			t.Fatalf("authorized_keys: %q", got)
		}
		if h.exists("/home/tend-ak/.ssh") {
			t.Fatal("first user's ~/.ssh left")
		}
		// The user's home moves: the key is not in the new one, and is added
		// there. Its removal deletes what tend made there.
		const moved = "/home/tend-ak-moved"
		h.fixture("install -d -m 0700 -o tend-ak-2 -g tend-ak-2 "+moved+" && usermod -d "+moved+" tend-ak-2",
			"usermod -d /home/tend-ak-2 tend-ak-2; rm -rf "+moved)
		p := h.plan(cfg("tend-ak-2", akECDSA))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "authorized_key.k:create" {
			t.Fatalf("home moved: drift %+v, changes %s", p.Drift, summary(p))
		}
		h.apply(cfg("tend-ak-2", akECDSA))
		if got := h.sh("cat " + moved + "/.ssh/authorized_keys"); got != akECDSA+" deploy\n" {
			t.Fatalf("home moved: authorized_keys %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(moved + "/.ssh") {
			t.Fatal("the new home's ~/.ssh left")
		}
	})
}

func TestAuthorizedKeySeveralInOneFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.user("tend-ak")
		all := []string{akEd25519, akECDSA, akRSA}
		cfg := func(from int) *graph.Graph {
			var b strings.Builder
			for i, k := range all[from:] {
				fmt.Fprintf(&b, "authorized_key \"k%d\" {\n  user = \"tend-ak\"\n  key  = %q\n}\n", from+i, k)
			}
			return h.graph(b.String())
		}
		lines := func(want ...string) {
			t.Helper()
			got := strings.Split(strings.TrimSuffix(h.sh("cat "+akKeys("tend-ak")), "\n"), "\n")
			slices.Sort(got)
			want = slices.Sorted(slices.Values(want))
			if !slices.Equal(got, want) {
				t.Fatalf("authorized_keys: %q, want %q", got, want)
			}
		}
		h.apply(cfg(0))
		lines(all...)
		// Whichever key created the file, it stays while other keys are
		// in it, and goes with the last one, with ~/.ssh: tend created
		// both.
		h.apply(cfg(1))
		lines(all[1:]...)
		h.apply(h.graph(""))
		if h.exists("/home/tend-ak/.ssh") {
			t.Fatalf("~/.ssh left: %s", h.sh("ls -la /home/tend-ak/.ssh"))
		}
	})
}

func TestAuthorizedKeyNeedsTheHome(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("useradd -M tend-ak-nohome", "userdel tend-ak-nohome")
		for user, want := range map[string]string{
			"tend-ak-nohome": "home directory /home/tend-ak-nohome of tend-ak-nohome does not exist: create it first, with a directory resource in depends_on",
			"tend-ak-nobody": "user tend-ak-nobody does not exist",
		} {
			g := h.graph(`
authorized_key "k" {
  user = "` + user + `"
  key  = "` + akEd25519 + `"
}`)
			if got := summary(h.plan(g)); got != "authorized_key.k:create" {
				t.Fatalf("%s: got %s", user, got)
			}
			if err := akApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: err = %v", user, err)
			}
		}
		// A failed create leaves nothing.
		if h.exists("/home/tend-ak-nohome") {
			t.Fatal("home created")
		}
	})
}

func TestAuthorizedKeyOfAUserCreatedInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		g := h.graph(`
user "app" {
  name = "tend-ak-app"
  home = "/home/tend-ak-app"
}

directory "home" {
  path  = "/home/tend-ak-app"
  owner = user.app.name
  group = user.app.name
  mode  = "0700"
}

authorized_key "deploy" {
  user       = user.app.name
  key        = "` + akEd25519 + ` deploy"
  depends_on = [directory.home]
}`)
		p := h.plan(g)
		for _, c := range p.Changes {
			if c.Action != engine.Create || c.Adopt {
				t.Errorf("%s: %s, want a new create", c.Address, c.Action)
			}
		}
		h.apply(g)
		if got := h.sh("stat -c '%a %U %G' /home/tend-ak-app/.ssh " + akKeys("tend-ak-app") + "; cat " + akKeys("tend-ak-app")); got != "700 tend-ak-app tend-ak-app\n600 tend-ak-app tend-ak-app\n"+akEd25519+" deploy\n" {
			t.Fatalf("authorized_keys: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists("/home/tend-ak-app") {
			t.Fatal("home left")
		}
	})
}

func TestAuthorizedKeyInAPurgedHome(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.user("tend-ak")
		keys := akKeys("tend-ak")
		akWrite(h, "tend-ak", keys, akRSA+" other\n", "0600")
		h.sh("touch /home/tend-ak/stray")
		mode := strings.TrimSpace(h.sh("stat -c %a /home/tend-ak"))
		// The purge keeps ~/.ssh, whichever runs first.
		h.apply(h.graph(`
directory "home" {
  path            = "/home/tend-ak"
  mode            = "0` + mode + `"
  owner           = "tend-ak"
  group           = "tend-ak"
  purge_unmanaged = true
}

authorized_key "k" {
  user = "tend-ak"
  key  = "` + akEd25519 + `"
}`))
		if got := h.sh("ls -A /home/tend-ak; cat " + keys); got != ".ssh\n"+akRSA+" other\n"+akEd25519+"\n" {
			t.Fatalf("home: %q", got)
		}
	})
}
