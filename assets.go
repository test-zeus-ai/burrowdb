// Package burrowdb holds the files the burrow binary carries with it: agent skills and the deploy kit.
package burrowdb

import "embed"

// Skills are the agent skills (skills/<name>/SKILL.md), installed with `burrow skills install`.
//
//go:embed skills
var Skills embed.FS

// Deploy is the deploy kit used by `burrow up`: the compose stack, the Helm chart and the Terraform modules.
//
//go:embed all:deploy/compose all:charts/burrowdb all:deploy/terraform
var Deploy embed.FS
