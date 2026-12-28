package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// stopWait is how long a provider has to end a call that is interrupted: more
// than its command has to end by itself (resource.WithInterrupt). Unit tests
// shorten it.
var stopWait = 3 * time.Minute

// Process is a provider that runs for one plan or apply. Its calls come one
// after another.
type Process struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	mu     sync.Mutex // of in
	out    *json.Decoder
	stderr tail
	id     int
	dead   error // why it answers no more
	// HideOutput keeps what the provider itself prints out of the error that
	// it died. A call for a resource that holds a sensitive value sets it.
	HideOutput bool
	types      resource.Registry
	// checked keeps the answers to check, by type and spec: the engine
	// decodes the same specs again and again.
	checked map[string]*spec
}

// start runs a provider's binary. sum is its SHA-256, and dataDir the types'
// resource.Ctx.DataDir.
func start(path, sum, dataDir string) (*Process, error) {
	p := &Process{cmd: exec.Command(path, "serve"), checked: map[string]*spec{}}
	// In a session of its own, so a Ctrl-C in the terminal reaches it only
	// through callStop.
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	p.cmd.Dir = "/"
	p.cmd.Stderr = &p.stderr
	p.cmd.WaitDelay = time.Second
	var err error
	if p.in, err = p.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	out, err := p.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	p.out = json.NewDecoder(out)
	if err := p.cmd.Start(); err != nil {
		return nil, fmt.Errorf("start it: %w", err)
	}
	hello, err := p.call(context.Background(), nil, request{Call: callHello, DataDir: dataDir})
	if err == nil && hello.Schema == nil {
		err = errors.New("it did not say what types it has")
	}
	if err == nil {
		err = hello.Schema.check()
	}
	if err == nil {
		p.types, err = hello.Schema.registry(func(t Type, _ reflect.Type) resource.Operations { return &remote{p, t} })
	}
	if err != nil {
		p.Close()
		return nil, err
	}
	for _, t := range p.types {
		t.Provider = sum
	}
	return p, nil
}

// Types are the provider's types, which run in p.
func (p *Process) Types() resource.Registry { return p.types }

// Close ends the provider.
func (p *Process) Close() {
	p.in.Close()
	kill := time.AfterFunc(5*time.Second, p.kill)
	defer kill.Stop()
	p.cmd.Wait()
}

func (p *Process) kill() { syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL) }

func (p *Process) send(r request) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = p.in.Write(append(raw, '\n'))
	return err
}

// call sends a request and waits for its reply. When ctx ends before that, the
// provider is told to stop, and its reply says how that went.
func (p *Process) call(ctx context.Context, log func(string), r request) (reply, error) {
	if p.dead != nil {
		return reply{}, p.dead
	}
	if err := ctx.Err(); err != nil {
		return reply{}, err
	}
	p.id++
	r.ID = p.id
	// It can print what it was given long after the call, and die in another.
	p.HideOutput = p.HideOutput || r.HideOutput && !r.ShowOutput
	// When it is gone, reading its reply says so, with what it printed.
	p.send(r)
	done := make(chan struct{})
	defer close(done)
	defer context.AfterFunc(ctx, func() {
		p.send(request{ID: r.ID, Call: callStop})
		select {
		case <-done:
		case <-time.After(stopWait):
			p.kill()
		}
	})()
	for {
		var ans reply
		if err := p.out.Decode(&ans); err != nil {
			p.kill()
			p.cmd.Wait()
			p.dead = errors.New("the provider ended without an answer")
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				p.dead = fmt.Errorf("the provider's answer cannot be read: %w", err)
			}
			switch printed := p.stderr.String(); {
			case printed == "":
			case p.HideOutput:
				p.dead = fmt.Errorf("%w %s", p.dead, resource.OutputHidden)
			default:
				p.dead = fmt.Errorf("%w\n%s", p.dead, printed)
			}
			return reply{}, p.dead
		}
		switch {
		case ans.ID != r.ID:
		case ans.Log != "":
			if log != nil {
				log(ans.Log)
			}
		case ans.Disappeared:
			return ans, disappeared(ans.Error)
		case ans.Error != "":
			return ans, errors.New(ans.Error)
		default:
			return ans, nil
		}
	}
}

// disappeared is the text of an error that wraps resource.ErrDisappeared.
type disappeared string

func (e disappeared) Error() string { return string(e) }
func (e disappeared) Unwrap() error { return resource.ErrDisappeared }

// tail keeps the last lines of what is written to it. It cuts none in two: what
// is left of a secret at the start would not be found, and hidden.
type tail struct {
	mu  sync.Mutex
	buf []byte
	cut bool // the first line in buf is not whole
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if over := len(t.buf) - 8<<10; over > 0 {
		t.cut = t.buf[over-1] != '\n'
		t.buf = t.buf[over:]
	}
	return len(b), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	text := string(t.buf)
	if t.cut {
		_, text, _ = strings.Cut(text, "\n")
	}
	return strings.TrimSpace(text)
}

// remote runs the operations of one type in a provider.
type remote struct {
	p *Process
	t Type
}

// spec is a decoded spec: the provider has decoded it too, and found no fault.
type spec struct {
	raw     json.RawMessage
	id      string
	setting bool
	files   []string // that its HostFile attributes name
}

func (r *remote) call(c *resource.Ctx, req request) (reply, error) {
	req.Type, req.HideOutput, req.ShowOutput = r.t.Name, c.HideOutput, c.ShowOutput
	return r.p.call(c, c.Log, req)
}

