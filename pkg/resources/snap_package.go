package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// SnapPackageSpec is a snap installed by snapd.
type SnapPackageSpec struct {
	Name     string            `hcl:"name" json:"name" doc:"Snap name in the Snap Store, such as \"certbot\"."`
	Channel  string            `hcl:"channel,optional" json:"channel,omitempty" doc:"Channel to track, track first: \"latest/stable\", \"1.35/stable\", \"latest/edge/fix-1\". Omit it to install from the snap's default channel and accept whatever channel it tracks later."`
	Classic  bool              `hcl:"classic,optional" json:"classic,omitempty" doc:"Allow classic confinement, which runs the snap outside the sandbox with full access to the host (snap install --classic), as certbot, kubectl and helm need. Ignored for strictly confined snaps."`
	Revision int               `hcl:"revision,optional" json:"revision,omitempty" doc:"Keep exactly this revision installed, as snap list shows it under Rev. Needs hold, so that snapd does not refresh it away. Omit it to accept any revision, so automatic refreshes are not drift."`
	Hold     bool              `hcl:"hold,optional" json:"hold,omitempty" doc:"Hold snapd's automatic refreshes of the snap indefinitely (snap refresh --hold); tend still moves it to a changed channel or revision. Default false, which releases a hold made by hand."`
	Options  map[string]string `hcl:"options,optional" json:"options,omitempty" doc:"Configuration options (snap set): option to value, nested options with dotted names such as \"ports.http\". snap set reads a value as JSON when it parses, as a string otherwise. Only these options are managed. Plans show them and state keeps them: keep secrets out."`
}

// snapNameRe is snapd's rule for snap names and for each dotted part of an
// option name, together with snapNamed's letter: lowercase letters, digits
// and single hyphens, neither first nor last.
var snapNameRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// snapNamed reports whether s is a name snapd accepts for an option:
// snapNameRe, with a letter in it.
func snapNamed(s string) bool {
	return snapNameRe.MatchString(s) && strings.ContainsFunc(s, func(r rune) bool { return 'a' <= r && r <= 'z' })
}

// snapName reports whether s is a name snapd accepts for a snap
// (naming.ValidateSnap): snapNamed, 2 to 40 characters.
func snapName(s string) bool {
	return snapNamed(s) && len(s) >= 2 && len(s) <= 40
}

// snapRisks are the risk levels of a channel.
var snapRisks = []string{"stable", "candidate", "beta", "edge"}

func (s *SnapPackageSpec) Normalize() error {
	if s.Name == "system" {
		return errors.New(`"system" is snapd's own settings, not a snap`)
	}
	if name, _, ok := strings.Cut(s.Name, "_"); ok && snapName(name) {
		return fmt.Errorf("name %q has an instance key: parallel instances are not supported", s.Name)
	}
	if !snapName(s.Name) {
		return fmt.Errorf("name %q must be a snap name: lowercase letters, digits and single hyphens, with a letter, 2 to 40 characters", s.Name)
	}
	if err := checkSnapChannel(s.Channel); err != nil {
		return err
	}
	switch {
	case s.Revision < 0:
		return fmt.Errorf("revision %d must be a revision number, as snap list shows it under Rev", s.Revision)
	case s.Revision > 0 && !s.Hold:
		return errors.New("revision needs hold = true, or snapd refreshes it to its channel's revision")
	}
	return checkSnapOptions(s.Options)
}

// checkSnapChannel accepts "" or track/risk[/branch], with a track that is
// not a risk: snapd reads "stable" as the default track's, and "stable/edge"
// as the risk stable with the branch edge.
func checkSnapChannel(ch string) error {
	if ch == "" {
		return nil
	}
	parts := strings.Split(ch, "/")
	ok := (len(parts) == 2 || len(parts) == 3) && !slices.Contains(snapRisks, parts[0]) && slices.Contains(snapRisks, parts[1])
	for _, p := range parts {
		if p == "" || strings.ContainsFunc(p, unicode.IsSpace) {
			ok = false
		}
	}
	if !ok {
		return fmt.Errorf("channel %q must be track/risk[/branch], such as \"latest/stable\": snapd reads a channel without a track as the snap's default track, which is not always latest", ch)
	}
	return nil
}

