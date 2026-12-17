package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// Leave room for the SSH route and options on Windows command lines.
const execOnMaxToken = 16 << 10

type execOnRequest struct {
	Version int    `json:"version"`
	Project string `json:"project"`
	Branch  string `json:"branch"`
	// JSON strings would replace invalid UTF-8 in Unix arguments.
	Argv [][]byte `json:"argv"`
}

func (r execOnRequest) validate() error {
	if r.Version != 1 || len(r.Argv) == 0 || len(r.Argv[0]) == 0 {
		return errors.New("invalid remote exec version or command")
	}
	for _, name := range []string{r.Project, r.Branch} {
		if name == "" || !utf8.ValidString(name) || strings.ContainsAny(name, ":\x00") {
			return errors.New("invalid remote project or branch")
		}
	}
	for _, arg := range r.Argv {
		if arg == nil || bytes.IndexByte(arg, 0) >= 0 {
			return errors.New("invalid remote argument")
		}
	}
	return nil
}

func decodeExecOnRequest(token string) (execOnRequest, error) {
	var r execOnRequest
	invalid := errors.New("invalid remote exec request")
	if len(token) > execOnMaxToken {
		return r, invalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || !utf8.Valid(raw) {
		return r, invalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&r) != nil || dec.Decode(new(any)) != io.EOF {
		return r, invalid
	}
	return r, r.validate()
}

func runExecOn(cmd *cobra.Command, args *execArgs) error {
	project, branch, _ := strings.Cut(args.pattern, ":")
	request := execOnRequest{Version: 1, Project: project, Branch: branch}
	for _, arg := range args.commandArgs {
		request.Argv = append(request.Argv, []byte(arg))
	}
	if err := request.validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if base64.RawURLEncoding.EncodedLen(len(raw)) > execOnMaxToken {
		return errors.New("remote exec request exceeds 16 KiB, send large inputs on stdin")
	}
	// Only the fixed helper and a shell-safe word cross the login shell.
	remote := "kwt _exec-on " + base64.RawURLEncoding.EncodeToString(raw)
	return runLeasedSSHCommand(cmd, kwt.SSHTarget{Hostname: args.on}, kwt.SSHHostKeyPolicyStrict, "", true, false, "exec --on", []string{remote})
}

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use: "_exec-on TOKEN", Hidden: true, DisableFlagParsing: true, Args: cobra.ExactArgs(1),
		PersistentPreRunE: globalOnlyPreRun, RunE: withGracefulSignals(runExecOnPeer),
	})
}

func runExecOnPeer(cmd *cobra.Command, args []string) error {
	r, err := decodeExecOnRequest(args[0])
	if err != nil {
		return err
	}
	snapshot, err := config.LoadGlobalSnapshot()
	if err != nil {
		return err
	}
	target, err := resolveExecOnTarget(snapshot.Config, r.Project, r.Branch)
	if err != nil {
		return err
	}
	ctx := commandContext(cmd)
	if err := rejectProtectedWorkspaceOpen(ctx, target.entry.Path, target.entry.Generation); err != nil {
		return err
	}
	var argv []string
	for _, arg := range r.Argv {
		argv = append(argv, string(arg))
	}
	var child *exec.Cmd
	err = target.start(ctx, func(dir string) error {
		child = exec.CommandContext(ctx, argv[0], argv[1:]...)
		child.Dir = dir
		child.Env = updateEnvVar(credentials.StripEnvironment(git.WithoutRepositoryBindings(os.Environ()), target.protected), "PWD", dir)
		child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
		return child.Start()
	})
	if err == nil {
		err = child.Wait()
	}
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) {
		cmd.Root().SilenceErrors = true
	}
	return err
}

type execOnTarget struct {
	main      string
	reg       *registry.Registry
	entry     registry.WorktreeEntry
	protected []string
}

func resolveExecOnTarget(cfg *models.Config, project, branch string) (*execOnTarget, error) {
	var match *models.Project
	for i := range cfg.Projects {
		if cfg.Projects[i].Name == project {
			if match != nil {
				return nil, errors.New("ambiguous registered project name")
			}
			match = &cfg.Projects[i]
		}
	}
	if match == nil || !filepath.IsAbs(match.Path) {
		return nil, errors.New("missing registered project or path on host, register it with kwt projects add <path>")
	}
	id, ok := repositoryurl.CanonicalRepositoryIdentity(match.Repository)
	if !ok {
		return nil, errors.New("missing project repository identity on host, register it with kwt projects add <path>")
	}
	reg, err := registry.New()
	if err != nil {
		return nil, err
	}
	var found *registry.WorktreeEntry
	for _, entry := range reg.ListByRepository(id) {
		if entry.Branch == branch {
			if found != nil {
				return nil, errors.New("ambiguous worktree registry entries for project and branch")
			}
			found = entry
		}
	}
	const record = "kwt add --expires <duration> <branch> records these fields only for new checkouts; kwt open cannot backfill existing entries"
	switch {
	case found == nil:
		return nil, errors.New("missing matching repository and branch in the worktree registry, " + record)
	case !filepath.IsAbs(found.Path):
		return nil, errors.New("missing absolute registry path, " + record)
	case found.Generation == "":
		return nil, errors.New("missing registry generation, " + record)
	case found.CreationToken != "":
		return nil, errors.New("remote worktree creation is provisional")
	case found.IsExpired():
		return nil, errors.New("remote worktree registration has expired; " + record)
	case found.UnreviewedRemoteSource:
		return nil, errors.New("unreviewed remote checkout, inspect it on the host before using kwt open to acknowledge it")
	}
	return &execOnTarget{main: match.Path, reg: reg, entry: *found, protected: credentials.ProtectedNames(cfg)}, nil
}

func (t *execOnTarget) start(ctx context.Context, start func(string) error) error {
	g := git.NewForInventory(ctx, t.main, t.protected)
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return err
	}
	identity := shared.IdentityPolicy{FileName: "kwt-generation", Value: t.entry.Generation}
	return repo.WithIdentity(ctx, t.entry.Path, identity, func(s *shared.Scope) error {
		matches, err := t.reg.EntryMatches(t.entry.Path, &t.entry)
		if err != nil {
			return err
		}
		if !matches {
			return errors.New("worktree registry entry changed before remote exec")
		}
		// EntryMatches refreshes the registry snapshot before this selection.
		count := 0
		for _, entry := range t.reg.ListByRepository(t.entry.Repository) {
			if entry.Branch == t.entry.Branch {
				count++
			}
		}
		if count != 1 {
			return errors.New("ambiguous worktree registry entries for project and branch")
		}
		ref, err := s.RunGit(ctx, t.entry.Path, "symbolic-ref", "--quiet", "HEAD")
		if err != nil || strings.TrimSpace(string(ref)) != "refs/heads/"+t.entry.Branch {
			return fmt.Errorf("worktree is no longer on branch %q", t.entry.Branch)
		}
		if t.entry.IsExpired() {
			return errors.New("remote worktree registration has expired; kwt add --expires <duration> records only new checkouts, and kwt open cannot backfill existing entries")
		}
		return start(t.entry.Path)
	})
}
