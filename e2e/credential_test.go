//go:build e2e && linux

package e2e

import (
	"os/exec"
	"testing"
)

// Exercise the release binary with a genuine masked TTY, without inheriting
// user configuration. No OAuth exchange or real credential is required.
func TestLauncherCredentialLifecycle(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for PTY")
	}
	dir := t.TempDir()
	cmd := exec.Command(python, "-I", "-c", credentialTTY, lhE2EBin)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("credential TTY: %v\n%s", err, out)
	}
}

const credentialTTY = `
import json, os, pathlib, pty, select, subprocess, sys, termios, time

binary = sys.argv[1]
def run(*args):
    return subprocess.check_output([binary, "credential", *args], stderr=subprocess.STDOUT, timeout=15)

sample = {
    "recipe": dict(alias="agenda", service="calendar", purpose="events", host="api.example.com",
                   path="/events", method="GET", auth_type="bearer", scope="work"),
    "oauth": dict(provider="demo", issuer="https://auth.example.com", client_id="public",
                  token_endpoint="https://auth.example.com/token", scope="events.read",
                  token_type="Bearer", access_token="PRIVATE_SAMPLE", refresh_token="PRIVATE_ROTATION",
                  expires_at="2000-01-01T00:00:00Z")
}
master, slave = pty.openpty()
p = subprocess.Popen([binary, "credential", "add", "agenda", "--kind", "managed_http", "--scope", "work"],
                     stdin=slave, stdout=slave, stderr=slave)
try:
    output = b""
    end = time.monotonic() + 15
    while b"Credential value:" not in output or termios.tcgetattr(slave)[3] & termios.ECHO:
        assert time.monotonic() < end, "missing masked input"
        if select.select([master], [], [], .05)[0]:
            output += os.read(master, 4096)
    os.write(master, json.dumps(sample).encode() + b"\n")
    assert p.wait(timeout=15) == 0
    while select.select([master], [], [], .05)[0]:
        output += os.read(master, 4096)
    assert b"PRIVATE" not in output
finally:
    if p.poll() is None:
        p.kill()
        p.wait()
    os.close(master)
    os.close(slave)

listed = run("list")
assert b"agenda" in listed and b"expired" in listed and b"PRIVATE" not in listed
run("revoke", "agenda")
assert b"revoked" in run("list")
assert all(b"PRIVATE_" not in f.read_bytes() for f in pathlib.Path(".").rglob("*") if f.is_file())
run("remove", "agenda")
assert b"agenda" not in run("list")
`
