package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/fleet"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// prepare connects to the target, gathers facts and evaluates the config.
func prepare(cmd *cobra.Command, f *flags) (target.Target, *graph.Graph, error) {
	t, err := f.target()
	if err != nil {
		return nil, nil, err
	}
	fs, err := t.Facts(cmd.Context())
	if err != nil {
		t.Close()
		return nil, nil, err
	}
	g, err := f.load(cmd.Context(), &fs)
	if err != nil {
		t.Close()
		return nil, nil, err
	}
	return t, g, nil
}

func planCmd() *cobra.Command {
	var f flags
	var asJSON, detailed bool
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Show what apply would change, and what was changed by hand",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := f.checkReveal(asJSON, false); err != nil {
				return err
			}
			if onFleet, err := f.checkFleet(cmd); err != nil {
				return err
			} else if onFleet {
				return f.planFleet(cmd.Context(), asJSON, detailed)
			}
			t, g, err := prepare(cmd, &f)
			if err != nil {
				return err
			}
			defer t.Close()
			p, err := t.Plan(cmd.Context(), g)
			if err != nil {
				return err
			}
			if asJSON {
				if err := printJSON(p); err != nil {
					return err
				}
			} else {
				renderPlan(os.Stdout, p)
			}
			if err := p.Err(); err != nil {
				return err
			}
			if detailed && !p.Done() {
				return &exitError{code: exitChanges}
			}
			return nil
		},
	}
	f.addConfig(cmd)
	addState(cmd, &f.state)
	f.addTarget(cmd)
	f.addFleet(cmd)
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the plan as JSON, which apply --plan takes; with a fleet file, those of all hosts")
	f.addReveal(cmd, "in clear, the diffs of files that hold one, and what a program printed for a resource with one")
	cmd.Flags().BoolVar(&detailed, "detailed-exitcode", false, "exit 2 when an apply has something to do")
	return cmd
}

func applyCmd() *cobra.Command {
	var f flags
	var yes bool
	var planFile string
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Plan, ask for approval, then change the host to match the config",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := f.checkReveal(false, cmd.Flags().Changed("plan")); err != nil {
				return err
			}
			if onFleet, err := f.checkFleet(cmd); err != nil {
				return err
			} else if onFleet {
				return f.applyFleet(cmd.Context(), yes, planFile)
			}
			var p *engine.Plan
			if planFile != "" {
				// The saved plan is the approval: the host must produce
				// it again, or apply changes nothing.
				var err error
				if p, err = readPlan(planFile); err != nil {
					return err
				}
				if err := p.CheckState(f.state); err != nil {
					return err
				}
			}
			t, g, err := prepare(cmd, &f)
			if err != nil {
				return err
			}
			defer t.Close()
			if p == nil {
				if p, err = t.Plan(cmd.Context(), g); err != nil {
					return err
				}
			}
			renderPlan(os.Stdout, p)
			if err := p.Err(); err != nil {
				return err
			}
			if p.Done() {
				return nil
			}
			// What only updates tend's records needs no approval.
			if !yes && planFile == "" && !p.Empty() {
				if err := approve(cmd.Context(), os.Stdin, os.Stdout, term.IsTerminal(int(os.Stdin.Fd())), "Apply these changes?"); err != nil {
					return err
				}
			}
			fmt.Println()
			_, err = t.Apply(cmd.Context(), g, p, func(ev engine.Event) { renderEvent(os.Stdout, ev) })
			if err != nil {
				return err
			}
			fmt.Println("\nApply complete.")
			return nil
		},
	}
	f.addConfig(cmd)
	addState(cmd, &f.state)
	f.addTarget(cmd)
	f.addFleet(cmd)
	cmd.Flags().BoolVar(&f.keepGoing, "keep-going", false, "with a fleet file: start the remaining hosts also after one has failed")
	f.addReveal(cmd, "in clear, the diffs of files that hold one, and what a program printed for a resource with one")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "apply without asking")
	cmd.Flags().StringVar(&planFile, "plan", "", "apply exactly this plan, saved by plan --json, without asking; exit 4 if the host now plans differently; with a fleet file, this holds for each host in it")
	return cmd
}