// checkSnapOptions checks option names as snapd does, that no option holds
// another, and that no value is null, which snap set reads as unset.
func checkSnapOptions(opts map[string]string) error {
	keys := slices.Sorted(maps.Keys(opts))
	for i, k := range keys {
		for part := range strings.SplitSeq(k, ".") {
			if !snapNamed(part) {
				return fmt.Errorf("options: %q must be an option name: lowercase letters, digits and single hyphens, with a letter, and dots between nested names, such as \"ports.http\"", k)
			}
		}
		for _, other := range keys[i+1:] {
			if strings.HasPrefix(other, k+".") {
				return fmt.Errorf("options: %q is inside %q: set one of them", other, k)
			}
		}
		if v, ok := snapJSON(opts[k]); ok && v == nil {
			return fmt.Errorf("options[%q]: null unsets an option; leave the key out", k)
		}
	}
	return nil
}

// snapObserved holds the channel and the revision only when the spec sets
// them, so that refreshes and switches are not drift otherwise, and the
// options the spec sets that the snap has, as snapRender writes them.
type snapObserved struct {
	Channel  string            `json:"channel,omitempty"`
	Revision string            `json:"revision,omitempty"`
	Hold     bool              `json:"hold"`
	Options  map[string]string `json:"options,omitempty"`
}

// snapData is an adopted snap's state before tend changed it, recorded
// whatever the spec manages: empty for a snap tend installed.
type snapData struct {
	Channel  string `json:"channel,omitempty"`
	Revision string `json:"revision,omitempty"`
	Hold     bool   `json:"hold,omitempty"`
	// Options is the snap's whole configuration, as snapConf returns it:
	// {} when it had none. Removal puts back only the options the last
	// applied spec set.
	Options json.RawMessage `json:"options,omitempty"`
}

type snapImpl struct{}

// SnapPackage manages a snap.
var SnapPackage = resource.Define[SnapPackageSpec, snapObserved, snapData]("snap_package",
	"A snap from the Snap Store, installed by snapd: the channel it tracks, a pinned revision, whether snapd's automatic refreshes are held, and its configuration options. Needs snapd running; on the RHEL family, classic snaps also need the /snap symlink. Removing it removes a snap tend installed, keeping snapd's automatic snapshot of its data; an adopted snap stays installed, with its channel, hold and options put back.",
	false, snapImpl{})

func (snapImpl) ID(s *SnapPackageSpec) string { return s.Name }

// snapdSocket is snapd's REST API; snapBlobDir holds the .snap file of each
// installed revision. Both are vars for tests.
var (
	snapdSocket = "/run/snapd.socket"
	snapBlobDir = "/var/lib/snapd/snaps"
)

// snapdTimeout bounds each request to snapd's API.
const snapdTimeout = 30 * time.Second

// snapdClient reaches snapd's API on its socket, one connection a request,
// so that a socket the same run replaces is dialed again.
var snapdClient = &http.Client{Transport: &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", snapdSocket)
	},
	DisableKeepAlives: true,
}}

