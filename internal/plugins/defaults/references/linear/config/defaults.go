package config

import "github.com/lotekrelay/icebath-server/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: APIKeyEnv, Title: "Linear"}},
		Shapes: []config.CredentialShape{{Pattern: `lin_api_[A-Za-z0-9]{10,}`}, {Pattern: `lin_oauth_[A-Za-z0-9]{10,}`}}})
}
