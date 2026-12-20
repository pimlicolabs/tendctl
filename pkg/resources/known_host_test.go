package resources

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

const (
	// GitHub's ed25519 host key, and its fingerprint as GitHub publishes it.
	testGitHubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	testGitHubFP  = "SHA256:+DiY3wvvV6TuJJhbpZisF/zLDA0zPMSvHdkr4UvCOqU"
	// Another ed25519 key, made with ssh-keygen; testEd25519 and the
	// others are sshkey_test.go's.
	testEd25519b = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFygGoBVUIv0aQVkNmIox9ZqYf7/W5SIXu+5ABc8V89u"
	// Ansible's existing_known_hosts holds this DSA key.
	testDSA = "ssh-dss AAAAB3NzaC1kc3MAAACBALT8YHxZ59d8yX4oQNPbpdK9AMPRQGKFY9X13S2fp4UMPijiB3ETxU1bAyVTjTbsoag065naFt13aIVl+u0MDPfMuYgVJFEorAZkDlBixvT25zpKyQhI4CtHhZ9Y9YWug4xLqSaFUYEPO31Bie7k8xRfDwsHtzTRPp/0zRURwARHAAAAFQDLx2DZMm3cR8cZtbq4zdSvkXLh0wAAAIAalkQYziu2b5dDRQMiFpDLpPdbymyVhDMmRKnXwAB1+dhGyJLGvfe0xO+ibqGXMp1aZ1iC3a/vHTpYKDVqKIIpFg5r0fxAcAZkJR0aRC8RDxW/IclbIliETD71osIT8I47OFc7vAVCWP8JbV3ZYzR+i98WUkmZ4/ZUzsDl2gi7WAAAAIAsdTGwAo4Fs784TdP2tIHCqxAIz2k4tWmZyeRmXkH5K/P1o9XSh3RNxvFKK7BY6dQK+h9jLunMBs0SCzhMoTcXaJq331kmLJltjq5peo0PnLGnQz5pas0PD7p7gb+soklmHoVp7J2oMC/U4N1Rxr6g9sv8Rpsf1PTPDT3sEbze6A=="
	// testEd25519b's line for b.example and for [git.tend.test]:2222, as
	// ssh-keygen -H (OpenSSH 9.6) hashed them.
	testHashedB   = "|1|y6N8IzhZooBL5vdyz+giJxKt1so=|riYMoVefebZwv0+8bViVAe/5QQ0="
	testHashedGit = "|1|c7CjMm3G51rbhZ+tsrqvvIbazA4=|DKS+btQLm4nj9HB4awSQbIQp2RM="
	// An RSA host key certified by an ed25519 CA, made with ssh-keygen -s.
	testRSACert = "ssh-rsa-cert-v01@openssh.com AAAAHHNzaC1yc2EtY2VydC12MDFAb3BlbnNzaC5jb20AAAAgzvWgfuYWCGq+rREkAhyYaD4W0Pz67S2nnUcqYMFKK1MAAAADAQABAAABAQCoPmaFSryFLP9RM5dJT7rohAEDZPEuqYgMyhEqcTyl8xwpOr6yQ4BIyRKVpl8p7lfuYJ1AnV0Bqt8/p0un1SM60OeAteSJnPDIDN4QYSOX4++QiVrVZkL7b3hV6VxRsQ+1XLWNA3in6dTzVFobeaVaBYFPNrdvgHQiFnKaNw9rKPbWPHK0FHPZNr95S3Y03vMGzI1SAs7CCT9JNgvTiSEJCrZ7TJHcn83fRrQFftm421sKcr4/vyvIR/pk6cKqMjLzNhvzVNfHvX+9u1j7jh79NGnEmdHjADRe2DSttw/QoYM1lktBX7zzvfLGmymqc9szfMB4L3I6vu/BrKpnk6+1AAAAAAAAAAAAAAACAAAAAXgAAAAHAAAAA2EudAAAAAAAAAAA//////////8AAAAAAAAAAAAAAAAAAAAzAAAAC3NzaC1lZDI1NTE5AAAAIAVMM/Spdn9ZPyy9JBl4rDwBjpKXDo/we3V59TtHFjl8AAAAUwAAAAtzc2gtZWQyNTUxOQAAAEAN/cyj2YIxGZBvgX04i5yGj9crAZCak3eISNk7dcWSOTpsuwhEA6m0CM7NH0dJIDemCc6uZE2D+1MGGP8dGdkD"
)

