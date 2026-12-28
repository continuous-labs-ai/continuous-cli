package custom

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/continuous-labs-ai/continuous-cli/internal/client"
	"github.com/continuous-labs-ai/continuous-cli/internal/config"
	"github.com/continuous-labs-ai/continuous-cli/internal/flagutil"
	"github.com/continuous-labs-ai/continuous-cli/internal/interactive"
	"github.com/continuous-labs-ai/continuous-cli/internal/output"
	"github.com/continuous-labs-ai/continuous-cli/internal/sdk"
	"github.com/continuous-labs-ai/continuous-cli/internal/usage"
)

// maxPollFailures is how many polls in a row may fail before login gives up.
const maxPollFailures = 3

// Replaced in tests.
var (
	pause       = pauseFor
	openBrowser = openInBrowser
)

func initLoginCmd(cmd *cobra.Command) {
	generated := cmd.RunE
	cmd.Short = "Connect the CLI to your workspace"
	cmd.Long = `Connect the CLI to your workspace.

Shows a link and a code, and waits until a person opens the link, checks that
the page shows the same code and presses Allow. The API key is then stored in
the OS keychain when available, with a config file fallback. It is never printed.

If your shell shows output only after a command ends, run it twice: with
--no-wait to get the link and the code, then without --no-wait to wait for the
answer. A login that was interrupted continues the same way.

With --api-key and --no-interactive, stores that key without a link. When stdin
is not a terminal and no coding agent is detected, reads the key from stdin.`
	cmd.Example = "  continuous auth login\n  continuous auth login --no-wait\n  continuous auth login --no-interactive --api-key \"$CONTINUOUS_API_KEY\""
	usage.MarkDynamic(cmd)
	cmd.Flags().Bool("no-wait", false, "Print the link and the code and exit; run login again without this flag to wait for the answer")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		noWait, _ := cmd.Flags().GetBool("no-wait")
		if !noWait && !logsInByLink(cmd) {
			return generated(cmd, args)
		}
		if noWait && (client.IsDryRun(cmd) || flagutil.FlagChanged(cmd, "api-key")) {
			return output.WithCLIReason(errors.New("--no-wait cannot be used with --api-key or --dry-run"), output.ReasonCLIValidation)
		}
		return runLogin(cmd, noWait)
	}
}

// logsInByLink reports whether a person or an agent is there to pass the link
// on. Otherwise login stores --api-key or reads the key from stdin.
func logsInByLink(cmd *cobra.Command) bool {
	if client.IsDryRun(cmd) || flagutil.FlagChanged(cmd, "api-key") {
		return false
	}
	noInteractive, _ := flagutil.GetBoolFlag(cmd, "no-interactive")
	allowed, _ := flagutil.GetBoolFlag(cmd, "interactive")
	if noInteractive || !allowed {
		return false
	}
	return output.IsAgentMode() || interactive.Resolve(cmd).FormMode() == interactive.FormTUI
}

func runLogin(cmd *cobra.Command, noWait bool) error {
	server, err := serverURL(cmd)
	if err != nil {
		return err
	}
	request := pendingLogin(server)
	if request == nil || noWait {
		if request, err = startLogin(cmd.Context(), server); err != nil {
			return err
		}
	}
	if noWait {
		return showLink(cmd, request)
	}

	fmt.Fprintf(cmd.ErrOrStderr(), "%s\nWaiting for the answer...\n", request.instructions())
	if !output.IsAgentMode() {
		openBrowser(request.VerificationURL)
	}
	agent, err := request.wait(cmd.Context())
	if err != nil {
		return err
	}
	return storeLogin(cmd, agent)
}

// serverURL is the server that API commands with the same flags call.
func serverURL(cmd *cobra.Command) (string, error) {
	if server, _ := flagutil.GetStringFlag(cmd, "server-url"); server != "" {
		return strings.TrimRight(server, "/"), flagutil.ValidateServerURL(server)
	}
	server, _ := flagutil.GetStringFlag(cmd, "server")
	if i, err := strconv.Atoi(server); err == nil && i >= 0 && i < len(sdk.ServerList) {
		return sdk.ServerList[i], nil
	}
	return sdk.ServerList[0], nil
}

