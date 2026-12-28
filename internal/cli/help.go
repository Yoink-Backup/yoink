package cli

import "github.com/Yoink-Backup/yoink/internal/help"

const reasonHelp = "`<why>` is your reason in your words, which the run shows to everyone who may read it."

// Help describes the commands against a cluster.
var Help = help.Register(help.Group{
	Name: "cluster", Title: "Against a cluster",
	Intro: "the commands that use your kubeconfig and your sign-in",
	Sections: []help.Section{
		{Title: "See what is protected", Commands: []help.Command{
			{Name: "status", Args: []string{"--cluster <cluster>", "[--namespace <namespace>]", "[--format text|json]"},
				Summary:  "Show the registered data sets and the retained restores",
				Detail:   []string{"It prints text on a terminal and JSON otherwise. The JSON holds everything the command read, including the procedure enrollment."},
				Examples: []string{"yoink status --cluster east", "yoink status --cluster east --namespace shop --format json"}},
			{Name: "report", Args: []string{"--cluster <cluster>", "[--namespace <namespace>]", "[--format text|json|markdown]"},
				Summary: "Audit every registered data set's protection, control by control",
				Detail: []string{"It exits 0 when all controls hold, 3 when one does not, and 4 when data is insufficient.",
					"It prints text on a terminal and JSON otherwise. The JSON and the Markdown carry the evidence of every control."},
				Examples: []string{"yoink report --cluster east --format markdown > report.md"}},
			{Name: "preview-enrollment", Args: []string{"--cluster <cluster>", "[--policy <file>]", "[--format text|json]"},
				Summary: "Show what the enrollment policies would register, without a change",
				Detail:  []string{"It evaluates the registration against live resource metadata. `--policy` adds a proposed BackupEnrollmentPolicy to the evaluation. It prints text on a terminal and JSON otherwise."}},
		}},
		{Title: "Back up, test and restore", Commands: []help.Command{
			{Name: "backup", Args: []string{"<namespace>/<data set>", "--cluster <cluster>", "[--reason <why>]"},
				Summary:  "Start a data set's backup now",
				Detail:   []string{"It creates a Backup of the procedure-bound data set.", reasonHelp},
				Examples: []string{`yoink backup shop/orders --cluster east --reason "before the migration"`}},
			{Name: "test", Args: []string{"<namespace>/<data set>", "--cluster <cluster>", "[--reason <why>]"},
				Summary:  "Start a data set's restore test now, of its newest sealed point",
				Detail:   []string{reasonHelp},
				Examples: []string{"yoink test shop/orders --cluster east"}},
			{Name: "restore", Args: []string{"<namespace>/<data set>", "--cluster <cluster>", "--mode drill|beside|recover", "[--point <sealed-id>]", "--request-name <name>", "[--reason <why>]"},
				Summary: "Restore a data set at an exact recovery point",
				Detail: []string{"`--mode drill` restores into a throwaway target; without `--point` it tests the newest sealed point.",
					"`--mode beside` restores into a new store beside the live one. It needs `--reason`.",
					"`--mode recover` overwrites the live store with the point. It needs `--reason`. It prints what it overwrites and loses, and runs only with `--confirm <namespace>/<data set>`. With `--skip-final-point` it takes no final point of the store first.",
					reasonHelp},
				Examples: []string{
					"yoink restore shop/orders --cluster east --mode drill --request-name first-test",
					`yoink restore shop/orders --cluster east --mode beside --point <sealed-id> --request-name orders-copy --reason "a deleted row"`}},
			{Name: "preserve", Args: []string{"<namespace>/<data set>", "--cluster <cluster>", "--point <sealed-id>", "--reason <why>", "[--class <name>]"},
				Summary: "Keep one recovery point beyond its retention",
				Detail: []string{"The platform writes a second, complete copy of the point, locked for the preservation class's days. The command prints the size and the end date and runs only with `--confirm <namespace>/<data set>`, since it cannot be undone.",
					"Put no personal data or secrets in the reason.",
					"`--another` makes one more copy of a point preserved in the class already."}},
			{Name: "stop", Args: []string{"<namespace>/<run>", "--cluster <cluster>", "[--reason <why>]"},
				Summary: "Stop a running Backup or procedure Restore",
				Detail:  []string{"The platform ends the running step, removes what it made and records you as its stopper.", reasonHelp}},
		}},
	},
	Topics: []help.Topic{{Title: "How the program finds the cluster", Text: []string{
		"With `--kubeconfig` it reads that file. Otherwise it reads `$YOINK_KUBE_DIR/<cluster>.yaml` if that file exists, and else `$KUBECONFIG` or ~/.kube/config.",
		"In the last case the context is that of `--context`, else the one `$YOINK_KUBE_CONTEXT` names with {cluster} replaced, else the one named like the cluster.",
	}}},
})
