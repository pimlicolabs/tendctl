package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Main is the main function of a provider: `schema` prints its schema.json,
// and `serve` is how the agent starts it. The name of each type starts with
// the provider's name and "_".
func Main(name string, types ...*resource.Type) {
	schema, err := describe(name, types)
	if err == nil {
		switch command := append(os.Args[1:], ""); command[0] {
		case "schema":
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			err = enc.Encode(schema)
		case "serve":
			out := os.Stdout
			os.Stdout = os.Stderr // what a type prints is not the protocol's
			err = serve(schema, types, os.Stdin, out)
		default:
			err = errors.New("this is a provider for tend: name it in a config's provider block")
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "tend-%s: %v\n", name, err)
		os.Exit(1)
	}
}

// call is a request with the context that stop, or the end of in, ends.
type call struct {
	request
	ctx    context.Context
	cancel context.CancelFunc
}

// serve answers the requests in in until it ends.
func serve(schema Schema, types []*resource.Type, in io.Reader, out io.Writer) error {
	calls := make(chan call, 1)
	var readErr error
	go func() {
		defer close(calls)
		dec := json.NewDecoder(in)
		last := call{cancel: func() {}}
		// The agent is gone, or done: nothing goes on without it.
		defer func() { last.cancel() }()
		for {
			var r request
			if err := dec.Decode(&r); err != nil {
				if !errors.Is(err, io.EOF) {
					readErr = fmt.Errorf("read a request: %w", err)
				}
				return
			}
			if r.Call == callStop {
				if r.ID == last.ID {
					last.cancel()
				}
				continue
			}
			last.cancel()
			last = call{request: r}
			last.ctx, last.cancel = context.WithCancel(context.Background())
			calls <- last
		}
	}()

	var mu sync.Mutex
	enc := json.NewEncoder(out)
	send := func(r reply) error {
		mu.Lock()
		defer mu.Unlock()
		return enc.Encode(r)
	}
	reg := resource.NewRegistry(types...)
	// One for the whole run, as the engine has: what Once and Keep hold is
	// of all its calls.
	c := &resource.Ctx{}
	for r := range calls {
		c.Files, c.HideOutput, c.ShowOutput = r.Files, r.HideOutput, r.ShowOutput
		c.Context = resource.WithInterrupt(r.ctx)
		c.Log = func(msg string) { send(reply{ID: r.ID, Log: msg}) }
		var ans reply
		var err error
		if r.Call == callHello {
			c.DataDir, ans.Schema = r.DataDir, &schema
		} else {
			ans, err = answer(c, reg[r.Type], r.request)
		}
		if err != nil {
			ans = reply{Error: err.Error(), Disappeared: errors.Is(err, resource.ErrDisappeared)}
		}
		ans.ID = r.ID
		if err := send(ans); err != nil {
			return err
		}
	}
	return readErr
}

func answer(c *resource.Ctx, t *resource.Type, r request) (ans reply, err error) {
	if t == nil {
		return ans, fmt.Errorf("unknown resource type %q", r.Type)
	}
	switch r.Call {
	case callDelete:
		return ans, t.Delete(c, &state.Record{Type: r.Type, Spec: r.Spec, Data: r.Data})
	case callCheckRemovals:
		recs := make([]*state.Record, len(r.Specs))
		for i, spec := range r.Specs {
			recs[i] = &state.Record{Type: r.Type, Spec: spec}
		}
		if ans.Checks, err = t.CheckRemovals(c, recs); ans.Checks == nil {
			ans.Checks = make([]resource.RemovalCheck, len(recs))
		}
		return ans, err
	}
	spec, err := t.Decode(r.Spec)
	if err != nil {
		return ans, err
	}
	switch r.Call {
	case callCheck:
		ans.Resource, ans.Setting = t.ID(spec), t.IsSetting(c, spec)
	case callRead:
		ans.Observed, ans.Exists, err = t.Read(c, spec)
		ans.Unseen, ans.Unmet = c.Unseen, c.Unmet
	case callDesired:
		ans.Observed, err = t.Desired(c, spec)
	case callCreate:
		ans.Data, ans.Observed, err = t.Create(c, spec)
		ans.Exists, ans.Started = ans.Observed != nil, c.Started
	case callUpdate:
		err = t.Update(c, spec, r.Data, r.Settled)
		ans.Started = c.Started
	case callTrigger:
		c.Ignored = r.Settled
		defer func() { c.Ignored = nil }()
		err = t.Trigger(c, spec, r.Action)
	default:
		err = fmt.Errorf("unknown call %q", r.Call)
	}
	return ans, err
}
