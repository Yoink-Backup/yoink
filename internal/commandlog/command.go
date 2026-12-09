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
	return RunStarted(cmd, log, func() {})
}

// RunStarted is Run with started called once the process runs, before it is waited for: the caller closes there its
// copies of the descriptors it handed the process and starts what feeds and drains them.
func RunStarted(cmd *exec.Cmd, log *slog.Logger, started func()) error {
	began := time.Now()
	if log != nil {
		log.Info("native command started", "program", cmd.Args[0], "argc", len(cmd.Args)-1)
	}
	err := cmd.Start()
	if err == nil {
		started()
		err = cmd.Wait()
	}
	if log == nil {
		return err
	}
	code := -1
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	log.Info("native command finished", "program", cmd.Args[0], "exitCode", code, "duration", time.Since(began).String())
	return err
}