func decodeKnownHost(raw string) (*KnownHostSpec, error) {
	spec, err := KnownHost.Decode(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return spec.(*KnownHostSpec), nil
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestKnownHostNormalize(t *testing.T) {
	ed, ec, rsa, gh := jsonString(testEd25519), jsonString(testECDSA256), jsonString(testRSA), jsonString(testGitHubKey)
	for _, tc := range []struct {
		raw, id string
		names   []string
		keys    []string
		port    string
	}{
		{`{"hosts":["github.com"],"keys":[` + gh + `]}`, "github.com", []string{"github.com"}, []string{testGitHubKey}, "22"},
		{`{"hosts":["git.example.com","203.0.113.5"],"keys":[` + ed + `],"port":"2222","user":"deploy"}`,
			"[203.0.113.5]:2222,[git.example.com]:2222 (user deploy)", []string{"[git.example.com]:2222", "[203.0.113.5]:2222"}, nil, "2222"},
		{`{"hosts":["*.example.com"],"keys":[` + ed + `],"marker":"cert-authority"}`, "@cert-authority *.example.com", nil, nil, "22"},
		{`{"hosts":["*"],"keys":[` + jsonString(testEd25519Cert) + `],"marker":"revoked"}`, "@revoked *", nil, []string{testEd25519Cert}, "22"},
		// Lowercased, written in the config's order, the ID sorted.
		{`{"hosts":["Host.Tend.Test","A.tend.test"],"keys":[` + ed + `]}`, "a.tend.test,host.tend.test", []string{"host.tend.test", "a.tend.test"}, nil, "22"},
		{`{"hosts":["h"],"keys":[` + ed + `],"port":"02222"}`, "[h]:2222", nil, nil, "2222"},
		{`{"hosts":["h"],"keys":[` + ed + `],"port":"022"}`, "h", nil, nil, "22"},
		{`{"hosts":["h"],"keys":[` + ed + `],"port":"65535"}`, "[h]:65535", nil, nil, "65535"},
		{`{"hosts":["2001:DB8::1"],"keys":[` + ed + `]}`, "2001:db8::1", nil, nil, "22"},
		{`{"hosts":["2001:db8::1"],"keys":[` + ed + `],"port":"2222"}`, "[2001:db8::1]:2222", nil, nil, "2222"},
		{`{"hosts":["*.tend.test","!bastion.tend.test"],"keys":[` + ed + `],"port":"2222"}`,
			"![bastion.tend.test]:2222,[*.tend.test]:2222", []string{"[*.tend.test]:2222", "![bastion.tend.test]:2222"}, nil, "2222"},
		{`{"hosts":["*.tend.test","!bastion.tend.test"],"keys":[` + ed + `]}`, "!bastion.tend.test,*.tend.test", nil, nil, "22"},
		// A "!" pattern that excludes some of a pattern's hosts, or not for
		// certain all of them ("a*" matches "abc", "!a?" does not), stays.
		{`{"hosts":["*.tend.test","!*.b.tend.test"],"keys":[` + ed + `]}`, "!*.b.tend.test,*.tend.test", nil, nil, "22"},
		{`{"hosts":["a*","!a?"],"keys":[` + ed + `]}`, "!a?,a*", nil, nil, "22"},
		{`{"hosts":["git.tend.test","!*.example.com"],"keys":[` + ed + `]}`, "!*.example.com,git.tend.test", nil, nil, "22"},
		// Keys: the comment and blanks go, the order stays.
		{`{"hosts":["h"],"keys":[` + jsonString("  "+strings.Replace(testRSA, " ", "\t", 1)+" a comment ") + `,` + ec + `]}`, "h", nil, []string{testRSA, testECDSA256}, "22"},
		{`{"hosts":["h"],"keys":[]}`, "h", nil, []string{}, "22"},
		{`{"hosts":["h"],"keys":null}`, "h", nil, []string{}, "22"},
		{`{"hosts":["h"],"keys":[` + rsa + `],"hash":true}`, "h", nil, nil, "22"},
		{`{"hosts":["h"],"keys":[` + rsa + `],"hash":false,"marker":"revoked"}`, "@revoked h", nil, nil, "22"},
		{`{"hosts":["host-1:x"],"keys":[` + ed + `]}`, "host-1:x", nil, nil, "22"},
		// Only ASCII letters are lowercased, as ssh lowercases them: U+212A
		// (KELVIN SIGN) stays, and so does É.
		{`{"hosts":["\u212a.Tend.test","\u00c9.tend.test"],"keys":[` + ed + `]}`, "\u00c9.tend.test,\u212a.tend.test", []string{"\u212a.tend.test", "\u00c9.tend.test"}, nil, "22"},
	} {
		s, err := decodeKnownHost(tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if id := KnownHost.ID(s); id != tc.id {
			t.Errorf("%s: ID %q, want %q", tc.raw, id, tc.id)
		}
		if tc.names != nil && !reflect.DeepEqual(s.names(), tc.names) {
			t.Errorf("%s: names %q, want %q", tc.raw, s.names(), tc.names)
		}
		if tc.keys != nil && !reflect.DeepEqual(s.Keys, tc.keys) {
			t.Errorf("%s: keys %q, want %q", tc.raw, s.Keys, tc.keys)
		}
		if s.Port != tc.port {
			t.Errorf("%s: port %q, want %q", tc.raw, s.Port, tc.port)
		}
		// The stored spec keeps keys = [] as a list.
		if raw, _ := json.Marshal(s); !strings.Contains(string(raw), `"keys":[`) {
			t.Errorf("%s: stored as %s", tc.raw, raw)
		}
	}

	edBlob := strings.TrimPrefix(testEd25519, "ssh-ed25519 ")
	for _, tc := range []struct{ raw, err string }{
		{`{"hosts":[],"keys":[]}`, "hosts must list at least one name"},
		{`{"keys":[]}`, "hosts must list at least one name"},
		{`{"hosts":[""],"keys":[]}`, "hosts: a name is empty"},
		{`{"hosts":["!"],"keys":[]}`, "hosts: a name is empty"},
		{`{"hosts":["a b"],"keys":[]}`, `hosts: "a b" holds a blank or a control character`},
		{`{"hosts":["a\tb"],"keys":[]}`, "holds a blank or a control character"},
		{`{"hosts":["a\u0000"],"keys":[]}`, "holds a blank or a control character"},
		{`{"hosts":["a,b"],"keys":[]}`, `hosts: "a,b": write one name per element`},
		{`{"hosts":["[a]:2222"],"keys":[]}`, "set port for a port other than 22"},
		{`{"hosts":["#a"],"keys":[]}`, `hosts: "#a" cannot start with "#"`},
		{`{"hosts":["@cert-authority"],"keys":[]}`, `cannot start with "@"`},
		{`{"hosts":["|1|abc"],"keys":[]}`, `cannot start with "|"`},
		{`{"hosts":["host.tend.test:2222"],"keys":[]}`, `hosts: "host.tend.test:2222": set port = 2222 instead`},
		{`{"hosts":["a","A"],"keys":[]}`, `hosts: "a" is listed twice`},
		{`{"hosts":["!a","!b"],"keys":[]}`, `every name is a "!" pattern`},
		// A name its own "!" patterns exclude: ssh never trusts its keys.
		{`{"hosts":["git.tend.test","!git.tend.test"],"keys":[` + jsonString(testEd25519) + `]}`,
			`hosts: "!git.tend.test" excludes "git.tend.test": ssh never trusts the keys for a name its own line excludes`},
		{`{"hosts":["!GIT.tend.test","git.tend.test"],"keys":[]}`, `hosts: "!git.tend.test" excludes "git.tend.test"`},
		{`{"hosts":["*.tend.test","!*.tend.test"],"keys":[],"marker":"cert-authority"}`, `hosts: "!*.tend.test" excludes "*.tend.test"`},
		{`{"hosts":["*.tend.test","git.tend.test","!*.tend.test"],"keys":[]}`, `hosts: "!*.tend.test" excludes "*.tend.test"`},
		{`{"hosts":["a.tend.test","git.tend.test","!git.*"],"keys":[]}`, `hosts: "!git.*" excludes "git.tend.test"`},
		{`{"hosts":["h","!*"],"keys":[]}`, `hosts: "!*" excludes "h"`},
		{`{"hosts":["h1","!h?"],"keys":[],"port":"2222"}`, `hosts: "!h?" excludes "h1"`},
		{`{"hosts":["a?.tend.test","!*.tend.test"],"keys":[]}`, `hosts: "!*.tend.test" excludes "a?.tend.test"`},
		{`{"hosts":["h"],"keys":[],"port":"2222-2223"}`, `port "2222-2223" must be one port from 1 to 65535, such as "2222"`},
		{`{"hosts":["h"],"keys":[],"port":"0"}`, `port "0" must be one port from 1 to 65535`},
		{`{"hosts":["h"],"keys":[],"port":"65536"}`, `port "65536" must be one port`},
		{`{"hosts":["h"],"keys":[],"port":" 22"}`, `port " 22" must be one port`},
		{`{"hosts":["h"],"keys":[` + jsonString("github.com "+testGitHubKey) + `]}`, "keys: this is a known_hosts line: put its names in hosts and its key in keys"},
		{`{"hosts":["h"],"keys":[` + jsonString("@cert-authority *.example.com "+testEd25519+" ca") + `]}`, "keys: this is a known_hosts line"},
		{`{"hosts":["h"],"keys":[` + jsonString(testHashedB+" "+testEd25519b) + `]}`, "keys: this is a known_hosts line"},
		{`{"hosts":["h"],"keys":[` + jsonString("ssh-ed25519 "+edBlob[:52]) + `]}`, "keys: invalid ssh-ed25519 key: ssh: short read"},
		{`{"hosts":["h"],"keys":[` + jsonString(testDSA) + `]}`, "keys: ssh-dss (DSA) keys are not supported"},
		{`{"hosts":["h"],"keys":["ssh-ed25519"]}`, `keys: a public key is written "<type> <base64> [comment]"`},
		{`{"hosts":["h"],"keys":["ssh-ed25519 not*base64"]}`, "keys: the key data is not base64"},
		{`{"hosts":["h"],"keys":[` + jsonString("ssh-rsa "+edBlob) + `]}`, "keys: the key data is a ssh-ed25519 key, not ssh-rsa"},
		{`{"hosts":["h"],"keys":[` + jsonString("ssh-ed25519 "+edBlob[:40]+"\n"+edBlob[40:]) + `]}`, "keys: a key is one line"},
		{`{"hosts":["h"],"keys":[` + jsonString(testEd25519Cert) + `]}`, `keys: a certificate can only be revoked (marker = "revoked"); pin the key of the CA that signs it with marker = "cert-authority"`},
		{`{"hosts":["h"],"keys":[` + jsonString(testEd25519Cert) + `],"marker":"cert-authority"}`, "keys: a certificate can only be revoked"},
		{`{"hosts":["h"],"keys":[` + ed + `,` + jsonString(testEd25519+" again") + `]}`, "keys: ssh-ed25519 key listed twice"},
		{`{"hosts":["h"],"keys":[],"marker":"@cert-authority"}`, `marker is written without "@": "cert-authority"`},
		{`{"hosts":["h"],"keys":[],"marker":"@revoked"}`, `marker is written without "@": "revoked"`},
		{`{"hosts":["h"],"keys":[],"marker":"ca"}`, `marker must be "cert-authority" or "revoked"`},
		{`{"hosts":["h"],"keys":[],"marker":"revoked","hash":true}`, "hash cannot be true with a marker"},
		{`{"hosts":["*.tend.test"],"keys":[],"hash":true}`, `hash cannot be true with a pattern such as "*.tend.test"`},
		{`{"hosts":["h","!g"],"keys":[],"hash":true}`, `hash cannot be true with a pattern such as "!g"`},
		{`{"hosts":["h?"],"keys":[],"hash":true}`, "hash cannot be true with a pattern"},
		{`{"hosts":["h"],"keys":[],"user":"my user"}`, `user "my user" must be a user or group name`},
		{`{"hosts":["h"],"keys":[],"path":"/etc/x"}`, "unknown field"},
	} {
		_, err := decodeKnownHost(tc.raw)
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v, want %q", tc.raw, err, tc.err)
		}
	}
}

// TestKnownHostExcludes checks excludes against ssh's match_pattern for
// names, and its certainty for patterns.
func TestKnownHostExcludes(t *testing.T) {
	for _, tc := range []struct {
		p, n string
		want bool
	}{
		{"git.tend.test", "git.tend.test", true},
		{"git.tend.test", "git.tend.tes", false},
		{"git.tend.tes", "git.tend.test", false},
		{"*", "", true},
		{"*", "anything", true},
		{"*.tend.test", "git.tend.test", true},
		{"*.tend.test", ".tend.test", true},
		{"*.tend.test", "tend.test", false},
		{"git.*", "git.tend.test", true},
		{"g*t*t", "git.tend.test", true},
		{"g*x*t", "git.tend.test", false},
		{"?it.tend.test", "git.tend.test", true},
		{"?", "", false},
		{"h?", "h", false},
		{"**", "h", true},
		{"2001:db8::*", "2001:db8::1", true},
		// Patterns: certain only.
		{"*.tend.test", "*.tend.test", true},
		{"*", "*.tend.test", true},
		{"*.tend.test", "a?.tend.test", true},
		{"??.tend.test", "a?.tend.test", true},
		{"a?", "a*", false},
		{"a", "?", false},
		{"?", "*", false},
		{"*.b.tend.test", "*.tend.test", false},
		{"git.tend.test", "*.tend.test", false},
	} {
		if got := excludes(tc.p, tc.n); got != tc.want {
			t.Errorf("excludes(%q, %q) = %v, want %v", tc.p, tc.n, got, tc.want)
		}
	}
}

// testRule is the rule of hosts and keys, at port 22 without a marker.
func testRule(t *testing.T, names []string, keys ...string) knownHostRule {
	t.Helper()
	s := &KnownHostSpec{Hosts: names, Keys: keys}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	return s.rule()
}

func TestParseKnownHostLine(t *testing.T) {
	ed := testEd25519
	rsaBlob := strings.Fields(testRSA)[1]
	certBlob := strings.Fields(testRSACert)[1]
	skBlob := strings.Fields(testSKECDSA)[1]
	for _, tc := range []struct {
		line          string
		ok            bool
		marker, hosts string
		elements      []string
	}{
		{"a,b " + ed + " comment\n", true, "", "a,b", []string{"a", "b"}},
		{" \t a\t" + strings.Replace(ed, " ", "\t ", 1) + "\r\n", true, "", "a", []string{"a"}},
		{"a " + ed, true, "", "a", []string{"a"}},
		{"@cert-authority *.x " + ed + "\n", true, "cert-authority", "*.x", []string{"*.x"}},
		{"@revoked\t*\t" + strings.Replace(ed, " ", "\t", 1) + "\n", true, "revoked", "*", []string{"*"}},
		{"  @revoked   a,b " + ed + "\n", true, "revoked", "a,b", []string{"a", "b"}},
		{testHashedB + " " + testEd25519b + "\n", true, "", testHashedB, []string{testHashedB}},
		{testHashedB + ",c " + testEd25519b + "\n", true, "", testHashedB + ",c", []string{testHashedB + ",c"}},
		// sshkey_read's start: a key of a type tend refuses still counts.
		{"example.com " + testDSA + " root@freezer\n", true, "", "example.com", []string{"example.com"}},
		{"a,,b " + ed + "\n", true, "", "a,,b", []string{"a", "", "b"}},
		// A marker ends at the line's first space, or at a tab when the
		// line has no space, as check_markers ends it.
		{"@cert-authority\t*.x\t" + strings.Replace(ed, " ", "\t", 1) + "\n", true, "cert-authority", "*.x", []string{"*.x"}},
		{"@cert-authority *.x\t" + ed + "\n", true, "cert-authority", "*.x", []string{"*.x"}},
		// No key.
		{"\n", false, "", "", nil},
		{" \t\r\n", false, "", "", nil},
		{"# a " + ed + "\n", false, "", "", nil},
		{"  # a " + ed + "\n", false, "", "", nil},
		{"remote-host.net\n", false, "", "", nil},
		{"remote-host.net ssh-ed25519\n", false, "", "", nil},
		{"remote-host.net ssh-ed25519 \n", false, "", "", nil},
		{"remote-host.net # " + ed + "\n", false, "", "", nil},
		{"@cert-authority\n", false, "", "", nil},
		{"@cert-authority *.x\n", false, "", "", nil},
		{"@cert-authority @revoked *.x " + ed + "\n", false, "", "", nil},
		{"@cert-authorityx *.x " + ed + "\n", false, "", "", nil},
		{"@other *.x " + ed + "\n", false, "", "", nil},
		{"a ssh-ed25519 not*base64\n", false, "", "", nil},
		{"a ssh-rsa " + strings.TrimPrefix(ed, "ssh-ed25519 ") + "\n", false, "", "", nil},
		{"a ssh-ed25519 AAAA\n", false, "", "", nil},
		{"a ssh-ed25519 AAAAC3Nz\n", false, "", "", nil},
		{"@cert-authority\t*.x " + ed + "\n", false, "", "", nil},
		{"@revoked\t* " + ed + "\n", false, "", "", nil},
		{"@cert-authority\t*.x\t" + ed + "\n", false, "", "", nil},
		{"a RSA " + rsaBlob + "\n", false, "", "", nil},
		{"a rsa " + rsaBlob + "\n", false, "", "", nil},
		{"a ED25519 " + strings.Fields(ed)[1] + "\n", false, "", "", nil},
		{"a ssh-rsa " + certBlob + "\n", false, "", "", nil},
		{"a rsa-sha2-512 " + certBlob + "\n", false, "", "", nil},
		{"a ecdsa-sha2-nistp384 " + strings.Fields(testECDSA256)[1] + "\n", false, "", "", nil},
	} {
		l, ok := parseKnownHostLine(tc.line)
		if ok != tc.ok {
			t.Errorf("%q: ok %v", tc.line, ok)
			continue
		}
		if !ok {
			continue
		}
		if l.marker != tc.marker || l.hosts != tc.hosts || !reflect.DeepEqual(l.elements(), tc.elements) {
			t.Errorf("%q: marker %q hosts %q elements %q", tc.line, l.marker, l.hosts, l.elements())
		}
		if got := tc.line[l.start:l.end]; got != tc.hosts {
			t.Errorf("%q: hosts at %d:%d is %q", tc.line, l.start, l.end, got)
		}
	}

	// The key's type, from its data: a signature algorithm's name in the
	// type field stands for its key's type, as OpenSSH reads it (checked on
	// 8.0 and 10.0); short names such as RSA are refused above.
	for line, typ := range map[string]string{
		"a " + ed:                   "ssh-ed25519",
		"a rsa-sha2-512 " + rsaBlob: "ssh-rsa",
		"a rsa-sha2-256 " + rsaBlob: "ssh-rsa",
		"@revoked a rsa-sha2-512-cert-v01@openssh.com " + certBlob: "ssh-rsa-cert-v01@openssh.com",
		"@revoked a rsa-sha2-256-cert-v01@openssh.com " + certBlob: "ssh-rsa-cert-v01@openssh.com",
		"a webauthn-sk-ecdsa-sha2-nistp256@openssh.com " + skBlob:  "sk-ecdsa-sha2-nistp256@openssh.com",
		"a " + testSKECDSA: "sk-ecdsa-sha2-nistp256@openssh.com",
	} {
		if l, ok := parseKnownHostLine(line); !ok || l.typ != typ {
			t.Errorf("%q: %v, type %q, want %q", line, ok, l.typ, typ)
		}
	}
}

func TestKnownHostEntries(t *testing.T) {
	ed, edb := testEd25519, testEd25519b
	fpEd := "SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis"
	fpEdb := "SHA256:bi7X04J8v/aa8RcBDE1rMlQ5KpT8FsYQFMtLqJ8wmYE"
	// pyinfra's false matches, its malformed lines, and lines that do hold
	// remote-host.net.
	content := strings.Join([]string{
		"[remote-host.net]:2222 " + ed,
		"other-remote-host.net " + ed,
		"remote-host.net.example " + ed,
		"x.example " + ed + " remote-host.net",
		"# remote-host.net " + ed,
		"@cert-authority remote-host.net " + ed,
		"remote-host.net",
		"remote-host.net ssh-ed25519",
		"@cert-authority",
		"Remote-Host.NET " + ed,
		"alias,remote-host.net " + edb + " comment",
		"remote-host.net,REMOTE-HOST.net\t" + ed + "\r",
		"example.com " + testDSA,
		"remote-host.net " + testDSA,
		"",
	}, "\n")
	r := testRule(t, []string{"remote-host.net", "example.com"})
	got := knownHostEntries([]byte(content), r)
	want := []string{
		"example.com ssh-dss SHA256:PnpieTfiVuQdv2ZmUc7TInYrI2YBDchssQSjC972WLU",
		"remote-host.net ssh-dss SHA256:PnpieTfiVuQdv2ZmUc7TInYrI2YBDchssQSjC972WLU",
		"remote-host.net ssh-ed25519 " + fpEdb,
		"remote-host.net ssh-ed25519 " + fpEd,
		"remote-host.net ssh-ed25519 " + fpEd,
		"remote-host.net ssh-ed25519 " + fpEd,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("entries:\n%q\nwant\n%q", got, want)
	}
	if got := knownHostEntries(nil, r); got == nil || len(got) != 0 {
		t.Errorf("no file: %#v", got)
	}

	// Marker lines are another resource's.
	ca := r
	ca.Marker = "cert-authority"
	if got := knownHostEntries([]byte(content), ca); !reflect.DeepEqual(got, []string{"remote-host.net ssh-ed25519 " + fpEd}) {
		t.Errorf("cert-authority: %q", got)
	}

	// Hashed names, checked against ssh-keygen -H; " (hashed)" only when
	// hash is set. A hashed name with others after a comma is never
	// matched, as ssh never matches it.
	hashed := testHashedB + " " + edb + "\n" + testHashedGit + " " + edb + "\n" + testHashedB + ",b.example " + edb + "\n"
	r = testRule(t, []string{"b.example"})
	if got := knownHostEntries([]byte(hashed), r); !reflect.DeepEqual(got, []string{"b.example ssh-ed25519 " + fpEdb}) {
		t.Errorf("hashed, hash unset: %q", got)
	}
	for _, h := range []bool{true, false} {
		r.Hash = &h
		if got := knownHostEntries([]byte(hashed), r); !reflect.DeepEqual(got, []string{"b.example (hashed) ssh-ed25519 " + fpEdb}) {
			t.Errorf("hashed, hash %v: %q", h, got)
		}
	}
	s := &KnownHostSpec{Hosts: []string{"git.tend.test"}, Keys: []string{edb}, Port: "2222"}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	if got := knownHostEntries([]byte(hashed), s.rule()); !reflect.DeepEqual(got, []string{"[git.tend.test]:2222 ssh-ed25519 " + fpEdb}) {
		t.Errorf("hashed with a port: %q", got)
	}

	// The "!" patterns of a line apply to every name on it, so an entry
	// shows them, lowercased, sorted, each once; a "!" pattern has no entry
	// of its own. Names compare by ASCII case only: U+212A is no "k". A
	// signature algorithm's name is its key's type.
	content = strings.Join([]string{
		"*.t,!b.t " + ed,
		"*.t " + ed,
		"x,*.t,!Z.t,!b.t,!z.t " + ed,
		"other,!b.t " + ed,
		"!b.t " + ed,
		"\u212a.t " + ed,
		"K.t rsa-sha2-512 " + strings.Fields(testRSA)[1],
		"",
	}, "\n")
	s = &KnownHostSpec{Hosts: []string{"*.t", "!b.t", "k.t"}, Keys: []string{testRSA}}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	want = []string{
		"*.t ssh-ed25519 " + fpEd,
		"*.t,!b.t ssh-ed25519 " + fpEd,
		"*.t,!b.t,!z.t ssh-ed25519 " + fpEd,
		"k.t ssh-rsa SHA256:HG029ORyZxHci97Mx4FIKm4kB54IlWzBfJiBSG60gJM",
	}
	if got := knownHostEntries([]byte(content), s.rule()); !reflect.DeepEqual(got, want) {
		t.Errorf("negations:\n%q\nwant\n%q", got, want)
	}
	o, _ := knownHostImpl{}.Desired(nil, s)
	if want := []string{"*.t,!b.t ssh-rsa SHA256:HG029ORyZxHci97Mx4FIKm4kB54IlWzBfJiBSG60gJM", "k.t,!b.t ssh-rsa SHA256:HG029ORyZxHci97Mx4FIKm4kB54IlWzBfJiBSG60gJM"}; !reflect.DeepEqual(o.Entries, want) {
		t.Errorf("desired with negations: %q", o.Entries)
	}
}

func TestKnownHostDesired(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{`{"hosts":["github.com"],"keys":[` + jsonString(testGitHubKey) + `]}`, []string{"github.com ssh-ed25519 " + testGitHubFP}},
		{`{"hosts":["github.com"],"keys":[` + jsonString(testGitHubKey) + `],"hash":true}`, []string{"github.com (hashed) ssh-ed25519 " + testGitHubFP}},
		{`{"hosts":["github.com"],"keys":[` + jsonString(testGitHubKey) + `],"hash":false}`, []string{"github.com ssh-ed25519 " + testGitHubFP}},
		{`{"hosts":["github.com","140.82.121.4"],"keys":[` + jsonString(testRSA) + `,` + jsonString(testGitHubKey) + `],"port":"443"}`, []string{
			"[140.82.121.4]:443 ssh-ed25519 " + testGitHubFP,
			"[140.82.121.4]:443 ssh-rsa SHA256:HG029ORyZxHci97Mx4FIKm4kB54IlWzBfJiBSG60gJM",
			"[github.com]:443 ssh-ed25519 " + testGitHubFP,
			"[github.com]:443 ssh-rsa SHA256:HG029ORyZxHci97Mx4FIKm4kB54IlWzBfJiBSG60gJM",
		}},
		{`{"hosts":["github.com"],"keys":[]}`, []string{}},
	} {
		s, err := decodeKnownHost(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		o, err := knownHostImpl{}.Desired(nil, s)
		if err != nil || !reflect.DeepEqual(o.Entries, tc.want) {
			t.Errorf("%s: %q, %v", tc.raw, o.Entries, err)
		}
	}
}

// unhash writes each hashed name of content that is one of r's names as
// HASH(<name>), so outputs with random salts compare.
func unhash(content []byte, r knownHostRule) string {
	var out []string
	for _, line := range splitLines(content) {
		if l, ok := parseKnownHostLine(line); ok && strings.HasPrefix(l.hosts, "|") {
			if n := r.match(l.hosts); n >= 0 {
				line = l.withHosts(line, []string{"HASH(" + r.Names[n] + ")"})
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "")
}

func TestConvergeKnownHosts(t *testing.T) {
	K, K2, O := testEd25519, testECDSA256, testEd25519b
	yes, no := true, false
	for _, tc := range []struct {
		name    string
		content *string // nil: no file
		names   []string
		keys    []string
		marker  string
		hash    *bool
		want    string
		orig    []int // the originals' indexes
		// restored is restore after converge, when it is not the input.
		restored *string
	}{
		{name: "missing", names: []string{"a"}, keys: []string{K}, want: "a " + K + "\n", restored: ptr("")},
		{name: "empty", content: ptr(""), names: []string{"a"}, keys: []string{K}, want: "a " + K + "\n"},
		{name: "names in one line, keys in order", content: ptr("# x\n"), names: []string{"b", "a"}, keys: []string{K2, K},
			want: "# x\nb,a " + K2 + "\nb,a " + K + "\n"},
		{name: "no trailing newline", content: ptr("# x"), names: []string{"a"}, keys: []string{K},
			want: "# x\na " + K + "\n", restored: ptr("# x\n")},
		{name: "converged", content: ptr("x " + O + "\na,b " + K + " c\n"), names: []string{"a", "b"}, keys: []string{K},
			want: "x " + O + "\na,b " + K + " c\n", orig: []int{1}},
		{name: "converged, other case", content: ptr("A " + K + "\n"), names: []string{"a"}, keys: []string{K},
			want: "A " + K + "\n", orig: []int{0}},
		{name: "stale keys", content: ptr("a " + O + "\nx " + O + "\na " + K + "\nb " + testDSA + "\n"), names: []string{"a", "b"}, keys: []string{K},
			want: "x " + O + "\na " + K + "\nb " + K + "\n", orig: []int{0, 2, 3}},
		{name: "taken off a shared line", content: ptr("alias,a,b " + O + " old\n"), names: []string{"a"}, keys: []string{K},
			want: "alias,b " + O + " old\na " + K + "\n", orig: []int{0}},
		{name: "kept on a shared line", content: ptr("alias,a\t" + K + " c\n"), names: []string{"a", "z"}, keys: []string{K},
			want: "alias,a\t" + K + " c\nz " + K + "\n", orig: []int{0}},
		{name: "duplicate lines", content: ptr("a " + K + "\nx\na " + K + "\n"), names: []string{"a"}, keys: []string{K},
			want: "a " + K + "\nx\n", orig: []int{0, 2}},
		{name: "duplicate names", content: ptr("a,A,b " + K + "\n"), names: []string{"a"}, keys: []string{K},
			want: "a,b " + K + "\n", orig: []int{0}},
		{name: "some pairs present", content: ptr("a " + K + "\n"), names: []string{"a", "b"}, keys: []string{K, K2},
			want: "a " + K + "\nb " + K + "\na,b " + K2 + "\n", orig: []int{0}},
		{name: "to hashed", content: ptr("x\na,c " + K + "\n"), names: []string{"a", "b"}, keys: []string{K}, hash: &yes,
			want: "x\nc " + K + "\nHASH(a) " + K + "\nHASH(b) " + K + "\n", orig: []int{1}},
		{name: "hashed kept", content: ptr(testHashedB + " " + O + "\n"), names: []string{"b.example"}, keys: []string{O}, hash: &yes,
			want: "HASH(b.example) " + O + "\n", orig: []int{0}},
		{name: "to clear", content: ptr(testHashedB + " " + O + "\n" + testHashedGit + " " + O + "\n"), names: []string{"b.example"}, keys: []string{O}, hash: &no,
			want: testHashedGit + " " + O + "\nb.example " + O + "\n", orig: []int{0}},
		{name: "hash unset keeps either", content: ptr(testHashedB + " " + O + "\nc " + O + "\n"), names: []string{"b.example", "c"}, keys: []string{O},
			want: "HASH(b.example) " + O + "\nc " + O + "\n", orig: []int{0, 1}},
		{name: "hashed with commas is foreign", content: ptr(testHashedB + ",x " + O + "\n"), names: []string{"b.example"}, keys: []string{O},
			want: testHashedB + ",x " + O + "\nb.example " + O + "\n"},
		{name: "markers apart", content: ptr("@cert-authority *.x " + K + "\n*.x " + O + "\n@revoked *.x " + O + "\n"), names: []string{"*.x"}, keys: []string{K2},
			want: "@cert-authority *.x " + K + "\n@revoked *.x " + O + "\n*.x " + K2 + "\n", orig: []int{1}},
		{name: "cert-authority", content: ptr("@cert-authority *.x " + K + "\n*.x " + O + "\n"), names: []string{"*.x", "!b.x"}, keys: []string{K2}, marker: "cert-authority",
			want: "*.x " + O + "\n@cert-authority *.x,!b.x " + K2 + "\n", orig: []int{0}},
		{name: "keys []", content: ptr("a " + K + "\nb " + K + "\nalias,a " + O + "\n"), names: []string{"a"}, keys: []string{},
			want: "b " + K + "\nalias " + O + "\n", orig: []int{0, 2}},
		{name: "keys [] without entries", content: ptr("b " + K + "\n"), names: []string{"a"}, keys: []string{},
			want: "b " + K + "\n"},
		{name: "negated patterns", content: ptr("*.t,!b.t " + K + "\n"), names: []string{"*.t", "!b.t"}, keys: []string{K},
			want: "*.t,!b.t " + K + "\n", orig: []int{0}},
		{name: "crlf", content: ptr("x\r\nb,a " + O + "\r\n"), names: []string{"a"}, keys: []string{K},
			want: "x\r\nb " + O + "\r\na " + K + "\n", orig: []int{1}},
		{name: "last line without newline", content: ptr("x\nb,a " + O), names: []string{"a"}, keys: []string{K},
			want: "x\nb " + O + "\na " + K + "\n", orig: []int{1}},
		{name: "last line goes", content: ptr("x\na " + O), names: []string{"a"}, keys: []string{K},
			want: "x\na " + K + "\n", orig: []int{1}},
		{name: "malformed lines stay", content: ptr("a\na ssh-ed25519\n@cert-authority\n# a " + K + "\n"), names: []string{"a"}, keys: []string{K},
			want: "a\na ssh-ed25519\n@cert-authority\n# a " + K + "\na " + K + "\n"},
		// ssh applies a "!" pattern only to the names on its line: the
		// names count only on lines with exactly the spec's "!" patterns.
		{name: "negation missing from the line", content: ptr("@cert-authority *.x " + K + "\n"), names: []string{"*.x", "!b.x"}, keys: []string{K}, marker: "cert-authority",
			want: "@cert-authority *.x,!b.x " + K + "\n", orig: []int{0}},
		{name: "negation missing, line shared", content: ptr("*.x,o " + K + "\n"), names: []string{"*.x", "!b.x"}, keys: []string{K},
			want: "o " + K + "\n*.x,!b.x " + K + "\n", orig: []int{0}},
		{name: "names apart, each with the negations", content: ptr("a.*,!x " + K + "\nb.*,!X " + K + "\n"), names: []string{"a.*", "b.*", "!x"}, keys: []string{K},
			want: "a.*,!x " + K + "\nb.*,!X " + K + "\n", orig: []int{0, 1}},
		{name: "negations in another order and case", content: ptr("!B.x,*.x,!b.x " + K + "\n"), names: []string{"*.x", "!b.x"}, keys: []string{K},
			want: "!B.x,*.x,!b.x " + K + "\n", orig: []int{0}},
		{name: "a negation of the spec on others' line", content: ptr("o,!b.x " + K + "\n"), names: []string{"*.x", "!b.x"}, keys: []string{K},
			want: "o,!b.x " + K + "\n*.x,!b.x " + K + "\n"},
		{name: "another negation excludes the name", content: ptr("k,!*.t " + K + "\n"), names: []string{"k"}, keys: []string{K},
			want: "k " + K + "\n", orig: []int{0}},
		{name: "another negation stays with others", content: ptr("k,o,!*.t " + K + "\n"), names: []string{"k"}, keys: []string{K},
			want: "o,!*.t " + K + "\nk " + K + "\n", orig: []int{0}},
		{name: "an extra negation", content: ptr("*.x,!b.x,!c.x " + K + "\n"), names: []string{"*.x", "!b.x"}, keys: []string{K},
			want: "*.x,!b.x " + K + "\n", orig: []int{0}},
		{name: "new key, negations kept for others", content: ptr("*.x,o,!b.x " + O + "\n"), names: []string{"*.x", "!b.x"}, keys: []string{K},
			want: "o,!b.x " + O + "\n*.x,!b.x " + K + "\n", orig: []int{0}},
		// Names compare by ASCII case only, as ssh compares them.
		{name: "kelvin sign is not k", content: ptr("\u212a.t " + K + "\n"), names: []string{"k.t"}, keys: []string{K},
			want: "\u212a.t " + K + "\nk.t " + K + "\n"},
		// A signature algorithm's name is its key's type to ssh.
		{name: "rsa-sha2-512 stale", content: ptr("a rsa-sha2-512 " + strings.Fields(testRSA)[1] + "\n"), names: []string{"a"}, keys: []string{K},
			want: "a " + K + "\n", orig: []int{0}},
		{name: "rsa-sha2-512 pinned", content: ptr("a rsa-sha2-512 " + strings.Fields(testRSA)[1] + "\n"), names: []string{"a"}, keys: []string{testRSA},
			want: "a rsa-sha2-512 " + strings.Fields(testRSA)[1] + "\n", orig: []int{0}},
		// A tab after a marker, then a space: no marker to ssh.
		{name: "tab after the marker", content: ptr("@cert-authority\t*.x " + K + "\n"), names: []string{"*.x"}, keys: []string{K}, marker: "cert-authority",
			want: "@cert-authority\t*.x " + K + "\n@cert-authority *.x " + K + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &KnownHostSpec{Hosts: tc.names, Keys: tc.keys, Marker: tc.marker, Hash: tc.hash}
			if err := s.Normalize(); err != nil {
				t.Fatal(err)
			}
			r := s.rule()
			var in []byte
			if tc.content != nil {
				in = []byte(*tc.content)
			}
			out, orig := convergeKnownHosts(in, r)
			if got := unhash(out, r); got != tc.want {
				t.Fatalf("converge:\n%q\nwant\n%q", got, tc.want)
			}
			var idx []int
			for _, o := range orig {
				idx = append(idx, o.Index)
				if lines := splitLines(in); string(o.Text) != lines[o.Index] || (o.Index > 0 && string(o.Prev) != lineText(lines[o.Index-1])) {
					t.Errorf("original %+v", o)
				}
			}
			if !reflect.DeepEqual(idx, tc.orig) {
				t.Errorf("originals at %v, want %v", idx, tc.orig)
			}
			// Converged, every entry is desired.
			want, _ := knownHostImpl{}.Desired(nil, s)
			if got := knownHostEntries(out, r); !reflect.DeepEqual(got, want.Entries) {
				t.Errorf("entries %q, want %q", got, want.Entries)
			}
			if again, _ := convergeKnownHosts(out, r); string(again) != string(out) {
				t.Errorf("converging twice: %q", again)
			}
			restored := restoreKnownHosts(out, r, orig)
			wantRestored := string(in)
			if tc.restored != nil {
				wantRestored = *tc.restored
			}
			if string(restored) != wantRestored {
				t.Errorf("restore:\n%q\nwant\n%q", restored, wantRestored)
			}
			if twice := restoreKnownHosts(restored, r, orig); string(twice) != string(restored) {
				t.Errorf("restoring twice:\n%q\nwant\n%q", twice, restored)
			}
		})
	}
}

func TestRestoreKnownHostsAfterOthersEdited(t *testing.T) {
	K, O := testEd25519, testEd25519b
	r := testRule(t, []string{"a"}, K)
	for _, tc := range []struct {
		name, in string
		// edit changes the converged file as others would.
		edit func(string) string
		want string
	}{
		{"lines added above", "x\na " + O + "\ny\n",
			func(s string) string { return "new1\nnew2\n" + s },
			"new1\nnew2\nx\na " + O + "\ny\n"},
		{"lines deleted above", "p\nq\na " + O + "\ny\n",
			func(s string) string { return strings.TrimPrefix(s, "p\n") },
			"q\na " + O + "\ny\n"},
		{"lines added below", "x\na " + O + "\ny\n",
			func(s string) string { return s + "b " + O + "\n" },
			"x\na " + O + "\ny\nb " + O + "\n"},
		{"tend's line deleted by hand", "x\na " + O + "\ny\n",
			func(s string) string { return strings.Replace(s, "a "+K+"\n", "", 1) },
			"x\na " + O + "\ny\n"},
		{"an entry added by hand", "x\na " + O + "\ny\n",
			func(s string) string { return strings.Replace(s, "y\n", "y\nz,A "+O+"\n", 1) },
			"x\na " + O + "\ny\nz " + O + "\n"},
		{"remnant moved by lines added above", "x\nalias,a " + O + "\ny\na " + O + "\nz\n",
			func(s string) string { return "new\n" + s },
			"new\nx\nalias,a " + O + "\ny\na " + O + "\nz\n"},
		// The rest of a shared line is gone: only the resource's own
		// entry comes back, with the line's "!" patterns.
		{"remnant edited by hand", "x\nalias,a " + O + "\ny\n",
			func(s string) string { return strings.Replace(s, "alias "+O, "alias2 "+O, 1) },
			"x\na " + O + "\nalias2 " + O + "\ny\n"},
		{"remnant deleted by hand", "x\nalias,a,!n " + O + "\ny\n",
			func(s string) string { return strings.Replace(s, "alias,!n "+O+"\n", "", 1) },
			"x\na,!n " + O + "\ny\n"},
		// Without the line before, it goes back at its index.
		{"line before deleted by hand", "x\nw\na " + O + "\ny\n",
			func(s string) string { return strings.Replace(s, "w\n", "", 1) },
			"x\ny\na " + O + "\n"},
		{"at index 0", "a " + O + "\nx\n",
			func(s string) string { return "new\n" + s },
			"a " + O + "\nnew\nx\n"},
		{"past the end", "x\ny\nz\na " + O + "\n",
			func(string) string { return "" },
			"a " + O + "\n"},
		{"adjacent originals", "x\na " + O + "\nalias,a " + O + "\na " + testDSA + "\ny\n",
			func(s string) string { return "new\n" + strings.Replace(s, "y\n", "", 1) },
			"new\nx\na " + O + "\nalias,a " + O + "\na " + testDSA + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, orig := convergeKnownHosts([]byte(tc.in), r)
			edited := tc.edit(string(out))
			got := restoreKnownHosts([]byte(edited), r, orig)
			if string(got) != tc.want {
				t.Fatalf("restore of %q:\n%q\nwant\n%q", edited, got, tc.want)
			}
			if twice := restoreKnownHosts(got, r, orig); string(twice) != string(got) {
				t.Errorf("restoring twice:\n%q\nwant\n%q", twice, got)
			}
		})
	}

	// Two resources on one file, removed in reverse order of their
	// converges, give the file back.
	in := "x\na " + O + "\nb,a " + O + "\ny\nb " + K + "\n"
	ra, rb := testRule(t, []string{"a"}, K), testRule(t, []string{"b"}, testECDSA256)
	outA, origA := convergeKnownHosts([]byte(in), ra)
	outB, origB := convergeKnownHosts(outA, rb)
	got := restoreKnownHosts(restoreKnownHosts(outB, rb, origB), ra, origA)
	if string(got) != in {
		t.Errorf("two resources:\n%q\nwant\n%q", got, in)
	}

	// Two resources took their names off one line, and the first is
	// removed while the second stays: the first puts back its own name
	// alone, not the second's old key, which the second removed.
	in = "a,b " + O + "\n"
	outA, origA = convergeKnownHosts([]byte(in), ra)
	outB, origB = convergeKnownHosts(outA, rb)
	got = restoreKnownHosts(outB, ra, origA)
	if want := "a " + O + "\nb " + testECDSA256 + "\n"; string(got) != want {
		t.Errorf("a removed, b stays:\n%q\nwant\n%q", got, want)
	}
	if twice := restoreKnownHosts(got, ra, origA); string(twice) != string(got) {
		t.Errorf("restoring twice:\n%q\nwant\n%q", twice, got)
	}
	if got, want := knownHostEntries(got, rb), knownHostEntries(outB, rb); !reflect.DeepEqual(got, want) {
		t.Errorf("b's entries after a's removal: %q, want %q", got, want)
	}
	// Then the second: each name is back with its old key, on its own line.
	if got, want := restoreKnownHosts(got, rb, origB), "b "+O+"\na "+O+"\n"; string(got) != want {
		t.Errorf("then b removed:\n%q\nwant\n%q", got, want)
	}
}

func TestKnownHostCreatedMarks(t *testing.T) {
	dir := t.TempDir()
	file, link := filepath.Join(dir, "known_hosts"), filepath.Join(dir, "link")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("known_hosts", link); err != nil {
		t.Fatal(err)
	}
	if err := setXattr(file, "user.tend.probe", "1"); err != nil {
		t.Skipf("no user extended attributes here: %v", err)
	}
	made := func(path string, undo bool) bool {
		t.Helper()
		ok, err := madeByTend(path, undo)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if made(file, false) || !made(file, true) || made(link, true) || made(filepath.Join(dir, "missing"), true) {
		t.Fatal("before the mark")
	}

	// A link is not marked through.
	if err := remark(os.OpenFile(link, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)); err != nil || made(file, false) {
		t.Fatalf("through the link: %v", err)
	}
	if err := remark(os.OpenFile(filepath.Join(dir, "missing"), os.O_RDONLY, 0)); err != nil {
		t.Fatal(err)
	}
	if err := remark(os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)); err != nil || !made(file, false) {
		t.Fatalf("marked: %v", err)
	}
	if made(link, false) {
		t.Fatal("a link counts")
	}

	// In a home, through the root; a directory too.
	home, r, _ := testHome(t)
	in := func(name string, undo bool) bool {
		t.Helper()
		ok, err := madeIn(r, name, undo)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return ok
	}
	mark := func(name string) {
		t.Helper()
		if err := remark(openNoFollowIn(r, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	marked := func(name string) bool {
		t.Helper()
		ok, err := createdByTend(filepath.Join(home, name))
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if err := os.Mkdir(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if in(".ssh", false) {
		t.Fatal("unmarked directory")
	}
	mark(".ssh")
	if !in(".ssh", false) {
		t.Fatal("marked directory")
	}
	if in(".ssh/known_hosts", true) {
		t.Fatal("missing in the home")
	}

	// A link at the name itself leads nowhere: neither the link nor what
	// it leads to counts, and nothing behind it is marked.
	// ~/.ssh/known_hosts a link to the user's own file in the home.
	mustWrite(t, filepath.Join(home, "kh-real"), "x\n", 0o644)
	mustLink(t, "../kh-real", filepath.Join(home, ".ssh", "known_hosts"))
	mark(".ssh/known_hosts")
	if marked("kh-real") || in(".ssh/known_hosts", true) {
		t.Fatal("a link to a file in the home")
	}

	// ~/.ssh a link to a directory in the home (dotfiles): the link is
	// not tend's, nor the directory it leads to, but the file in it is
	// reached as editFileIn reaches it. The file editFileIn has just
	// created there counts, so Create records it; one written over it by
	// hand (sed -i) counts once remark gives it the mark back.
	other, _, _ := testHome(t)
	_, r, _ = testHome(t)
	home = r.Name()
	if err := os.Mkdir(filepath.Join(home, "ssh-real"), 0o700); err != nil {
		t.Fatal(err)
	}
	mustLink(t, "ssh-real", filepath.Join(home, ".ssh"))
	created, err := editFileIn(r, userKnownHosts, &idMeta{UID: os.Getuid(), GID: os.Getgid(), Mode: 0o644}, func([]byte) ([]byte, error) {
		return []byte("x\n"), nil
	})
	if err != nil || !created || !in(".ssh/known_hosts", created) {
		t.Fatalf("the file editFileIn created behind a linked ~/.ssh: %v, %v", created, err)
	}
	mark(".ssh")
	if marked("ssh-real") || in(".ssh", true) {
		t.Fatal("a link to a directory in the home")
	}
	if err := os.Remove(filepath.Join(home, "ssh-real", "known_hosts")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(home, "ssh-real", "known_hosts"), "x\n", 0o644)
	if in(".ssh/known_hosts", false) {
		t.Fatal("unmarked behind a linked ~/.ssh")
	}
	mark(".ssh/known_hosts")
	if !marked("ssh-real/known_hosts") || !in(".ssh/known_hosts", false) {
		t.Fatal("marked behind a linked ~/.ssh")
	}

	// ~/.ssh a link out of the home: nothing behind it is tend's, and
	// nothing is marked.
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "known_hosts"), "x\n", 0o644)
	_, r, _ = testHome(t)
	home = r.Name()
	mustLink(t, outside, filepath.Join(home, ".ssh"))
	mark(".ssh/known_hosts")
	if in(".ssh/known_hosts", true) {
		t.Fatal("a link out of the home")
	}
	if ok, err := createdByTend(filepath.Join(outside, "known_hosts")); err != nil || ok {
		t.Fatalf("marked out of the home: %v, %v", ok, err)
	}
	// A FIFO and a socket are not tend's either, and opening them does not
	// block or fail.
	if err := syscall.Mkfifo(filepath.Join(other, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	ro, ok, err := openHome(account{Home: other})
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer ro.Close()
	l, err := net.Listen("unix", filepath.Join(other, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, name := range []string{"fifo", "sock"} {
		promptly(t, func() {
			if ok, err := madeIn(ro, name, true); err != nil || ok {
				t.Errorf("%s: %v, %v", name, ok, err)
			}
			if err := remark(openNoFollowIn(ro, name)); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
}