// snapdDown reports whether err says nothing listens on snapd's socket: it
// is missing (snapd not installed, or snapd.socket never started), or a
// stopped snapd.socket left the file behind.
func snapdDown(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

// snapdUp reports whether snapd answers on its socket. With socket
// activation, systemd answers for a snapd that is not started yet.
func snapdUp() (bool, error) {
	conn, err := net.DialTimeout("unix", snapdSocket, snapdTimeout)
	if err == nil {
		conn.Close()
		return true, nil
	}
	if snapdDown(err) {
		return false, nil
	}
	return false, fmt.Errorf("snapd: %w", err)
}

// snapdGet sends a GET request to snapd's API and returns the response's
// body; an error that snapdDown recognizes when snapd is not there.
func snapdGet(c *resource.Ctx, path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(c, snapdTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost"+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := snapdClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("snapd: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("snapd: GET %s: %w", path, err)
	}
	return body, nil
}

// snapdResult decodes a response of snapd's API: its result on success; on
// failure the error kind, such as "snap-not-found", and an error with
// snapd's message.
func snapdResult(body []byte) (result json.RawMessage, kind string, err error) {
	var resp struct {
		Type       string          `json:"type"`
		StatusCode int             `json:"status-code"`
		Result     json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, "", fmt.Errorf("snapd: cannot read its response: %w: %q", err, body)
	}
	if resp.Type != "error" {
		return resp.Result, "", nil
	}
	var e struct {
		Message string `json:"message"`
		Kind    string `json:"kind"`
	}
	if err := json.Unmarshal(resp.Result, &e); err != nil || e.Message == "" {
		return nil, e.Kind, fmt.Errorf("snapd: error %d: %s", resp.StatusCode, resp.Result)
	}
	return nil, e.Kind, fmt.Errorf("snapd: %s", e.Message)
}

// snapInfo is what tend reads of an installed snap, from GET /v2/snaps/<name>.
type snapInfo struct {
	// TrackingChannel is the channel the snap follows, with its branch.
	TrackingChannel string `json:"tracking-channel"`
	// Revision is "29" for a store revision, "x1" for a local one.
	Revision string `json:"revision"`
	// Hold is when snapd's hold on its automatic refreshes ends; an
	// indefinite hold ends in 2319.
	Hold *time.Time `json:"hold"`
}

// parseSnapInfo reads the response to GET /v2/snaps/<name>: exists is false
// when snapd says the snap is not installed.
func parseSnapInfo(body []byte) (info snapInfo, exists bool, err error) {
	result, kind, err := snapdResult(body)
	if kind == "snap-not-found" {
		return snapInfo{}, false, nil
	}
	if err != nil {
		return snapInfo{}, false, err
	}
	if err := json.Unmarshal(result, &info); err != nil {
		return snapInfo{}, false, fmt.Errorf("snapd: cannot read the snap: %w", err)
	}
	return info, true, nil
}

// snapAbout reads an installed snap; exists is false when it is not
// installed, or snapd is not there.
func snapAbout(c *resource.Ctx, name string) (info snapInfo, exists bool, err error) {
	body, err := snapdGet(c, "/v2/snaps/"+name)
	if snapdDown(err) {
		return snapInfo{}, false, nil
	}
	if err != nil {
		return snapInfo{}, false, err
	}
	return parseSnapInfo(body)
}

// snapConf returns a snap's whole configuration, GET /v2/snaps/<name>/conf
// with no keys, as raw JSON: {} when it has none.
func snapConf(c *resource.Ctx, name string) (json.RawMessage, error) {
	body, err := snapdGet(c, "/v2/snaps/"+name+"/conf")
	if err != nil {
		return nil, err
	}
	result, _, err := snapdResult(body)
	return result, err
}

// snapHeld reports whether a hold is in force at now: a timed hold counts
// while it lasts.
func snapHeld(hold *time.Time, now time.Time) bool {
	return hold != nil && hold.After(now)
}

// snapJSON parses v as snap set does without -t (snapd's
// jsonutil.DecodeWithNumber): one JSON value, numbers kept as written. ok is
// false when it does not parse, and snap set stores v as a string.
func snapJSON(v string) (value any, ok bool) {
	dec := json.NewDecoder(strings.NewReader(v))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil || dec.More() {
		return nil, false
	}
	return value, true
}

// snapDecode decodes a configuration document, numbers kept as written; an
// empty one is {}.
func snapDecode(doc json.RawMessage) (any, error) {
	if len(bytes.TrimSpace(doc)) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("snapd: cannot read a snap's configuration: %w", err)
	}
	return v, nil
}

// snapCompact writes v as compact JSON, numbers as stored, keys sorted,
// without escaping HTML characters.
func snapCompact(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v) // a value decoded from JSON always encodes
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// snapRender writes a configuration value the way snap set reads it back
// to the same value: a string as is, unless it would parse as JSON
// ("8080", "true"), then quoted; anything else as compact JSON.
func snapRender(v any) string {
	if s, ok := v.(string); ok {
		if _, isJSON := snapJSON(s); !isJSON {
			return s
		}
	}
	return snapCompact(v)
}

// snapCanonical is how a spec's value reads back once snap set stored it.
func snapCanonical(v string) string {
	if parsed, ok := snapJSON(v); ok {
		return snapRender(snapDropNulls(parsed))
	}
	return v
}

// snapDropNulls drops the null members of an object, and of the objects in
// it, as snapd does when it stores a value (removeNulls); arrays, and the
// objects in them, keep theirs.
func snapDropNulls(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	for k, e := range m {
		if e == nil {
			delete(m, k)
		} else {
			m[k] = snapDropNulls(e)
		}
	}
	return m
}

// snapOptionValue walks a decoded configuration down a dotted option name.
func snapOptionValue(conf any, key string) (any, bool) {
	v := conf
	for part := range strings.SplitSeq(key, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[part]; !ok {
			return nil, false
		}
	}
	return v, true
}

