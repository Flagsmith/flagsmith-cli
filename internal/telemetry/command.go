package telemetry

import (
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	detectagent "github.com/vercel/detect-agent"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/version"
)

// CommandExecuted is the event recorded once per invocation, when it exits.
const CommandExecuted = "flagsmith.cli.command.executed"

// Invocation is what the CLI observed of one invocation. It holds names and
// measurements only: never a flag's value or an argument.
type Invocation struct {
	InstallationID string
	Start          time.Time
	Duration       time.Duration
	// Command is the command path without the binary's name: "flag list".
	Command string
	// Flags are the names of the flags set on the command line, in any order:
	// "--jq".
	Flags []string
	// OutputFormat is "text", "json" or "jq".
	OutputFormat string
	// OutputSize and StderrSize are the bytes written to stdout and stderr.
	OutputSize int64
	StderrSize int64
	// APIDeployment is "saas" or "self-hosted".
	APIDeployment string
	APIRequests   int64
	// ErrorCode is the code of the error the command failed with, "" when it
	// succeeded or the error has no code.
	ErrorCode string
	// OrganisationID is the organisation worked with on Flagsmith's SaaS, or 0.
	OrganisationID int
	Interactive    bool
	ExitCode       int
}

// CommandEvent is the flagsmith.cli.command.executed event for inv. It adds
// what describes the installation and its surroundings: the CLI version, OS,
// architecture, the AI agent running it, and whether it runs in CI.
func CommandEvent(inv Invocation) Event {
	m := map[string]any{
		"service.name":                     "flagsmith-cli",
		"service.version":                  version.Version,
		"os.type":                          featureflags.OSType(runtime.GOOS),
		"host.arch":                        featureflags.HostArch(runtime.GOARCH),
		"app.installation.id":              inv.InstallationID,
		"flagsmith.cli.agent.name":         agentName(),
		"flagsmith.cli.command":            inv.Command,
		"flagsmith.cli.ci":                 os.Getenv("CI") != "",
		"flagsmith.cli.flags":              strings.Join(slices.Sorted(slices.Values(inv.Flags)), ","),
		"flagsmith.cli.output.format":      inv.OutputFormat,
		"flagsmith.cli.output.size":        inv.OutputSize,
		"flagsmith.cli.output.stderr.size": inv.StderrSize,
		"flagsmith.cli.duration":           float64(inv.Duration.Microseconds()) / 1e6,
		"flagsmith.cli.api.deployment":     inv.APIDeployment,
		"flagsmith.cli.api.request.count":  inv.APIRequests,
		"process.interactive":              inv.Interactive,
		"process.exit.code":                inv.ExitCode,
	}
	// Omitted rather than empty: no error, or one with no code to report.
	if inv.ErrorCode != "" {
		m["flagsmith.cli.error.code"] = inv.ErrorCode
	}
	if inv.OrganisationID > 0 {
		m["flagsmith.organisation.id"] = inv.OrganisationID
	}
	return Event{
		Event:      CommandExecuted,
		Identifier: featureflags.Identifier(inv.InstallationID),
		Timestamp:  inv.Start.UnixMilli(),
		Metadata:   m,
	}
}

// agentName is the AI agent running the CLI, as detect-agent names it, or ""
// when it finds none (or fails to look).
func agentName() string {
	agent, err := detectagent.Detect()
	if err != nil {
		return ""
	}
	return agent.Name
}
