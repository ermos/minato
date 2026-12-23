// Package daemon implements the minato reconciliation loop, the local API
// and the webhook server.
package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/ermos/minato/internal/auth"
	"github.com/ermos/minato/internal/config"
	"github.com/ermos/minato/internal/docker"
	"github.com/ermos/minato/internal/gitsync"
	"github.com/ermos/minato/internal/render"
	"github.com/ermos/minato/internal/secrets"
	"github.com/ermos/minato/internal/stack"
)

// Daemon reconciles the git repository with docker.
type Daemon struct {
	cfg    *config.Config
	log    *slog.Logger
	docker *docker.Client
	repos  []repository // the main one first
	ids    []age.Identity

	syncMu     sync.Mutex
	stackLocks sync.Map

	mu      sync.RWMutex
	state   *State
	bundles map[string]*render.Bundle

	trigger chan bool
	baseCtx context.Context

	users    *auth.Users
	sessions *auth.Sessions
	sshAuth  *auth.SSHVerifier
	limiter  *auth.Limiter
}

// repository is a git repository deployed by the daemon. The name is empty for
// the main one.
type repository struct {
	*gitsync.Repo
	name string
}

func (r repository) label() string { return cmp.Or(r.name, config.DefaultRepoName) }

// gitTimeout keeps an unreachable git server from blocking the other
// repositories.
const gitTimeout = 10 * time.Minute

func (r repository) sync(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	return r.Sync(ctx)
}

// Version is reported by /v1/info.
var Version = "dev"

// New creates a daemon.
func New(cfg *config.Config, log *slog.Logger) (*Daemon, error) {
	state, err := loadState(cfg.StatePath())
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	// Secrets are optional: a repository without secret files needs no key.
	ids, err := secrets.LoadIdentities(cfg.AgeKey)
	if err != nil {
		log.Warn("no age identity loaded, stacks with secrets will fail", "key", cfg.AgeKey)
	}
	users, err := auth.LoadUsers(cfg.Auth.UsersFile)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	sessions, err := auth.LoadSessions(cfg.SessionsPath())
	if err != nil {
		return nil, fmt.Errorf("load sessions: %w", err)
	}
	cas, err := auth.ParseCAs(cfg.Auth.SSHCAs)
	if err != nil {
		return nil, err
	}
	var repos []repository
	for _, r := range cfg.Repositories() {
		repos = append(repos, repository{&gitsync.Repo{URL: r.URL, Branch: r.Branch, Dir: r.Dir, SSHKey: r.SSHKey}, r.Name})
	}
	maps.DeleteFunc(state.Repos, func(name string, _ RepoState) bool {
		_, ok := cfg.Repos[name]
		return !ok
	})
	return &Daemon{
		users:    users,
		sessions: sessions,
		sshAuth:  &auth.SSHVerifier{Challenges: auth.NewChallenges(), CAs: cas},
		limiter:  auth.NewLimiter(10, 15*time.Minute),
		cfg:      cfg,
		log:      log,
		docker:   &docker.Client{Bin: cfg.Docker.Bin},
		repos:    repos,
		ids:      ids,
		state:    state,
		bundles:  map[string]*render.Bundle{},
		trigger:  make(chan bool, 1),
	}, nil
}

// Run starts the API, the webhook server and the reconcile loop until ctx is
// cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	d.baseCtx = ctx
	if err := os.MkdirAll(d.cfg.StacksDir(), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(d.cfg.DataDir, 0o700); err != nil {
		return err
	}

	errc := make(chan error, 2)
	api, err := d.startAPI()
	if err != nil {
		return err
	}
	go func() { errc <- serve(api.srv, api.ln) }()
	var public *http.Server
	if d.cfg.Server.Listen != "" {
		var start func() error
		if public, start, err = d.startPublic(); err != nil {
			return err
		}
		go func() { errc <- start() }()
	}
	for _, r := range d.repos {
		d.log.Info("minato daemon started", "name", r.label(), "repo", redactURL(r.URL), "branch", r.Branch, "poll", d.cfg.Repo.Poll)
	}

	d.Trigger(false)
	var tick <-chan time.Time
	if d.cfg.Repo.Poll > 0 {
		t := time.NewTicker(d.cfg.Repo.Poll)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = api.srv.Shutdown(shutdown)
			if public != nil {
				_ = public.Shutdown(shutdown)
			}
			return nil
		case err := <-errc:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
		case <-tick:
			_, _ = d.Sync(ctx, false)
		case force := <-d.trigger:
			_, _ = d.Sync(ctx, force)
		}
	}
}

// Trigger asks the loop for a sync without waiting for it.
func (d *Daemon) Trigger(force bool) {
	select {
	case d.trigger <- force:
	default:
	}
}

