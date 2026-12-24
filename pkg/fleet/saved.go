package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/engine"
)

// SavedPlan is what planning the hosts of a run came to, to be reviewed as JSON
// and applied later.
type SavedPlan struct {
	Hosts []SavedHost `json:"hosts"`
}

// SavedHost has the plan of a host, or why there is none.
type SavedHost struct {
	Name  string       `json:"name"`
	Plan  *engine.Plan `json:"plan,omitempty"`
	Error string       `json:"error,omitempty"`
}

// Save returns the plans that Run.Plan made. What is wrong with a config is
// left in Result.Diags, whose text can show values.
func Save(results []*Result) *SavedPlan {
	s := &SavedPlan{}
	for _, res := range results {
		h := SavedHost{Name: res.Host.Name, Plan: res.Plan}
		if h.Plan == nil {
			h.Error = res.savedError()
		}
		s.Hosts = append(s.Hosts, h)
	}
	return s
}

// savedError is the text of Err, or a fixed one in the place of an error that
// can quote what was read from the environment: ssh and docker quote how the
// host is reached, and planning on the host anything of its config.
func (r *Result) savedError() string {
	reached := r.target != nil && !errors.Is(r.Err, ErrConfig)
	if reached && (r.Host.secretRoute || r.graph != nil) {
		return "the error is not saved, because it can show what was read from the environment; plan printed it"
	}
	return r.Err.Error()
}

// SelectSaved returns the hosts that s has, in the file's order. One that the
// file does not have is an error.
func (f *Fleet) SelectSaved(s *SavedPlan) ([]*Host, error) {
	var hosts []*Host
	for _, h := range f.Hosts {
		if s.host(h.Name) != nil {
			hosts = append(hosts, h)
		}
	}
	var errs []error
	for _, saved := range s.Hosts {
		if !slices.ContainsFunc(f.Hosts, func(h *Host) bool { return h.Name == saved.Name }) {
			errs = append(errs, fmt.Errorf("%s has no host %q, which the saved plan has", f.Path, saved.Name))
		}
	}
	return hosts, errors.Join(errs...)
}

// host returns what s has of the host called name, or nil.
func (s *SavedPlan) host(name string) *SavedHost {
	for i := range s.Hosts {
		if s.Hosts[i].Name == name {
			return &s.Hosts[i]
		}
	}
	return nil
}

// Approve takes the place of Plan for hosts whose plans were reviewed: Apply
// then applies those of s. A host without one fails. It connects only to the
// hosts that have something to apply.
func (r *Run) Approve(ctx context.Context, s *SavedPlan) []*Result {
	r.visit(ctx, r.results, func(res *Result, _ func()) { res.Err = r.approve(ctx, res, s.host(res.Host.Name)) })
	return r.results
}

func (r *Run) approve(ctx context.Context, res *Result, saved *SavedHost) error {
	switch {
	case saved == nil:
		return errors.New("it is not in the saved plan")
	case saved.Plan == nil:
		return fmt.Errorf("it has no saved plan, because planning it failed: %s", saved.Error)
	}
	if len(saved.Plan.Problems) == 0 && !saved.Plan.Done() {
		if err := r.config(ctx, res); err != nil {
			return err
		}
	}
	res.Plan = saved.Plan
	return res.Plan.Err()
}
