package main

import "testing"

func TestActionRequiresUnambiguousIntent(t *testing.T) {
	for _, tc := range []struct {
		action string
		uid    string
		valid  bool
	}{
		{"run", "", true},
		{"collect", "", true},
		{"revoke", "snapshot", true},
		{"run", "snapshot", false},
		{"collect", "snapshot", false},
		{"revoke", "", false},
		{"unknown", "", false},
	} {
		if err := validateAction(tc.action, tc.uid); (err == nil) != tc.valid {
			t.Errorf("action %q, uid %q: %v", tc.action, tc.uid, err)
		}
	}
}