// SyncReport summarizes a sync. Rev is the commit of the main repository.
type SyncReport struct {
	Rev      string   `json:"rev"`
	Deployed []string `json:"deployed,omitempty"`
	Failed   []string `json:"failed,omitempty"`
	Removed  []string `json:"removed,omitempty"`
	Errors   []string `json:"errors,omitempty"`
}

// Sync pulls every repository and reconciles their stacks. With force, every
// stack is redeployed even without change. A repository that fails does not
// stop the others.
func (d *Daemon) Sync(ctx context.Context, force bool) (*SyncReport, error) {
	d.syncMu.Lock()
	defer d.syncMu.Unlock()
	report := &SyncReport{}
	var errs []error
	for _, r := range d.repos {
		if err := d.syncRepo(ctx, r, force, report); err != nil {
			if len(d.repos) > 1 {
				err = fmt.Errorf("repository %s: %w", r.label(), err)
			}
			errs = append(errs, err)
		}
	}
	// Stacks of a repository dropped from the configuration.
	report.Removed = append(report.Removed, d.handleRemoved(ctx, func(s *StackState) bool { return !d.configured(s.Repo) })...)
	d.saveState()
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return report, nil
}

// syncStackRepo syncs the repository of a stack only.
func (d *Daemon) syncStackRepo(ctx context.Context, stackName string) error {
	d.syncMu.Lock()
	defer d.syncMu.Unlock()
	d.mu.RLock()
	owner := ""
	if s := d.state.Stacks[stackName]; s != nil {
		owner = s.Repo
	}
	d.mu.RUnlock()
	for _, r := range d.repos {
		if r.name == owner {
			return d.syncRepo(ctx, r, false, &SyncReport{})
		}
	}
	return fmt.Errorf("stack %s: repository %q is not in the configuration", stackName, owner)
}

func (d *Daemon) configured(repo string) bool {
	return slices.ContainsFunc(d.repos, func(r repository) bool { return r.name == repo })
}

// claim makes repo the owner of a stack. Names and projects are unique on the
// server: a stack belongs to the repository that deployed it first, until it
// is removed from it.
func (d *Daemon) claim(repo, name, project string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.state.Stacks {
		if s.Repo == repo || s.Status == StatusOrphaned || !d.configured(s.Repo) {
			continue
		}
		owner := cmp.Or(s.Repo, config.DefaultRepoName)
		if s.Name == name {
			return fmt.Errorf("stack %s ignored: repository %s already has a stack with this name, rename the folder", name, owner)
		}
		if project != "" && s.Project == project {
			return fmt.Errorf("stack %s ignored: its project name %s is used by stack %s of repository %s", name, project, s.Name, owner)
		}
	}
	s, ok := d.state.Stacks[name]
	if !ok {
		s = &StackState{Name: name}
		d.state.Stacks[name] = s
	}
	s.Repo = repo
	return nil
}

func (d *Daemon) syncRepo(ctx context.Context, r repository, force bool, report *SyncReport) error {
	rev, err := r.sync(ctx)
	if err != nil {
		d.log.Error("git sync failed", "repo", r.label(), "err", err)
		d.repoSynced(r.name, "", err)
		return err
	}
	if r.name == "" {
		report.Rev = rev
	}

	repoSpec, err := config.LoadRepoSpec(r.Dir)
	if err != nil {
		d.repoSynced(r.name, "", err)
		return err
	}
	stacks, loadErrs, err := stack.Discover(filepath.Join(r.Dir, repoSpec.StacksDir))
	if err != nil {
		d.repoSynced(r.name, "", err)
		return err
	}

	var conflicts []error
	conflict := func(name, project string) bool {
		err := d.claim(r.name, name, project)
		if err != nil {
			d.log.Error("stack conflict", "repo", r.label(), "err", err)
			conflicts = append(conflicts, err)
			report.Errors = append(report.Errors, err.Error())
		}
		return err != nil
	}
	sharedSecrets := repoSpec.SharedSecretsPath(r.Dir)
	present := map[string]bool{}
	for name, e := range loadErrs {
		if conflict(name, "") {
			continue
		}
		present[name] = true
		report.Errors = append(report.Errors, e.Error())
		d.setStatus(name, StatusError, e.Error())
		d.log.Error("invalid stack", "stack", name, "err", e)
	}

	for _, st := range stacks {
		if conflict(st.Name, st.Project()) {
			continue
		}
		present[st.Name] = true
		b, err := render.Build(st, render.Options{
			OutDir:        filepath.Join(d.cfg.StacksDir(), st.Name),
			Identities:    d.ids,
			HostEnv:       hostEnv(),
			SharedSecrets: sharedSecrets,
		})
		if err != nil {
			report.Failed = append(report.Failed, st.Name)
			d.setStatus(st.Name, StatusError, err.Error())
			d.log.Error("render failed", "stack", st.Name, "err", err)
			d.notify(st.Name, false, err.Error(), rev)
			continue
		}
		d.mu.Lock()
		d.bundles[st.Name] = b
		prev := d.stackStateLocked(st)
		d.mu.Unlock()

		if st.Spec.Disabled {
			if prev.Hash != "" || prev.Status == StatusDeployed {
				d.log.Info("taking down disabled stack", "stack", st.Name)
				if _, err := d.run(ctx, b, docker.ActionDown, nil); err != nil {
					d.setStatus(st.Name, StatusError, err.Error())
					continue
				}
			}
			d.update(st.Name, func(s *StackState) { s.Status, s.Hash, s.Error = StatusDisabled, "", "" })
			continue
		}

		needed := force || prev.Hash != b.Hash || prev.Status == StatusError
		if !needed {
			if prev.Status == StatusOrphaned { // back in git, or moved here from another repository
				d.update(st.Name, func(s *StackState) { s.Status = StatusDeployed })
			}
			continue
		}
		if !force && !st.AutoDeploy() {
			d.update(st.Name, func(s *StackState) { s.Status = StatusOutOfSync })
			continue
		}
		if err := d.deploy(ctx, b, rev); err != nil {
			report.Failed = append(report.Failed, st.Name)
		} else {
			report.Deployed = append(report.Deployed, st.Name)
		}
	}

	report.Removed = append(report.Removed, d.handleRemoved(ctx, func(s *StackState) bool { return s.Repo == r.name && !present[s.Name] })...)
	d.repoSynced(r.name, rev, errors.Join(conflicts...))
	d.log.Info("sync done", "repo", r.label(), "rev", short(rev), "deployed", report.Deployed, "failed", report.Failed)
	return nil
}

