package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode/utf8"

	"github.com/hashicorp/hcl/v2"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/fleet"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// failed returns the results of the hosts that failed, in planning or later. A
// host that was not started has not.
func failed(results []*fleet.Result) []*fleet.Result {
	return where(results, func(res *fleet.Result) bool { return res.Err != nil && !errors.Is(res.Err, fleet.ErrNotStarted) })
}

// toApply returns the results whose plan has something to do.
func toApply(results []*fleet.Result) []*fleet.Result {
	return where(results, func(res *fleet.Result) bool { return res.Err == nil && !res.Plan.Done() })
}

// changing counts the plans that change something on their host, and not only
// tend's records there.
func changing(results []*fleet.Result) int {
	return len(where(results, func(res *fleet.Result) bool { return res.Err == nil && !res.Plan.Empty() }))
}

func where(results []*fleet.Result, is func(*fleet.Result) bool) []*fleet.Result {
	var out []*fleet.Result
	for _, res := range results {
		if is(res) {
			out = append(out, res)
		}
	}
	return out
}

func names(results []*fleet.Result) string {
	var out []string
	for _, res := range results {
		out = append(out, res.Host.Name)
	}
	return strings.Join(out, ", ")
}

func hostCount(n int) string {
	if n == 1 {
		return "1 host"
	}
	return fmt.Sprintf("%d hosts", n)
}

// someFailed is the error of a command whose output does not end with a line
// about all hosts.
func someFailed(bad []*fleet.Result, all int) string {
	return fmt.Sprintf("%d of %s failed: %s", len(bad), hostCount(all), names(bad))
}

// question asks for the approval of plans that change n hosts.
func question(n int) string { return fmt.Sprintf("Apply these changes on %s?", hostCount(n)) }

// exitCode is that of a run over a fleet. detailed is plan --detailed-exitcode.
func exitCode(results []*fleet.Result, detailed bool) int {
	for _, res := range results {
		if c, ok := errors.AsType[cancelled](res.Err); ok {
			return exitSignal + int(c.signal)
		}
	}
	bad := failed(results)
	all := func(target error) bool {
		return len(where(bad, func(res *fleet.Result) bool { return errors.Is(res.Err, target) })) == len(bad)
	}
	switch {
	case len(bad) == 0 && detailed && len(toApply(results)) > 0:
		return exitChanges
	case len(bad) == 0:
		return 0
	case all(engine.ErrPlanChanged):
		return exitPlanChanged
	case all(target.ErrUnreachable):
		return exitUnreachable
	}
	return 1
}

// renderPlans prints what planning came to for each host, and a line about all.
func renderPlans(w io.Writer, results []*fleet.Result, width int) {
	renderSections(w, results, width)
	change, bad := changing(results), len(failed(results))
	fmt.Fprintln(w, summary(
		count{change, "to change", "to change"},
		count{len(results) - change - bad, "matches its config", "match their config"},
		count{bad, "failed", "failed"},
	))
}

