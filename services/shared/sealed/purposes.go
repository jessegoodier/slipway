package sealed

// The purposes values are sealed for. workspace-gateway seals and github-credential-provider opens, so both use these.
// The API key ones are also api_keys.kind.
const (
	GitHubToken   = "github-user-token" //nolint:gosec // names, not credentials, as all of these
	GitHubApp     = "github-app-config"
	GitHubState   = "github-app-state"
	SSHKeys       = "ssh-authorized-keys"
	BobKey        = "bob-api-key"
	KiroKey       = "kiro-api-key"
	OpenRouterKey = "openrouter-api-key"
	AnthropicKey  = "anthropic-api-key"
	OpenAIKey     = "openai-api-key"
)
