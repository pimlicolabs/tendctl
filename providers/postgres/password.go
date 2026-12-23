package main

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"

	"github.com/xdg-go/stringprep"
)

// scramIterations is PostgreSQL's default.
const scramIterations = 4096

// A stored password, as pg_authid has it.
var (
	scramForm = regexp.MustCompile(`^SCRAM-SHA-256\$(\d+):([A-Za-z0-9+/=]+)\$([A-Za-z0-9+/=]+):([A-Za-z0-9+/=]+)$`)
	md5Form   = regexp.MustCompile(`^md5[0-9a-f]{32}$`)
)

// hashed reports whether password is in the form PostgreSQL stores, which it
// takes as it is.
func hashed(password string) bool {
	return scramForm.MatchString(password) || md5Form.MatchString(password)
}

// scram returns the SCRAM-SHA-256 verifier that PostgreSQL would store for a
// password. tend sends that and never the password, which the server would
// write to its log together with the statement.
func scram(password string, salt []byte, iterations int) (string, error) {
	// PostgreSQL and its clients take a password that SASLprep refuses as it is.
	if prepared, err := stringprep.SASLprep.Prepare(password); err == nil {
		password = prepared
	}
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := func(key []byte, text string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(text))
		return h.Sum(nil)
	}
	stored := sha256.Sum256(mac(salted, "Client Key"))
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", iterations, b64(salt), b64(stored[:]), b64(mac(salted, "Server Key"))), nil
}

// newVerifier returns what to store for a password.
func newVerifier(password string) (string, error) {
	if hashed(password) {
		return password, nil
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	return scram(password, salt, scramIterations)
}

// matches reports whether stored, from pg_authid, is of role's password.
func matches(stored, role, password string) bool {
	if hashed(password) {
		return stored == password
	}
	if md5Form.MatchString(stored) {
		sum := md5.Sum([]byte(password + role))
		return stored == "md5"+hex.EncodeToString(sum[:])
	}
	m := scramForm.FindStringSubmatch(stored)
	if m == nil {
		return false
	}
	iterations, err := strconv.Atoi(m[1])
	if err != nil {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(m[2])
	if err != nil {
		return false
	}
	verifier, err := scram(password, salt, iterations)
	return err == nil && verifier == stored
}