// repoSynced records the result of a sync. An empty rev keeps the last one.
func (d *Daemon) repoSynced(name, rev string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := RepoState{Rev: cmp.Or(rev, d.state.repo(name).Rev), LastSync: time.Now()}
	if err != nil {
		st.LastSyncError = err.Error()
	}
	d.state.setRepo(name, st)
	d.saveLocked()
}

// handleRemoved prunes the stacks isGone matches, or marks them orphaned.
func (d *Daemon) handleRemoved(ctx context.Context, isGone func(*StackState) bool) []string {
	d.mu.RLock()
	var gone []StackState
	for _, s := range d.state.Stacks {
		if isGone(s) && s.Status != StatusOrphaned {
			gone = append(gone, *s)
		}
	}
	d.mu.RUnlock()

	var removed []string
	for _, s := range gone {
		if !d.cfg.Prune {
			d.log.Warn("stack removed from git, left running (prune disabled)", "stack", s.Name)
			d.update(s.Name, func(st *StackState) { st.Status = StatusOrphaned })
			continue
		}
		d.log.Info("pruning stack removed from git", "stack", s.Name)
		var out bytes.Buffer
		var err error
		if s.Mode == stack.ModeSwarm {
			err = d.docker.Exec(ctx, nil, &out, "stack", "rm", s.Project)
		} else {
			err = d.docker.Exec(ctx, nil, &out, "compose", "-p", s.Project, "down", "--remove-orphans")
		}
		if err != nil {
			d.setStatus(s.Name, StatusError, err.Error()+"\n"+out.String())
			continue
		}
		_ = os.RemoveAll(filepath.Join(d.cfg.StacksDir(), s.Name))
		d.mu.Lock()
		delete(d.state.Stacks, s.Name)
		delete(d.bundles, s.Name)
		d.saveLocked()
		d.mu.Unlock()
		removed = append(removed, s.Name)
	}
	return removed
}

// deploy writes and deploys a bundle, then restarts services whose mounted
// files changed.
func (d *Daemon) deploy(ctx context.Context, b *render.Bundle, rev string) error {
	unlock := d.lock(b.Stack.Name)
	defer unlock()
	name := b.Stack.Name
	d.log.Info("deploying", "stack", name, "rev", short(rev))

	var out bytes.Buffer
	wr, err := b.Write()
	if err == nil {
		err = d.docker.Run(ctx, b, docker.ActionDeploy, nil, &out)
	}
	if err == nil && !wr.Fresh && b.Stack.Spec.Files.OnChange != "none" {
		if affected := b.ServicesUsing(wr.Changed); len(affected) > 0 {
			action := docker.Action(b.Stack.Spec.Files.OnChange)
			d.log.Info("files changed, "+string(action)+"ing services", "stack", name, "services", affected)
			err = d.docker.Run(ctx, b, action, affected, &out)
		}
	}
	if err != nil {
		msg := err.Error() + "\n" + tail(out.String(), 2000)
		d.log.Error("deploy failed", "stack", name, "err", err, "output", tail(out.String(), 2000))
		d.setStatus(name, StatusError, msg)
		d.notify(name, false, msg, rev)
		return err
	}
	d.update(name, func(s *StackState) {
		s.Status, s.Error, s.Hash, s.Rev, s.DeployedAt = StatusDeployed, "", b.Hash, rev, time.Now()
	})
	d.notify(name, true, "deployed", rev)
	return nil
}

