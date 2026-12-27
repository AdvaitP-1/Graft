package helm_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestOrderedUninstall(t *testing.T) {
	const script = `
kubectl() {
    case "$*" in
        "config current-context") echo lab ;;
        *"get deployment graft-manager "*) echo "$OWNER" ;;
        *"get databasebranches "*)
            if [[ $BLOCK == active || ($BLOCK == race && -e $LAB/stopped) ]]; then
                echo databasebranch/live
            fi ;;
        *"get secrets "*)
            if [[ $BLOCK == credentials ]]; then echo secret/graft-client; fi ;;
        *"get pods,pvc,"*) [[ $BLOCK != api ]] || return 1 ;;
        *"delete rolebinding graft-requester "*)
            echo stop >&2
            touch "$LAB/stopped" ;;
        *"delete rolebinding graft-manager-cleanup "*)
            echo cleanup >&2
            [[ $BLOCK != finalizer ]] ;;
        *) exit 2 ;;
    esac
}
helm() {
    [[ $* == "uninstall alpha --kube-context lab --namespace graft-alpha-system --wait --timeout 3m" ]]
    echo uninstall >&2
}
source ./uninstall.sh alpha
`
	for _, tc := range []struct{ block, owner, steps string }{
		{"owner", "beta", ""},
		{"active", "alpha", ""},
		{"api", "alpha", ""},
		{"credentials", "alpha", ""},
		{"race", "alpha", "stop"},
		{"finalizer", "alpha", "stop cleanup"},
		{"success", "alpha", "stop cleanup uninstall"},
	} {
		t.Run(tc.block, func(t *testing.T) {
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "BLOCK="+tc.block, "OWNER="+tc.owner, "LAB="+t.TempDir())
			out, err := cmd.CombinedOutput()
			if (err == nil) != (tc.block == "success") {
				t.Fatalf("unexpected result %v\n%s", err, out)
			}
			var steps []string
			for line := range strings.SplitSeq(string(out), "\n") {
				switch line {
				case "stop", "cleanup", "uninstall":
					steps = append(steps, line)
				}
			}
			if strings.Join(steps, " ") != tc.steps {
				t.Fatalf("expected %q, got %q", tc.steps, steps)
			}
		})
	}
}