// approve asks question on out and fails unless the answer from in, which must
// be a terminal, is yes.
func approve(ctx context.Context, in io.Reader, out io.Writer, terminal bool, question string) error {
	if !terminal {
		return errors.New("not applying without approval: pass --yes, or run in a terminal")
	}
	fmt.Fprintf(out, "\n%s Only 'yes' is accepted: ", question)
	answer, err := readLine(ctx, in)
	if err != nil {
		return err
	}
	if answer != "yes" {
		return &exitError{code: 1, msg: "apply cancelled"}
	}
	return nil
}

// readLine reads a line from in, trimmed, or fails when ctx ends first.
func readLine(ctx context.Context, in io.Reader) (string, error) {
	line := make(chan string, 1)
	go func() {
		l, _ := bufio.NewReader(in).ReadString('\n')
		line <- strings.TrimSpace(l)
	}()
	select {
	case l := <-line:
		return l, nil
	case <-ctx.Done():
		return "", fmt.Errorf("%w: nothing was changed", context.Cause(ctx))
	}
}

// readPlan reads the plan of one host, saved by plan --json.
func readPlan(path string) (*engine.Plan, error) {
	p, fp, err := readSaved(path)
	if err == nil && fp != nil {
		return nil, fmt.Errorf("%s has the plans of a fleet: apply it with -f and the fleet file", path)
	}
	return p, err
}

// readFleetPlan reads the plans of a fleet, saved by plan -f --json.
func readFleetPlan(path string) (*fleet.SavedPlan, error) {
	p, fp, err := readSaved(path)
	if err == nil && p != nil {
		return nil, fmt.Errorf("%s has the plan of one host, not of a fleet: apply it without -f", path)
	}
	return fp, err
}

// readSaved reads what plan --json saved: the plan of one host, or those of a
// fleet.
func readSaved(path string) (*engine.Plan, *fleet.SavedPlan, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	type plan struct {
		engine.Plan
		fleet.SavedPlan
	}
	var saved plan
	if err := dec.Decode(&saved); err != nil {
		return nil, nil, fmt.Errorf("%s is not a plan saved by plan --json: %w", path, err)
	}
	one, all := &saved.Plan, &saved.SavedPlan
	switch {
	case isPlan(one) && all.Hosts == nil:
		return one, nil, nil
	case one.State == "" && one.Changes == nil && one.Drift == nil && isFleetPlan(all):
		return nil, all, nil
	}
	return nil, nil, fmt.Errorf("%s is not a plan saved by plan --json", path)
}

func isPlan(p *engine.Plan) bool { return p.Changes != nil && p.Drift != nil }

// isFleetPlan reports whether each host has a name of its own, and either a plan
// or an error.
func isFleetPlan(s *fleet.SavedPlan) bool {
	seen := map[string]bool{"": true}
	for _, h := range s.Hosts {
		if seen[h.Name] || (h.Plan == nil) == (h.Error == "") || h.Plan != nil && !isPlan(h.Plan) {
			return false
		}
		seen[h.Name] = true
	}
	return len(s.Hosts) > 0
}

// printJSON prints v on standard output.
func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

var symbols = map[engine.Action]string{
	engine.Create:    "+",
	engine.Update:    "~",
	engine.Replace:   "-/+",
	engine.Delete:    "-",
	engine.Forget:    "-",
	engine.Undecided: "?",
	engine.Trigger:   "!",
	engine.Move:      ">",
	engine.Import:    ">",
}

