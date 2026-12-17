package hooks

import (
	"net/http"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/continuous-labs-ai/continuous-cli/internal/config"
)

// Earlier releases named the API key api-key-auth: the CONTINUOUS_API_KEY_AUTH
// variable, the api-key-auth keychain entry and security.api_key_auth in the
// config file. apiKeyFallbackHook sends a key stored under that name when the
// request carries no key of its own, so upgrading keeps an existing setup working.
type apiKeyFallbackHook struct{}

const legacyAPIKeyName = "api-key-auth"

func (apiKeyFallbackHook) BeforeRequest(_ BeforeRequestContext, req *http.Request) (*http.Request, error) {
	// The generated client sends a bare "Bearer" when it has no key.
	if auth := strings.TrimSpace(req.Header.Get("Authorization")); auth != "" && !strings.EqualFold(auth, "Bearer") {
		return req, nil
	}
	key := legacyAPIKey()
	if key == "" {
		return req, nil
	}
	config.RegisterSecret(key)
	if len(key) < 7 || !strings.EqualFold(key[:7], "Bearer ") {
		key = "Bearer " + key
	}
	req.Header.Set("Authorization", key)
	return req, nil
}

func legacyAPIKey() string {
	if key := os.Getenv("CONTINUOUS_API_KEY_AUTH"); key != "" {
		return key
	}
	if key := config.GetKeyringValue(legacyAPIKeyName); key != "" {
		return key
	}
	return legacyConfigAPIKey()
}

// legacyConfigAPIKey reads security.api_key_auth from the config file.
func legacyConfigAPIKey() string {
	data, err := os.ReadFile(config.GetConfigPath())
	if err != nil {
		return ""
	}
	var file struct {
		Security struct {
			APIKeyAuth string `yaml:"api_key_auth"`
		} `yaml:"security"`
	}
	if yaml.Unmarshal(data, &file) != nil {
		return ""
	}
	return file.Security.APIKeyAuth
}
