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

// Save returns the plans that Run.Plan made, and the errors of the hosts that
// have none. Of a config with errors it says only that: what is wrong is in
// Result.Diags.
func Save(results []*Result) *SavedPlan {
	s := &SavedPlan{}
	for _, res := range results {
		h := SavedHost{Name: res.Host.Name, Plan: res.Plan}
		if h.Plan == nil {
			h.Error = res.Err.Error()
		}
		s.Hosts = append(s.Hosts, h)
	}
	return s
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
	r.visit(ctx, r.results, func(res *Result, _ func()) { res.Err = r.hide(res, r.approve(ctx, res, s.host(res.Host.Name))) })
	return r.results
}

func (r *Run) approve(ctx context.Context, res *Result, saved *SavedHost) error {
	switch {
	case saved == nil:
		return errors.New("it is not in the saved plan")
	case saved.Plan == nil:
		return fmt.Errorf("it has no saved plan, because planning it failed: %s", saved.Error)
	}
	if err := saved.Plan.CheckState(r.options.State); err != nil {
		return err
	}
	if len(saved.Plan.Problems) == 0 && !saved.Plan.Done() {
		if err := r.config(ctx, res); err != nil {
			return err
		}
	}
	res.Plan = saved.Plan
	return res.Plan.Err()
}
