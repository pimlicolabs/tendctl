package resources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCloudTrue(t *testing.T) {
	for _, v := range []any{true, "true", "True", " yes ", "on", "ON", "1", json.Number("1")} {
		if !cloudTrue(v) {
			t.Errorf("cloudTrue(%#v) = false", v)
		}
	}
	for _, v := range []any{false, "false", "no", "off", "0", "", " ", nil, json.Number("0"), json.Number("1.0"), json.Number("2"),
		"template", "localhost", "yes please", []any{"x"}, []any{}, map[string]any{}, map[string]any{"a": true}} {
		if cloudTrue(v) {
			t.Errorf("cloudTrue(%#v) = true", v)
		}
	}
}

func TestReadCloudConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	cfg, ok, err := readCloudConfig(filepath.Join(dir, "missing.json"))
	if cfg != nil || ok || err != nil {
		t.Fatalf("a missing file: %v, %v, %v", cfg, ok, err)
	}

	cfg, ok, err = readCloudConfig(write("good.json", `{"manage_etc_hosts": true, "preserve_hostname": false, "n": 1, "f": 1.0, "s": "template"}`+"\n"))
	if err != nil || !ok {
		t.Fatalf("good: %v, %v", ok, err)
	}
	want := map[string]any{"manage_etc_hosts": true, "preserve_hostname": false, "n": json.Number("1"), "f": json.Number("1.0"), "s": "template"}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("good: %#v", cfg)
	}
	if !cloudTrue(cfg["manage_etc_hosts"]) || !cloudTrue(cfg["n"]) || cloudTrue(cfg["f"]) || cloudTrue(cfg["preserve_hostname"]) || cloudTrue(cfg["missing"]) {
		t.Fatal("cloudTrue of the values read")
	}

	if _, _, err := readCloudConfig(write("empty.json", `{}`)); err != nil {
		t.Fatalf("an empty object: %v", err)
	}

	for name, content := range map[string]string{
		"array.json":     `[]`,
		"truncated.json": `{`,
		"null.json":      `null`,
		"string.json":    `"x"`,
		"empty2.json":    ``,
		"trailing.json":  `{} x`,
		"two.json":       `{} {}`,
	} {
		path := write(name, content)
		if _, ok, err := readCloudConfig(path); err == nil || ok || !strings.HasPrefix(err.Error(), path+": ") {
			t.Errorf("%s: ok %v, err %v", name, ok, err)
		}
	}

	if _, _, err := readCloudConfig(dir); err == nil || !strings.HasPrefix(err.Error(), "read cloud-init's config: ") {
		t.Errorf("a directory: %v", err)
	}
}

func TestHostsTemplate(t *testing.T) {
	for family, want := range map[string]string{
		"debian": "/etc/cloud/templates/hosts.debian.tmpl",
		"rhel":   "/etc/cloud/templates/hosts.redhat.tmpl",
		"":       "",
		"arch":   "",
	} {
		if got := hostsTemplate(family); got != want {
			t.Errorf("hostsTemplate(%q) = %q, want %q", family, got, want)
		}
	}
}
