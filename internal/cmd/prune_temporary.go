package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/maintenance"
	"go.kenn.io/kwt/internal/prunepolicy"
	appworktree "go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

func reviewTemporaryRuns(ctx context.Context, cfg *models.Config, remove bool) ([]lifecycle.TemporaryDecision, error) {
	dir, err := appworktree.TemporaryLeaseDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	results := make([]lifecycle.TemporaryDecision, 0, len(entries))
	var reviewer lifecycle.TemporaryReviewer
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		results = append(results, reviewer.ReviewTemporaryRun(ctx, cfg, filepath.Join(dir, entry.Name()), remove))
	}
	return results, nil
}

func temporaryOutcome(d lifecycle.TemporaryDecision) prunepolicy.Outcome {
	path := d.Lease.Path
	if path == "" {
		path = d.File
	}
	return prunepolicy.Outcome{Path: path, Reason: prunepolicy.Reason(d.Reason), Message: d.Message, Evidence: temporaryEvidence(d), Remediation: temporaryRemediation(d)}
}

func temporaryEvidence(d lifecycle.TemporaryDecision) map[string]string {
	evidence := map[string]string{"lease_file": d.File}
	if d.Lease.RunID != "" {
		evidence["run_id"], evidence["state"] = d.Lease.RunID, d.Lease.State
	}
	return evidence
}

func temporaryRemediation(d lifecycle.TemporaryDecision) string {
	switch d.Reason {
	case "dirty_worktree":
		return "Review or save the files, then remove the checkout by hand; --temporary never deletes dirty or ignored output."
	case "locked_worktree":
		return "Unlock the worktree with git worktree unlock, then retry."
	case "worktree_in_use":
		return "Stop the listed processes and retry."
	case "temporary_creation_incomplete":
		return "Inspect the checkout and registration; once the checkout is confirmed gone, use git worktree prune and retry."
	case "path_unavailable":
		return "If the repository or checkout is confirmed gone, or the lease file is corrupt, delete the lease file " + d.File + "; otherwise inspect the checkout and its Git registration before removing it by hand."
	case "generation_changed", "head_changed", "registration_changed":
		return "Inspect the checkout and its Git registration before removing it by hand."
	}
	return ""
}

func runPruneTemporary(cmd *cobra.Command) error {
	cfg, err := config.Load()
	if err != nil {
		return writeMaintenanceError(cmd, "prune", "inspection_failed", err.Error(), 2, pruneJSON)
	}
	decisions, err := reviewTemporaryRuns(cmd.Context(), cfg, !pruneDryRun)
	if err != nil {
		return writeMaintenanceError(cmd, "prune", "inspection_failed", err.Error(), 2, pruneJSON)
	}
	report := prunepolicy.Report{SchemaVersion: prunepolicy.SchemaVersion, Command: "prune", Policy: "temporary", DryRun: pruneDryRun, Outcomes: make([]prunepolicy.Outcome, 0, len(decisions))}
	for _, d := range decisions {
		report.Outcomes = append(report.Outcomes, temporaryOutcome(d))
	}
	report.Finalize()
	if err := renderPruneReport(cmd, report, pruneJSON); err != nil {
		return err
	}
	if temporaryReportChanged(report) {
		publishFleetBestEffortForCommand(cmd, cfg)
	}
	if code := report.ExitCode(); code != 0 {
		cmd.Root().SilenceUsage, cmd.Root().SilenceErrors = true, true
		return &maintenanceCommandError{code: code, err: fmt.Errorf("%d prune candidate(s) require attention", report.Summary.Skipped)}
	}
	return nil
}

func temporaryReportChanged(report prunepolicy.Report) bool {
	for _, outcome := range report.Outcomes {
		if outcome.Reason == prunepolicy.Removed || outcome.Reason == prunepolicy.CleanupIncomplete {
			return true
		}
	}
	return false
}

func temporaryDoctorFindings(ctx context.Context, cfg *models.Config) (map[string][]maintenance.Finding, error) {
	decisions, err := reviewTemporaryRuns(ctx, cfg, false)
	if err != nil {
		return nil, err
	}
	findings := make(map[string][]maintenance.Finding)
	for _, d := range decisions {
		if !temporaryDoctorReports(d) {
			continue
		}
		findings[d.Lease.CommonDir] = append(findings[d.Lease.CommonDir], temporaryFinding(d))
	}
	return findings, nil
}

// temporaryDoctorReports reports whether a decision describes a broken state.
// An active run and a retained lease are deliberate outcomes, even after the user removed the kept checkout.
func temporaryDoctorReports(d lifecycle.TemporaryDecision) bool {
	return d.Reason != "temporary_run_active" && !d.Lease.Retained
}

func temporaryFinding(d lifecycle.TemporaryDecision) maintenance.Finding {
	o := temporaryOutcome(d)
	message, remediation := d.Message, "Preview recovery with kwt prune --temporary --dry-run."
	if d.Lease.State != "" {
		message = fmt.Sprintf("%s: %s", d.Lease.State, d.Message)
	}
	if d.Reason == "path_unavailable" {
		remediation = o.Remediation
	}
	o.Evidence["reason"] = d.Reason
	return maintenance.Finding{Code: maintenance.InterruptedTemporaryRun, Severity: maintenance.SeverityWarning, Path: o.Path, Message: message, Remediation: remediation, Evidence: o.Evidence}
}
