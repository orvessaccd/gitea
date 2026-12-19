// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testEgressControl() EgressControl {
	return EgressControl{Token: strings.Repeat("a", 64), LimitBytes: 1_000_000_000}
}

func TestBootstrap(t *testing.T) {
	control := testEgressControl()
	token, _ := actions_model.NewCloudRegistrationToken()
	script, err := Bootstrap("https://ci.example.org/git/", "gitea-ci-1234", "cloud-linux", "registry.example.org:5000/team/job:v1", token, 77*time.Minute, control)
	require.NoError(t, err)
	body := string(script)
	assert.True(t, strings.HasPrefix(body, "#!/bin/sh\n"))
	for _, fragment := range []string{
		"set +x", "umask 077", "exec </dev/null >/dev/null 2>&1", "timeout --kill-after=10s 4620s",
		"trap finish EXIT", "systemctl --no-block poweroff", "docker image inspect --", "docker_host: '-'",
		"cloud-linux:docker://registry.example.org:5000/team/job:v1", "privileged: false", "force_pull: false",
		"register --ephemeral --instance 'https://ci.example.org/git/'", "--token-file", "<registration.token",
		"rm -f registration.token", "exec python3 -I meter.py", `"config.yaml", "daemon"`,
		"docker network create --driver bridge", "network: gitea-ci", "valid_volumes: []",
		"create table inet gitea_ci", "type filter hook forward priority 200", "host_guard drop",
		`iifname "br-*" goto workload`, `iifname "docker*" goto workload`,
		"169.254.0.0/16, 100.100.100.200 } drop", "fd00:ec2::254, fe80::/10 } drop",
		"10.0.0.0/8", "127.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "::1, fc00::/7",
		"quota over 1000000000 bytes counter name \"rejected\" drop\nadd rule inet gitea_ci workload counter name \"sent_bytes\"",
		"Authorization: Bearer " + control.Token + "\n", `"--header", "@egress.headers"`,
		"https://ci.example.org/git/api/actions/runner/egress", `"$work/meter.py" --final`,
	} {
		assert.Contains(t, body, fragment)
	}
	assert.Less(t, len(script), 16*1024)
	assert.Equal(t, 1, strings.Count(body, control.Token))
	assert.Equal(t, 1, strings.Count(body, token))
	assert.Less(t, strings.Index(body, "nft -f -"), strings.Index(body, "register --ephemeral"))
	assert.Less(t, strings.Index(body, "100.100.100.200"), strings.Index(body, "100.64.0.0/10"))
	assert.Less(t, strings.Index(body, "fd00:ec2::254"), strings.Index(body, "fc00::/7"))
	assert.Contains(t, body, "\n"+token+"\nREGISTRATION\n")
	assert.Less(t, strings.Index(body, "rm -f registration.token"), strings.Index(body, "exec python3 -I meter.py"))
	for _, forbidden := range []string{"--token ", "set -x", "docker pull", "docker.gitea.com", "dl.gitea.com", "hook output", "/var/run/docker.sock", "wget "} {
		assert.NotContains(t, body, forbidden)
	}
	if shell, err := exec.LookPath("sh"); err == nil {
		_, nested, found := bytes.Cut(script, []byte("<<'CLOUD_RUNNER'\n"))
		require.True(t, found)
		for _, program := range [][]byte{script, bytes.TrimSuffix(nested, []byte("CLOUD_RUNNER\n"))} {
			cmd := exec.CommandContext(t.Context(), shell, "-n")
			cmd.Stdin = bytes.NewReader(program)
			require.NoError(t, cmd.Run())
		}
	}
}

func TestBootstrapRejectsUnsafeInputs(t *testing.T) {
	token, _ := actions_model.NewCloudRegistrationToken()
	defaults := [5]string{"https://ci.example.org/", "gitea-ci-1234", "cloud-linux", "ubuntu:24.04", token}
	for index, invalid := range [][]string{
		{"http://ci.example.org/", "https://user:pass@ci.example.org/", "https://ci.example.org/?secret=a",
			"https://ci.example.org/'\nexit 0", "https://ci.example.org/$(id)", "https://ci.example.org/%0A",
			"https://localhost/", "https://[::1]/", "https://ci.example.org:0/", "https://ci.example.org:65536/"},
		{"-option", "evil';exit 1", "bad\nname"},
		{"host", "linux:host", "invalid,label", "label\nRUNNER_CONFIG"},
		{"docker://registry.example.org/job:v1", "image;exit 1", "image\nRUNNER_CONFIG", "$(id)"},
		{"", "persistent-registration-token", token + "\nREGISTRATION", "cloud_" + strings.Repeat("!", 64)},
	} {
		for _, input := range invalid {
			args := defaults
			args[index] = input
			script, err := Bootstrap(args[0], args[1], args[2], args[3], args[4], time.Hour, testEgressControl())
			require.ErrorIs(t, err, util.ErrInvalidArgument)
			assert.Empty(t, script)
		}
	}
	_, err := Bootstrap(defaults[0], defaults[1], defaults[2], defaults[3], defaults[4], 0, testEgressControl())
	require.ErrorIs(t, err, util.ErrInvalidArgument)
}

