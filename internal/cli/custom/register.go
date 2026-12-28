// Package custom hosts hand-written commands that register into the generated CLI.
package custom

import "github.com/spf13/cobra"

// Register receives the fully assembled root after every generated command has
// been attached. Speakeasy writes this file only when it is missing.
func Register(root *cobra.Command) {
	for _, kind := range buildKinds {
		if cmd := findCommand(root, kind.group, "wait"); cmd != nil {
			initWaitCmd(cmd, kind)
		}
	}
	if cmd := findCommand(root, "auth", "login"); cmd != nil && cmd.RunE != nil {
		initLoginCmd(cmd)
	}
	if cmd := findCommand(root, "auth", "logout"); cmd != nil && cmd.RunE != nil {
		initLogoutCmd(cmd)
	}
	adoptLegacyConfigKey(root)
}

func findCommand(root *cobra.Command, path ...string) *cobra.Command {
	cmd := root
	for _, name := range path {
		var next *cobra.Command
		for _, child := range cmd.Commands() {
			if child.Name() == name {
				next = child
				break
			}
		}
		if next == nil {
			return nil
		}
		cmd = next
	}
	return cmd
}
