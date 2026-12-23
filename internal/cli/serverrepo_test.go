package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ermos/minato/internal/config"
)

func TestAddRepoKeepsTheConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	before := renderConfig(config.Config{Repo: config.Repo{URL: "git@host:main.git", Branch: "main"}, DataDir: "/data", Server: config.Server{TLS: "off"}}, true)
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"shop", "blog"} {
		if err := addRepo(path, name, config.ExtraRepo{URL: "git@host:" + name + ".git", Branch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repo.URL != "git@host:main.git" || cfg.Repos["shop"].URL != "git@host:shop.git" || cfg.Repos["blog"].Dir != "/data/repos/blog" || cfg.Auth.PasswordEnabled() {
		t.Fatalf("unexpected configuration: %+v", cfg)
	}
	valid, _ := os.ReadFile(path)
	if !strings.Contains(string(valid), "# polling interval") {
		t.Error("comments are lost")
	}
	if err := addRepo(path, "default", config.ExtraRepo{URL: "x"}); err == nil {
		t.Error("reserved name accepted")
	}
	if after, _ := os.ReadFile(path); string(after) != string(valid) {
		t.Error("an invalid change was written")
	}
}
