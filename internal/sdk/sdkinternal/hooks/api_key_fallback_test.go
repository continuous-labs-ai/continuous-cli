package hooks

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/continuous-labs-ai/continuous-cli/internal/config"
)

func TestAPIKeyFallbackHook(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CONTINUOUS_API_KEY_AUTH", "")
	config.Reset()
	config.DisableKeyring()
	if err := config.Init("continuous", "CONTINUOUS"); err != nil {
		t.Fatal(err)
	}
	send := func(header string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, "https://example.com", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		req, err := apiKeyFallbackHook{}.BeforeRequest(BeforeRequestContext{}, req)
		if err != nil {
			t.Fatal(err)
		}
		return req.Header.Get("Authorization")
	}

	if got := send(""); got != "" {
		t.Errorf("no stored key: Authorization = %q, want none", got)
	}
	path := filepath.Join(home, ".config", "continuous", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("security:\n  api_key_auth: from-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := send(""); got != "Bearer from-config" {
		t.Errorf("config key: Authorization = %q", got)
	}
	t.Setenv("CONTINUOUS_API_KEY_AUTH", "Bearer from-env")
	if got := send(""); got != "Bearer from-env" {
		t.Errorf("env key: Authorization = %q", got)
	}
	if got := send("Bearer"); got != "Bearer from-env" {
		t.Errorf("bare Bearer: Authorization = %q", got)
	}
	if got := send("Bearer new"); got != "Bearer new" {
		t.Errorf("request key: Authorization = %q, want it kept", got)
	}
}
