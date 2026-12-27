package config

const (
	Name    = "huggingface"
	Title   = "Hugging Face"
	BaseURL = "https://router.huggingface.co/v1"
)

const (
	APIKeyEnv  = "HF_TOKEN"
	BaseURLEnv = "HF_BASE_URL"
	// EndpointEnv holds the Hub address when it is not huggingface.co, such as a mirror.
	EndpointEnv = "HF_ENDPOINT"
)

// TokenVariables are the environment variables that can hold a Hugging Face token, in order of precedence.
var TokenVariables = []string{APIKeyEnv, "HUGGINGFACE_HUB_TOKEN", "HUGGING_FACE_HUB_TOKEN", "HUGGINGFACE_TOKEN"}
