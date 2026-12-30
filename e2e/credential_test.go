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
import json, os, pathlib, pty, select, subprocess, sys, termios, time, urllib.parse, http.client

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
def submit(profile, *args):
    master, slave = pty.openpty()
    p = subprocess.Popen([binary, "credential", *args],
                         stdin=slave, stdout=slave, stderr=slave)
    try:
        output = b""
        end = time.monotonic() + 15
        while b"Credential value:" not in output or termios.tcgetattr(slave)[3] & termios.ECHO:
            assert time.monotonic() < end, "missing masked input"
            if select.select([master], [], [], .05)[0]:
                output += os.read(master, 4096)
        os.write(master, json.dumps(profile).encode() + b"\n")
        if args[0] == "login":
            while b"state=" not in output or not output.endswith(b"\n"):
                assert time.monotonic() < end, "no authorization link"
                if select.select([master], [], [], .05)[0]:
                    output += os.read(master, 4096)
            link = next(line for line in output.decode().splitlines() if line.startswith("https://auth.example.com/authorize?"))
            params = urllib.parse.parse_qs(urllib.parse.urlsplit(link).query)
            assert params["code_challenge_method"] == ["S256"]
            target = urllib.parse.urlsplit(params["redirect_uri"][0])
            assert target.hostname == "127.0.0.1"
            for state, expected in [("wrong", 400), (params["state"][0], 200)]:
                client = http.client.HTTPConnection("127.0.0.1", target.port, timeout=3)
                client.request("GET", target.path + "?error=access_denied&state=" + state)
                assert client.getresponse().status == expected
                client.close()
            assert p.wait(timeout=10) != 0
        else:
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

submit(sample, "add", "agenda", "--kind", "managed_http", "--scope", "work")
requirement = dict(kind="managed_http", service="calendar", purpose="events",
                   permission="http.read_status", field="access_token", scope="work")
for name in ("demo", "second"):
    plugin = pathlib.Path(name + "-plugin")
    plugin.mkdir()
    (plugin / "plugin.json").write_text(json.dumps(dict(
        name=name, version="1.0.0", credential_requirement=requirement)))
    subprocess.check_output([binary, "plugin", "install", str(plugin.resolve()), "--trust"],
                            stderr=subprocess.STDOUT, timeout=15)

def inspect(name="demo"):
    data = run("binding", name)
    assert b"PRIVATE" not in data
    return next(json.loads(line) for line in data.decode().splitlines() if line.startswith('{') and 'requirement' in line)
info = inspect()
assert not info["bound"] and info["state"] == "unbound"
args = ["bind", "demo", "agenda", "--scope", "work", "--digest", info["requirement"]["digest"]]
assert subprocess.run([binary, "credential", *args], capture_output=True, timeout=10).returncode != 0
run(*args, "--confirm")
run("bind", "second", "agenda", "--scope", "work", "--digest",
    inspect("second")["requirement"]["digest"], "--confirm")
assert inspect()["bound"] and inspect()["state"] == "active"
run("unbind", "demo")
assert inspect("second")["bound"]
assert not inspect()["bound"] and inspect()["state"] == "revoked" and b"agenda" in run("list")
assert b"PRIVATE" not in run("rules")
profile = dict(recipe=sample["recipe"], authorization_endpoint="https://auth.example.com/authorize",
               oauth={key: sample["oauth"][key] for key in ("provider","issuer","client_id","scope","token_endpoint")})
submit(profile, "login", "agenda")
listed = run("list")
assert b"agenda" in listed and b"expired" in listed and b"PRIVATE" not in listed
remote = subprocess.run([binary, "credential", "revoke", "agenda", "--remote"], capture_output=True, timeout=15)
assert remote.returncode != 0 and b"local access revoked" in remote.stdout + remote.stderr
run("revoke", "agenda")
assert b"revoked" in run("list")
second = inspect("second")
assert second["state"] == "active" and not second["bound"]
assert inspect()["state"] == "revoked"
assert all(b"PRIVATE_" not in f.read_bytes() for f in pathlib.Path(".").rglob("*") if f.is_file())
run("remove", "agenda")
assert b"agenda" not in run("list")
`