// renderPlan prints p, or what it hides too when it has that (Plan.Clear).
func renderPlan(w io.Writer, p *engine.Plan) {
	if p.State != "" {
		fmt.Fprintln(w, "State:", p.State)
	}
	revealed := map[string]bool{} // content that is hidden without Clear
	if p.Clear != nil {
		for _, c := range p.Changes {
			revealed[c.Address] = revealed[c.Address] || c.Sensitive
		}
		p = p.Clear
	}
	if len(p.Notes) > 0 {
		defer func() {
			fmt.Fprintln(w, "\nNotes:")
			for _, n := range p.Notes {
				fmt.Fprintf(w, "  %s: %s\n", n.Address, n.Message)
			}
		}()
	}
	if len(p.Forgotten) > 0 {
		defer fmt.Fprintf(w, "An apply that failed forgot %s. Until one finishes, tend keeps a note of that, so that no removal takes it along.\n", strings.Join(p.Forgotten, ", "))
	}
	if p.HasDrift() {
		fmt.Fprintln(w, "Changed outside tend since the last apply:")
		for _, d := range p.Drift {
			switch {
			case d.Reason != "":
				fmt.Fprintf(w, "  ~ %s: %s\n", named(d.Address, d.ID), d.Reason)
				if d.Printed != "" {
					fmt.Fprintf(w, "      it printed:\n%s\n", indent(d.Printed, "        "))
				}
				continue
			case d.Gone:
				fmt.Fprintf(w, "  - %s was deleted\n", named(d.Address, d.ID))
				continue
			}
			fmt.Fprintf(w, "  ~ %s\n", named(d.Address, d.ID))
			renderDiff(w, d.Diff)
		}
		fmt.Fprintln(w)
	}
	if p.Empty() && len(p.Problems) > 0 {
		fmt.Fprintln(w, "Nothing is planned: the config first has to settle the problems below.")
		return
	}
	if p.Empty() {
		fmt.Fprintln(w, "No changes: the host matches the config.")
		if len(p.Unrecorded) > 0 {
			fmt.Fprintf(w, "An apply records what the config now says about %s.\n", strings.Join(p.Unrecorded, ", "))
		}
		return
	}
	fmt.Fprintln(w, "Changes:")
	for _, c := range p.Changes {
		line := fmt.Sprintf("  %s %s", symbols[c.Action], named(c.Address, c.ID))
		if c.Action == engine.Replace {
			line = fmt.Sprintf("  %s %s (%s, replacing %s: %s)", symbols[c.Action], c.Address, c.ID, c.OldID, removal(c.OldAction, c.OldSetting))
		}
		switch {
		case c.Import:
			line += ", importing what is there"
		case c.Adopt:
			line += ", adopting what is there"
		case c.Action == engine.Delete || c.Action == engine.Forget || c.Action == engine.Undecided:
			if c.Ownership != "" {
				line += ", " + string(c.Ownership)
			}
			line += ": " + removal(c.Action, c.Setting)
		case c.Action == engine.Trigger:
			line += ", " + triggered(c)
		case c.Recorded:
			if len(c.TriggeredBy) == 0 {
				line += ", nothing to do on the host"
			}
		case c.Action == engine.Update && c.ID == c.Address: // an exec
			line += ", runs its command"
		}
		if c.Absent && c.Action != engine.Move {
			if len(c.Diff)+len(c.Takes) > 0 {
				line += ", deleting what is there"
			} else {
				line += ", nothing is there"
			}
		}
		if c.MovedFrom != "" {
			line += ", moved from " + c.MovedFrom
		}
		if c.Action != engine.Trigger && len(c.TriggeredBy) > 0 {
			line += ", also " + triggered(c)
		}
		fmt.Fprintln(w, line)
		if len(c.Takes) > 0 {
			fmt.Fprintf(w, "      takes along: %s\n", strings.Join(c.Takes, ", "))
		}
		shows := showsDiff(c, p.Drift)
		if shows {
			renderDiff(w, c.Diff)
		}
		// Something new in a file that is there shows where it goes, but not its
		// attributes, which are all new.
		edits := c.Edits && c.Action == engine.Create
		renderContent(w, c, shows || edits || revealed[c.Address])
	}
	var counts []string
	for _, a := range []engine.Action{engine.Create, engine.Update, engine.Replace, engine.Delete, engine.Forget, engine.Undecided, engine.Trigger, engine.Move, engine.Import} {
		if n := p.Count(a); n > 0 {
			if a == engine.Undecided {
				counts = append(counts, fmt.Sprintf("%d undecided", n))
				continue
			}
			counts = append(counts, fmt.Sprintf("%d to %s", n, a))
		}
	}
	fmt.Fprintf(w, "\nPlan: %s.\n", strings.Join(counts, ", "))
}

