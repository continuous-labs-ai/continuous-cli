package custom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/continuous-labs-ai/continuous-cli/internal/client"
	"github.com/continuous-labs-ai/continuous-cli/internal/output"
	"github.com/continuous-labs-ai/continuous-cli/internal/sdk"
	"github.com/continuous-labs-ai/continuous-cli/internal/sdk/models/components"
	"github.com/continuous-labs-ai/continuous-cli/internal/sdk/models/operations"
	"github.com/continuous-labs-ai/continuous-cli/internal/usage"
)

// ExitWaiting is the exit status of wait when the build waits for the
// requester. The generated runtime owns 0 to 3.
const ExitWaiting = 4

const (
	defaultInterval = 10 * time.Second
	maxInterval     = 60 * time.Second
	defaultTimeout  = 72 * time.Hour
)

// snapshot is what wait reads from one poll of a Snapshot.
type snapshot struct {
	response any
	status   string
	waiting  *components.BuildWaiting
	failure  *components.BuildError
}

type snapshotKind struct {
	group string
	label string
	get   func(ctx context.Context, s *sdk.Continuous, id string, opts []operations.Option) (snapshot, error)
}

var snapshotKinds = []snapshotKind{
	{"apibox-snapshots", "API Box Snapshot", func(ctx context.Context, s *sdk.Continuous, id string, opts []operations.Option) (snapshot, error) {
		res, err := s.ApiboxSnapshots.Get(ctx, operations.GetApiboxSnapshotRequest{ID: id}, opts...)
		if err != nil || res.APIBoxSnapshot == nil {
			return snapshot{response: res}, err
		}
		v := res.APIBoxSnapshot
		return snapshot{res, string(v.GetStatus()), v.GetBuild().GetWaiting(), v.GetError()}, nil
	}},
	{"mcpbox-snapshots", "MCP Box Snapshot", func(ctx context.Context, s *sdk.Continuous, id string, opts []operations.Option) (snapshot, error) {
		res, err := s.McpboxSnapshots.Get(ctx, operations.GetMcpboxSnapshotRequest{ID: id}, opts...)
		if err != nil || res.MCPBoxSnapshot == nil {
			return snapshot{response: res}, err
		}
		v := res.MCPBoxSnapshot
		return snapshot{res, string(v.GetStatus()), v.GetBuild().GetWaiting(), v.GetError()}, nil
	}},
	{"webbox-snapshots", "Web Box Snapshot", func(ctx context.Context, s *sdk.Continuous, id string, opts []operations.Option) (snapshot, error) {
		res, err := s.WebboxSnapshots.Get(ctx, operations.GetWebboxSnapshotRequest{ID: id}, opts...)
		if err != nil || res.WebBoxSnapshot == nil {
			return snapshot{response: res}, err
		}
		v := res.WebBoxSnapshot
		return snapshot{res, string(v.GetStatus()), v.GetBuild().GetWaiting(), v.GetError()}, nil
	}},
}

func initWaitCmd(cmd *cobra.Command, kind snapshotKind) {
	cmd.Use = "wait [id]"
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = fmt.Sprintf("  continuous %s wait --id <id>", kind.group)
	cmd.Flags().StringP("id", "i", "", kind.label+" ID (or pass it as the [id] argument)")
	cmd.Flags().Duration("poll-interval", defaultInterval, "First interval between polls; later ones grow to at most 60s")
	cmd.Flags().Duration("poll-timeout", defaultTimeout, "Stop waiting after this time")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if usage.UsageRequested(cmd) {
			return usage.EmitSchema(cmd, cmd.OutOrStdout())
		}
		return runWait(cmd, args, kind)
	}
}

func runWait(cmd *cobra.Command, args []string, kind snapshotKind) error {
	id, _ := cmd.Flags().GetString("id")
	switch {
	case len(args) == 1 && id != "":
		return output.WithCLIReason(errors.New("pass the ID once, as --id or as the argument"), output.ReasonCLIValidation)
	case len(args) == 1:
		id = args[0]
	case id == "":
		return output.WithCLIReason(errors.New("missing required flag: --id (or pass it as the [id] argument)"), output.ReasonCLIValidation)
	}
	interval, _ := cmd.Flags().GetDuration("poll-interval")
	timeout, _ := cmd.Flags().GetDuration("poll-timeout")
	if interval <= 0 || timeout < interval {
		return output.WithCLIReason(errors.New("--poll-interval must be positive and --poll-timeout at least --poll-interval"), output.ReasonCLIValidation)
	}

	s, err := client.NewClient(cmd)
	if err != nil {
		return err
	}
	opts, err := output.PrepareCallOpts(cmd)
	if err != nil {
		return err
	}
	if client.IsDryRun(cmd) {
		_, _ = kind.get(cmd.Context(), s, id, append(opts, operations.WithSkipDeserialization()))
		return nil
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
	defer cancel()
	started := time.Now()
	lastStatus := ""
	for {
		snap, err := kind.get(ctx, s, id, opts)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("timed out after %s waiting for %s %s", timeout, kind.label, id)
			}
			return output.Error(cmd, err)
		}
		switch {
		case snap.status == "ready":
			return output.Result(cmd, snap.response)
		case snap.status == "failed" || snap.status == "canceled":
			if err := output.Result(cmd, snap.response); err != nil {
				return err
			}
			message := fmt.Sprintf("%s %s %s", kind.label, id, snap.status)
			if snap.failure != nil && snap.failure.Detail != "" {
				message += ": " + snap.failure.Detail
			}
			return errors.New(message)
		case snap.waiting != nil:
			if err := output.Result(cmd, snap.response); err != nil {
				return err
			}
			reportWaiting(cmd, kind, id, snap.waiting)
			os.Exit(ExitWaiting)
		}
		if !output.IsMachineMode(cmd) && snap.status != lastStatus {
			fmt.Fprintf(cmd.ErrOrStderr(), "Waiting for %s %s: %s (%s elapsed)\n", kind.label, id, snap.status, time.Since(started).Round(time.Second))
			lastStatus = snap.status
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("timed out after %s waiting for %s %s", timeout, kind.label, id)
			}
			return ctx.Err()
		case <-time.After(interval):
		}
		interval = min(time.Duration(float64(interval)*1.5), maxInterval)
	}
}

// reportWaiting tells the requester why the build waits and how to resume it.
func reportWaiting(cmd *cobra.Command, kind snapshotKind, id string, w *components.BuildWaiting) {
	resume := fmt.Sprintf("continuous %s resume --id %s", kind.group, id)
	message := fmt.Sprintf("%s %s is waiting for you (%s)", kind.label, id, w.Type)
	if w.UserMessage != nil && *w.UserMessage != "" {
		message += ": " + *w.UserMessage
	}
	if output.IsMachineMode(cmd) {
		data, _ := json.MarshalIndent(map[string]any{
			"error":        message,
			"error_reason": "BUILD_WAITING",
			"waiting_type": w.Type,
			"deadline":     w.Deadline,
			"resume":       resume,
			"exit_code":    ExitWaiting,
		}, "", "  ")
		fmt.Fprintln(cmd.ErrOrStderr(), string(data))
		return
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "%s\nResume it with %s before %s, then run wait again.\n", message, resume, w.Deadline.Format(time.RFC3339))
}
