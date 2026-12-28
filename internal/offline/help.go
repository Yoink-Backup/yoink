package offline

import "github.com/Yoink-Backup/yoink/internal/help"

// Help describes the offline commands.
var Help = help.Register(help.Group{
	Name: "offline", Title: "Offline",
	Intro: "restore with nothing but the backups' buckets, a provider key and the escrowed key",
	Sections: []help.Section{
		{Title: "Restore offline", Commands: []help.Command{
			{Name: "--offline status", Args: []string{"[--preservations]", "<stores>"},
				Summary: "List what the buckets hold: every data set's newest backup",
				Detail:  []string{"With `--preservations` it lists what preservation buckets hold."},
				Examples: []string{
					"yoink --offline status --bucket region-a/backups --region-endpoint region-a=https://storage.example.com"}},
			{Name: "--offline restore", Args: []string{"<namespace>/<data set>", "<stores>", "(--to <dir> | --verify-only)", "[--at <time> | --run <run>]",
				"[--since <time>]", "[--cluster <cluster>]", "[--preserved <uid>]"},
				Summary: "Fetch a backup, check it, decrypt it and write it into a directory",
				Detail: []string{"It checks the backup against its manifest and decrypts it with the escrowed key. It then writes it into the directory of `--to`, or discards the verified plaintext with `--verify-only`.",
					"`--point <signed.json> --point-key <PEM>` recovers an exact authenticated run from retained site-local versions. `--restore-request <stored Restore.json> --history <history.json> --receipt <signed history> --history-key <PEM>` selects the point of the original registered DataSet."},
				Examples: []string{
					"yoink --offline restore shop/orders --bucket region-a/backups --object-bucket region-a/objects \\",
					"    --region-endpoint region-a=https://storage.example.com --to /secure/restore"}},
			{Name: "--offline replay", Args: []string{"<point>.tar", "--in <private dir>", "[--catalog <declarations>]", "[--bundle <OCI layout>] ...",
				"[--bind <binding>=<file>]", "[--value <binding>=<value>]", "[--config-map|--secret <name>=<dir>]", "[--keep]",
				"[--action restore|verify|<extra action>]", "[--set <parameter>=<JSON list>] ..."},
				Summary: "Run a restored point's restore and verify steps on this machine",
				Detail:  []string{"Each step, or the action of `--action`, runs in its runtime's image (podman or docker), into the target profile's services or an existing target. The file report.json records the replay."}},
			{Name: "--offline restore-set", Args: []string{"--set <envelope>", "--set-id <id>", "--set-key <PEM>", "--evidence <cut receipt>",
				"--member <cluster/namespace/name> ...", "--to <private-parent>", "<stores>", "[--kit-archives]"},
				Summary: "Restore the points of a coordinated set together or not at all",
				Detail:  []string{"`--restore-request`, `--history`, `--receipt` and `--history-key` select the set of the original registered DataSet, as in `--offline restore`."}},
		}},
		{Title: "Recover the program and its images offline", Commands: []help.Command{
			{Name: "--offline fetch-bundle", Args: []string{"(--cluster <cluster> | --bundle bundles/<cluster>/<time>/)", "--to <empty dir>", "[--digest sha256:<bundle.json>]", "<stores>"},
				Summary: "Fetch a recovery bundle (the program and every runtime image) and verify it"},
			{Name: "--offline verify-bundle", Args: []string{"--bundle <dir>", "[--digest sha256:<bundle.json>]"},
				Summary: "Verify a recovery bundle's program and images"},
			{Name: "--offline stage-runtime", Args: []string{"--layout <dir>", "[--layout <fallback>] ...", "--digest sha256:<manifest>", "--platform linux/<arch>",
				"--stage-in <private-parent>", "[--format layout|oci-archive]"},
				Summary: "Print the path of the first complete verified local copy of an image"},
			{Name: "--offline verify-runtime", Args: []string{"--layout <dir>", "--digest sha256:<manifest>", "--platform linux/<arch>"},
				Summary: "Verify the bytes of a recovered procedure image"},
			{Name: "--offline verify-asset", Args: []string{"--asset <file>", "--approval <envelope>", "--role <role>", "--platform <os/arch>", "--trusted-key <PEM>"},
				Summary: "Verify a retained recovery asset against its signed approval"},
		}},
		{Title: "Plan and audit offline", Commands: []help.Command{
			{Name: "--offline plan-retention", Args: []string{"<namespace>/<data set>", "--cluster <cluster>", "--dataset-uid <uid>", "--cutoff <RFC3339>",
				"--tier <tier>", "--catalog <Kubernetes List.json>", "--journal <sealed-points.json>"},
				Summary: "Print where a tier's retention keeps the sealed points at a cutoff, as JSON"},
			{Name: "--offline plan-drill", Args: []string{"<namespace>/<data set>", "--cluster <cluster>", "--dataset-uid <uid>", "--cutoff <RFC3339>",
				"--receipt <signed.json>", "--history <json>", "--history-key <PEM>", "--select latest", "[--select oldest]"},
				Summary: "Print which points a restore test selects from a signed history, as JSON"},
			{Name: "--offline audit-versions", Args: []string{"--point-digest <sha256>", "--inventory <signed sites>", "--inventory-key <PEM>", "--data-site <id>",
				"--receipt <signed lock requirements>", "--audit-key <PEM>", "--objects <versions.json>"},
				Summary: "Check the locks of exact object versions at one site, as JSON"},
			{Name: "--offline archive-recall", Args: []string{"--point-digest <sha256>", "--inventory <signed sites>", "--inventory-key <PEM>", "--data-site <id>",
				"--receipt <signed recall policy>", "--recall-key <PEM>", "--objects <versions.json>", "[--request-days <days>]"},
				Summary: "Observe archived object versions, or request temporary access to them, as JSON"},
		}},
	},
	Topics: []help.Topic{
		{Title: "The stores", Text: []string{
			"`<stores>` is any number of `--bucket <region>/<bucket>` and `--store <profile.json>`, or a signed inventory on its own.",
			"A `--bucket` is read at its region's `--region-endpoint <region>=<base URL>` through its `--driver <region>=<driver>`: s3 (the default), azureBlob or gcs. Add `--s3-path-style` for an s3 store that addresses buckets by path, and `--account-key <region>` for an azureBlob store read with its storage account's key.",
			"A point's files (its chunks) and a bucket data set's objects lie in its region's objects repository, named with `--object-bucket <region>/<bucket>` beside that region's `--bucket`.",
			"A trusted `--store <profile.json>` names a store of any driver and its reader profile in place of `--bucket`.",
			"`--inventory <signed.json> --inventory-key <PEM>` searches every active and retired store in a recovery inventory.",
		}},
		{Title: "Signed points and sets", Text: []string{
			"`--point-id <sha256:digest>` matches the requested signed point or set while the command searches the available sites. With a signed point or set, `--data-site <inventory ID>` qualifies a single repository without peer fallback.",
		}},
		{Title: "The keys", Text: []string{
			"The object storage key comes from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, or an Azure client identity from `AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET` or `AZURE_FEDERATED_TOKEN_FILE`. Without them the program asks for the key. The program uses the key as it is; buckets that need different keys are named with a `--store` profile each.",
			"The escrowed key comes from `--identity <file>`. Without it the program asks for the key without echo.",
			"Neither key is printed or written anywhere.",
		}},
	},
})
