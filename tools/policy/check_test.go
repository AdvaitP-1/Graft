package policy_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestRequesterPreflight(t *testing.T) {
	const script = `
kubectl() {
    case "$*" in
        "config current-context") echo lab ;;
        "--context lab -n graft-alpha-preview wait --timeout=6m quota/branch-limit --for=jsonpath={.status.used.count/databasebranches\.graft\.dev}")
            [[ $CASE != branch ]] ;;
        "--context lab -n graft-alpha-db wait --timeout=90s quota/runtime-budget --for=jsonpath={.status.used.requests\.storage}")
            [[ $CASE != budget ]] ;;
        *"describe quota/"*) echo "diagnosed $*" ;;
        "--context lab --request-timeout=10s --as= -n graft-alpha-preview create --dry-run=server -f - -o name")
            echo probe >> "$TRACE"
            if [[ $CASE == offline ]]; then echo "cluster unavailable"; else echo "Only the team requester may create branches"; fi
            return 1 ;;
        "--context lab auth can-i --as=system:serviceaccount:graft-alpha-preview:graft-requester -n graft-alpha-preview create databasebranches.graft.dev")
            if [[ $CASE == granted ]]; then echo yes; else echo no; return 1; fi ;;
        *) exit 2 ;;
    esac
}
source ./check.sh --before-enable alpha
`
	for _, tc := range []struct{ name, diagnostic string }{
		{"branch", "diagnosed --context lab -n graft-alpha-preview describe quota/branch-limit"},
		{"budget", "diagnosed --context lab -n graft-alpha-db describe quota/runtime-budget"},
		{"offline", "cluster unavailable"},
		{"granted", "Could not confirm requester access is disabled"},
		{"disabled", "requester access is disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := t.TempDir() + "/probes"
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(cmd.Environ(), "CASE="+tc.name, "TRACE="+trace)
			out, err := cmd.CombinedOutput()
			if (err == nil) != (tc.name == "disabled") || !strings.Contains(string(out), tc.diagnostic) {
				t.Fatalf("unexpected result %v\n%s", err, out)
			}
			if tc.name == "branch" || tc.name == "budget" {
				if _, err := os.Stat(trace); !os.IsNotExist(err) {
					t.Error("attempted admission before quota availability")
				}
			}
		})
	}
}