// snapObservedOptions renders the options of keys that conf has.
func snapObservedOptions(conf json.RawMessage, keys []string) (map[string]string, error) {
	doc, err := snapDecode(conf)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, k := range keys {
		if v, ok := snapOptionValue(doc, k); ok {
			out[k] = snapRender(v)
		}
	}
	return out, nil
}

// snapRestoreOptions returns the arguments of snap set -t that put back
// each of keys as orig, the configuration at adoption, had it, sorted:
// k=<its value as compact JSON>, or k=null for one orig did not have. A key
// whose value in now is the same is left out.
func snapRestoreOptions(orig, now json.RawMessage, keys []string) ([]string, error) {
	was, err := snapDecode(orig)
	if err != nil {
		return nil, err
	}
	is, err := snapDecode(now)
	if err != nil {
		return nil, err
	}
	var args []string
	for _, k := range slices.Sorted(slices.Values(keys)) {
		before, had := snapOptionValue(was, k)
		after, has := snapOptionValue(is, k)
		switch {
		case !had && !has:
		case !had:
			args = append(args, k+"=null")
		case !has || snapCompact(before) != snapCompact(after):
			args = append(args, k+"="+snapCompact(before))
		}
	}
	return args, nil
}

func (snapImpl) Read(c *resource.Ctx, s *SnapPackageSpec) (snapObserved, bool, error) {
	info, ok, err := snapAbout(c, s.Name)
	if err != nil || !ok {
		return snapObserved{}, false, err
	}
	o := snapObserved{Hold: snapHeld(info.Hold, time.Now())}
	if s.Channel != "" {
		o.Channel = info.TrackingChannel
	}
	if s.Revision > 0 {
		o.Revision = info.Revision
	}
	if len(s.Options) > 0 {
		conf, err := snapConf(c, s.Name)
		if err != nil {
			return snapObserved{}, false, err
		}
		if o.Options, err = snapObservedOptions(conf, slices.Collect(maps.Keys(s.Options))); err != nil {
			return snapObserved{}, false, err
		}
	}
	return o, true, nil
}

func (snapImpl) Desired(c *resource.Ctx, s *SnapPackageSpec) (snapObserved, error) {
	o := snapObserved{Channel: s.Channel, Hold: s.Hold}
	if s.Revision > 0 {
		o.Revision = strconv.Itoa(s.Revision)
	}
	if len(s.Options) > 0 {
		o.Options = map[string]string{}
		for k, v := range s.Options {
			o.Options[k] = snapCanonical(v)
		}
	}
	return o, nil
}

// snapReady fails unless snapd answers, then waits once per run for it to
// have seeded the system: snap commands fail before that on a new host.
// snapd is looked for each time, so one the same apply starts is found.
func snapReady(c *resource.Ctx) error {
	up, err := snapdUp()
	if err != nil {
		return err
	}
	if !up {
		if _, err := exec.LookPath("snap"); resource.CommandMissing(err) {
			return errors.New("snapd is not installed: install it first, with an apt_package or dnf_package in depends_on")
		}
		return errors.New("snapd is not running: start snapd.socket first, with a systemd_service in depends_on")
	}
	return snapSeeded(c)
}

func snapSeeded(c *resource.Ctx) error {
	return c.Once("snapd seeded", func() error {
		_, err := c.Exec("snap", "wait", "system", "seed.loaded")
		return err
	})
}

// snapBusyWait is how long a snap command waits for another change on the
// same snap, such as snapd's auto-refresh on a new host.
const snapBusyWait = 10 * time.Minute

// snapCmd logs and runs a snap command that changes the host, again while
// snapBusy says another try may succeed.
func snapCmd(c *resource.Ctx, args ...string) (string, error) {
	c.Logf("snap %s", strings.Join(args, " "))
	return retryBusy(c, snapBusyWait, func(time.Duration) (string, error) {
		return c.Run(resource.Command{Name: "snap", Args: args})
	}, snapBusy)
}

var (
	snapConflictRe = regexp.MustCompile(`snap "[^"]+" has (?:"[^"]+" change|changes) in progress`)
	snapCanceledRe = regexp.MustCompile(`error: (\S.*?: context canceled)`)
)

