package custom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/continuous-labs-ai/continuous-cli/internal/client"
	"github.com/continuous-labs-ai/continuous-cli/internal/config"
	"github.com/continuous-labs-ai/continuous-cli/internal/flagutil"
	"github.com/continuous-labs-ai/continuous-cli/internal/forms"
	"github.com/continuous-labs-ai/continuous-cli/internal/interactive"
	"github.com/continuous-labs-ai/continuous-cli/internal/output"
	"github.com/continuous-labs-ai/continuous-cli/internal/sdk"
	"github.com/continuous-labs-ai/continuous-cli/internal/usage"
)

const (
	// maxPollFailures is how many polls in a row may fail before login gives up.
	maxPollFailures = 3
	// lastPollLimit bounds the poll that an interrupted login lets finish.
	lastPollLimit = 10 * time.Second
)

// Replaced in tests.
var (
	pause       = pauseFor
	openBrowser = openInBrowser
	inTerminal  = func(cmd *cobra.Command) bool {
		return interactive.Resolve(cmd).FormMode() == interactive.FormTUI
	}
)

func initLoginCmd(cmd *cobra.Command) {
	generated := cmd.RunE
	cmd.Short = "Connect the CLI to your workspace"
	cmd.Long = `Connect the CLI to your workspace.

In a terminal, press Enter to connect in your browser, or paste an API key.

To connect, open the link that login shows, check that the page shows the same
code and press Allow. Login waits for that and gets an API key. The key is
stored in the OS keychain when available, with a config file fallback. It is
never printed.

A coding agent gets the link and the code at once. If its shell shows output
only after a command ends, run login twice: with --no-wait to get the link and
the code, then without --no-wait to wait for the answer. A login that was
interrupted continues the same way.

With --no-interactive --api-key, stores that key. When stdin is not a terminal
and no coding agent is detected, reads the key from stdin.`
	cmd.Example = "  continuous auth login\n  continuous auth login --no-wait\n  continuous auth login --no-interactive --api-key \"$CONTINUOUS_API_KEY\""
	usage.MarkDynamic(cmd)
	cmd.Flags().Bool("no-wait", false, "Print the link and the code and exit; run login again without this flag to wait for the answer")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		noWait, _ := cmd.Flags().GetBool("no-wait")
		hasKey := flagutil.FlagChanged(cmd, "api-key")
		switch {
		case client.IsDryRun(cmd):
			return reportDryRun(cmd)
		case noWait && hasKey:
			return output.WithCLIReason(errors.New("--no-wait cannot be used with --api-key"), output.ReasonCLIValidation)
		case noWait:
			return runLogin(cmd, true)
		case hasKey || forbidsPrompts(cmd):
			return generated(cmd, args)
		case output.IsAgentMode():
			return runLogin(cmd, false)
		case inTerminal(cmd):
			return runTerminalLogin(cmd, args, generated)
		}
		return generated(cmd, args)
	}
}

func forbidsPrompts(cmd *cobra.Command) bool {
	noInteractive, _ := flagutil.GetBoolFlag(cmd, "no-interactive")
	allowed, _ := flagutil.GetBoolFlag(cmd, "interactive")
	return noInteractive || !allowed
}

// reportDryRun replaces the generated report, which says that login makes no
// API request, in the same format.
func reportDryRun(cmd *cobra.Command) error {
	const message = "auth login was not run; no request was sent and nothing was changed."
	if !client.IsJSONDryRun(cmd) {
		fmt.Fprintln(cmd.ErrOrStderr(), "[DRY-RUN] "+message)
		return nil
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		DryRun  bool   `json:"dry_run"`
		Local   bool   `json:"local"`
		Command string `json:"command"`
		Message string `json:"message"`
	}{true, true, cmd.CommandPath(), message})
}

// runTerminalLogin lets the person choose between the link and a key they have.
func runTerminalLogin(cmd *cobra.Command, args []string, generated func(*cobra.Command, []string) error) error {
	key, err := askKey(cmd, "Press Enter to connect in your browser, or paste an API key:")
	if err != nil {
		return err
	}
	if key == "" {
		err = runLogin(cmd, false)
		var unsupported *unsupportedError
		if !errors.As(err, &unsupported) {
			return err
		}
		if key, _ = askKey(cmd, unsupported.server+" does not support login by link. Paste an API key:"); key == "" {
			return err
		}
	}
	// The generated command stores the key as if it came from these flags.
	if err := errors.Join(cmd.Flags().Set("api-key", key), cmd.Flags().Set("no-interactive", "true")); err != nil {
		return err
	}
	return generated(cmd, args)
}

func askKey(cmd *cobra.Command, question string) (string, error) {
	var key string
	field := forms.NewInput(&key).Title(question).Password()
	if err := forms.New(forms.NewPage("", field)).IO(cmd.InOrStdin(), cmd.OutOrStdout()).Run(); err != nil {
		return "", fmt.Errorf("auth login: %w", err)
	}
	return key, nil
}

func runLogin(cmd *cobra.Command, noWait bool) error {
	server, err := serverURL(cmd)
	if err != nil {
		return err
	}
	// The API hands the key out once, so find out first whether it can be stored.
	if err := config.SaveConfig(currentConfig()); err != nil {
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
	// Agents' shells end slow commands with SIGTERM.
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM)
	defer stop()
	agent, err := request.wait(ctx)
	if err != nil {
		return err
	}
	request.forget()
	return storeLogin(cmd, request, agent)
}

func currentConfig() *config.Config {
	if cfg := config.GetConfig(); cfg != nil {
		return cfg
	}
	return &config.Config{}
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
		agent, err := r.pollToEnd(ctx)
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
			r.forget()
			return nil, pollError(refused)
		}
	}
}

// pollToEnd polls once and, when the login is interrupted meanwhile, still
// waits a while for the answer: the API may already be handing the key out.
func (r *loginRequest) pollToEnd(ctx context.Context) (*connectedAgent, error) {
	polling, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(lastPollLimit, cancel) })
	defer stop()
	return r.poll(polling)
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

func storeLogin(cmd *cobra.Command, request *loginRequest, agent *connectedAgent) error {
	cfg := currentConfig()
	inKeychain := config.StoreSecret("api-key", agent.APIKey, &cfg.Security.ApiKey) == nil
	if err := config.SaveConfig(cfg); err != nil {
		if inKeychain {
			return fmt.Errorf("the API key is stored in the OS keychain, but the configuration was not saved: %w", err)
		}
		return fmt.Errorf("the new API key could not be stored, so revoke the key named %q in the workspace's settings, then run login again: %w", request.Name, err)
	}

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
