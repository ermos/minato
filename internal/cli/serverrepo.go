package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/ermos/minato/internal/config"
)

func serverRepoCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "repo", Short: "Manage the additional repositories deployed on this server"}
	var branch, sshKey string
	add := &cobra.Command{
		Use:   "add NAME URL",
		Short: "Deploy the stacks of another repository on this server",
		Long: `Add a repository to the server configuration, next to the main one. A deploy key
is generated for it, unless the URL is https or --ssh-key is set: git hosts
accept a deploy key on a single repository.

Stack and project names are unique on the server, whatever their repository.`,
		Example: `  sudo minato server repo add shop git@github.com:me/shop-infra.git`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.config()
			if err != nil {
				return err
			}
			name, url := args[0], args[1]
			if _, ok := cfg.Repos[name]; ok {
				return fmt.Errorf("repository %s already exists in %s", name, g.configPath)
			}
			generate := sshKey == "" && !strings.HasPrefix(url, "http")
			if generate {
				sshKey = filepath.Join(filepath.Dir(g.configPath), "deploy_key_"+name)
			}
			if err := addRepo(g.configPath, name, config.ExtraRepo{URL: url, Branch: branch, SSHKey: sshKey}); err != nil {
				return err
			}
			fmt.Printf("✔ repository %s added to %s\n", name, g.configPath)
			if generate {
				pub, err := ensureDeployKey(sshKey)
				if err != nil {
					return err
				}
				fmt.Printf("\nGit deploy key, add it to the repository (write access enables remote secret edition):\n  %s\n", pub)
			}
			fmt.Println("\nAdd the age public key of the server to secrets.recipients in its .minato.yml (minato server info).")
			fmt.Println("Then apply: sudo systemctl restart minato")
			return nil
		},
	}
	add.Flags().StringVar(&branch, "branch", "main", "branch to track")
	add.Flags().StringVar(&sshKey, "ssh-key", "", "existing SSH private key used for git")
	cmd.AddCommand(add)
	return cmd
}

// addRepo writes a repository in the configuration file, keeping its comments.
// The file is only replaced by a valid configuration.
func addRepo(path, name string, r config.ExtraRepo) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	root := doc.Content[0]
	repos := mapValue(root, "repos")
	if repos == nil {
		// Next to repo, which every configuration has.
		repos = &yaml.Node{}
		for i := 0; i < len(root.Content); i += 2 {
			if root.Content[i].Value == "repo" {
				key := &yaml.Node{Kind: yaml.ScalarNode, Value: "repos"}
				root.Content = append(root.Content[:i+2], append([]*yaml.Node{key, repos}, root.Content[i+2:]...)...)
				break
			}
		}
	}
	if repos.Kind != yaml.MappingNode { // missing, or an empty "repos:"
		*repos = yaml.Node{Kind: yaml.MappingNode}
	}
	entry := &yaml.Node{Kind: yaml.MappingNode}
	for _, kv := range [][2]string{{"url", r.URL}, {"branch", r.Branch}, {"ssh_key", r.SSHKey}} {
		if kv[1] != "" {
			entry.Content = append(entry.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: kv[0]},
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: kv[1]})
		}
	}
	repos.Style = 0
	repos.Content = append(repos.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, entry)

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out.Bytes(), 0o600); err != nil {
		return err
	}
	if _, err := config.Load(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func mapValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}