func TestBootstrapEgressControl(t *testing.T) {
	token, _ := actions_model.NewCloudRegistrationToken()
	render := func(controls ...EgressControl) ([]byte, error) {
		return Bootstrap("https://ci.example.org/", "gitea-ci-1234", "cloud-linux", "ubuntu:24.04", token, time.Hour, controls...)
	}
	control := testEgressControl()
	control.LimitBytes = 7777
	for _, inputs := range [][]EgressControl{
		nil, {control, control}, {{}},
		{{Token: control.Token, LimitBytes: 0}},
		{{Token: control.Token, LimitBytes: -1}},
		{{Token: strings.ToUpper(control.Token), LimitBytes: 1}},
		{{Token: strings.TrimPrefix(token, actions_model.CloudRegistrationPrefix), LimitBytes: 1}},
		{{Token: control.Token + "\nHEADERS\nexit 0", LimitBytes: 1}},
	} {
		script, err := render(inputs...)
		require.ErrorIs(t, err, util.ErrInvalidArgument)
		assert.Empty(t, script)
	}
	script, err := render(control)
	require.NoError(t, err)
	assert.Contains(t, string(script), "quota over 7777 bytes")
	assert.Contains(t, string(script), "https://ci.example.org/api/actions/runner/egress")
}

// Run only the generated reporter. The process, file and clock interfaces are
// doubles, so the test never touches a firewall, a network or a real runner.
func TestBootstrapEgressReporter(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	token, _ := actions_model.NewCloudRegistrationToken()
	script, err := Bootstrap("https://ci.example.org/git/", "gitea-ci-1234", "cloud-linux", "ubuntu:24.04", token, time.Hour, testEgressControl())
	require.NoError(t, err)
	_, after, found := bytes.Cut(script, []byte("<<'METER'\n"))
	require.True(t, found)
	meter, _, found := bytes.Cut(after, []byte("\nMETER\n"))
	require.True(t, found)
	cmd := exec.CommandContext(t.Context(), python, "-I", "-c", `
import json, subprocess, sys
from unittest.mock import Mock

meter = {"__name__": "meter"}
exec(compile(sys.stdin.read(), "meter.py", "exec"), meter)

def sample(sent=0, rejected=0):
    return json.dumps({"nftables": [
        {"counter": {"name": "sent_bytes", "bytes": sent}},
        {"counter": {"name": "rejected", "bytes": 2500, "packets": rejected}},
    ]})

def setup(readings, replies):
    calls = []
    def run(argv, **kw):
        if argv[0] == "nft":
            assert argv[1:] == ["insert", "rule", "inet", "gitea_ci", "workload", "drop"]
            calls.append("freeze")
            return
        assert argv[0] == "curl" and "@egress.headers" in argv and "Bearer" not in str(argv)
        assert argv[-1] == "https://ci.example.org/git/api/actions/runner/egress"
        calls.append(json.loads(kw["input"]))
        return Mock(returncode=0, stdout=replies.pop(0))
    def snapshot(argv, timeout):
        assert argv == ["nft", "-j", "list", "table", "inet", "gitea_ci"]
        calls.append("read")
        return readings.pop(0)
    def start(argv, stdin):
        calls.append("start")
        daemon = Mock()
        daemon.poll.return_value = None
        daemon.terminate.side_effect = lambda: calls.append("stop")
        def wait(timeout):
            if daemon.terminate.called:
                return 1
            assert timeout == 15
            if not readings:
                daemon.poll.return_value = 0
                return 0
            clock.monotonic.return_value += timeout
            raise subprocess.TimeoutExpired(argv, timeout)
        daemon.wait.side_effect = wait
        return daemon
    clock = Mock()
    clock.monotonic.return_value = 0
    processes = Mock(run=run, check_output=snapshot, Popen=start,
                     TimeoutExpired=subprocess.TimeoutExpired, SubprocessError=subprocess.SubprocessError)
    meter.update(subprocess=processes, time=clock, open=Mock())
    return calls

initial = {"bytes": 0, "limited": False, "final": False}
calls = setup([sample()], [b"503"])
assert meter["supervise"]("runner") == 1 and calls == ["read", initial]
calls = setup([sample(1)], [])
assert meter["supervise"]("runner") == 1 and calls == ["read"]
calls = setup([sample(), sample(900, 1)], [b"204", b"409"])
assert meter["supervise"]("runner") == 1
assert calls == ["read", initial, "start", "read",
                 {"bytes": 900, "limited": True, "final": False}, "freeze", "stop"]
calls = setup([sample()] * 4, [b"204", b"503", b"503", b"503"])
assert meter["supervise"]("runner") == 1 and calls[-2:] == ["freeze", "stop"]
calls = setup([sample(), sample(50), sample(100)], [b"204", b"503", b"204"])
assert meter["supervise"]("runner") == 0 and calls[-1]["bytes"] == 100
calls = setup([sample(), sample(100), sample(10)], [b"204", b"204"])
assert meter["supervise"]("runner") == 1 and calls[-2:] == ["freeze", "stop"]
calls = setup([sample(999999998, 2)], [b"503", b"409"])
meter["finalize"]()
final = {"bytes": 999999998, "limited": True, "final": True}
assert calls == ["freeze", "read", final, final]
`)
	cmd.Stdin = bytes.NewReader(meter)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}
