// Package commandlog records native program execution without copying arguments, data or credentials into operational logs.
package commandlog

import (
	"log/slog"
	"os/exec"
	"time"
)

// Run records each invocation, including attempts that fail before the process starts.
// The caller can attach its frozen step identity to the logger.
func Run(cmd *exec.Cmd, log *slog.Logger) error {
	if log == nil {
		return cmd.Run()
	}
	began := time.Now()
	log.Info("native command started", "program", cmd.Args[0], "argc", len(cmd.Args)-1)
	err := cmd.Run()
	code := -1
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	log.Info("native command finished", "program", cmd.Args[0], "exitCode", code, "duration", time.Since(began).String())
	return err
}
