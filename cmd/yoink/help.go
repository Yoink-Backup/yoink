package main

import "github.com/Yoink-Backup/yoink/internal/help"

// programHelp describes the commands about the program itself.
var programHelp = help.Register(help.Group{
	Name: "program", Title: "The program itself",
	Intro: "the commands about this build and the deployments of it",
	Sections: []help.Section{{Title: "Inspect the program", Commands: []help.Command{
		{Name: "version", Summary: "Print the version, the system and the newest backup format it reads"},
		{Name: "crds", NoFlags: true, Summary: "Print the CustomResourceDefinitions this build was generated with, as YAML"},
		{Name: "permissions", NoFlags: true, Summary: "Print the Kubernetes API requests of each component, as RBAC rules by role"},
		{Name: "check-deployment", Args: []string{"--image <ref>", "[<file>]"},
			Summary:  "Check a deployment's rendered manifests against this build",
			Detail:   []string{"The manifests come from the file, or from standard input. Every container of the image must run one of the build's commands with flags it takes, and every file a command reads at start must be in the render and fit."},
			Examples: []string{"helm template yoink <chart> --values <values.yaml> | yoink check-deployment --image <ref>"}},
	}}},
})
