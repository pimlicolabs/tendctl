package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// login is how to reach the droplets: a "dev" user whose sudo asks for a
// password, like real dev environments.
type login struct {
	key      string // the private key's file
	password string
}

// loginDir holds the password, and the host keys of the droplets made by up.
func loginDir() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".config", "tend-sandbox"), err
}

// newLogin reads the key and the password, and makes them the first time.
func newLogin() (login, error) {
	dir, err := loginDir()
	if err != nil {
		return login{}, err
	}
	home := filepath.Dir(filepath.Dir(dir))
	l := login{key: filepath.Join(home, ".ssh", "tend-sandbox")}
	if _, err := os.Stat(l.key); errors.Is(err, os.ErrNotExist) {
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "tend-sandbox", "-f", l.key).CombinedOutput(); err != nil {
			return login{}, fmt.Errorf("make %s: %w: %s", l.key, err, out)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return login{}, err
	}
	file := filepath.Join(dir, "password")
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		var b [16]byte
		rand.Read(b[:])
		data = []byte(hex.EncodeToString(b[:]) + "\n")
		err = os.WriteFile(file, data, 0o600)
	}
	l.password = strings.TrimSpace(string(data))
	return l, err
}

// publicKey is the public half of the key.
func (l login) publicKey() (string, error) {
	data, err := os.ReadFile(l.key + ".pub")
	return strings.TrimSpace(string(data)), err
}

// register makes DigitalOcean know the key and returns its fingerprint there.
// A droplet made without one mails a root password to the account's owner.
func (l login) register() (string, error) {
	public, err := l.publicKey()
	if err != nil {
		return "", err
	}
	out, err := doctl("ssh-key", "list", "-o", "json")
	if err != nil {
		return "", err
	}
	find := func(out []byte) (string, error) {
		var keys []struct {
			Fingerprint string `json:"fingerprint"`
			Public      string `json:"public_key"`
		}
		if err := json.Unmarshal(out, &keys); err != nil {
			return "", fmt.Errorf("doctl's list of ssh keys: %w", err)
		}
		for _, k := range keys {
			// The comment at the end may differ.
			if a, b := strings.Fields(k.Public), strings.Fields(public); len(a) > 1 && len(b) > 1 && a[1] == b[1] {
				return k.Fingerprint, nil
			}
		}
		return "", nil
	}
	if fingerprint, err := find(out); err != nil || fingerprint != "" {
		return fingerprint, err
	}
	if out, err = doctl("ssh-key", "create", "tend-sandbox", "--public-key", public, "-o", "json"); err != nil {
		return "", err
	}
	fingerprint, err := find(out)
	if err == nil && fingerprint == "" {
		err = errors.New("DigitalOcean did not keep the ssh key")
	}
	return fingerprint, err
}

// userData is what cloud-init does at an image's first boot.
func (l login) userData(image string) (string, error) {
	public, err := l.publicKey()
	if err != nil {
		return "", err
	}
	cmd := exec.Command("openssl", "passwd", "-6", "-stdin")
	cmd.Stdin = strings.NewReader(l.password)
	hash, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("hash the password: %w", err)
	}
	admin, more := "wheel", ""
	if family(image) == "debian" {
		admin = "sudo"
		// The daily upgrade, which starts at about 6:00 UTC, holds the lock of
		// the package manager for minutes.
		more = `  - path: /etc/apt/apt.conf.d/99-no-automatic-upgrades
    content: |
      APT::Periodic::Enable "0";
`
	}
	run := ""
	if strings.HasPrefix(image, "fedora-") {
		// Fedora's resolver sends its queries for DigitalOcean's name server out
		// of the public interface, where no answer comes. It turns to TCP after
		// 10 to 20 seconds, and back every few minutes, and lookups fail meanwhile.
		// These servers answer there. The resolver starts before this is written.
		more = `  - path: /etc/systemd/resolved.conf.d/90-tend-e2e.conf
    content: |
      [Resolve]
      DNS=67.207.67.2 67.207.67.3
      Domains=~.
`
		run = `runcmd:
  - [systemctl, restart, systemd-resolved]
`
	}
	return `#cloud-config
users:
  - name: dev
    shell: /bin/bash
    groups: [` + admin + `]
    lock_passwd: false
    passwd: '` + strings.TrimSpace(string(hash)) + `'
    ssh_authorized_keys:
      - ` + public + `
write_files:
  - path: /etc/sudoers.d/90-no-lecture
    permissions: '0440'
    content: |
      Defaults lecture=never
` + more + run, nil
}

// options are the ssh options that reach a droplet whose host key is kept in
// the file knownHosts. Each droplet has its own: addresses are used again.
//
// The key exchange is named because the one that ssh agrees on with Ubuntu and
// Debian by itself takes ten times the CPU here, and a run makes a connection
// for every command of dozens of tests at once.
func (l login) options(knownHosts string) []string {
	return []string{"-i", l.key, "-o", "UserKnownHostsFile=" + knownHosts, "-o", "KexAlgorithms=curve25519-sha256"}
}

// ssh runs a command on the droplet at address.
func (l login) ssh(ctx context.Context, address, knownHosts, command string) *exec.Cmd {
	args := append(l.options(knownHosts), "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3", "dev@"+address, command)
	return exec.CommandContext(ctx, "ssh", args...)
}

// boot waits until the droplet at address has finished its first boot.
func (l login) boot(ctx context.Context, address, knownHosts string) error {
	for {
		// The host's key may change while it boots for the first time.
		os.Remove(knownHosts)
		out, err := l.ssh(ctx, address, knownHosts, "cloud-init status --wait").CombinedOutput()
		// 2 is done, with errors that did not stop it, such as old keys in
		// what DigitalOcean itself sets up.
		if ee, ok := errors.AsType[*exec.ExitError](err); err == nil || ok && ee.ExitCode() == 2 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not finish its first boot: %w: %s", address, context.Cause(ctx), strings.TrimSpace(string(out)))
		case <-time.After(2 * time.Second):
		}
	}
}
