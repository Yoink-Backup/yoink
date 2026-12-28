package serve

import "github.com/Yoink-Backup/yoink/internal/help"

// Help describes the in-cluster commands.
var Help = help.Register(help.Group{
	Name: "in-cluster", Title: "In a cluster",
	Intro: "the platform's own components, which the chart and the platform's Jobs run",
	Sections: []help.Section{
		{Title: "Services", Commands: []help.Command{
			{Name: "coordinator", Args: []string{"--cluster <name>", "--journal <ns>", "--image <ref>", "--isolation-probe <name>=<host>:<port>", "[options]"},
				Summary: "Schedule and run the registered capture procedures"},
			{Name: "broker", Args: []string{"[options]"}, Summary: "Grant the coordinator's seal and fetch Jobs their object storage requests"},
			{Name: "copier", Args: []string{"--config <file>", "[options]"}, Summary: "Write every copy of each point that its tier's plan names"},
			{Name: "reader", Args: []string{"--config <file>", "[options]"}, Summary: "Serve each data set's newest backup per site and each object's lock check"},
			{Name: "enrollment", Args: []string{"--cluster <name>", "[options]"}, Summary: "Register the subjects that the backup enrollment policies select"},
			{Name: "restore-admission", Args: []string{"[options]"}, Summary: "Validate isolated procedure restore requests as the API caller"},
			{Name: "web", Args: []string{"--cluster <name>", "--region <r>", "--remote-region <r>", "[options]"}, Summary: "Serve the console with this cluster's backup status"},
			{Name: "api", Args: []string{"--bucket <log bucket>", "--cluster <name>", "--points <region>=<bucket>", "[options]"},
				Summary: "Serve the kept step logs and the recovery points as an aggregated API",
				Detail:  []string{"The API group is `archive.yoink-backup.org`."}},
		}},
		{Title: "Jobs", Commands: []help.Command{
			{Name: "worker", NoFlags: true, Args: []string{"seal|fetch|stream|serve", "[options]"},
				Summary: "Run a seal or fetch Job of the coordinator, or a stream server beside its steps",
				Detail:  []string{"It runs in the data's namespace. The stream server runs beside a capture's or a restore's steps. `yoink worker seal -h` prints the options."}},
			{Name: "bundle", Args: []string{"--cluster <name>", "--bucket <region>/<bucket> ...", "--stage-in <dir>", "[options]"},
				Summary: "Publish the cluster's recovery bundle",
				Detail:  []string{"The bundle holds every runtime image the cluster's procedures declare and this program, for a restore without registry, forge or cluster."}},
			{Name: "materialize-runtime", Args: []string{"[options]"}, Summary: "Stage the approved runtime from its ordered registry and retained sources"},
			{Name: "isolation-check", Args: []string{"--endpoint <name>=<host:port>", "[options]"}, Summary: "Prove from inside a restore test's target that it reaches nothing"},
		}},
		{Title: "Steps of a procedure", Commands: []help.Command{
			{Name: "freeze-capture", Args: []string{"[options]"}, Summary: "Save the registered source and the capture and recovery declarations"},
			{Name: "prepare-step", Args: []string{"[options]"}, Summary: "Prepare a native step from a pinned catalog and request"},
			{Name: "procedure-dispatch", Args: []string{"[options]"}, Summary: "Issue one ticket and release its approved suspended native Job"},
			{Name: "procedure-claim", Args: []string{"[options]"}, Summary: "Claim one authorized Kubernetes step from its trusted init container"},
			{Name: "procedure-step", Args: []string{"--digest <sha256>", "[options]"}, Summary: "Run a frozen native step inside its isolated tool container"},
			{Name: "procedure-done", NoFlags: true, Summary: "End a step Pod whose init containers ran its steps"},
			{Name: "install", NoFlags: true, Args: []string{"<path>"}, Summary: "Copy this program to a path, for an engine's image"},
			{Name: "seed-path", NoFlags: true, Args: []string{"<from>", "<to>"}, Summary: "Copy a directory of a step's image into its writable directory of that path"},
		}},
		{Title: "Containers of a replay's Kubernetes engine", Commands: []help.Command{
			{Name: "engine-exec", NoFlags: true, Args: []string{"[--stdin <pipe>]", "--stdout <pipe>", "--stderr <pipe>", "--", "<program>", "[<argument>...]"},
				Summary: "Connect the standard streams to named pipes and run the container's entrypoint"},
			{Name: "engine-isolated", NoFlags: true, Args: []string{"[--address <host>:<port>] ...", "[--kubernetes-service]", "[--node-port <port>]", "[--timeout <duration>]"},
				Summary: "End once none of the addresses answers, in the init container of a restricted network"},
		}},
	},
})