// callFor is call with a spec and the files it names.
func (r *remote) callFor(c *resource.Ctx, s any, req request) (reply, error) {
	req.Spec = s.(*spec).raw
	for _, path := range s.(*spec).files {
		if content, ok := c.Files[path]; ok {
			if req.Files == nil {
				req.Files = map[string][]byte{}
			}
			req.Files[path] = content
		}
	}
	return r.call(c, req)
}

func (r *remote) Decode(raw json.RawMessage) (any, error) {
	// The state is written with other whitespace than a graph.
	var text bytes.Buffer
	if err := json.Compact(&text, raw); err != nil {
		return nil, err
	}
	raw = text.Bytes()
	key := r.t.Name + " " + string(raw)
	if s := r.p.checked[key]; s != nil {
		return s, nil
	}
	ans, err := r.p.call(context.Background(), nil, request{Call: callCheck, Type: r.t.Name, Spec: raw})
	if err != nil {
		return nil, err
	}
	s := &spec{raw: raw, id: ans.Resource, setting: ans.Setting}
	var attrs map[string]json.RawMessage
	if err := json.Unmarshal(raw, &attrs); err != nil {
		return nil, err
	}
	for _, a := range r.t.Attributes {
		var path string
		if !a.HostFile || attrs[a.Name] == nil {
			continue
		}
		if err := json.Unmarshal(attrs[a.Name], &path); err != nil {
			return nil, fmt.Errorf("%s: %w", a.Name, err)
		}
		if path != "" {
			s.files = append(s.files, path)
		}
	}
	r.p.checked[key] = s
	return s, nil
}

// Stored puts the digest of each sensitive value in its place.
func (r *remote) Stored(c *resource.Ctx, raw json.RawMessage) (json.RawMessage, error) {
	var attrs map[string]json.RawMessage
	if err := json.Unmarshal(raw, &attrs); err != nil {
		return nil, err
	}
	digest := func(attr, value string) (string, error) {
		if Secret(value).Kept() {
			return "", fmt.Errorf("%s: a value that starts with %q is one that tend made: use another", attr, digestPrefix)
		}
		return Digest(c, value)
	}
	for _, a := range r.t.Attributes {
		raw := attrs[a.Name]
		if !a.Sensitive || raw == nil || string(raw) == "null" {
			continue
		}
		var kept any
		var err error
		if a.Type.IsMapType() {
			var values map[string]string
			if err = json.Unmarshal(raw, &values); err == nil {
				for _, k := range slices.Sorted(maps.Keys(values)) {
					if values[k], err = digest(a.Name+"."+k, values[k]); err != nil {
						break
					}
				}
			}
			kept = values
		} else {
			var value string
			if err = json.Unmarshal(raw, &value); err == nil {
				kept, err = digest(a.Name, value)
			}
		}
		if err != nil {
			return nil, err
		}
		if attrs[a.Name], err = json.Marshal(kept); err != nil {
			return nil, err
		}
	}
	return json.Marshal(attrs)
}

func (r *remote) HasSecret(raw json.RawMessage) bool {
	var attrs map[string]json.RawMessage
	if json.Unmarshal(raw, &attrs) != nil {
		return true // it fails when it is decoded
	}
	return slices.ContainsFunc(r.t.Attributes, func(a Attribute) bool {
		return a.Sensitive && !slices.Contains([]string{"", "null", `""`, "{}"}, string(attrs[a.Name]))
	})
}

func (r *remote) ID(s any) string { return s.(*spec).id }

func (r *remote) Setting(s any) bool { return s.(*spec).setting }

// Needs orders a resource after the ones that write the files it names.
func (r *remote) Needs(s any) []resource.Need {
	var out []resource.Need
	for _, path := range s.(*spec).files {
		out = append(out, resource.Need{Type: "file", ID: path, What: "which writes the file it reads"})
	}
	return out
}

func (r *remote) Read(c *resource.Ctx, s any) (map[string]any, bool, error) {
	ans, err := r.callFor(c, s, request{Call: callRead})
	c.Unseen, c.Unmet = ans.Unseen, ans.Unmet
	return ans.Observed, ans.Exists, err
}

func (r *remote) Desired(c *resource.Ctx, s any) (map[string]any, error) {
	ans, err := r.callFor(c, s, request{Call: callDesired})
	return ans.Observed, err
}

func (r *remote) Create(c *resource.Ctx, s any) (json.RawMessage, map[string]any, error) {
	ans, err := r.callFor(c, s, request{Call: callCreate})
	c.Started = ans.Started
	if ans.Exists && ans.Observed == nil {
		ans.Observed = map[string]any{} // a type that observes nothing
	}
	return ans.Data, ans.Observed, err
}

func (r *remote) Update(c *resource.Ctx, s any, data json.RawMessage, settled map[string]any) error {
	ans, err := r.callFor(c, s, request{Call: callUpdate, Data: data, Settled: settled})
	c.Started = ans.Started
	return err
}

func (r *remote) Trigger(c *resource.Ctx, s any, action string) error {
	_, err := r.callFor(c, s, request{Call: callTrigger, Settled: c.Ignored, Action: action})
	return err
}

func (r *remote) Delete(c *resource.Ctx, spec, data json.RawMessage) error {
	_, err := r.call(c, request{Call: callDelete, Spec: spec, Data: data})
	return err
}

func (r *remote) CheckRemovals(c *resource.Ctx, specs []json.RawMessage) ([]resource.RemovalCheck, error) {
	ans, err := r.call(c, request{Call: callCheckRemovals, Specs: specs})
	return ans.Checks, err
}
