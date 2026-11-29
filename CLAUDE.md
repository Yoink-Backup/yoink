# yoink

## Rule #1: no backup target is a second-class citizen

Every backup target's procedure is defined the same way: as data in the custom resources (BackupProcedure, BackupRuntime
and their siblings), never in the operator. The operator knows no target type: no PostgreSQL, no object store, no search
engine, no special case for any of them. Capture, restore and verify steps, their commands and their runtime images are
declared in those resources, so a procedure that ships with this repository and one an operator writes for their own
system work exactly alike.

So never move a procedure's logic into the `yoink` binary, never add a target-specific subcommand, flag, code path or
default to the operator, and never make one target easier to back up than another by building it in. When a procedure
needs something the resources cannot express, extend the resources generically, so every procedure can use it.

## Everything else

Follow @AGENTS.md.
