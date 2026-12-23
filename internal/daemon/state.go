package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Stack statuses.
const (
	StatusDeployed  = "deployed"
	StatusOutOfSync = "out-of-sync"
	StatusError     = "error"
	StatusDisabled  = "disabled"
	StatusDown      = "down"
	StatusOrphaned  = "orphaned"
)

// StackState is the persisted state of a stack.
type StackState struct {
	Name string `json:"name"`
	// Repo owns the stack, empty for the main repository.
	Repo       string    `json:"repo,omitempty"`
	Project    string    `json:"project"`
	Mode       string    `json:"mode"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
	Hash       string    `json:"hash,omitempty"`
	Rev        string    `json:"rev,omitempty"`
	DeployedAt time.Time `json:"deployed_at,omitzero"`
	AutoDeploy bool      `json:"auto_deploy"`
}

// RepoState is the last sync of a repository.
type RepoState struct {
	Rev           string    `json:"rev"`
	LastSync      time.Time `json:"last_sync,omitzero"`
	LastSyncError string    `json:"last_sync_error,omitempty"`
}

// State is the persisted daemon state. The embedded fields are those of the
// main repository, Repos holds the additional ones.
type State struct {
	RepoState
	Repos  map[string]RepoState   `json:"repos,omitempty"`
	Stacks map[string]*StackState `json:"stacks"`
}

// repo returns the last sync of a repository, "" being the main one.
func (s *State) repo(name string) RepoState {
	if name == "" {
		return s.RepoState
	}
	return s.Repos[name]
}

func (s *State) setRepo(name string, r RepoState) {
	if name == "" {
		s.RepoState = r
		return
	}
	if s.Repos == nil {
		s.Repos = map[string]RepoState{}
	}
	s.Repos[name] = r
}

func loadState(path string) (*State, error) {
	s := &State{Stacks: map[string]*StackState{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, err
	}
	if s.Stacks == nil {
		s.Stacks = map[string]*StackState{}
	}
	return s, nil
}

func (s *State) save(path string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), ".state.json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// sortedStacks returns a copy of stack states sorted by name.
func (s *State) sortedStacks() []StackState {
	out := make([]StackState, 0, len(s.Stacks))
	for _, st := range s.Stacks {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
