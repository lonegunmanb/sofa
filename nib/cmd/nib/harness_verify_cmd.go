package main

import (
	"errors"
	"fmt"

	"github.com/lonegunmanb/sofa/nib/harness/verify"
	"github.com/spf13/cobra"
)

func newHarnessCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "harness",
		Short: "Inspect and verify nib AgentHarness plugins",
	}
	command.AddCommand(newHarnessVerifyCommand())
	return command
}

func newHarnessVerifyCommand() *cobra.Command {
	var (
		opts         verify.VerifyOptions
		providerType string
		wireAPI      string
		skipChaos    bool
		jsonOutput   bool
	)
	command := &cobra.Command{
		Use:   "verify <plugin-path>",
		Short: "Run phase-1 static audit and phase-2 mock-LLM chaos verification",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(command *cobra.Command, args []string) error {
			opts.PluginPath = args[0]
			opts.ProviderType = providerType
			opts.WireAPI = wireAPI
			opts.SkipLLMChaos = skipChaos
			result, err := verify.RunVerify(command.Context(), opts)
			if err != nil {
				return err
			}
			if err := writeVerifyOutput(command, result, jsonOutput); err != nil {
				return err
			}
			if !result.Passed {
				return errors.New("harness verification failed")
			}
			return nil
		},
	}
	command.Flags().BoolVar(&skipChaos, "skip-llm-chaos", false, "Skip the phase-2 mock-LLM chaos scenarios")
	command.Flags().StringVar(&providerType, "provider-type", "openai", "Mock LLM provider type: openai or anthropic")
	command.Flags().StringVar(&wireAPI, "wire-api", "", "Mock LLM wire API: openai chat_completions|responses (default chat_completions), anthropic messages")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Emit the verification result as JSON")
	return command
}

func writeVerifyOutput(command *cobra.Command, result *verify.VerifyResult, jsonOutput bool) error {
	if jsonOutput {
		raw, err := result.FormatJSON()
		if err != nil {
			return err
		}
		_, err = fmt.Fprint(command.OutOrStdout(), raw)
		return err
	}
	_, err := fmt.Fprint(command.OutOrStdout(), result.FormatText())
	return err
}