// snapBusy returns why a failed snap command may succeed when run again,
// from its output, or "". snap wraps long messages, so blanks are joined
// first.
//   - Another change on the snap is in progress (exit 10): snap's message,
//     such as `snap "hello-world" has "install-snap" change in progress`.
//   - snapd stopped while it served the command, and its request to the
//     store failed with "context canceled": a snapd without snaps goes
//     into standby seconds after its last request and starts again on the
//     next one (socket activation), so the first install on such a host
//     can meet it stopping. Nothing changed; the next try starts it again.
func snapBusy(out string) string {
	joined := strings.Join(strings.Fields(out), " ")
	if m := snapConflictRe.FindString(joined); m != "" {
		return m
	}
	if m := snapCanceledRe.FindStringSubmatch(joined); m != nil {
		return "snapd stopped while it served the command: " + m[1]
	}
	return ""
}

// snapInstallArgs installs the snap on its channel and revision: snapd takes
// both together.
func snapInstallArgs(s *SnapPackageSpec) []string {
	return snapMoveArgs("install", s.Name, s.Classic, s.Channel, snapRevision(s.Revision))
}

// snapRefreshArgs moves an installed snap to the spec's channel and
// revision; an explicit refresh moves a held snap too.
func snapRefreshArgs(s *SnapPackageSpec) []string {
	return snapMoveArgs("refresh", s.Name, s.Classic, s.Channel, snapRevision(s.Revision))
}

func snapMoveArgs(verb, name string, classic bool, channel, revision string) []string {
	args := []string{verb}
	if classic {
		args = append(args, "--classic")
	}
	if channel != "" {
		args = append(args, "--channel="+channel)
	}
	if revision != "" {
		args = append(args, "--revision="+revision)
	}
	return append(args, name)
}

func snapRevision(r int) string {
	if r <= 0 {
		return ""
	}
	return strconv.Itoa(r)
}

func snapHoldArgs(name string, hold bool) []string {
	if hold {
		return []string{"refresh", "--hold", name}
	}
	return []string{"refresh", "--unhold", name}
}

// snapSetArgs returns snap set's k=v arguments for the options whose value
// differs from cur, sorted; v as the spec writes it, for snap set to read.
func snapSetArgs(opts, cur map[string]string) []string {
	var args []string
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		if have, ok := cur[k]; !ok || have != snapCanonical(opts[k]) {
			args = append(args, k+"="+opts[k])
		}
	}
	return args
}

// snapRestoreRefresh returns the snap refresh arguments that put a snap back
// on the channel d recorded, or nil when the spec set neither channel nor
// revision, or they are as they were. A snap held then goes back to its
// revision, also when it is still at it: a refresh to a channel alone takes
// the channel's revision. Another goes to its channel's revision, where
// snapd would have taken it.
func snapRestoreRefresh(s *SnapPackageSpec, d snapData, now snapInfo) []string {
	channel := s.Channel != "" && now.TrackingChannel != d.Channel
	revision := s.Revision > 0 && now.Revision != d.Revision
	if !channel && !revision {
		return nil
	}
	rev := ""
	if d.Hold {
		rev = d.Revision
	}
	return snapMoveArgs("refresh", s.Name, s.Classic, d.Channel, rev)
}

