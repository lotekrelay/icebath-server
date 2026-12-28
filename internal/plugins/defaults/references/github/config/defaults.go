package config

import "github.com/lotekrelay/icebath-server/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: GHTokenEnv}, {Name: GitHubTokenEnv}}})
}
