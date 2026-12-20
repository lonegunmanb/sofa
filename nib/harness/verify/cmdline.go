package verify

import "strings"

// formatWindowsBatchCommandLine builds the cmd.exe command line for launching a
// batch script with /s /c so the outer quote pair is stripped exactly once and
// quoted script and argument paths containing spaces survive unchanged.
func formatWindowsBatchCommandLine(shell, script string, args []string) string {
	var command strings.Builder
	command.WriteString(quoteWindowsBatchArg(script))
	for _, arg := range args {
		command.WriteByte(' ')
		command.WriteString(quoteWindowsBatchArg(arg))
	}
	return quoteWindowsBatchArg(shell) + ` /d /s /c "` + command.String() + `"`
}

func quoteWindowsBatchArg(value string) string {
	if value == "" {
		return `""`
	}
	escaped := strings.ReplaceAll(value, `"`, `\"`)
	return `"` + escaped + `"`
}
