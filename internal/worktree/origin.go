package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kwt/internal/git"
	shared "go.kenn.io/kwt/worktree"
)

const localOriginMarker = "kwt-local-origin"

// SourceLocal only recognizes a structural primary checkout or an identity-bound
// marker. Absence of an unreviewed registry entry is never evidence of origin.
func SourceLocal(ctx context.Context, root string) (bool, string) {
	return sourceLocal(ctx, root, nil)
}

// SourceLocalAtGeneration binds a linked source to the generation observed by the caller.
func SourceLocalAtGeneration(ctx context.Context, root, generation string) (bool, string) {
	return sourceLocal(ctx, root, &generation)
}

func sourceLocal(ctx context.Context, root string, observed *string) (bool, string) {
	g := git.NewOffline(ctx, root, nil)
	top, err := g.GetRepositoryPath()
	if err != nil {
		return false, "cannot identify source checkout"
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return false, "cannot inspect source checkout"
	}
	topInfo, err := os.Stat(top)
	if err != nil || !os.SameFile(rootInfo, topInfo) {
		return false, "source is not the checkout root"
	}
	bare, e1 := g.RunCommand("rev-parse", "--is-bare-repository")
	admin, e2 := g.RunCommand("rev-parse", "--absolute-git-dir")
	common, e3 := g.RunCommand("rev-parse", "--git-common-dir")
	gitInfo, e4 := os.Lstat(filepath.Join(root, ".git"))
	commonPath := strings.TrimSpace(common)
	if !filepath.IsAbs(commonPath) {
		commonPath = filepath.Join(root, commonPath)
	}
	adminInfo, e5 := os.Stat(strings.TrimSpace(admin))
	commonInfo, e6 := os.Stat(commonPath)
	if e1 == nil && strings.TrimSpace(bare) == "false" && e2 == nil && e3 == nil && e4 == nil && gitInfo.IsDir() && e5 == nil && e6 == nil && os.SameFile(adminInfo, commonInfo) {
		return true, ""
	}
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return false, "cannot inspect source identity"
	}
	generation, err := repo.ReadIdentity(ctx, root, "kwt-generation")
	if err == nil && (observed == nil || generation == *observed) && LocalOrigin(ctx, repo, root, generation) {
		return true, ""
	}
	return false, "source lacks local creation provenance"
}

func LocalOrigin(ctx context.Context, repo *shared.Repository, path, generation string) bool {
	if shared.ValidateWorktreeGeneration(generation) != nil {
		return false
	}
	match := false
	err := repo.WithLock(ctx, func(scope *shared.Scope) error {
		current, err := scope.ReadIdentity(ctx, path, "kwt-generation")
		if err != nil || current != generation {
			return err
		}
		origin, err := scope.ReadIdentity(ctx, path, localOriginMarker)
		match = err == nil && origin == generation
		return err
	})
	return err == nil && match
}

func markLocalOrigin(ctx context.Context, repo *shared.Repository, path, generation string) error {
	return repo.WithIdentity(ctx, path, shared.IdentityPolicy{FileName: "kwt-generation", Value: generation}, func(scope *shared.Scope) error {
		_, err := scope.EnsureIdentity(ctx, path, shared.IdentityPolicy{FileName: localOriginMarker, Value: generation})
		return err
	})
}

// BaseInDefaultHistory proves ancestry against the same offline default used by add.
func BaseInDefaultHistory(ctx context.Context, root, base string) (bool, string) {
	g := git.NewOffline(ctx, root, nil)
	execution, err := g.WorktreeExecution(nil, nil)
	if err != nil {
		return false, "cannot inspect default history"
	}
	repo, err := git.OpenWorktrees(ctx, execution)
	if err != nil {
		return false, "cannot inspect default history"
	}
	ref, err := localDefaultBase(ctx, repo, execution, true)
	if err != nil {
		return false, "cannot resolve default history"
	}
	if _, err = execution.Runner.Output(ctx, execution.Path, "merge-base", "--is-ancestor", base, ref); err != nil {
		return false, "base is not in the project's default history"
	}
	return true, ""
}
