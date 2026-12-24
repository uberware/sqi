// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/uberware/sqi/internal/worker/capabilities"
	"github.com/uberware/sqi/internal/worker/commands"
	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/session"
)

// Where a command's executable was decided.
const (
	sourceConfig   = "config"   // the operator's worker.commands
	sourcePATH     = "PATH"     // the host already has the command
	sourceDetected = "detected" // the worker's own default, from an install it found
)

// commandReport says what one command name resolves to, and why.
type commandReport struct {
	Name    string
	Path    string
	Args    []string
	Source  string
	Version string // the detected install's version, when Source is sourceDetected
}

// commandPlan is the table of command mappings the worker runs with, and a
// report of every command it decided something about.
type commandPlan struct {
	// Table is what the session manager resolves job commands through: the
	// operator's entries plus any detected default.
	Table   commands.Table
	Reports []commandReport
}

// planCommands decides, for each command a detector can supply, where it
// resolves, by this precedence:
//
//  1. the operator's worker.commands entry;
//  2. a command of that name already on PATH, which the host set up and the
//     worker leaves alone;
//  3. the newest install a detector found, as a default.
//
// A default only fills a gap. It never replaces an entry the operator wrote or
// shadows a command the studio's own setup provides.
//
// A detector may declare arguments the application's own invocation requires on
// an OS (a flag that keeps it from opening a window on a headless worker). They
// are applied to a detected default and to a command found on PATH, where the
// worker registers that PATH result with the arguments so the studio's choice of
// executable stands, and never to an operator entry, which is the operator's
// whole say. A detector carries no license flag: Nuke's --nc depends on the
// license, which is the operator's to state in worker.commands, so Nuke's
// detector declares no arguments and a PATH hit for it is left alone.
//
// The returned Table is a copy; operator is not changed.
func planCommands(operator commands.Table, detected []capabilities.DetectedCommand, lookPath func(string) (string, error)) commandPlan {
	plan := commandPlan{Table: maps.Clone(operator)}
	if plan.Table == nil {
		plan.Table = commands.Table{}
	}
	for name, c := range operator {
		plan.Reports = append(plan.Reports, commandReport{Name: name, Path: c.Path, Args: c.Args, Source: sourceConfig})
	}
	for _, d := range detected {
		if operator.Contains(d.Name) {
			continue
		}
		if found, err := lookPath(d.Name); err == nil {
			r := commandReport{Name: d.Name, Path: found, Source: sourcePATH}
			if len(d.Args) > 0 {
				plan.Table[d.Name] = commands.Command{Path: found, Args: d.Args}
				r.Args = d.Args
			}
			plan.Reports = append(plan.Reports, r)
			continue
		}
		if d.Path == "" {
			continue // arguments for a command nothing provides
		}
		plan.Table[d.Name] = commands.Command{Path: d.Path, Args: d.Args}
		plan.Reports = append(plan.Reports, commandReport{
			Name: d.Name, Path: d.Path, Args: d.Args, Source: sourceDetected, Version: d.Version,
		})
	}
	slices.SortFunc(plan.Reports, func(a, b commandReport) int { return strings.Compare(a.Name, b.Name) })
	return plan
}

// buildCapabilities is capabilities.BuildWorkerCapabilities plus the tags a
// worker.commands entry implies, and returns the implied tags so a caller can
// show where they came from.
//
// An operator who maps "nuke" has said where Nuke is, so the worker advertises
// the nuke tag without making them add it to capability_tags as well, provided
// the target exists on this host. Every place the worker decides its tags goes
// through here; one that called BuildWorkerCapabilities directly would
// advertise differently from the others.
func buildCapabilities(cfg workerconfig.WorkerConfig, env capabilities.CheckEnv) (caps capabilities.Capabilities, implied []string, err error) {
	caps, err = capabilities.BuildWorkerCapabilities(cfg.Capabilities, cfg.Worker.CapabilityTags, env)
	if err != nil {
		return capabilities.Capabilities{}, nil, err
	}
	sessionRoot, _ := effectiveSessionRoot(cfg.Worker)
	caps.ScratchGB = capabilities.ScratchGB(sessionRoot, cfg.Capabilities.ScratchGB)
	detectors, err := capabilities.LoadDetectors(cfg.Capabilities)
	if err != nil {
		return capabilities.Capabilities{}, nil, fmt.Errorf("load detectors: %w", err)
	}
	implied = caps.ApplyConfiguredCommands(detectors, func(name string) (string, bool) {
		c, ok := cfg.Worker.Commands.Lookup(name)
		if !ok || !targetExists(c.Path) {
			return "", false
		}
		return c.Path, true
	})
	if err := capabilities.ValidateTagKeys(caps.Tags); err != nil {
		return capabilities.Capabilities{}, nil, fmt.Errorf("validate capability tag keys: %w", err)
	}
	return caps, implied, nil
}

// hostLookPath resolves a command name through this process's PATH.
func hostLookPath(name string) (string, error) { return exec.LookPath(name) }

// detectCommandPlan runs the active detectors on env and plans the commands.
func detectCommandPlan(cfg workerconfig.WorkerConfig, env capabilities.CheckEnv, lookPath func(string) (string, error)) (commandPlan, error) {
	detected, err := capabilities.DetectCommands(cfg.Capabilities, env)
	if err != nil {
		return commandPlan{}, fmt.Errorf("detect commands: %w", err)
	}
	return planCommands(cfg.Worker.Commands, detected, lookPath), nil
}

// option hands the plan's table to the session manager, and records each
// command in the worker log.
//
// A mapping the operator wrote whose target does not exist is a warning: a typo
// in a path is otherwise found only when the first job names the command, in a
// task log that shows "executable file not found" with no hint that the
// operator already configured it.
func (p commandPlan) option(logger *slog.Logger) session.ManagerOption {
	ctx := context.Background()
	for _, r := range p.Reports {
		logger.InfoContext(
			ctx, "worker command",
			slog.String("command", r.Name),
			slog.String("path", r.Path),
			slog.Any("args", r.Args),
			slog.String("source", r.Source),
			slog.String("version", r.Version),
		)
		if r.Source == sourceConfig && !targetExists(r.Path) {
			logger.WarnContext(
				ctx, "worker command mapping points at something that cannot be found; "+
					"a job that runs this command will fail",
				slog.String("command", r.Name),
				slog.String("path", r.Path),
			)
		}
	}
	return session.WithCommands(commands.NewResolver(p.Table))
}

// targetExists reports whether a mapping's target can be found on this host: an
// absolute path that exists, or a bare name the worker's PATH resolves.
func targetExists(path string) bool {
	if filepath.IsAbs(path) {
		_, err := os.Stat(path)
		return err == nil
	}
	_, err := exec.LookPath(path)
	return err == nil
}

// write prints the plan as a table, for `sqi-worker capabilities` and
// `start --dry-run`.
func (p commandPlan) write(w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "COMMAND\tRESOLVES TO\tARGS\tSOURCE\tVERSION")
	for _, r := range p.Reports {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.Path, strings.Join(r.Args, " "), r.Source, r.Version)
	}
	return tw.Flush()
}
