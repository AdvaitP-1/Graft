package failover_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func runProbe(t *testing.T, script string, variables ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", "-euc", "set -o pipefail\n"+script)
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), "LAB="+t.TempDir())
	cmd.Env = append(cmd.Env, variables...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestInterruptionRestoresConnectivity(t *testing.T) {
	const trial = `
source tools/failover/partitions.sh
agent=worker
on_server() { echo "containerd://original"; }
on_agent() {
    for arg; do
        case $arg in cut|heal|write) echo "$arg"; return ;; esac
    done
    exit 2
}
partition_check() {
    case $2 in
        target) echo 10.42.0.1 ;;
        wait_for_commit) [[ $FAIL != commit ]] ;;
        observe) [[ $FAIL != observe ]] ;;
        restored) echo checked ;;
    esac
}
interrupt replication 1
`
	for _, tc := range []struct {
		name string
		want string
	}{
		{"success", "cut write heal checked"},
		{"observe", "cut heal"},
		{"commit", "cut heal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runProbe(t, trial, "FAIL="+tc.name)
			if (err != nil) != (tc.name != "success") {
				t.Fatalf("unexpected interrupt result: %v\n%s", err, out)
			}
			var actions []string
			for _, line := range strings.Split(out, "\n") {
				switch line {
				case "cut", "write", "heal", "checked":
					actions = append(actions, line)
				}
			}
			if strings.Join(actions, " ") != tc.want {
				t.Fatalf("expected %s, got %s", tc.want, out)
			}
		})
	}
}

func TestPartitionLedgerRejectsLostWrites(t *testing.T) {
	const trial = `
source tools/failover/probes.sh
cd "$LAB"
fail() { echo "$*" >&2; exit 1; }
query() {
    read -r statement
    if [[ $statement == *witnesses* ]]; then echo "$WORKER"; else printf '%s\n' $CLIENT; fi
}
printf '1\n2\n3\n' >partition.acks
touch partition.stop
verify_ledger
`
	for _, tc := range []struct{ name, client, worker string }{
		{"complete", "1 2 3", "6"},
		{"missing client write", "1 3", "6"},
		{"unexpected client write", "1 2 3 4", "6"},
		{"missing worker write", "1 2 3", "5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runProbe(t, trial, "CLIENT="+tc.client, "WORKER="+tc.worker)
			if (err == nil) != (tc.name == "complete") {
				t.Fatalf("unexpected ledger result: %v\n%s", err, out)
			}
		})
	}
}

func TestPartitionRequiresTheOriginalWriter(t *testing.T) {
	const trial = `
source tools/failover/probes.sh
cd "$LAB"
uid=branch original=writer agent=worker volume=claim
runtime() { echo "$PODS"; }
kubectl() { echo "$ATTACHMENTS"; }
storage_identity() { echo "$IDENTITY"; }
fail() { echo "$*" >&2; exit 1; }
echo initial >failover.identity
assert_writer
`
	for _, tc := range []struct{ name, pods, attachments, identity string }{
		{"original", "writer worker 0", "worker true", "initial"},
		{"replacement", "other worker 0", "worker true", "initial"},
		{"second writer", "writer worker 0\nother server 0", "worker true", "initial"},
		{"moved volume", "writer worker 0", "server true", "initial"},
		{"detaching", "writer worker 0", "worker true2026-01-01", "initial"},
		{"replaced storage", "writer worker 0", "worker true", "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runProbe(t, trial, "PODS="+tc.pods, "ATTACHMENTS="+tc.attachments, "IDENTITY="+tc.identity)
			if (err == nil) != (tc.name == "original") {
				t.Fatalf("unexpected writer result: %v\n%s", err, out)
			}
		})
	}
}
