package cli

import "testing"

func TestTopLevelCommandsHaveGroups(t *testing.T) {
	root := NewRootCmd()
	// Materialize the built-in help and completion commands.
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	for _, c := range root.Commands() {
		if c.Hidden {
			continue
		}
		if c.GroupID == "" {
			t.Errorf("top-level command %q has no GroupID; add it to topLevelGroup in helpgroups.go", c.Name())
		}
	}
}
