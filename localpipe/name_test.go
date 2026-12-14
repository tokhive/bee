package localpipe

import "testing"

// The desktop app derives pipe names on its own; control.rs tests the same
// cases, so the two cannot drift apart.
func TestNameOf(t *testing.T) {
	cases := map[string]string{
		`C:\Users\Ada\AppData\Roaming\tokhive\bee.json`: `\\.\pipe\tokhive-bee-4cf1e55fff63ceb3475934f75dbf7fa8`,
		`c:\users\ada\appdata\roaming\tokhive\bee.json`: `\\.\pipe\tokhive-bee-4cf1e55fff63ceb3475934f75dbf7fa8`,
		`D:\dev\bee.json`: `\\.\pipe\tokhive-bee-87b7c80ec31f37fb7c16d983a086ead7`,
	}
	for path, want := range cases {
		if got := NameOf(path); got != want {
			t.Errorf("NameOf(%q) = %q, want %q", path, got, want)
		}
	}
}
