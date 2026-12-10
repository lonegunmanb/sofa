package cli

import (
	"encoding/json"
	"fmt"

	"github.com/lonegunmanb/sofa/internal/version"
	"github.com/spf13/cobra"
)

func newVersionCommand() *cobra.Command {
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "version",
		Short: "Print build version, commit, and date",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			if jsonOutput {
				encoded, err := json.Marshal(version.Info())
				if err != nil {
					return fmt.Errorf("encode version info: %w", err)
				}
				if _, err := command.OutOrStdout().Write(encoded); err != nil {
					return fmt.Errorf("write version info: %w", err)
				}
				return nil
			}
			_, err := fmt.Fprintln(command.OutOrStdout(), version.Info().String())
			return err
		},
	}
	command.Flags().BoolVar(&jsonOutput, "json", false, "output version information as JSON")
	return command
}
