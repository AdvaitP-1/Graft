package helm_test

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestQuotaDiscoveryWindow(t *testing.T) {
	const script = `
kubectl() {
    case "$*" in
        "config current-context") echo lab ;;
        "--context lab apply -f config/crd/bases") ;;
        "--context lab wait --for=condition=Established "*"crd/databasebranches.graft.dev crd/databasetemplates.graft.dev")
            [[ $CASE != unavailable ]] ;;
        "--context lab get crd/databasebranches.graft.dev "*"lastTransitionTime"*) echo "$ESTABLISHED" ;;
        *) exit 2 ;;
    esac
}
date() {
    if [[ $* == "-u +%s" ]]; then echo "$NOW"; else command date "$@"; fi
}
sleep() { echo "delay=$1"; }
source ./crds.sh
`
	now := time.Unix(1800000000, 0).UTC()
	for _, tc := range []struct {
		name       string
		age, delay int
		fail       bool
	}{
		{"new", 0, 35, false},
		{"partial", 25, 10, false},
		{"existing", 3600, 0, false},
		{"clockSkew", -120, 35, false},
		{"missing", 0, 0, true},
		{"unavailable", 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			established := now.Add(-time.Duration(tc.age) * time.Second).Format(time.RFC3339)
			if tc.name == "missing" {
				established = ""
			}
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(cmd.Environ(), "CASE="+tc.name, "ESTABLISHED="+established, fmt.Sprintf("NOW=%d", now.Unix()))
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.fail {
				t.Fatalf("unexpected result %v\n%s", err, out)
			}
			_, delay, slept := strings.Cut(string(out), "delay=")
			if slept != (tc.delay > 0) || slept && strings.TrimSpace(delay) != fmt.Sprint(tc.delay) {
				t.Fatalf("expected delay of %ds, got %s", tc.delay, out)
			}
		})
	}
}