// renderApplied prints what an apply came to: the hosts by name when not all
// were applied, and a line about all.
func renderApplied(w io.Writer, results []*fleet.Result) {
	applied := where(results, func(res *fleet.Result) bool { return res.Applied })
	left := where(results, func(res *fleet.Result) bool { return errors.Is(res.Err, fleet.ErrNotStarted) })
	bad := failed(results)
	fmt.Fprintln(w)
	if len(bad)+len(left) > 0 {
		if len(applied) > 0 {
			fmt.Fprintf(w, "Applied: %s\n", names(applied))
		}
		if len(bad) > 0 {
			fmt.Fprintln(w, "Failed:")
			for _, res := range bad { // the further lines of an error are further in
				fmt.Fprintln(w, indent(res.Host.Name+": "+res.Err.Error(), "    ")[2:])
			}
		}
		if len(left) > 0 {
			fmt.Fprintf(w, "Not started: %s\n", names(left))
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, summary(
		count{len(applied), "applied", "applied"},
		count{len(bad), "failed", "failed"},
		count{len(left), "not started", "not started"},
	))
}

// count is a number of hosts, and what is said of one and of several.
type count struct {
	n         int
	one, many string
}

// summary is the last line of a run: "Fleet: 2 hosts to change, 1 failed."
func summary(counts ...count) string {
	var parts []string
	for _, c := range counts {
		if c.n == 0 {
			continue
		}
		part := fmt.Sprint(c.n)
		if len(parts) == 0 {
			part = hostCount(c.n)
		}
		if c.n == 1 {
			part += " " + c.one
		} else {
			part += " " + c.many
		}
		parts = append(parts, part)
	}
	return "Fleet: " + strings.Join(parts, ", ") + "."
}

// renderSections prints what a run came to for each host, under a heading that
// hosts share where it reads the same.
func renderSections(w io.Writer, results []*fleet.Result, width int) {
	var bodies []string // in the order of their first host
	sharing := map[string][]*fleet.Result{}
	for _, res := range results {
		b := body(res, width-2)
		if sharing[b] == nil {
			bodies = append(bodies, b)
		}
		sharing[b] = append(sharing[b], res)
	}
	for _, b := range bodies {
		fmt.Fprintf(w, "%s:\n%s\n\n", names(sharing[b]), indent(b, "  "))
	}
}

// renderTrouble prints a section for each host with errors or warnings, without
// plans.
func renderTrouble(w io.Writer, results []*fleet.Result, width int) {
	var out []*fleet.Result
	for _, res := range results {
		if len(res.Diags) > 0 || res.Err != nil {
			out = append(out, &fleet.Result{Host: res.Host, Diags: res.Diags, Files: res.Files, Err: res.Err})
		}
	}
	renderSections(w, out, width)
}

// body is what a run came to for one host: what is wrong with its config, its
// plan and its error.
func body(res *fleet.Result, width int) string {
	var parts []string
	add := func(render func(w io.Writer)) {
		var b strings.Builder
		render(&b)
		parts = append(parts, strings.TrimRight(b.String(), "\n"))
	}
	if len(res.Diags) > 0 {
		add(func(w io.Writer) {
			hcl.NewDiagnosticTextWriter(w, res.Files, uint(width), false).WriteDiagnostics(res.Diags)
		})
	}
	if res.Plan != nil {
		add(func(w io.Writer) { renderPlan(w, res.Plan) })
	}
	if res.Err != nil && !errors.Is(res.Err, fleet.ErrConfig) { // whose details are above
		add(func(w io.Writer) { fmt.Fprintln(w, "Error:", res.Err) })
	}
	return strings.Join(parts, "\n\n")
}

// renderHosts prints a line for each host, with show also what is sensitive.
func renderHosts(w io.Writer, hosts []*fleet.Host, show bool) {
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, h := range hosts {
		fmt.Fprintf(table, "%s\t%s\t%s\n", h.Name, h.Reached(show), strings.Join(h.Groups, ", "))
	}
	table.Flush()
}

// renderDetails prints what each host gets, and below it why its variables did
// not all get a value. vars has those of each result, or nil for a failed one.
// With show it prints what is sensitive.
func renderDetails(w io.Writer, results []*fleet.Result, vars map[*fleet.Host][]config.Variable, show bool, width int) {
	for i, res := range results {
		if i > 0 {
			fmt.Fprintln(w)
		}
		h := res.Host
		fmt.Fprintf(w, "%s  %s\n  groups  %s\n", h.Name, h.Reached(show), strings.Join(h.Groups, ", "))
		var dirs strings.Builder
		table := tabwriter.NewWriter(&dirs, 0, 0, 3, ' ', 0)
		for _, d := range h.Dirs {
			fmt.Fprintf(table, "%s/\t%s\n", d.Path, d.From)
		}
		table.Flush()
		renderDetail(w, "config", dirs.String())
		renderDetail(w, "vars", variables(h, vars[h], show))
		if res.Err != nil {
			fmt.Fprintf(w, "\n%s\n", indent(body(res, width-2), "  "))
		}
	}
}

// renderDetail prints lines about a host, with a label before the first.
func renderDetail(w io.Writer, label, lines string) {
	if lines != "" {
		fmt.Fprintf(w, "\n  %-8s%s", label, strings.TrimPrefix(indent(lines, "          "), "          "))
	}
}

// variables lists the variables of the config of h, with where the value of
// each comes from. Without them it lists the values of the fleet file. With show
// it shows what is sensitive.
func variables(h *fleet.Host, vars []config.Variable, show bool) string {
	if vars == nil {
		for _, name := range slices.Sorted(maps.Keys(h.Values)) {
			vars = append(vars, config.Variable{Name: name, Value: h.Values[name].Value, Range: h.Values[name].Range})
		}
	}
	var out strings.Builder
	for _, v := range vars {
		value, ok := h.Values[v.Name]
		if !ok {
			value.From = "default"
		}
		value = value.With(v.Value) // which has the type of the variable
		text := value.String()
		if show {
			text = value.Clear()
		}
		fmt.Fprintf(&out, "%s = %s\n  %s, %s:%d\n", v.Name, text, value.From, v.Range.Filename, v.Range.Start.Line)
	}
	return out.String()
}

// indent puts prefix before every line of s that is not empty.
func indent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if line != "" {
			lines[i] = prefix + line
		}
	}
	return strings.Join(lines, "\n")
}

// prefixes returns what stands before the lines about each host while all of
// them are applied: its name, padded to the longest.
func prefixes(results []*fleet.Result) map[*fleet.Host]string {
	width := 0
	for _, res := range results {
		width = max(width, utf8.RuneCountInString(res.Host.Name))
	}
	out := map[*fleet.Host]string{}
	for _, res := range results {
		out[res.Host] = fmt.Sprintf("%-*s  ", width, res.Host.Name)
	}
	return out
}

// renderDone prints how the apply of a host ended, with prefix before each line.
// The reason of a failure does not wait for the hosts that still run.
func renderDone(w io.Writer, prefix string, res *fleet.Result) {
	text := "Apply complete."
	if res.Err != nil {
		text = "Apply failed: " + res.Err.Error()
	}
	renderLines(w, prefix, text+"\n")
}

// renderLines prints text with prefix before each line: a log message can have
// several.
func renderLines(w io.Writer, prefix, text string) {
	for line := range strings.Lines(text) {
		fmt.Fprint(w, prefix, line)
	}
}