// Action runs an action on a stack using its latest rendered version.
func (d *Daemon) Action(ctx context.Context, name string, action docker.Action, services []string) (string, error) {
	d.mu.RLock()
	b := d.bundles[name]
	rev := ""
	if s := d.state.Stacks[name]; s != nil {
		rev = d.state.repo(s.Repo).Rev
	}
	d.mu.RUnlock()
	if b == nil {
		return "", fmt.Errorf("unknown or invalid stack %q", name)
	}
	if action == docker.ActionDeploy && len(services) == 0 {
		err := d.deploy(ctx, b, rev)
		d.saveState()
		if err != nil {
			d.mu.RLock()
			msg := d.state.Stacks[name].Error
			d.mu.RUnlock()
			return msg, err
		}
		return "deployed " + name, nil
	}
	unlock := d.lock(name)
	defer unlock()
	out, err := d.run(ctx, b, action, services)
	if err != nil {
		d.notify(name, false, fmt.Sprintf("%s failed: %v", action, err), rev)
		return out, err
	}
	d.update(name, func(s *StackState) {
		switch {
		case action == docker.ActionDown:
			s.Status, s.Hash = StatusDown, ""
		case len(services) == 0 && action != docker.ActionRestart:
			s.Status, s.Error, s.Hash, s.Rev, s.DeployedAt = StatusDeployed, "", b.Hash, rev, time.Now()
		}
	})
	d.saveState()
	d.log.Info("action done", "stack", name, "action", action, "services", services)
	return out, nil
}

// run writes the bundle when needed and executes the action.
func (d *Daemon) run(ctx context.Context, b *render.Bundle, action docker.Action, services []string) (string, error) {
	var out bytes.Buffer
	if action != docker.ActionRestart && action != docker.ActionDown {
		if _, err := b.Write(); err != nil {
			return "", err
		}
	}
	err := d.docker.Run(ctx, b, action, services, &out)
	return out.String(), err
}

// Bundle returns the latest rendered version of a stack.
func (d *Daemon) Bundle(name string) *render.Bundle {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.bundles[name]
}

// Status returns a snapshot of the state.
func (d *Daemon) Status() State {
	d.mu.RLock()
	defer d.mu.RUnlock()
	s := *d.state
	s.Stacks, s.Repos = nil, maps.Clone(s.Repos)
	return s
}

// Stacks returns the stack states sorted by name.
func (d *Daemon) Stacks() []StackState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.state.sortedStacks()
}

func (d *Daemon) lock(name string) func() {
	m, _ := d.stackLocks.LoadOrStore(name, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (d *Daemon) stackStateLocked(st *stack.Stack) StackState {
	s, ok := d.state.Stacks[st.Name]
	if !ok {
		s = &StackState{Name: st.Name}
		d.state.Stacks[st.Name] = s
	}
	s.Project, s.Mode, s.AutoDeploy = st.Project(), st.Spec.Mode, st.AutoDeploy()
	return *s
}

func (d *Daemon) update(name string, fn func(*StackState)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.state.Stacks[name]
	if !ok {
		s = &StackState{Name: name}
		d.state.Stacks[name] = s
	}
	fn(s)
}

func (d *Daemon) setStatus(name, status, msg string) {
	d.update(name, func(s *StackState) { s.Status, s.Error = status, msg })
}

func (d *Daemon) saveState() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.saveLocked()
}

func (d *Daemon) saveLocked() {
	if err := d.state.save(d.cfg.StatePath()); err != nil {
		d.log.Error("save state", "err", err)
	}
}

// notify posts a Slack/Discord compatible message.
func (d *Daemon) notify(stackName string, ok bool, msg, rev string) {
	n := d.cfg.Notify
	event := "failure"
	icon := "❌"
	if ok {
		event, icon = "success", "✅"
	}
	if n.URL == "" || !slices.Contains(n.On, event) {
		return
	}
	text := fmt.Sprintf("%s minato %s (%s): %s", icon, stackName, short(rev), tail(msg, 1500))
	body, _ := json.Marshal(map[string]string{
		"text": text, "content": text, "stack": stackName, "status": event, "rev": rev,
	})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			d.log.Warn("notification failed", "err", err)
			return
		}
		_ = resp.Body.Close()
	}()
}

func hostEnv() map[string]string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

func short(rev string) string {
	if len(rev) > 8 {
		return rev[:8]
	}
	return rev
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

func redactURL(u string) string { return credentialsRe.ReplaceAllString(u, "://***@") }
