package custom

import (
	"context"
	"testing"
	"time"
)

// StubLogin makes login call wait between polls, and open no browser.
func StubLogin(t *testing.T, wait func(context.Context, time.Duration) error) {
	oldPause, oldOpen := pause, openBrowser
	pause, openBrowser = wait, func(string) {}
	t.Cleanup(func() { pause, openBrowser = oldPause, oldOpen })
}
