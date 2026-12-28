package custom_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/continuous-labs-ai/continuous-cli/internal/cli"
	"github.com/continuous-labs-ai/continuous-cli/internal/cli/custom"
	"github.com/continuous-labs-ai/continuous-cli/internal/config"
	"github.com/continuous-labs-ai/continuous-cli/internal/forms"
	"github.com/continuous-labs-ai/continuous-cli/internal/output"
)

const (
	apiKey     = "sk_secret_key_1234567890"
	deviceCode = "DEVICE-SECRET-1234567890"
	userCode   = "BCDF-GHJK"
)

// answer is one response of the fake API.
type answer struct {
	status int
	body   string
}

func refused(status int, code string) answer {
	return answer{status, `{"code":"` + code + `","detail":"..."}`}
}

var allowed = answer{200, `{"api_key":"` + apiKey + `","workspace_id":"ws_1","workspace_name":"Acme"}`}

type fakeAPI struct {
	*httptest.Server
	start  answer
	polls  []answer
	starts int
	// onPoll runs before a poll is answered.
	onPoll func()
}

func newFakeAPI(t *testing.T, polls ...answer) *fakeAPI {
	api := &fakeAPI{polls: polls}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, a answer) {
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}
	mux.HandleFunc("POST /v1/connect", func(w http.ResponseWriter, _ *http.Request) {
		api.starts++
		reply(w, api.start)
	})
	mux.HandleFunc("POST /v1/connect/token", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["device_code"] != deviceCode || len(api.polls) == 0 {
			t.Errorf("unexpected poll %v", body)
			reply(w, refused(400, "invalid_grant"))
			return
		}
		if api.onPoll != nil {
			api.onPoll()
		}
		next := api.polls[0]
		api.polls = api.polls[1:]
		reply(w, next)
	})
	api.Server = httptest.NewServer(mux)
	t.Cleanup(api.Close)
	api.start = answer{201, `{"device_code":"` + deviceCode + `","user_code":"` + userCode +
		`","verification_uri_complete":"` + api.URL + `/connect?code=` + userCode + `","expires_in":600,"interval":7}`}
	return api
}

// setUp gives the test its own home directory and returns the waits between polls.
func setUp(t *testing.T) *[]time.Duration {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("CONTINUOUS_API_KEY", "")
	t.Setenv("CONTINUOUS_NO_KEYRING", "true")
	waits := &[]time.Duration{}
	custom.StubLogin(t, func(_ context.Context, d time.Duration) error {
		*waits = append(*waits, d)
		return nil
	})
	return waits
}

func run(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runWith(t, context.Background(), "", args...)
}

func runWith(t *testing.T, ctx context.Context, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	config.Reset()
	output.ResetAgentMode()
	root, err := cli.NewRootCommand()
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	root.SetIn(forms.NewReader(strings.NewReader(stdin)))
	root.SetOut(&out)
	root.SetErr(&errOut)
	err = cli.ExecuteRoot(ctx, root, args)
	all := out.String() + errOut.String()
	if err != nil {
		all += err.Error()
	}
	for _, secret := range []string{apiKey, deviceCode} {
		if strings.Contains(all, secret) {
			t.Errorf("%v printed a secret:\n%s", args, all)
		}
	}
	return out.String(), errOut.String(), err
}

func storedFile(name string) string {
	data, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".config", "continuous", name))
	return string(data)
}

