package main

import (
	"strings"
	"testing"

	"diskyard/internal/domain"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func operationalRoot() *cobra.Command {
	root := &cobra.Command{Use: "diskyard"}
	registerOperationalCommands(root, cliOpener{})
	return root
}

func walkCommands(c *cobra.Command, visit func(*cobra.Command)) {
	visit(c)
	for _, sub := range c.Commands() {
		walkCommands(sub, visit)
	}
}

// Backticks in a flag's usage name its value in --help, so a quoted command
// there would show as the value's type.
func TestFlagHelpNamesAValueType(t *testing.T) {
	walkCommands(operationalRoot(), func(c *cobra.Command) {
		c.LocalFlags().VisitAll(func(f *pflag.Flag) {
			if name, _ := pflag.UnquoteUsage(f); strings.ContainsAny(name, " ") {
				t.Errorf("%s --%s shows %q as its value", c.CommandPath(), f.Name, name)
			}
		})
	})
}

func TestKeyAddHelpListsEveryScope(t *testing.T) {
	add, _, err := operationalRoot().Find([]string{"key", "add"})
	if err != nil {
		t.Fatal(err)
	}
	usage := add.Flags().Lookup("scopes").Usage
	for _, s := range domain.APIScopeNames() {
		if !strings.Contains(usage, s) {
			t.Errorf("--scopes help %q does not name %s", usage, s)
		}
	}
}
