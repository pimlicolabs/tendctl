package resources

import (
	"os"
	"path/filepath"
	"testing"
)

// Two spellings of one name are one file, whether it is there yet or not.
func TestOneFileInTwoSpellings(t *testing.T) {
	h := newAbsentHost(t)
	for _, c := range [][2]string{{"Conf", "conf"}, {"caf\u00e9", "cafe\u0301"}, {"sub/x", "SUB/x"}} {
		h.fails(": use one path", h.file("a", c[0]), h.file("b", c[1]))
		mkTree(t, h.dir, c[0])
		h.fails(": use one path", h.file("a", c[0]), h.file("b", c[1]))
	}
	h.fails(": use one path", h.directory("a", "sub", ""), h.absent("directory", "b", "Sub"))
}

// A purge leaves what the config manages, however it spells it, and a config
// that changes the spelling goes on with the same file.
func TestPurgeKnowsOtherSpellings(t *testing.T) {
	h := newAbsentHost(t)
	mkTree(t, h.dir, "D/README", "D/caf\u00e9", "D/Sub/In", "D/stray", "D/Conf.d/stray", "D/Conf.d/Kept")
	dir := h.directory("d", "d", `,"purge_unmanaged":true`)
	conf := h.directory("conf", "d/conf.d", `,"purge_unmanaged":true`)
	h.apply("directory.d:create directory.conf:create file.readme:create file.cafe:create file.in:create file.kept:create",
		dir, conf, h.file("readme", "d/readme"), h.file("cafe", "D/cafe\u0301"), h.file("in", "d/sub/in"), h.file("kept", "D/conf.D/kept"))
	h.has("D/ D/Conf.d/ D/Conf.d/Kept D/README D/Sub/ D/Sub/In D/caf\u00e9")
}

// A file whose name the config writes in another case stays: it is not deleted
// as the old one after the new one is written.
func TestSpellingChanges(t *testing.T) {
	h := newAbsentHost(t)
	h.apply("file.f:create", h.file("f", "Conf"))
	h.apply("", h.file("f", "conf"))
	h.has("Conf")
	h.converged(h.file("f", "conf"))
	// Also when it is gone, and made again.
	must(t, os.Remove(filepath.Join(h.dir, "Conf")))
	h.apply("file.f:replace", h.file("f", "CONF"))
	h.has("CONF")
	// Under another address: the old record's removal leaves the new one's file.
	must(t, os.Remove(filepath.Join(h.dir, "CONF")))
	h.apply("file.f:delete file.g:create", h.file("g", "Conf"))
	h.has("Conf")
	h.apply("file.f:move", h.file("f", "CONF"))
	h.has("Conf")
	h.apply("symlink.l:create", h.file("f", "CONF"), h.res("symlink", "l", `{"path":"$/Link","target":"conf"}`))
	h.apply("", h.file("f", "CONF"), h.res("symlink", "l", `{"path":"$/link","target":"conf"}`))
	h.apply("symlink.l:delete", h.file("f", "CONF"))
	h.has("Conf")
}

// In an archive too, two spellings are one name: a later entry replaces the
// earlier, as with tar, an upgrade that respells a name does not delete what it
// just placed, and what a file resource manages stays its own.
func TestArchiveSpellings(t *testing.T) {
	c := archiveCtx(t)
	dir := t.TempDir()
	s := archiveSpec(t, dir, buildTar(t, []tarEntry{
		{name: "Docs/", dir: true, mode: 0o755}, {name: "Docs/README", body: "one", mode: 0o644}, {name: "docs/readme", body: "two", mode: 0o644},
		{name: "Conf", body: "archive's", mode: 0o644}, {name: "gone", body: "x", mode: 0o644},
	}), 0)
	must(t, os.Mkdir(s.Path, 0o755))
	mkTree(t, s.Path, "CONF")
	c.Managed = map[string]bool{filepath.Join(s.Path, "CONF"): true}
	_, err := archiveImpl{}.Create(c, s, &archiveObserved{})
	must(t, err)
	if got := listTree(t, s.Path); got != "CONF Docs/ Docs/README gone" || read(t, filepath.Join(s.Path, "docs/README")) != "two" || read(t, filepath.Join(s.Path, "conf")) != "CONF" {
		t.Fatalf("%s: README %q, conf %q", got, read(t, filepath.Join(s.Path, "docs/README")), read(t, filepath.Join(s.Path, "conf")))
	}
	archiveConverged(t, c, s)
	next := archiveSpec(t, dir, buildTar(t, []tarEntry{{name: "docs/readme", body: "three", mode: 0o644}, {name: "conf", body: "archive's", mode: 0o644}}), 0)
	next.Path = s.Path
	must(t, archiveImpl{}.Update(c, next, archiveObserved{SHA256: s.SHA256, Owner: s.Owner, Group: s.Group}, archiveData{}))
	if got := read(t, filepath.Join(s.Path, "docs/readme")); got != "three" || read(t, filepath.Join(s.Path, "conf")) != "CONF" {
		t.Fatalf("readme %q", got)
	}
	if fi, err := os.Lstat(filepath.Join(s.Path, "gone")); err == nil {
		t.Errorf("gone is left: %v", fi)
	}
	archiveConverged(t, c, next)
	must(t, archiveImpl{}.Delete(c, next, archiveData{}))
	if got := listTree(t, s.Path); got != "CONF" {
		t.Errorf("left %s", got)
	}
}
