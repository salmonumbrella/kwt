package worktree

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"go.kenn.io/kwt/internal/filesystem"
	"go.kenn.io/kwt/internal/git"
)

type PreviewSkip struct {
	Action string `json:"action"`
	Reason string `json:"reason"`
}
type PreviewRule struct {
	Rule    int            `json:"rule"`
	Matches int            `json:"matches"`
	Reason  string         `json:"reason,omitempty"`
	Paths   map[string]int `json:"paths,omitempty"`
}
type Preview struct {
	Mode                string        `json:"mode"`
	Branch              string        `json:"branch"`
	Destination         string        `json:"destination"`
	Base                string        `json:"base"`
	BaseRef             string        `json:"base_ref"`
	Provisional         bool          `json:"provisional,omitempty"`
	LocalConfig         string        `json:"local_config,omitempty"`
	Copies              int           `json:"copies"`
	SetupCommands       int           `json:"setup_commands"`
	SetupTemplateErrors int           `json:"setup_template_errors,omitempty"`
	Skipped             []PreviewSkip `json:"skipped"`
	Rules               []PreviewRule `json:"rules"`
	Explanation         *CopyDecision `json:"explanation,omitempty"`
}

func treeEntries(g *git.Git, rev string) (map[string]string, error) {
	var data bytes.Buffer
	if err := g.RunToWriterWithEnvironment(&data, nil, "ls-tree", "-r", "-t", "-z", rev); err != nil {
		return nil, err
	}
	entries := map[string]string{}
	for _, record := range strings.Split(data.String(), "\x00") {
		if record == "" {
			continue
		}
		meta, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, fmt.Errorf("invalid tree entry")
		}
		entries[name] = fields[0]
	}
	return entries, nil
}

func readCheckoutTree(ctx context.Context, dst string) (map[string]string, error) {
	if _, err := os.Lstat(filepath.Join(dst, ".git")); err != nil {
		return nil, fmt.Errorf("destination is not a checkout root: %w", err)
	}
	g := git.NewForInventory(ctx, dst, nil)
	prefix, err := g.RunCommand("rev-parse", "--show-prefix")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(prefix) != "" {
		return nil, fmt.Errorf("destination is not a checkout root")
	}
	return treeEntries(g, "HEAD")
}

func (m *Manager) copyFilesInCheckout(ctx context.Context, src, dst string, patterns []string) []error {
	if len(patterns) == 0 {
		return nil
	}
	tracked, err := readCheckoutTree(ctx, dst)
	if err != nil {
		return []error{err}
	}
	return writeCopies(src, dst, planCopies(filesystem.NewStandardFileSystem(), src, patterns, tracked))
}

