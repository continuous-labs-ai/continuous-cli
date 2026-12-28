package custom

import (
	"context"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// InTerminal makes login behave as in a terminal.
func InTerminal(t *testing.T) {
	old := inTerminal
	inTerminal = func(*cobra.Command) bool { return true }
	t.Cleanup(func() { inTerminal = old })
}

// StubLogin makes login call wait between polls, and open no browser.
func StubLogin(t *testing.T, wait func(context.Context, time.Duration) error) {
	oldPause, oldOpen := pause, openBrowser
	pause, openBrowser = wait, func(string) {}
	t.Cleanup(func() { pause, openBrowser = oldPause, oldOpen })
}