func TestLoginStoresTheKeyOfAnAllowedRequest(t *testing.T) {
	waits := setUp(t)
	api := newFakeAPI(t, refused(400, "authorization_pending"), refused(400, "slow_down"), refused(503, "unavailable"), allowed)
	stdout, stderr, err := run(t, "auth", "login", "--agent-mode", "--server-url", api.URL)
	if err != nil {
		t.Fatal(err, stderr)
	}
	if !strings.Contains(stderr, api.URL+"/connect?code="+userCode) || !strings.Contains(stdout, "Acme") {
		t.Errorf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if want := []time.Duration{7 * time.Second, 7 * time.Second, 12 * time.Second, 12 * time.Second}; !slices.Equal(*waits, want) {
		t.Errorf("waits = %v, want %v", *waits, want)
	}
	if !strings.Contains(storedFile("config.yaml"), apiKey) || storedFile("login.json") != "" {
		t.Error("want the key stored and the request forgotten")
	}
}

func TestLoginContinuesAfterNoWait(t *testing.T) {
	setUp(t)
	api := newFakeAPI(t, allowed)
	stdout, _, err := run(t, "auth", "login", "--no-wait", "--agent-mode", "--server-url", api.URL)
	if err != nil || !strings.Contains(stdout, userCode) {
		t.Fatalf("stdout %q, err %v", stdout, err)
	}
	if _, stderr, err := run(t, "auth", "login", "--agent-mode", "--server-url", api.URL); err != nil {
		t.Fatal(err, stderr)
	}
	if api.starts != 1 || !strings.Contains(storedFile("config.yaml"), apiKey) {
		t.Errorf("%d requests started, want 1 and its key stored", api.starts)
	}
}

func TestLoginReportsWhyThereIsNoKey(t *testing.T) {
	gone := refused(502, "")
	for name, test := range map[string]struct {
		start answer
		polls []answer
		want  string
	}{
		"denied":           {polls: []answer{refused(400, "access_denied")}, want: "not allowed"},
		"expired":          {polls: []answer{refused(400, "expired_token")}, want: "expired"},
		"used":             {polls: []answer{refused(400, "invalid_grant")}, want: "already used"},
		"server down":      {polls: []answer{gone, gone, gone}, want: "run login again to continue"},
		"too many starts":  {start: refused(429, "rate_limited"), want: "too many logins"},
		"server too old":   {start: refused(404, "not_found"), want: "does not support login by link"},
		"incomplete start": {start: answer{201, `{}`}, want: "incomplete answer"},
	} {
		t.Run(name, func(t *testing.T) {
			setUp(t)
			api := newFakeAPI(t, test.polls...)
			if test.start.status != 0 {
				api.start = test.start
			}
			_, stderr, err := run(t, "auth", "login", "--agent-mode", "--server-url", api.URL)
			if err == nil || !strings.Contains(stderr, test.want) {
				t.Errorf("err %v, stderr:\n%s\nwant %q", err, stderr, test.want)
			}
			if strings.Contains(storedFile("config.yaml"), "api_key") {
				t.Error("a key was stored")
			}
		})
	}
}

func TestLoginWithAKeyStartsNoRequest(t *testing.T) {
	setUp(t)
	api := newFakeAPI(t)
	if _, stderr, err := run(t, "auth", "login", "--agent-mode", "--api-key", "sk_given_1234567890", "--server-url", api.URL); err != nil {
		t.Fatal(err, stderr)
	}
	if _, _, err := run(t, "auth", "login", "--agent-mode", "--no-interactive", "--server-url", api.URL); err == nil {
		t.Error("--no-interactive without a key must stay a usage error")
	}
	if api.starts != 0 || !strings.Contains(storedFile("config.yaml"), "sk_given_1234567890") {
		t.Errorf("%d requests started, want 0 and the given key stored", api.starts)
	}
}

func TestTerminalLoginAsksForTheLinkOrAKey(t *testing.T) {
	const pasted = "sk_pasted_1234567890"
	for name, test := range map[string]struct {
		stdin     string
		oldServer bool
		starts    int
		stored    string
	}{
		"Enter":                       {"\n", false, 1, apiKey},
		"pasted key":                  {pasted + "\n", false, 0, pasted},
		"pasted key at an old server": {"\n" + pasted + "\n", true, 1, pasted},
	} {
		t.Run(name, func(t *testing.T) {
			setUp(t)
			custom.InTerminal(t)
			t.Setenv("TERM", "dumb") // line prompts, which a test can answer
			api := newFakeAPI(t, allowed)
			if test.oldServer {
				api.start = refused(404, "not_found")
			}
			_, stderr, err := runWith(t, context.Background(), test.stdin, "auth", "login", "--agent-mode=false", "--server-url", api.URL)
			if err != nil {
				t.Fatal(err, stderr)
			}
			if api.starts != test.starts || !strings.Contains(storedFile("config.yaml"), test.stored) {
				t.Errorf("%d requests started, want %d; config:\n%s", api.starts, test.starts, storedFile("config.yaml"))
			}
		})
	}
}

func TestLoginStartsAnewAtAnotherServer(t *testing.T) {
	setUp(t)
	first, second := newFakeAPI(t), newFakeAPI(t, allowed)
	if _, stderr, err := run(t, "auth", "login", "--no-wait", "--agent-mode", "--server-url", first.URL); err != nil {
		t.Fatal(err, stderr)
	}
	if _, stderr, err := run(t, "auth", "login", "--agent-mode", "--server-url", second.URL); err != nil {
		t.Fatal(err, stderr)
	}
	if second.starts != 1 {
		t.Errorf("%d requests started at the second server, want 1", second.starts)
	}
}

func TestLoginStoresTheKeyWhenInterruptedDuringTheHandOver(t *testing.T) {
	setUp(t)
	ctx, interrupt := context.WithCancel(context.Background())
	api := newFakeAPI(t, allowed)
	api.onPoll = func() {
		interrupt()
		time.Sleep(100 * time.Millisecond) // a canceled request would end now
	}
	if _, stderr, err := runWith(t, ctx, "", "auth", "login", "--agent-mode", "--server-url", api.URL); err != nil {
		t.Fatal(err, stderr)
	}
	if !strings.Contains(storedFile("config.yaml"), apiKey) {
		t.Error("the key was lost")
	}
}

func TestLoginKeepsTheRequestOfAnotherLogin(t *testing.T) {
	setUp(t)
	const other = `{"device_code":"OTHER"}`
	path := filepath.Join(os.Getenv("HOME"), ".config", "continuous", "login.json")
	api := newFakeAPI(t, allowed)
	api.onPoll = func() { _ = os.WriteFile(path, []byte(other), 0o600) }
	if _, stderr, err := run(t, "auth", "login", "--agent-mode", "--server-url", api.URL); err != nil {
		t.Fatal(err, stderr)
	}
	if got := storedFile("login.json"); got != other {
		t.Errorf("login.json = %q, want the other login's request", got)
	}
}

func TestLoginWithoutAPlaceForTheKey(t *testing.T) {
	// block makes config.yaml a link to nowhere, which cannot be written.
	block := func() {
		path := filepath.Join(os.Getenv("HOME"), ".config", "continuous", "config.yaml")
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		_ = os.Remove(path)
		if err := os.Symlink("missing/config.yaml", path); err != nil {
			t.Error(err)
		}
	}
	t.Run("from the start", func(t *testing.T) {
		setUp(t)
		block()
		api := newFakeAPI(t)
		if _, _, err := run(t, "auth", "login", "--agent-mode", "--server-url", api.URL); err == nil || api.starts != 0 {
			t.Errorf("err %v, %d requests started, want an error before the first", err, api.starts)
		}
	})
	t.Run("during the hand-over", func(t *testing.T) {
		setUp(t)
		api := newFakeAPI(t, allowed)
		api.onPoll = block
		_, stderr, err := run(t, "auth", "login", "--agent-mode", "--server-url", api.URL)
		if err == nil || !strings.Contains(stderr, "revoke the key named") {
			t.Errorf("err %v, stderr:\n%s", err, stderr)
		}
	})
}
