package custom

import (
	"github.com/continuous-labs-ai/continuous-cli/internal/config"
	"github.com/spf13/cobra"
)

// legacyKeyringKey is where CLI versions before 0.11 stored the API key. The
// request hook still reads it, so logout must remove it too.
const legacyKeyringKey = "api-key-auth"

func initLogoutCmd(cmd *cobra.Command) {
	run := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		if err := run(c, args); err != nil {
			return err
		}
		if dryRun, _ := c.Flags().GetBool("dry-run"); dryRun {
			return nil
		}
		if config.GetKeyringValue(legacyKeyringKey) == "" {
			return nil
		}
		return config.DeleteStoredSecret(legacyKeyringKey)
	}
}