// Preview describes creation without acquiring a worktree or executing setup.
func (m *Manager) Preview(ctx context.Context, opts CreateOptions, explain string) (Preview, error) {
	p := Preview{Branch: opts.Branch, Base: "unknown", Skipped: []PreviewSkip{}, Rules: []PreviewRule{}}
	var err error
	p.Destination, err = m.resolvePath(opts.Path, opts.Branch, nil)
	if err != nil {
		return p, err
	}
	if err := m.ValidateWorktreePath(p.Destination); err != nil {
		return p, err
	}
	g, ok := m.git.(*git.Git)
	if !ok {
		return p, fmt.Errorf("preview requires Git")
	}
	root, err := g.GetMainRepositoryPath()
	if err != nil {
		return p, err
	}
	if _, err := g.RunCommand("check-ref-format", "refs/heads/"+opts.Branch); err != nil {
		return p, fmt.Errorf("invalid branch name: %s", opts.Branch)
	}
	localRef := "refs/heads/" + opts.Branch
	refs, err := g.RunCommand("for-each-ref", "--format=%(refname)", "refs/heads")
	if err != nil {
		return p, err
	}
	localExists := false
	for _, ref := range strings.Split(strings.TrimSpace(refs), "\n") {
		if ref == localRef {
			localExists = true
			continue
		}
		if strings.HasPrefix(ref, localRef+"/") || strings.HasPrefix(localRef, ref+"/") {
			return p, fmt.Errorf("branch %s conflicts with %s", opts.Branch, ref)
		}
	}
	if opts.Source != "" && localExists {
		_, err = inspectTrackingBranch(opts.Branch, opts.Source, func(args ...string) ([]byte, error) {
			out, e := g.RunCommand(args...)
			return []byte(out), e
		})
		if err != nil {
			return p, err
		}
	}
	if localExists && (!opts.NewBranch || opts.Source != "") {
		list, e := g.RunCommand("worktree", "list", "--porcelain", "-z")
		if e != nil {
			return p, e
		}
		for _, field := range strings.Split(list, "\x00") {
			if field == "branch "+localRef {
				return p, fmt.Errorf("branch %s is already checked out", opts.Branch)
			}
		}
	}
	if opts.NewBranch {
		if opts.Source == "" {
			if _, err := g.RunCommand("show-ref", "--verify", "--quiet", "refs/heads/"+opts.Branch); err == nil {
				return p, fmt.Errorf("branch already exists: %s", opts.Branch)
			}
		}
		p.Mode = "new"
		p.Provisional = true
		p.Skipped = append(p.Skipped, PreviewSkip{"fetch", "dry_run"})
		p.BaseRef, _ = localDefaultBase(func(ref string) bool {
			_, err := g.RunCommand("show-ref", "--verify", "--quiet", ref)
			return err == nil
		}, func() (string, error) {
			pg := git.NewReadOnly(ctx, root)
			branch, err := pg.RunCommand("symbolic-ref", "--quiet", "--short", "HEAD")
			return strings.TrimSpace(branch), err
		})
	} else if opts.Source != "" {
		p.Mode = "tracking"
		p.BaseRef = opts.Source
	} else {
		p.Mode = "existing"
		p.BaseRef = "refs/heads/" + opts.Branch
		if _, err := g.RunCommand("rev-parse", "--verify", p.BaseRef+"^{commit}"); err != nil {
			return p, fmt.Errorf("branch does not exist: %s", opts.Branch)
		}
	}
	if p.BaseRef != "" {
		if base, e := g.RunCommand("rev-parse", "--verify", p.BaseRef+"^{commit}"); e == nil {
			p.Base = strings.TrimSpace(base)
		}
	}
	setting := findRepoSetting(m.config.RepositorySettings, root)
	if p.Mode != "new" {
		p.Skipped = append(p.Skipped, PreviewSkip{"copy_files", "unreviewed"})
	}
	var decisions []CopyDecision
	if setting != nil && p.Mode == "new" {
		var tracked map[string]string
		if p.Base != "unknown" {
			tracked, err = treeEntries(g, p.Base)
			if err != nil {
				return p, err
			}
		}
		decisions = planCopies(filesystem.NewStandardFileSystem(), root, setting.CopyFiles, tracked)
		p.Rules = make([]PreviewRule, len(setting.CopyFiles))
		for i := range p.Rules {
			p.Rules[i] = PreviewRule{Rule: i + 1, Paths: map[string]int{}}
		}
		for _, d := range decisions {
			r := &p.Rules[d.Rule-1]
			if d.Path == "" {
				r.Reason = d.Reason
			} else {
				r.Matches++
				r.Paths[d.Reason]++
			}
			if d.Action == "copy" {
				p.Copies++
			}
		}
	}
	if setting != nil && (p.Mode == "new" || setting.SetupUnreviewedCheckouts) {
		data := buildSetupTemplateData(m.git, opts.Branch, p.Destination)
		commands := setting.SetupCommands
		if p.Mode != "new" {
			var unsafe, laterLine int
			commands, unsafe, laterLine = branchSafeCommands(commands, data)
			if unsafe > 0 {
				p.Skipped = append(p.Skipped, PreviewSkip{"setup_commands", "unsafe_branch"})
			}
			if laterLine > 0 {
				p.Skipped = append(p.Skipped, PreviewSkip{"setup_commands", "value_after_first_line"})
			}
		}
		run, failed := renderedSetup(commands, data)
		p.SetupCommands = len(run)
		p.SetupTemplateErrors = len(failed)
	} else if p.Mode != "new" {
		p.Skipped = append(p.Skipped, PreviewSkip{"setup_commands", "unreviewed"})
	}
	if explain != "" {
		d := CopyDecision{Path: explain, Action: "skip", Reason: CopyReasonNoRule}
		if explain == "." || !filepath.IsLocal(explain) || path.Clean(explain) != explain || strings.Contains(explain, "\\") {
			d.Action, d.Reason = "blocked", CopyReasonEscapesRepository
		} else if p.Mode != "new" {
			d.Reason = CopyReasonUnreviewed
		} else {
			for _, candidate := range decisions {
				if candidate.Path == explain {
					d = candidate
					break
				}
			}
		}
		p.Explanation = &d
	}
	return p, nil
}
