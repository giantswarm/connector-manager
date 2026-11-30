package main

import (
	"github.com/giantswarm/connector-manager/cmd"
	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/pkg/project"
)

func main() {
	cmd.SetBuild(buildinfo.Read(project.Version(), project.GitSHA(), project.BuildTimestamp()))
	cmd.Execute()
}
