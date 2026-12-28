package custom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/continuous-labs-ai/continuous-cli/internal/client"
	"github.com/continuous-labs-ai/continuous-cli/internal/config"
	"github.com/continuous-labs-ai/continuous-cli/internal/output"
)

// The overlay keeps the two connect operations out of the generated client:
// generated commands and --debug would print the device code and the API key.

// loginRequest is a started request for an API key. It is kept in a file until
// it ends, so that login can go on after --no-wait or an interruption.
type loginRequest struct {
	Server          string    `json:"server"`
	Name            string    `json:"name"`
	DeviceCode      string    `json:"device_code"`
	UserCode        string    `json:"user_code"`
	VerificationURL string    `json:"verification_uri_complete"`
	Interval        int       `json:"interval"`
	ExpiresIn       int       `json:"expires_in"`
	ExpiresAt       time.Time `json:"expires_at"`
}

type connectedAgent struct {
	APIKey        string `json:"api_key"`
	WorkspaceID   string `json:"workspace_id"`
	WorkspaceName string `json:"workspace_name"`
}

// refusal is an error response of the API.
type refusal struct {
	status int
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

func (r *refusal) Error() string {
	if r.Detail != "" {
		return r.Detail
	}
	return fmt.Sprintf("the server answered with status %d", r.status)
}

func (r *refusal) is(code string) bool { return r != nil && r.Code == code }

// unsupportedError says that a server is too old to have the connect operations.
type unsupportedError struct{ server string }

func (e *unsupportedError) Error() string {
	return e.server + " does not support login by link; store an API key with `continuous configure`, or set CONTINUOUS_API_KEY"
}

func startLogin(ctx context.Context, server string) (*loginRequest, error) {
	request, name := &loginRequest{}, agentName()
	err := post(ctx, server+"/v1/connect", map[string]string{"name": name}, request)
	var refused *refusal
	switch {
	case errors.As(err, &refused) && refused.status == http.StatusTooManyRequests:
		return nil, errors.New("too many logins were started from your network; try again in a minute")
	case errors.As(err, &refused) && refused.status == http.StatusNotFound:
		return nil, &unsupportedError{server}
	case err != nil:
		return nil, fmt.Errorf("login could not start: %w", err)
	case request.DeviceCode == "" || request.UserCode == "" || request.VerificationURL == "":
		return nil, fmt.Errorf("login could not start: %s sent an incomplete answer", server)
	}
	request.Server, request.Name = server, name
	request.ExpiresAt = time.Now().Add(time.Duration(request.ExpiresIn) * time.Second)
	if err := request.save(); err != nil {
		return nil, fmt.Errorf("login could not start: %w", err)
	}
	return request, nil
}

func (r *loginRequest) poll(ctx context.Context) (*connectedAgent, error) {
	agent := &connectedAgent{}
	if err := post(ctx, r.Server+"/v1/connect/token", map[string]string{"device_code": r.DeviceCode}, agent); err != nil {
		return nil, err
	}
	if agent.APIKey == "" {
		return nil, &refusal{Detail: "the server sent no API key"}
	}
	config.RegisterSecret(agent.APIKey)
	return agent, nil
}

// agentName is what the person sees on the page and in Settings.
func agentName() string {
	name := "Continuous CLI"
	if output.IsAgentMode() {
		for _, agent := range []struct{ env, name string }{
			{"CLAUDECODE", "Claude Code"}, {"CODEX", "Codex"}, {"CURSOR_AGENT", "Cursor"},
		} {
			if os.Getenv(agent.env) != "" {
				name = agent.name
				break
			}
		}
	}
	host, _ := os.Hostname()
	if host, _, _ = strings.Cut(host, "."); host != "" {
		name += " on " + host
	}
	// The API's limit.
	if runes := []rune(name); len(runes) > 60 {
		name = string(runes[:60])
	}
	return name
}

func post(ctx context.Context, address string, body, answer any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// The API may take 30 seconds to create the key.
	httpClient := &http.Client{Timeout: 40 * time.Second, CheckRedirect: client.SameOriginRedirect}
	res, err := httpClient.Do(req)
	if err != nil {
		var failed *url.Error
		if errors.As(err, &failed) {
			err = failed.Err
		}
		return fmt.Errorf("could not reach %s: %w", req.URL.Host, err)
	}
	defer res.Body.Close()
	if res.StatusCode >= http.StatusBadRequest {
		refused := &refusal{}
		_ = json.NewDecoder(res.Body).Decode(refused)
		refused.status = res.StatusCode
		return refused
	}
	if err := json.NewDecoder(res.Body).Decode(answer); err != nil {
		return fmt.Errorf("could not read the answer of %s: %w", req.URL.Host, err)
	}
	return nil
}

func pendingLoginPath() string {
	return filepath.Join(filepath.Dir(config.GetConfigPath()), "login.json")
}

func (r *loginRequest) save() error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(pendingLoginPath()), 0o700); err != nil {
		return err
	}
	return os.WriteFile(pendingLoginPath(), data, 0o600)
}

// pendingLogin is the request at server that still waits for its answer, or nil.
func pendingLogin(server string) *loginRequest {
	request := savedLogin()
	if request == nil || request.Server != server || time.Now().After(request.ExpiresAt) {
		return nil
	}
	return request
}

func savedLogin() *loginRequest {
	data, err := os.ReadFile(pendingLoginPath())
	if err != nil {
		return nil
	}
	request := &loginRequest{}
	if json.Unmarshal(data, request) != nil {
		return nil
	}
	return request
}

// forget deletes the saved request, unless another login has saved its own since.
func (r *loginRequest) forget() {
	if saved := savedLogin(); saved != nil && saved.DeviceCode == r.DeviceCode {
		_ = os.Remove(pendingLoginPath())
	}
}
