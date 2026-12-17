package custom

import (
	"os"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/continuous-labs-ai/continuous-cli/internal/config"
)

// adoptLegacyConfigKey carries a key that CLI versions before 0.11 stored as
// security.api_key_auth over to security.api_key once the config is loaded, so
// the key keeps working and the next config save writes it under the new name
// instead of dropping it.
func adoptLegacyConfigKey(root *cobra.Command) {
	pre := root.PersistentPreRunE
	if pre == nil {
		return
	}
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if err := pre(cmd, args); err != nil {
			return err
		}
		cfg := config.GetConfig()
		if cfg == nil || cfg.Security.ApiKey != "" {
			return nil
		}
		data, err := os.ReadFile(config.GetConfigPath())
		if err != nil {
			return nil
		}
		var file struct {
			Security struct {
				APIKeyAuth string `yaml:"api_key_auth"`
			} `yaml:"security"`
		}
		if yaml.Unmarshal(data, &file) == nil && file.Security.APIKeyAuth != "" {
			cfg.Security.ApiKey = file.Security.APIKeyAuth
		}
		return nil
	}
}