func (snapImpl) Create(c *resource.Ctx, s *SnapPackageSpec, existing *snapObserved) (snapData, error) {
	if err := snapReady(c); err != nil {
		return snapData{}, err
	}
	if existing != nil {
		// After a failed adoption, the next plan adopts the snap as it was.
		return snapConvergeOrRestore(c, s, *existing)
	}
	if _, err := snapCmd(c, snapInstallArgs(s)...); err != nil {
		return snapData{}, err
	}
	err := func() error {
		if s.Hold {
			if _, err := snapCmd(c, snapHoldArgs(s.Name, true)...); err != nil {
				return err
			}
		}
		if args := snapSetArgs(s.Options, nil); len(args) > 0 {
			if _, err := snapCmd(c, append([]string{"set", s.Name}, args...)...); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		// A failed create leaves nothing, or the next plan would adopt a
		// half-made snap.
		if _, perr := snapCmd(c, "remove", "--purge", s.Name); perr != nil {
			return snapData{}, errors.Join(err, perr)
		}
		return snapData{}, err
	}
	return snapData{}, nil
}

func (snapImpl) Update(c *resource.Ctx, s *SnapPackageSpec, cur snapObserved, _ snapData) error {
	if err := snapReady(c); err != nil {
		return err
	}
	// A failed update puts back what it changed: the record keeps the last
	// applied spec, which may not manage what this one changed, such as a
	// channel it adds, so neither plans nor removal would see it.
	_, err := snapConvergeOrRestore(c, s, cur)
	return err
}

// snapConvergeOrRestore records an installed snap's state, whatever the
// spec manages, then converges it from cur, and returns the state it
// recorded: an adopted snap's undo data. When a step fails, it puts back
// what the steps before changed, as removal of an adopted snap does.
func snapConvergeOrRestore(c *resource.Ctx, s *SnapPackageSpec, cur snapObserved) (snapData, error) {
	info, ok, err := snapAbout(c, s.Name)
	if err == nil && !ok {
		err = fmt.Errorf("snap %s disappeared during apply", s.Name)
	}
	if err != nil {
		return snapData{}, err
	}
	conf, err := snapConf(c, s.Name)
	if err != nil {
		return snapData{}, err
	}
	d := snapData{Channel: info.TrackingChannel, Revision: info.Revision, Hold: snapHeld(info.Hold, time.Now()), Options: conf}
	if err := snapConverge(c, s, cur); err != nil {
		return snapData{}, errors.Join(err, snapRestore(c, s, d))
	}
	return d, nil
}

// snapConverge moves an installed snap from cur to the spec: its channel and
// revision, its hold, then its options, in one snap set so that the
// snap's configure hook runs once.
func snapConverge(c *resource.Ctx, s *SnapPackageSpec, cur snapObserved) error {
	if (s.Channel != "" && cur.Channel != s.Channel) || (s.Revision > 0 && cur.Revision != snapRevision(s.Revision)) {
		if _, err := snapCmd(c, snapRefreshArgs(s)...); err != nil {
			return err
		}
	}
	if cur.Hold != s.Hold {
		if _, err := snapCmd(c, snapHoldArgs(s.Name, s.Hold)...); err != nil {
			return err
		}
	}
	if args := snapSetArgs(s.Options, cur.Options); len(args) > 0 {
		if _, err := snapCmd(c, append([]string{"set", s.Name}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// snapFileRe matches the file of an installed revision, <name>_<rev>.snap.
var snapFileRe = regexp.MustCompile(`^(.+)_x?[0-9]+\.snap$`)

// snapInstalledFiles reports whether snapd's blob directory holds a file of
// the snap: it is installed, whether snapd runs or not.
func snapInstalledFiles(name string) (bool, error) {
	entries, err := os.ReadDir(snapBlobDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if m := snapFileRe.FindStringSubmatch(e.Name()); m != nil && m[1] == name {
			return true, nil
		}
	}
	return false, nil
}

func (snapImpl) Delete(c *resource.Ctx, s *SnapPackageSpec, d snapData) error {
	own := state.Owned // TODO(ownership): remove
	up, err := snapdUp()
	if err != nil {
		return err
	}
	if !up {
		remains, err := snapInstalledFiles(s.Name)
		if err != nil {
			return err
		}
		if remains {
			return fmt.Errorf("snapd is needed to remove snap_package %q: remove it before snapd (depends_on), or set lifecycle { on_remove = \"forget\" }", s.Name)
		}
		return nil
	}
	if err := snapSeeded(c); err != nil {
		return err
	}
	if own == state.Owned {
		// snapd saves a snapshot of the snap's data first (snap saved), and
		// a snap already gone is no error.
		_, err := snapCmd(c, "remove", s.Name)
		return err
	}
	return snapRestore(c, s, d)
}

// snapRestore puts a snap back as d recorded it (at adoption, or before a
// failed update), in what s manages and only where it differs now: its
// channel and revision, its hold, its options. A snap no longer installed
// is left alone.
func snapRestore(c *resource.Ctx, s *SnapPackageSpec, d snapData) error {
	info, ok, err := snapAbout(c, s.Name)
	if err != nil || !ok {
		return err
	}
	if args := snapRestoreRefresh(s, d, info); args != nil {
		if _, err := snapCmd(c, args...); err != nil {
			return err
		}
	}
	if snapHeld(info.Hold, time.Now()) != d.Hold {
		if _, err := snapCmd(c, snapHoldArgs(s.Name, d.Hold)...); err != nil {
			return err
		}
	}
	if len(s.Options) == 0 {
		return nil
	}
	now, err := snapConf(c, s.Name)
	if err != nil {
		return err
	}
	args, err := snapRestoreOptions(d.Options, now, slices.Collect(maps.Keys(s.Options)))
	if err != nil || len(args) == 0 {
		return err
	}
	_, err = snapCmd(c, append([]string{"set", "-t", s.Name}, args...)...)
	return err
}
