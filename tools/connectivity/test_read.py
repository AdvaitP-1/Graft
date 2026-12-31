import subprocess
import unittest
from pathlib import Path

SCRIPT = Path(__file__).with_name("read.sh")
STUBS = """
exec 3>&2
psql() {
    echo call >&3
    if [ "$attempt" -le "$failures" ]; then
        echo "sensitive detail: $failure" >&2
        return "$code"
    fi
    echo 1
}
sleep() { echo "sleep $1" >&2; }
read_when_ready 'SELECT 1'
echo "$result $attempt"
"""


class ReadTest(unittest.TestCase):
    def probe(self, message, code=2, failures=1):
        return subprocess.run(
            ["sh", "-ec", '. "$1"; failure=$2; code=$3; failures=$4\n' + STUBS,
             "sh", str(SCRIPT), message, str(code), str(failures)],
            capture_output=True, text=True, timeout=5, check=False,
        )

    def test_transient_connection_errors_use_bounded_delays(self):
        for message in ("Connection refused", "timeout expired"):
            with self.subTest(message=message):
                result = self.probe(message, failures=4)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), "1 5")
                self.assertEqual(result.stderr.splitlines(), [
                    "call", "sleep 0.1", "call", "sleep 0.2", "call", "sleep 0.4", "call", "sleep 0.8", "call",
                ])
        exhausted = self.probe("Connection refused", failures=5)
        self.assertNotEqual(exhausted.returncode, 0)
        self.assertEqual(exhausted.stderr.count("call"), 5)
        self.assertNotIn("sensitive", exhausted.stderr)

    def test_permanent_errors_fail_once_without_printing_diagnostics(self):
        for reason, code in (("password authentication failed", 2), ("certificate verify failed", 2),
                             ("Connection refused", 1), ("statement timeout", 3)):
            with self.subTest(reason=reason):
                result = self.probe(reason, code)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stderr.splitlines(), ["call", "Database read failed after 1 attempt(s)"])
