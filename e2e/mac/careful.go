package mac

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Careful refuses a shell command that removes, moves or changes the owner or
// mode of something on the Mac that is not a test's: whose path has no name in it
// that starts with "tend", or cannot be read off the command, as with a variable.
// It also refuses any that names Tailscale, as many a Mac is reached through it. It
// is there for slips. A command can do harm in ways that it does not see.
func Careful(line string) error {
	if strings.Contains(strings.ToLower(line), "tailscale") {
		return errors.New("the Mac may be reached through Tailscale: no test touches that")
	}
	own := false                       // the command is in a directory of a test
	entered := enter.MatchString(line) // and so is what follows, as nothing does without it
	for _, c := range commands(line) {
		own = own && (c.joined || entered)
		words, piped := program(c.words)
		if len(words) == 0 {
			continue
		}
		name, args := words[0][strings.LastIndex(words[0], "/")+1:], words[1:]
		if name == "eval" {
			if err := Careful(strings.Join(args, " ")); err != nil {
				return err
			}
		}
		for i, a := range args[:max(0, len(args)-1)] {
			switch {
			case runsLine.MatchString(a) && (a == "-c" || strings.HasSuffix(name, "sh")): // of sh and su
				if err := Careful(args[i+1]); err != nil {
					return err
				}
			case name == "sysadminctl" && a == "-deleteUser", name == "dscl" && slices.Contains(records, strings.TrimPrefix(a, "-")):
				if who := account.ReplaceAllString(args[i+1], ""); !strings.HasPrefix(who, "tend-") {
					return fmt.Errorf("the tests change and delete only users and groups whose names start with \"tend-\" on the Mac, not %q", args[i+1])
				}
			}
		}
		paths := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return strings.HasPrefix(a, "-") })
		switch name {
		case "cd":
			own = len(paths) == 1 && ofTests(paths[0], own)
			entered = entered && own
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
			if !slices.ContainsFunc(args, func(a string) bool { return a == "-delete" || strings.HasPrefix(a, "-exec") || a == "-ok" }) {
				continue
			}
			for len(args) > 0 && findOptions.MatchString(args[0]) {
				args = args[1:]
			}
			if paths = args[:max(0, slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") }))]; len(paths) == 0 {
				piped = true
			}
		default:
			continue
		}
		if piped {
			return fmt.Errorf("%s on the Mac without its paths: the tests write them out in the command", name)
		}
		for _, p := range paths {
			if !ofTests(p, own) {
				return fmt.Errorf("%s of %q on the Mac: the tests touch only paths there with \"tend\" in them, written out in the command, and relative ones only after a cd and &&", name, p)
			}
		}
	}
	return nil
}

var (
	// enter is a line that ends when the directory it starts with is not there.
	enter       = regexp.MustCompile(`^cd [^ \n]+ \|\| exit\n`)
	runsLine    = regexp.MustCompile(`^-[a-z]*c$`)
	findOptions = regexp.MustCompile(`^-[EHLPXdsx]+$`)
	// records are what dscl does to a record.
	records = []string{"create", "append", "merge", "change", "delete", "passwd"}
	account = regexp.MustCompile(`^/(Local/Default/)?(Users|Groups)/`)
	named   = regexp.MustCompile(`(^|[^A-Za-z])tend`)
)

// before are the words that can stand before a command, each with its options that
// take a value.
var before = map[string]string{
	"!": "", "{": "", "if": "", "then": "", "else": "", "elif": "", "while": "", "until": "", "do": "",
	"exec": "a", "command": "", "nohup": "", "time": "", "env": "uPS", "sudo": "ughpCrtUDRT", "xargs": "nIPLJRSsE",
}

// program is a command from the name of its program on. piped is set when it gets
// more words than there are, from xargs.
func program(words []string) (_ []string, piped bool) {
	for len(words) > 0 {
		valued, ok := before[words[0]]
		if !ok && !strings.Contains(words[0], "=") {
			break
		}
		piped = piped || words[0] == "xargs"
		words = words[1:]
		for ok && len(words) > 0 && strings.HasPrefix(words[0], "-") {
			option := words[0]
			words = words[1:]
			if len(option) == 2 && strings.Contains(valued, option[1:]) && len(words) > 0 {
				words = words[1:]
			}
		}
	}
	return words, piped
}

// ofTests reports whether a path is a test's; own is whether the directory is
// that a relative path starts at. One with a slash at its end is not: it is what a
// link there leads to.
func ofTests(path string, own bool) bool {
	if strings.ContainsAny(path, "$`{") || strings.HasSuffix(path, "/") || slices.Contains(strings.Split(path, "/"), "..") {
		return false
	}
	if strings.HasPrefix(path, "/") || strings.HasPrefix(path, "~") {
		return named.MatchString(path)
	}
	return own
}

// command is a simple command of sh: its words without their quotes. joined says
// that it runs only when the one before it went well.
type command struct {
	words  []string
	joined bool
}

// commands splits a line of sh into its simple commands. Redirections are left
// out.
func commands(line string) []command {
	var all []command
	var words []string
	joined := false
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
			all = append(all, command{words, joined})
			joined = true // until something but && follows
		}
		words = nil
	}
	for i := 0; i < len(line); i++ {
		switch c := line[i]; c {
		case ' ', '\t':
			endWord()
		case '\n':
			if len(words) > 0 || inWord { // not the end of a line after &&
				endCommand()
				joined = false
			}
		case ';', '|', '(', ')':
			endCommand()
			joined = false
		case '&':
			if redirect && !inWord {
				continue // >&2
			}
			endCommand()
			if i+1 < len(line) && line[i+1] == '&' {
				i++
			} else {
				joined = false
			}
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
