package offline

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"

	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// switchoverCommand runs one switchover command (internal/switchover): plan, the review document.
func (e *Env) switchoverCommand(_ context.Context, args []string) error {
	if len(args) == 0 {
		return usageError{errors.New("switchover needs a command: plan")}
	}
	switch args[0] {
	case "plan":
		return e.switchoverPlan(args[1:])
	}
	return usageError{fmt.Errorf("switchover has no command %q", args[0])}
}

func (e *Env) switchoverPlan(args []string) error {
	fs := flagset.New("switchover plan", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	var plans stringList
	fs.Var(&plans, "plan", "a file of the plan, its actions, runtimes and binding formats (YAML or JSON; repeatable)")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || len(plans) == 0 {
		return usageError{errors.New("switchover plan needs --plan <file> (repeatable)")}
	}
	b, err := switchover.Load(plans)
	if err != nil {
		return err
	}
	r := switchover.Report(b)
	if *asJSON {
		enc := json.NewEncoder(e.Out)
		enc.SetIndent("", " ")
		if err := enc.Encode(r); err != nil {
			return err
		}
	} else {
		r.WriteText(e.Out)
	}
	if len(r.Problems) > 0 {
		return fmt.Errorf("the plan cannot run: %d problems", len(r.Problems))
	}
	return nil
}