func (r *loginRequest) instructions() string {
	return fmt.Sprintf("Open this link to connect the CLI to your workspace:\n\n  %s\n\nCheck that the page shows this code, then press Allow:\n\n  %s\n",
		r.VerificationURL, r.UserCode)
}

func showLink(cmd *cobra.Command, request *loginRequest) error {
	const next = "Run the same command without --no-wait to wait for the answer."
	if output.IsMachineMode(cmd) {
		return output.LocalResult(cmd, map[string]any{
			"verification_url": request.VerificationURL,
			"user_code":        request.UserCode,
			"expires_at":       request.ExpiresAt.Format(time.RFC3339),
			"next":             "Show the person the link and the code. Ask them to check that the page shows the same code and to press Allow. " + next,
		})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s\n%s\n", request.instructions(), next)
	return nil
}

// wait polls until the person answers.
func (r *loginRequest) wait(ctx context.Context) (*connectedAgent, error) {
	interval := time.Duration(max(r.Interval, 1)) * time.Second
	failures := 0
	for {
		if pause(ctx, interval) != nil {
			return nil, errors.New("login was interrupted; run it again to continue")
		}
		agent, err := r.poll(ctx)
		if err == nil {
			return agent, nil
		}
		var refused *refusal
		_ = errors.As(err, &refused)
		switch {
		case refused.is("authorization_pending"):
			failures = 0
		case refused.is("slow_down"), refused != nil && refused.status == http.StatusTooManyRequests:
			failures = 0
			interval += 5 * time.Second
		case refused == nil || refused.status >= http.StatusInternalServerError:
			if failures++; failures == maxPollFailures {
				return nil, fmt.Errorf("%w; run login again to continue", err)
			}
		default:
			forgetPendingLogin()
			return nil, pollError(refused)
		}
	}
}

func pollError(refused *refusal) error {
	switch refused.Code {
	case "access_denied":
		return errors.New("the request was not allowed, so the CLI has no new API key")
	case "expired_token":
		return errors.New("the request expired before anyone allowed it; run login again for a new link")
	case "invalid_grant":
		return errors.New("the request is over or was already used; run login again for a new link")
	}
	return fmt.Errorf("login failed: %w", refused)
}

func storeLogin(cmd *cobra.Command, agent *connectedAgent) error {
	cfg := config.GetConfig()
	if cfg == nil {
		cfg = &config.Config{}
	}
	inKeychain := config.StoreSecret("api-key", agent.APIKey, &cfg.Security.ApiKey) == nil
	if err := config.SaveConfig(cfg); err != nil {
		return fmt.Errorf("failed to save configuration: %w", err)
	}
	forgetPendingLogin()

	if config.GetEnvValue("api-key") != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "Warning: CONTINUOUS_API_KEY is set, and commands use it instead of the stored key.")
	}
	if output.IsMachineMode(cmd) {
		return output.LocalResult(cmd, map[string]any{
			"workspace_id":    agent.WorkspaceID,
			"workspace_name":  agent.WorkspaceName,
			"config_file":     config.GetConfigPath(),
			"keychain_stored": inKeychain,
		})
	}
	place := config.GetConfigPath()
	if inKeychain {
		place = "the OS keychain"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Connected to the workspace %s (%s).\nThe API key is stored in %s.\n", agent.WorkspaceName, agent.WorkspaceID, place)
	return nil
}

func pauseFor(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// openInBrowser is best effort: the link is already on screen.
func openInBrowser(link string) {
	if !strings.HasPrefix(link, "https://") && !strings.HasPrefix(link, "http://") {
		return
	}
	// Over SSH a browser would open on the wrong machine.
	if os.Getenv("SSH_CONNECTION") != "" {
		return
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", link)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", link)
	default:
		// Without a display, xdg-open may start a text browser in this terminal.
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return
		}
		cmd = exec.Command("xdg-open", link)
	}
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}
