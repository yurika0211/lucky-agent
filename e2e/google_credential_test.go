//go:build e2e && linux

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Exercise the launcher's published module graph with a synthetic legacy HOME.
// No model, plugin process or external API is needed for these management steps.
func TestLauncherGoogleOnboarding(t *testing.T) {
	for _, tc := range []struct{ name, dir, purpose, permission, scope string }{
		{"gmail-managed", ".gmail-mcp", "gmail-read", "google_gmail.read", "gmail.modify"},
		{"google-calendar-managed", ".google-calendar-mcp", "calendar-read", "google_calendar.read", "calendar.events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, bundle := t.TempDir(), t.TempDir()
			writeConfig(t, home, nil)
			legacy := filepath.Join(home, tc.dir)
			if err := os.Mkdir(legacy, 0700); err != nil {
				t.Fatal(err)
			}
			manifest := fmt.Sprintf(`{"name":%q,"version":"0.1.0","credential_requirement":{"kind":"managed_http","service":%q,"scope":%q,"field":"access_token","purpose":%q,"permission":%q}}`, tc.name, tc.name, tc.name, tc.purpose, tc.permission)
			if err := os.WriteFile(filepath.Join(bundle, "plugin.json"), []byte(manifest), 0600); err != nil {
				t.Fatal(err)
			}
			originals := map[string]string{
				"gcp-oauth.keys.json": `{"installed":{"client_id":"123-synthetic.apps.googleusercontent.com","client_secret":"E2E_PRIVATE_CLIENT","token_uri":"https://ignored.invalid/token"}}`,
				"token.json":          `{"refresh_token":"E2E_PRIVATE_REFRESH","access_token":"E2E_PRIVATE_ACCESS","scope":"https://www.googleapis.com/auth/` + tc.scope + `","token_type":"Bearer"}`,
			}
			for name, body := range originals {
				if err := os.WriteFile(filepath.Join(legacy, name), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			run := func(ok bool, args ...string) []byte {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, lhBinary(t), args...)
				cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
				cmd.Dir = home
				out, err := cmd.CombinedOutput()
				if ctx.Err() != nil || (err == nil) != ok || bytes.Contains(out, []byte("E2E_PRIVATE_")) {
					t.Fatalf("unsafe or unexpected result from %s %s", args[0], args[1])
				}
				return out
			}
			binding := func(bound bool) string {
				t.Helper()
				for line := range bytes.SplitSeq(run(true, "credential", "binding", tc.name), []byte{'\n'}) {
					var b struct {
						Requirement struct{ Digest string }
						Bound       *bool
					}
					if json.Unmarshal(line, &b) == nil && b.Requirement.Digest != "" && b.Bound != nil && *b.Bound == bound {
						return b.Requirement.Digest
					}
				}
				t.Fatal("wrong binding state")
				return ""
			}
			const id = "google-e2e"
			run(true, "plugin", "install", bundle, "--trust")
			digest := binding(false)
			run(false, "credential", "import-google", tc.name, id, "--digest", "mismatch", "--confirm")
			run(true, "credential", "import-google", tc.name, id, "--digest", digest, "--confirm")
			run(false, "credential", "import-google", tc.name, id, "--digest", digest, "--confirm")
			binding(false)
			run(true, "credential", "bind", tc.name, id, "--scope", tc.name, "--digest", digest, "--confirm")
			binding(true)
			run(true, "credential", "revoke", id)
			binding(false)
			run(true, "credential", "unbind", tc.name)
			run(false, "credential", "bind", tc.name, id, "--scope", tc.name, "--digest", digest, "--confirm")
			for name, body := range originals {
				data, err := os.ReadFile(filepath.Join(legacy, name))
				if err != nil || !bytes.Equal(data, []byte(body)) {
					t.Fatal("legacy file changed")
				}
			}
		})
	}
}
