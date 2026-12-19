// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"bytes"
	"regexp"
	"strings"
	"text/template"
	"time"

	actions_model "gitea.dev/models/actions"
	cloud_model "gitea.dev/models/cloudrunner"
	"gitea.dev/modules/util"
)

var (
	bootstrapName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	egressToken   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type EgressControl struct {
	Token      string
	LimitBytes int64
}

// Bootstrap returns raw cloud-init user data, without any provider credentials.
// Only the provider transport should encode this or handle it outside memory.
func Bootstrap(instanceURL, name, label, jobImage, token string, maxLifetime time.Duration, controls ...EgressControl) ([]byte, error) {
	if checkEndpointURL(instanceURL) != nil || !bootstrapName.MatchString(name) ||
		cloud_model.ValidateLabel(label) != nil || cloud_model.ValidateJobImage(jobImage) != nil ||
		!actions_model.ValidCloudRegistrationToken(token) || maxLifetime < time.Second ||
		len(controls) != 1 || !egressToken.MatchString(controls[0].Token) || controls[0].LimitBytes <= 0 ||
		strings.EqualFold(actions_model.CloudRegistrationPrefix+controls[0].Token, token) {
		return nil, util.ErrInvalidArgument
	}
	var script bytes.Buffer
	if err := bootstrapScript.Execute(&script, struct {
		URL, Name, Label, Image, Token string
		Seconds                        int64
		ReportURL                      string
		Egress                         EgressControl
	}{
		URL: instanceURL, Name: name, Label: label, Image: jobImage, Token: token,
		Seconds: int64(maxLifetime / time.Second), Egress: controls[0],
		ReportURL: strings.TrimRight(instanceURL, "/") + "/api/actions/runner/egress",
	}); err != nil {
		return nil, err
	}
	if script.Len() > 16*1024 {
		return nil, util.ErrInvalidArgument
	}
	return script.Bytes(), nil
}

var bootstrapScript = template.Must(template.New("cloud-runner").Parse(`#!/bin/sh
set +x
exec </dev/null >/dev/null 2>&1
set -eu
umask 077
work=''
finish() {
    trap - EXIT
    if [ -n "$work" ]; then
        if [ -f "$work/reporting" ]; then
            timeout --kill-after=2s 25s python3 -I "$work/meter.py" --final || true
        fi
        rm -f "$work/registration.token" "$work/.runner" "$work/config.yaml" \
            "$work/egress.headers" "$work/meter.py" "$work/reporting" || true
    fi
    systemctl --no-block poweroff || poweroff -f
}
trap finish EXIT
trap 'exit 1' HUP INT TERM
work=$(mktemp -d /run/gitea-ci.XXXXXXXX)
cd "$work"

timeout --kill-after=10s {{.Seconds}}s /bin/sh -eu <<'CLOUD_RUNNER'
runner=$(command -v gitea-runner || command -v act_runner)
command -v curl
command -v nft
command -v python3
systemctl start docker.service
docker image inspect -- '{{.Image}}'
docker network create --driver bridge --opt com.docker.network.bridge.name=br-gitea-ci gitea-ci

# Both address families traverse the same quota. Count only packets that pass it.
nft -f - <<'NFT_RULES'
create table inet gitea_ci
add counter inet gitea_ci sent_bytes
add counter inet gitea_ci rejected
add chain inet gitea_ci workload
add chain inet gitea_ci host_guard
add chain inet gitea_ci forwarded { type filter hook forward priority 200; policy accept; }
add chain inet gitea_ci local_in { type filter hook input priority -10; policy accept; }
add rule inet gitea_ci local_in iifname "br-*" goto host_guard
add rule inet gitea_ci local_in iifname "docker*" goto host_guard
add rule inet gitea_ci host_guard ct state established,related return
add rule inet gitea_ci host_guard icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert, nd-router-solicit } return
add rule inet gitea_ci host_guard drop
add rule inet gitea_ci forwarded iifname "br-*" goto workload
add rule inet gitea_ci forwarded iifname "docker*" goto workload
add rule inet gitea_ci workload ip daddr { 169.254.0.0/16, 100.100.100.200 } drop
add rule inet gitea_ci workload ip6 daddr { fd00:ec2::254, fe80::/10 } drop
add rule inet gitea_ci workload ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4, 240.0.0.0/4 } return
add rule inet gitea_ci workload ip6 daddr { ::1, fc00::/7, ff00::/8 } return
add rule inet gitea_ci workload quota over {{.Egress.LimitBytes}} bytes counter name "rejected" drop
add rule inet gitea_ci workload counter name "sent_bytes"
NFT_RULES
cat >egress.headers <<'HEADERS'
Authorization: Bearer {{.Egress.Token}}
Content-Type: application/json
HEADERS

cat >meter.py <<'METER'
import json
import subprocess
import sys
import time

def snapshot():
    data = subprocess.check_output(
        ["nft", "-j", "list", "table", "inet", "gitea_ci"], timeout=3)
    counters = {obj["counter"]["name"]: obj["counter"]
                for obj in json.loads(data)["nftables"] if "counter" in obj}
    sent = counters["sent_bytes"]["bytes"]
    rejected = counters["rejected"]["packets"]
    if type(sent) is not int or type(rejected) is not int or rejected < 0 or not 0 <= sent <= {{.Egress.LimitBytes}}:
        raise ValueError("invalid counters")
    return sent, rejected > 0 or sent == {{.Egress.LimitBytes}}

def report(reading, final):
    sent, limited = reading
    payload = json.dumps({"bytes": sent, "limited": limited, "final": final}).encode()
    try:
        reply = subprocess.run([
            "curl", "-q", "--silent", "--globoff", "--proto", "=https",
            "--connect-timeout", "2", "--max-time", "5", "--output", "/dev/null",
            "--write-out", "%{http_code}", "--header", "@egress.headers",
            "--request", "POST", "--data-binary", "@-", "{{.ReportURL}}"
        ], input=payload, stdout=subprocess.PIPE, timeout=6)
        return reply.stdout if reply.returncode == 0 else b""
    except (OSError, subprocess.TimeoutExpired):
        return b""

def freeze():
    subprocess.run(["nft", "insert", "rule", "inet", "gitea_ci", "workload", "drop"],
                   check=True, timeout=2)

def finalize():
    # Stop forwarding before the final read, including on a daemon timeout.
    try:
        freeze()
    except (OSError, subprocess.SubprocessError):
        pass
    reading = snapshot()
    for _ in range(3):
        if report(reading, True) in (b"204", b"409"):
            return

def supervise(runner):
    initial = snapshot()
    if initial != (0, False) or report(initial, False) != b"204":
        return 1
    open("reporting", "x").close()
    daemon = subprocess.Popen([runner, "--config", "config.yaml", "daemon"],
                              stdin=subprocess.DEVNULL)
    failures = previous = 0
    wake = time.monotonic() + 15
    try:
        while True:
            try:
                return daemon.wait(timeout=max(0, wake - time.monotonic()))
            except subprocess.TimeoutExpired:
                wake += 15
            reading = snapshot()
            if reading[0] < previous:
                return 1
            previous = reading[0]
            status = report(reading, False)
            failures = 0 if status == b"204" else failures + 1
            if status == b"409" or failures >= 3:
                return 1
    finally:
        if daemon.poll() is None:
            try:
                freeze()
            finally:
                daemon.terminate()
                try:
                    daemon.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    daemon.kill()
                    daemon.wait()

if __name__ == "__main__":
    if sys.argv[1] == "--final":
        finalize()
    else:
        sys.exit(supervise(sys.argv[1]))
METER
cat >config.yaml <<'RUNNER_CONFIG'
runner:
  file: .runner
  capacity: 1
  timeout: {{.Seconds}}s
  labels:
    - '{{.Label}}:docker://{{.Image}}'
cache:
  enabled: false
container:
  network: gitea-ci
  docker_host: '-'
  privileged: false
  valid_volumes: []
  force_pull: false
RUNNER_CONFIG
cat >registration.token <<'REGISTRATION'
{{.Token}}
REGISTRATION
set -- --config "$PWD/config.yaml" register --ephemeral --instance '{{.URL}}' --name '{{.Name}}'
if "$runner" register --help | grep -q -- '--token-file'; then
    "$runner" "$@" --no-interactive --token-file "$PWD/registration.token" </dev/null
else
    # Older act_runner reads only the missing token from standard input.
    "$runner" "$@" <registration.token
fi
test -s .runner
rm -f registration.token
exec python3 -I meter.py "$runner" </dev/null
CLOUD_RUNNER
`))
