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
	"syscall"
	"unicode/utf8"

	"github.com/spf13/cobra"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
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
	target, err := resolveExecOnTarget(snapshot, r.Project, r.Branch)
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
	if child != nil && child.Process != nil {
		waitErr := child.Wait()
		if err != nil {
			if waitErr != nil {
				// A guard failure must remain a normal command failure, even if the child failed.
				err = errors.Join(err, fmt.Errorf("child process: %v", waitErr))
			}
			return err
		}
		err = waitErr
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			err = &signalExitError{code: 128 + int(status.Signal()), cause: err}
		}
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

func resolveExecOnTarget(snapshot *config.GlobalSnapshot, project, branch string) (*execOnTarget, error) {
	var match *models.Project
	var persistedPath string
	for i := range snapshot.Projects {
		if snapshot.Projects[i].Effective.Name == project {
			if match != nil {
				return nil, errors.New("ambiguous registered project name")
			}
			match = &snapshot.Projects[i].Effective
			persistedPath = snapshot.Projects[i].Persisted.Path
		}
	}
	if match == nil {
		return nil, errors.New("missing registered project on host, register it with kwt projects add <path>")
	}
	if !filepath.IsAbs(persistedPath) || !filepath.IsAbs(match.Path) {
		return nil, errors.New("project path must be absolute on host; register it with kwt projects add <path>")
	}
	id, ok := repositoryurl.CanonicalRepositoryIdentity(match.Repository)
	if !ok {
		return nil, errors.New("missing canonical project repository identity on host. Add a network remote to the repository, then run kwt projects add <path>. Create a new checkout with kwt add --expires <duration> <branch>")
	}
	reg, err := registry.New()
	if err != nil {
		return nil, err
	}
	found, err := selectExecOnEntry(reg, id, branch)
	if err != nil {
		return nil, err
	}
	const record = "a canonical network origin is required. kwt add --expires <duration> <branch> records its identity and these fields for new checkouts. kwt open cannot backfill existing entries"
	switch {
	case found == nil:
		return nil, errors.New("missing matching repository and branch in the worktree registry, " + record)
	case !filepath.IsAbs(found.Path):
		return nil, errors.New("worktree path in the registry must be absolute; " + record)
	case found.Generation == "":
		return nil, errors.New("missing registry generation, " + record)
	case found.CreationToken != "":
		return nil, errors.New("remote worktree creation is provisional")
	case found.IsExpired():
		return nil, errors.New("remote worktree registration has expired; " + record)
	case found.UnreviewedRemoteSource:
		return nil, errors.New("unreviewed remote checkout, inspect it on the host before using kwt open to acknowledge it")
	}
	return &execOnTarget{main: match.Path, reg: reg, entry: *found, protected: credentials.ProtectedNames(snapshot.Config)}, nil
}

func selectExecOnEntry(reg *registry.Registry, repository, branch string) (*registry.WorktreeEntry, error) {
	repository, _ = repositoryurl.CanonicalRepositoryIdentity(repository)
	found, paths := execOnMatches(reg, repository, branch)
	if len(paths) > 1 {
		return nil, fmt.Errorf("ambiguous worktree registry entries for project and branch: %s. Inspect kwt doctor and reconcile stale registry entries", strings.Join(paths, ", "))
	}
	return found, nil
}

func execOnMatches(reg *registry.Registry, repository, branch string) (*registry.WorktreeEntry, []string) {
	var found *registry.WorktreeEntry
	var paths []string
	for _, entry := range reg.List() {
		id, ok := repositoryurl.CanonicalRepositoryIdentity(entry.Repository)
		if ok && lifecycle.EqualProjectIdentity(id, repository) && entry.Branch == branch {
			found = entry
			paths = append(paths, fmt.Sprintf("%q", entry.Path))
		}
	}
	return found, paths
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
		if _, err := selectExecOnEntry(t.reg, t.entry.Repository, t.entry.Branch); err != nil {
			return err
		}
		ref, err := s.RunGit(ctx, t.entry.Path, "symbolic-ref", "--quiet", "HEAD")
		if err != nil || strings.TrimSpace(string(ref)) != "refs/heads/"+t.entry.Branch {
			return fmt.Errorf("worktree is no longer on branch %q", t.entry.Branch)
		}
		if t.entry.IsExpired() {
			return errors.New("remote worktree registration has expired. A canonical network origin is required. kwt add --expires <duration> records only new checkouts, and kwt open cannot backfill existing entries")
		}
		return start(t.entry.Path)
	})
}
