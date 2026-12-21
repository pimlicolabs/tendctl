package resources

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// cloudConfigPath is cloud-init's config as its modules saw it this boot:
// the base config, drop-ins, vendor data and user data, merged. cloud-init
// writes it, mode 0600, at every boot, under /run (a tmpfs).
const cloudConfigPath = "/run/cloud-init/combined-cloud-config.json"

// cloudConfig returns cloud-init's merged config of this boot. ok is false
// when cloud-init did not run this boot: the file is missing.
func cloudConfig() (cfg map[string]any, ok bool, err error) {
	return readCloudConfig(cloudConfigPath)
}

// readCloudConfig reads a merged cloud-init config. Numbers keep their
// literal text, as json.Number, so cloudTrue reads them as cloud-init does.
// A missing file is not an error: ok is false.
func readCloudConfig(path string) (cfg map[string]any, ok bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read cloud-init's config: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&cfg); err != nil {
		return nil, false, fmt.Errorf("%s: %w", path, err)
	}
	if cfg == nil {
		return nil, false, fmt.Errorf("%s: the config is null, not an object", path)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false, fmt.Errorf("%s: data after the config's object", path)
	}
	return cfg, true, nil
}

// cloudTrue reports whether cloud-init reads v as true: its
// util.translate_bool, without addons. A bool is itself; a string is true
// when, trimmed and lowercased, it is "true", "1", "on" or "yes"; a number
// when its text is "1" (Python's str(1); 1.0 is not); anything else, nil
// and empty values included, is false. A caller that accepts an addon,
// such as manage_etc_hosts' "template", checks it beside cloudTrue.
func cloudTrue(v any) bool {
	switch v := v.(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "on", "yes":
			return true
		}
	case json.Number:
		return v.String() == "1"
	}
	return false
}

// hostsTemplate is the template cloud-init renders /etc/hosts from, by
// family: "debian" gives /etc/cloud/templates/hosts.debian.tmpl, "rhel"
// gives /etc/cloud/templates/hosts.redhat.tmpl, anything else "". The path
// is given whether or not it exists: cloud-init picks
// hosts.<osfamily>.tmpl, and its osfamily is debian for Debian and Ubuntu,
// redhat for Fedora, CentOS Stream, AlmaLinux and Rocky.
func hostsTemplate(family string) string {
	switch family {
	case "debian":
		return "/etc/cloud/templates/hosts.debian.tmpl"
	case "rhel":
		return "/etc/cloud/templates/hosts.redhat.tmpl"
	}
	return ""
}
