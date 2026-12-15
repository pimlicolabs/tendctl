package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Own marks adopted resources as owned, as if tend had created them:
// removing them from the config then deletes them instead of restoring what
// was there before. Use it when tend takes over a host another tool set
// up. It changes only the state, and returns the addresses it changed.
func (e *Engine) Own(ctx context.Context, addrs []string) ([]string, error) {
	unlock, err := e.Store.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, addr := range addrs {
		rec, ok := st.Resources[addr]
		if !ok {
			return nil, fmt.Errorf("%s is not managed on this host", addr)
		}
		if rec.Ownership == state.Owned {
			continue
		}
		// The undo data restores an adopted original; an owned resource
		// has none.
		rec.Ownership, rec.Data = state.Owned, nil
		changed = append(changed, addr)
	}
	if len(changed) == 0 {
		return nil, nil
	}
	if err := e.Store.Save(st); err != nil {
		return nil, err
	}
	return changed, removeUnusedBackups(e.Store.BackupDir(), st)
}

// removeUnusedBackups deletes backups that no record's undo data refers to.
func removeUnusedBackups(dir string, st *state.State) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var data []string
	for _, rec := range st.Resources {
		data = append(data, string(rec.Data))
	}
	for _, rec := range st.Deposed {
		data = append(data, string(rec.Data))
	}
	all := strings.Join(data, "\n")
	for _, ent := range entries {
		p := filepath.Join(dir, ent.Name())
		// Undo data is JSON: look for the path as JSON writes it.
		quoted, _ := json.Marshal(p)
		if !strings.Contains(all, string(quoted)) {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
		}
	}
	return nil
}
