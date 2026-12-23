package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRepositories(t *testing.T) {
	for _, c := range []struct {
		name, yaml string
		want       []NamedRepo // nil: refused
	}{
		{"before repos existed", "repo: {url: a, ssh_key: k}\ndata_dir: /d", []NamedRepo{{"", "a", "main", "k", "/d/repo"}}},
		{"additional ones", "repo: {url: a}\ndata_dir: /d\nrepos:\n  z: {url: z, branch: prod}\n  b: {url: b}",
			[]NamedRepo{{"", "a", "main", "", "/d/repo"}, {"b", "b", "main", "", "/d/repos/b"}, {"z", "z", "prod", "", "/d/repos/z"}}},
		{"no main one", "repos: {b: {url: b}}", nil},
		{"without url", "repo: {url: a}\nrepos: {b: {branch: x}}", nil},
		{"reserved name", "repo: {url: a}\nrepos: {default: {url: b}}", nil},
		{"unsafe name", "repo: {url: a}\nrepos: {../b: {url: b}}", nil},
		{"same folder", "repo: {url: a, dir: /x}\nrepos: {b: {url: b, dir: /x/}}", nil},
		{"folder inside another", "repo: {url: a, dir: /x}\nrepos: {b: {url: b, dir: /x/b}}", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			if err := os.WriteFile(path, []byte(c.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if c.want == nil {
				if err == nil {
					t.Fatal("accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.Repositories()
			if len(got) != len(c.want) {
				t.Fatalf("got %+v", got)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Errorf("got %+v, want %+v", got[i], c.want[i])
				}
			}
		})
	}
}