// named is a resource with what it is on the host, unless only its address says that
// (resource.KnownByAddress).
func named(addr, id string) string {
	if id == addr {
		return addr
	}
	return fmt.Sprintf("%s (%s)", addr, id)
}

// triggered says what triggers c, and which action that runs, when the type has
// several: "reload, triggered by file.site". What changed in an earlier apply,
// after which the action has not run, says so.
func triggered(c engine.Change) string {
	var by []string
	for _, src := range c.TriggeredBy {
		if since, ok := c.Due[src]; ok {
			src += " (due since the apply of " + since.UTC().Format("2006-01-02 15:04 UTC") + ")"
		}
		by = append(by, src)
	}
	line := "triggered by " + strings.Join(by, ", ")
	if c.TriggerAction != "" {
		return c.TriggerAction + ", " + line
	}
	return line
}

// removal says what happens to a resource that leaves the config.
func removal(a engine.Action, setting bool) string {
	switch {
	case a == engine.Forget:
		return "forgotten, left on the host"
	case a == engine.Undecided:
		return "needs a decision"
	case setting:
		return "its value stays"
	}
	return "deleted"
}

// showsDiff reports whether a change's diff is against what is on the host,
// not the whole of something new.
func showsDiff(c engine.Change, drift []engine.Drift) bool {
	if c.ID == c.Address { // its diff is against the config of the last apply, if any
		return c.Action == engine.Update || slices.ContainsFunc(drift, func(d engine.Drift) bool { return d.Address == c.Address })
	}
	return c.Action == engine.Update || c.Adopt || c.Import || c.Setting && c.Action == engine.Create
}

func renderDiff(w io.Writer, diffs []engine.FieldDiff) {
	for _, d := range diffs {
		old, new := values(d.Old, d.New)
		fmt.Fprintf(w, "      %s: %s → %s\n", d.Attr, old, new)
	}
}

// renderContent shows what a change writes: a text diff, indented, or that
// sensitive content changes. A new file's diff is left out (diff is not set): its
// whole content is in the config.
func renderContent(w io.Writer, c engine.Change, diff bool) {
	switch {
	case c.Sensitive:
		fmt.Fprintln(w, "      content: (sensitive)")
	case c.TextDiff != "" && diff:
		for _, line := range strings.Split(strings.TrimSuffix(c.TextDiff, "\n"), "\n") {
			if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
				continue
			}
			fmt.Fprintln(w, "        "+line)
		}
	}
}

// values returns both sides of a change, each cut to a line, but for a list, which
// can be of what a purge deletes. Long ones that differ only behind the cut, as two
// versions of a script do, start shortly before that.
func values(old, new any) (string, string) {
	a, b := encoded(old), encoded(new)
	const most, before = 70, 20
	whole := func(v any) bool { _, list := v.([]any); return list }
	cut := func(v any, s string) string {
		if len(s) > most && !whole(v) {
			s = strings.ToValidUTF8(s[:most-3], "") + "..."
		}
		return s
	}
	same := 0
	for same < min(len(a), len(b)) && a[same] == b[same] {
		same++
	}
	if same >= most-3 && a != b && !whole(old) && !whole(new) {
		// Both are the JSON of a text or a map: its first character stays.
		a, b = a[:1]+"..."+strings.ToValidUTF8(a[same-before:], ""), b[:1]+"..."+strings.ToValidUTF8(b[same-before:], "")
	}
	return cut(old, a), cut(new, b)
}

func encoded(v any) string {
	if v == nil {
		return "(none)"
	}
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false) // && and > are in most checks
	enc.Encode(v)
	return strings.TrimSuffix(out.String(), "\n")
}

func renderEvent(w io.Writer, ev engine.Event) {
	switch ev.Kind {
	case "start":
		fmt.Fprintf(w, "%s: %s...\n", ev.Address, ev.Action)
	case "log":
		fmt.Fprintf(w, "%s: %s\n", ev.Address, ev.Message)
	}
}
