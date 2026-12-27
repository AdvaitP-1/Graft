package pressure_test

import (
	"os/exec"
	"strings"
	"testing"
)

func TestInterruptedOutageRemovesOnlyInstalledRules(t *testing.T) {
	const script = `
source outage.sh
runtime() { echo claim; }
system() { echo "10.42.0.4 10.42.0.5"; }
iptables() {
    echo "$3 $6"
    [[ $3 != -I || $6 != 10.42.0.5 ]] || exit 17
}
test_outage old survivor
`
	expectRollback(t, script, "-I 10.42.0.4 -I 10.42.0.5 -D 10.42.0.4")
}

func TestInterruptedMigrationRestoresOriginalQuota(t *testing.T) {
	const script = `
source storage.sh
runtime() { echo pvc-test; }
zfs() {
    if [[ $1 == set ]]; then echo "$2 $3"
    elif [[ $5 == quota ]]; then echo 2147483648
    else echo 1048576
    fi
}
query() { return 1; }
fail() { exit 17; }
test_storage target sibling
`
	expectRollback(t, script, "quota=26214400 graft/pvc-test quota=2147483648 graft/pvc-test")
}

func expectRollback(t *testing.T, script, expected string) {
	t.Helper()
	cmd := exec.Command("bash", "-euc", script)
	output, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 17 {
		t.Fatalf("expected injected failure: %v\n%s", err, output)
	}
	if got := strings.Join(strings.Fields(string(output)), " "); got != expected {
		t.Fatalf("expected %q, got %q", expected, got)
	}
}
