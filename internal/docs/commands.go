package main

import (
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// command documents one tend command.
type command struct {
	Name, Usage, Doc string
	Flags            []flag
}

type flag struct{ Name, Type, Default, Doc string }

func commandEntries(root *cobra.Command) []command {
	cobra.EnableCommandSorting = false // keep the order the CLI adds them in
	var out []command
	for _, c := range root.Commands() {
		if c.Hidden {
			continue
		}
		cmd := command{Name: c.Name(), Usage: c.UseLine(), Doc: c.Short + "."}
		if c.Long != "" {
			cmd.Doc = strings.ReplaceAll(c.Long, "\n", " ")
		}
		c.Flags().SortFlags = false
		c.Flags().VisitAll(func(f *pflag.Flag) { cmd.Flags = append(cmd.Flags, flagEntry(f)) })
		out = append(out, cmd)
	}
	return out
}

func flagEntry(f *pflag.Flag) flag {
	out := flag{Name: "--" + f.Name, Type: f.Value.Type(), Doc: strings.ToUpper(f.Usage[:1]) + f.Usage[1:]}
	if f.Shorthand != "" {
		out.Name = "-" + f.Shorthand + ", " + out.Name
	}
	if s, ok := f.Value.(pflag.SliceValue); ok {
		out.Type, out.Default = "string, repeatable", strings.Join(s.GetSlice(), ", ")
	} else if f.DefValue != "false" {
		out.Default = f.DefValue
	}
	return out
}
