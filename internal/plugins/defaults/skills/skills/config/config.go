package config

import skillsconfig "github.com/lotekrelay/icebath-server/v2/internal/skills/config"

const (
	// Skills hub setting keys
	Hub = skillsconfig.Key + ".hub"
	// GitHub credentials used by the skills hub alongside gh CLI sign-in
	GitHubToken           = Hub + ".github_token"
	GitHubAppID           = Hub + ".github_app_id"
	GitHubAppKey          = Hub + ".github_app_private_key_path"
	GitHubAppInstallation = Hub + ".github_app_installation_id"
	// API token that publishes skills to ClawHub
	ClawHubToken = Hub + ".clawhub_token"
)
