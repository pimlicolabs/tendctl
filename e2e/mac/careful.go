package mac

import (
	"fmt"
	"slices"
	"strings"
)

// Careful refuses a shell command that removes, moves or changes the owner or
// mode of something on the Mac that is not a test's: whose path has no "tend" in
// it, or cannot be read off the command, as with a variable. It is there for
// slips. A command can do harm in ways that it does not see.
func Careful(command string) error {
	own := false // the command is in a directory of a test
	for _, words := range commands(command) {
		for len(words) > 0 && (slices.Contains(before, words[0]) || strings.Contains(words[0], "=")) {
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				words = words[1:] // the options of sudo
			}
		}
		if len(words) == 0 {
			continue
		}
		name, args := words[0][strings.LastIndex(words[0], "/")+1:], words[1:]
		for i, a := range args[:max(0, len(args)-1)] {
			switch a {
			case "-c": // of sh and su
				if err := Careful(args[i+1]); err != nil {
					return err
				}
			case "-deleteUser", "-delete": // of sysadminctl and dscl
				if user := strings.TrimPrefix(args[i+1], "/Users/"); !strings.HasPrefix(user, "tend-") {
					return fmt.Errorf("the tests delete only users whose names start with \"tend-\" on the Mac, not %q", args[i+1])
				}
			}
		}
		paths := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return strings.HasPrefix(a, "-") })
		switch name {
		case "cd":
			own = len(paths) == 1 && ofTests(paths[0], own)
			continue
		case "rm", "rmdir", "unlink", "mv":
		case "chmod", "chown", "chgrp", "chflags":
			if len(paths) > 0 && !strings.ContainsAny(paths[0], "/~$") {
				acl := paths[0] == "+a"
				paths = paths[1:] // the mode or the owner
				if acl && len(paths) > 0 {
					paths = paths[1:] // the entry for its ACL
				}
			}
		case "find":
			if !slices.ContainsFunc(args, func(a string) bool { return a == "-delete" || strings.HasPrefix(a, "-exec") }) {
				continue
			}
			paths = args[:max(0, slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") }))]
		default:
			continue
		}
		for _, p := range paths {
			if !ofTests(p, own) {
				return fmt.Errorf("%s of %q on the Mac: the tests touch only paths there with \"tend\" in them, written out in the command", name, p)
			}
		}
	}
	return nil
}

// before are the words that can stand before a command.
var before = []string{"!", "{", "if", "then", "else", "elif", "while", "until", "do", "exec", "sudo", "env", "command"}

// ofTests reports whether a path is a test's; own is whether the directory is
// that a relative path starts at.
func ofTests(path string, own bool) bool {
	if strings.ContainsAny(path, "$`") || slices.Contains(strings.Split(path, "/"), "..") {
		return false
	}
	if strings.HasPrefix(path, "/") || strings.HasPrefix(path, "~") {
		return strings.Contains(path, "tend")
	}
	return own
}

// commands splits a line of sh into its simple commands, each into words without
// their quotes. Redirections are left out.
func commands(line string) [][]string {
	var all [][]string
	var words []string
	var word strings.Builder
	inWord, redirect := false, false
	endWord := func() {
		if inWord && !redirect {
			words = append(words, word.String())
		}
		if inWord {
			redirect = false
		}
		word.Reset()
		inWord = false
	}
	endCommand := func() {
		endWord()
		redirect = false
		if len(words) > 0 {
			all = append(all, words)
		}
		words = nil
	}
	for i := 0; i < len(line); i++ {
		switch c := line[i]; c {
		case ' ', '\t':
			endWord()
		case ';', '\n', '|', '(', ')':
			endCommand()
		case '&':
			if redirect && !inWord {
				continue // >&2
			}
			endCommand()
		case '<', '>':
			if strings.Trim(word.String(), "0123456789") == "" {
				word.Reset() // the 2 of 2>
				inWord = false
			}
			endWord()
			redirect = true
		case '\'':
			inWord = true
			for i++; i < len(line) && line[i] != '\''; i++ {
				word.WriteByte(line[i])
			}
		case '"':
			inWord = true
			for i++; i < len(line) && line[i] != '"'; i++ {
				if line[i] == '\\' && i+1 < len(line) {
					i++
				}
				word.WriteByte(line[i])
			}
		case '\\':
			if i++; i < len(line) && line[i] != '\n' {
				inWord = true
				word.WriteByte(line[i])
			}
		default:
			inWord = true
			word.WriteByte(c)
		}
	}
	endCommand()
	return all
}
