package resources

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestFileSpecContent(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString
	binary := []byte{0, 1, 2, 0xff, 0xfe}
	cases := []struct {
		name, spec, err string
		bytes           []byte
	}{
		{"text", `{"path":"/a","content":"hi\n"}`, "", []byte("hi\n")},
		{"base64", `{"path":"/a","content_base64":"` + b64(binary) + `"}`, "", binary},
		{"base64 in lines, as base64 prints it", `{"path":"/a","content_base64":"AAEC\n//4=\n"}`, "", binary},
		{"neither: empty", `{"path":"/a"}`, "", nil},
		{"both", `{"path":"/a","content":"x","content_base64":"eA=="}`, "set content or content_base64, not both", nil},
		{"invalid base64", `{"path":"/a","content_base64":"not base64!"}`, "content_base64 is not valid base64: illegal base64 data", nil},
		{"unpadded base64", `{"path":"/a","content_base64":"eA"}`, "content_base64 is not valid base64", nil},
	}
	for _, c := range cases {
		spec, err := File.Decode(json.RawMessage(c.spec))
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: %v, want %q", c.name, err, c.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		s := spec.(*FileSpec)
		if got := s.bytes(); string(got) != string(c.bytes) {
			t.Errorf("%s: bytes %q, want %q", c.name, got, c.bytes)
		}
		// Desired hashes the bytes written, not the attribute.
		o, err := fileImpl{}.Desired(nil, s)
		if err != nil || o.SHA256 != sha256Hex(c.bytes) {
			t.Errorf("%s: desired %v %v", c.name, o, err)
		}
	}
}

// What validate prints about a sensitive file, on a create as on an update, is
// not in the error: it can quote the file.
func TestFileValidateHidesASensitiveFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	m := myMeta(t, "0600")
	s := &FileSpec{Path: path, Content: "s3cret\n", Mode: m.Mode, Owner: m.Owner, Group: m.Group, Sensitive: true, Validate: "cat %s; false"}
	c := &resource.Ctx{Secret: map[string]bool{}}
	for _, p := range (fileImpl{}).SecretPaths(c, s) {
		c.Secret[p] = true
	}
	rejected := func(when string, err error) {
		t.Helper()
		if err == nil || !strings.HasPrefix(err.Error(), "validate "+path) || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "exit status 1 (output hidden)") {
			t.Errorf("%s: %v", when, err)
		}
	}
	_, err := fileImpl{}.Create(c, s, nil)
	rejected("create", err)
	write(t, path, "old\n", 0o600)
	rejected("update", fileImpl{}.Update(c, s, fileObserved{meta: m, SHA256: sha256Hex([]byte("old\n"))}, placed{}))
	// Shown when nothing hides the file.
	if _, err := (fileImpl{}).Create(&resource.Ctx{}, s, nil); err == nil || !strings.Contains(err.Error(), "s3cret") {
		t.Errorf("not hidden: %v", err)
	}
}

func TestFilePreview(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := os.WriteFile(path, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	preview := func(spec string) resource.Preview {
		t.Helper()
		s, err := File.Decode(json.RawMessage(spec))
		if err != nil {
			t.Fatal(err)
		}
		p, err := fileImpl{}.Preview(&resource.Ctx{}, s.(*FileSpec))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	b64 := base64.StdEncoding.EncodeToString

	// Text given as base64 gets a diff, as text does.
	p := preview(`{"path":"` + path + `","content_base64":"` + b64([]byte("two\n")) + `"}`)
	if !strings.Contains(p.TextDiff, "-one") || !strings.Contains(p.TextDiff, "+two") {
		t.Fatalf("base64 text: %+v", p)
	}
	// Binary content gets none.
	if p := preview(`{"path":"` + path + `","content_base64":"` + b64([]byte{0, 0xff}) + `"}`); p.TextDiff != "" || p.Sensitive {
		t.Fatalf("binary: %+v", p)
	}
	// The same bytes either way: nothing to show.
	if p := preview(`{"path":"` + path + `","content_base64":"` + b64([]byte("one\n")) + `"}`); p.TextDiff != "" {
		t.Fatalf("unchanged: %+v", p)
	}
	if p := preview(`{"path":"` + path + `","content_base64":"` + b64([]byte{0}) + `","sensitive":true}`); !p.Sensitive {
		t.Fatalf("sensitive: %+v", p)
	}
}
