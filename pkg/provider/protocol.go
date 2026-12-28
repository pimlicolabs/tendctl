package provider

import (
	"encoding/json"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// The calls. A request is one line of JSON, and so is its reply. Replies with
// Log may come before the one that ends the call.
const (
	callHello         = "hello"
	callCheck         = "check"
	callRead          = "read"
	callDesired       = "desired"
	callCreate        = "create"
	callUpdate        = "update"
	callTrigger       = "trigger"
	callDelete        = "delete"
	callCheckRemovals = "check_removals"
	// callStop interrupts the call with its ID, which still replies, and has
	// no reply itself.
	callStop = "stop"
)

type request struct {
	ID   int    `json:"id"`
	Call string `json:"call"`
	// DataDir is for hello: resource.Ctx.DataDir.
	DataDir string `json:"data_dir,omitempty"`
	Type    string `json:"type,omitempty"`
	// Spec is as in the config, or, for delete, as in the state.
	Spec json.RawMessage `json:"spec,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
	// HideOutput and ShowOutput are resource.Ctx's.
	HideOutput bool `json:"hide_output,omitempty"`
	ShowOutput bool `json:"show_output,omitempty"`
	// Files has the content of the files that the spec's HostFile attributes
	// name, by path, where the config gives it: resource.Ctx.Files.
	Files map[string][]byte `json:"files,omitempty"`
	// Settled is for update, and for trigger, which finds it in
	// resource.Ctx.Ignored.
	Settled map[string]any `json:"settled,omitempty"`
	// Action is for trigger, of a type that names its actions.
	Action string `json:"action,omitempty"`
	// Specs is for check_removals, as in the state.
	Specs []json.RawMessage `json:"specs,omitempty"`
}

type reply struct {
	ID    int    `json:"id"`
	Log   string `json:"log,omitempty"`
	Error string `json:"error,omitempty"`
	// Disappeared is set with Error for resource.ErrDisappeared.
	Disappeared bool `json:"disappeared,omitempty"`
	// Unmet is for read: resource.Ctx.Unmet.
	Unmet resource.Unmet `json:"unmet,omitzero"`

	Schema *Schema `json:"schema,omitempty"` // hello
	// Resource is the ID of a checked spec, and Setting whether it is one.
	Resource string `json:"resource,omitempty"`
	Setting  bool   `json:"setting,omitempty"`
	// Observed is for read, desired, and create: what was there before. It is {}
	// for what is there but has nothing to observe, and left out when nothing is.
	Observed map[string]any          `json:"observed,omitzero"`
	Exists   bool                    `json:"exists,omitempty"`  // read
	Data     json.RawMessage         `json:"data,omitempty"`    // create
	Unseen   bool                    `json:"unseen,omitempty"`  // read: resource.Ctx.Unseen
	Started  bool                    `json:"started,omitempty"` // create, update: resource.Ctx.Started
	Checks   []resource.RemovalCheck `json:"checks,omitempty"`
}
