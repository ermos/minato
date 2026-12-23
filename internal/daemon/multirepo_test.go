package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ermos/minato/internal/config"
	"github.com/ermos/minato/internal/secrets"
)

// gitRepo is a remote repository whose content is replaced by commit.
type gitRepo struct {
	t   *testing.T
	dir string
}

func newGitRepo(t *testing.T, files map[string]string) gitRepo {
	r := gitRepo{t, t.TempDir()}
	r.git("init", "-q", "-b", "main")
	r.git("config", "receive.denyCurrentBranch", "updateInstead")
	r.commit(files)
	return r
}

func (r gitRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (r gitRepo) commit(files map[string]string) {
	r.t.Helper()
	_ = os.RemoveAll(filepath.Join(r.dir, "stacks"))
	files["README"] = "x"
	for name, content := range files {
		p := filepath.Join(r.dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", "change")
}

func compose(image string) string { return "services: {web: {image: " + image + "}}\n" }

// testDaemon records docker calls instead of running them.
func testDaemon(t *testing.T, cfg *config.Config) (d *Daemon, calls func() string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	cfg.Docker.Bin = filepath.Join(dir, "docker")
	if err := os.WriteFile(cfg.Docker.Bin, []byte("#!/bin/sh\necho \"$@\" >> "+log+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.DataDir, "config.yml")
	yml := "repo: {url: " + cfg.Repo.URL + "}\ndata_dir: " + cfg.DataDir + "\nage_key: " + cfg.DataDir + "/age.key\nauth: {users_file: " + cfg.DataDir + "/users.yml}\ndocker: {bin: " + cfg.Docker.Bin + "}\nrepos:\n"
	for name, r := range cfg.Repos {
		yml += "  " + name + ": {url: " + r.URL + "}\n"
	}
	if cfg.Prune {
		yml += "prune: true\n"
	}
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if d, err = New(loaded, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	return d, func() string {
		data, _ := os.ReadFile(log)
		_ = os.Remove(log)
		return string(data)
	}
}

func (d *Daemon) describe() string {
	var out []string
	for _, s := range d.Stacks() {
		out = append(out, s.Name+":"+s.Repo+":"+s.Status)
	}
	return strings.Join(out, " ")
}

func expect(t *testing.T, d *Daemon, want string) {
	t.Helper()
	if got := d.describe(); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func mustSync(t *testing.T, d *Daemon) *SyncReport {
	t.Helper()
	r, err := d.Sync(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The state written before additional repositories existed is kept as is, and
// adding one redeploys nothing.
func TestUpgradeFromASingleRepository(t *testing.T) {
	main := newGitRepo(t, map[string]string{"stacks/blog/compose.yml": compose("blog")})
	data := t.TempDir()
	d, _ := testDaemon(t, &config.Config{DataDir: data, Repo: config.Repo{URL: main.dir}})
	mustSync(t, d)
	saved, err := os.ReadFile(filepath.Join(data, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), `"repo`) {
		t.Fatalf("a single repository changes the state format:\n%s", saved)
	}

	shop := newGitRepo(t, map[string]string{"stacks/shop/compose.yml": compose("shop")})
	d, calls := testDaemon(t, &config.Config{DataDir: data, Prune: true, Repo: config.Repo{URL: main.dir}, Repos: map[string]config.ExtraRepo{"shop": {URL: shop.dir}}})
	mustSync(t, d)
	expect(t, d, "blog::deployed shop:shop:deployed")
	if c := calls(); strings.Contains(c, "-p blog") || !strings.Contains(c, "-p shop") {
		t.Fatalf("unexpected docker calls:\n%s", c)
	}
	if d.state.Rev == "" || d.state.Repos["shop"].Rev == d.state.Rev {
		t.Fatalf("each repository has its commit: %+v", d.state)
	}

	// Dropped from the configuration: pruned, the main repository is untouched.
	d, calls = testDaemon(t, &config.Config{DataDir: data, Prune: true, Repo: config.Repo{URL: main.dir}})
	mustSync(t, d)
	expect(t, d, "blog::deployed")
	if c := calls(); !strings.Contains(c, "-p shop down") || strings.Contains(c, "blog") {
		t.Fatalf("unexpected docker calls:\n%s", c)
	}
}

func TestAStackHasOneRepository(t *testing.T) {
	main := newGitRepo(t, map[string]string{
		"stacks/blog/compose.yml": compose("main"),
		"stacks/wiki/compose.yml": compose("main"), "stacks/wiki/minato.yml": "project: docs\n",
	})
	shop := newGitRepo(t, map[string]string{
		"stacks/blog/compose.yml":  compose("thief"),
		"stacks/other/compose.yml": compose("thief"), "stacks/other/minato.yml": "project: docs\n",
		"stacks/shop/compose.yml": compose("shop"),
	})
	d, calls := testDaemon(t, &config.Config{DataDir: t.TempDir(), Repo: config.Repo{URL: main.dir}, Repos: map[string]config.ExtraRepo{"shop": {URL: shop.dir}}})
	for range 2 {
		if r := mustSync(t, d); len(r.Errors) != 2 {
			t.Fatalf("errors: %q", r.Errors)
		}
		expect(t, d, "blog::deployed shop:shop:deployed wiki::deployed")
	}
	if n := strings.Count(calls(), "-p blog"); n != 1 {
		t.Fatalf("blog deployed %d times", n)
	}
	if !strings.Contains(d.Status().Repos["shop"].LastSyncError, "rename the folder") {
		t.Fatal("the conflict is not shown")
	}
	// The main repository cannot take a stack either.
	main.commit(map[string]string{"stacks/blog/compose.yml": compose("main"), "stacks/shop/compose.yml": compose("main"),
		"stacks/wiki/compose.yml": compose("main"), "stacks/wiki/minato.yml": "project: docs\n"})
	mustSync(t, d)
	expect(t, d, "blog::deployed shop:shop:deployed wiki::deployed")

	// Moved from a repository to the other: taken over without a redeploy.
	calls()
	shop.commit(map[string]string{"stacks/blog/compose.yml": compose("main"), "stacks/shop/compose.yml": compose("shop")})
	main.commit(map[string]string{"stacks/last/compose.yml": compose("last")})
	mustSync(t, d)
	expect(t, d, "blog:shop:deployed last::deployed shop:shop:deployed wiki::orphaned")
	if c := calls(); strings.Contains(c, "-p blog") {
		t.Fatalf("redeployed:\n%s", c)
	}
}

func TestAFailingRepositoryDoesNotStopTheOthers(t *testing.T) {
	main := newGitRepo(t, map[string]string{"stacks/blog/compose.yml": compose("v1")})
	shop := newGitRepo(t, map[string]string{"stacks/shop/compose.yml": compose("v1")})
	d, calls := testDaemon(t, &config.Config{DataDir: t.TempDir(), Prune: true, Repo: config.Repo{URL: main.dir}, Repos: map[string]config.ExtraRepo{"shop": {URL: shop.dir}}})
	mustSync(t, d)
	calls()

	if err := os.Rename(main.dir, main.dir+".gone"); err != nil {
		t.Fatal(err)
	}
	shop.commit(map[string]string{"stacks/shop/compose.yml": compose("v2")})
	if _, err := d.Sync(context.Background(), false); err == nil || !strings.Contains(err.Error(), "repository default") {
		t.Fatalf("error: %v", err)
	}
	expect(t, d, "blog::deployed shop:shop:deployed")
	if c := calls(); !strings.Contains(c, "-p shop") || strings.Contains(c, "blog") {
		t.Fatalf("unexpected docker calls:\n%s", c)
	}
	// A stack webhook only depends on its own repository.
	if err := d.syncStackRepo(context.Background(), "shop"); err != nil {
		t.Fatal(err)
	}
	if err := d.syncStackRepo(context.Background(), "blog"); err == nil {
		t.Fatal("no error for the unreachable repository")
	}
}

func TestSecretsGoToTheRepositoryOfTheStack(t *testing.T) {
	main := newGitRepo(t, map[string]string{"stacks/blog/compose.yml": compose("v1")})
	shop := newGitRepo(t, map[string]string{"stacks/shop/compose.yml": compose("v1")})
	data := t.TempDir()
	if _, err := secrets.GenerateKey(filepath.Join(data, "age.key")); err != nil {
		t.Fatal(err)
	}
	d, _ := testDaemon(t, &config.Config{DataDir: data, Repo: config.Repo{URL: main.dir}, Repos: map[string]config.ExtraRepo{"shop": {URL: shop.dir}}})
	set := SecretsChange{Set: map[string]string{"KEY": "value"}}
	// The first change comes before any sync: the stack is searched.
	for _, target := range []string{"shop", "@shared:shop", "blog", "@shared"} {
		if _, err := d.ChangeSecrets(context.Background(), "alice", target, set); err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		info, err := d.ReadSecrets(target, true)
		if err != nil || info.Values["KEY"] != "value" {
			t.Fatalf("%s: %+v %v", target, info, err)
		}
	}
	for repo, want := range map[*gitRepo]string{&main: "stacks/blog/secrets.enc.yml", &shop: "stacks/shop/secrets.enc.yml"} {
		if got := strings.Fields(repo.git("ls-files", "*secrets.enc.yml")); len(got) != 2 || got[0] != "secrets.enc.yml" || got[1] != want {
			t.Errorf("got %v, want the shared file and %s", got, want)
		}
	}
	if _, err := d.ChangeSecrets(context.Background(), "alice", "@shared:nope", set); err == nil {
		t.Error("unknown repository accepted")
	}
}
