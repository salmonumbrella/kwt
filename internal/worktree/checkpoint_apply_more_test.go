package worktree

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
)

// isolateApplyGit keeps the developer's Git configuration out of merges.
func isolateApplyGit(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "global"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func applyFixture(t *testing.T) (*TestRepository, *Checkpoint) {
	t.Helper()
	isolateApplyGit(t)
	repo, dir := checkpointFixture(t)
	f := filepath.Join(repo.Path, "README.md")
	require.NoError(t, os.WriteFile(f, []byte("one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "pkg.lock"), []byte("v1\n"), 0600))
	require.NoError(t, repo.run("add", "README.md", "pkg.lock"))
	require.NoError(t, repo.run("commit", "-m", "base"))
	require.NoError(t, os.WriteFile(f, []byte("ONE\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"), 0600))
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "edit", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(f, []byte("one\ntwo\nthree\nfour\nfive\nsix\nseven\nEIGHT\n"), 0600))
	require.NoError(t, repo.run("commit", "-am", "target"))
	return repo, cp
}

func TestCheckpointApplyLinkedHead(t *testing.T) {
	requireApplyGit(t)
	repo, cp := applyFixture(t)
	linked := filepath.Join(t.TempDir(), "linked")
	require.NoError(t, repo.run("worktree", "add", "-b", "linked", linked))
	g := git.NewCapture(t.Context(), linked)
	_, err := g.RunCommand("commit", "--allow-empty", "-m", "linked target")
	require.NoError(t, err)
	target, err := g.RunCommand("rev-parse", "HEAD")
	require.NoError(t, err)
	p, err := PreviewApply(t.Context(), linked, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", p.Status, p.Message)
	require.Equal(t, strings.TrimSpace(target), p.Target)
}

func TestCheckpointApplySHA256(t *testing.T) {
	requireApplyGit(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("KWT_HOME", t.TempDir())
	root := t.TempDir()
	g := git.NewOffline(t.Context(), root, nil)
	if _, err := g.RunCommand("init", "--object-format=sha256", "-b", "main"); err != nil {
		t.Skip("Git lacks SHA-256 repository support")
	}
	for _, args := range [][]string{{"config", "user.name", "Fixture"}, {"config", "user.email", "fixture@example.invalid"}} {
		_, err := g.RunCommand(args...)
		require.NoError(t, err)
	}
	f := filepath.Join(root, "file")
	require.NoError(t, os.WriteFile(f, []byte("base\n"), 0600))
	_, err := g.RunCommand("add", "file")
	require.NoError(t, err)
	_, err = g.RunCommand("commit", "-m", "base")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(f, []byte("edit\n"), 0600))
	dir := t.TempDir()
	saved, err := SaveCheckpoint(t.Context(), root, dir, "sha", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	p, err := PreviewApply(t.Context(), root, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", p.Status, p.Message)
	require.Len(t, p.Target, 64)
	require.Len(t, p.Tree, 64)
	require.Len(t, p.Result, 64)
	_, delta, err := p.Fork()
	require.NoError(t, err)
	require.NotNil(t, delta)
}

func TestCheckpointApplyCancellationDuringGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper")
	}
	requireApplyGit(t)
	for _, tc := range []struct {
		name, operation string
		count           int
	}{{"version", "version", 1}, {"validation", "read-tree", 1}, {"fork validation", "read-tree", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			repo, cp := applyFixture(t)
			real, err := exec.LookPath("git")
			require.NoError(t, err)
			dir := t.TempDir()
			marker := filepath.Join(dir, "blocked")
			count := filepath.Join(dir, "count")
			script := fmt.Sprintf(`#!/bin/sh
matched=no
for arg in "$@"; do if [ "$arg" = '%s' ]; then matched=yes; break; fi; done
if [ "$matched" = yes ]; then
 n=0; if [ -f '%s' ]; then read n < '%s'; fi
 n=$((n+1)); printf '%%s\n' "$n" > '%s'
 if [ "$n" = '%d' ]; then : > '%s'; exec sleep 60; fi
fi
exec '%s' "$@"
`, tc.operation, count, count, count, tc.count, marker, real)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700))
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			type outcome struct {
				preview *ApplyPreview
				err     error
			}
			result := make(chan outcome, 1)
			go func() { p, err := PreviewApply(ctx, repo.Path, cp, "HEAD"); result <- outcome{p, err} }()
			// The stub sleeps after creating the marker; the go test timeout guards a hang.
			for {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				select {
				case got := <-result:
					t.Fatalf("preview exited before blocking: %+v, %v", got.preview, got.err)
				case <-time.After(20 * time.Millisecond):
				}
			}
			cancel()
			got := <-result
			require.Nil(t, got.preview)
			require.ErrorIs(t, got.err, context.Canceled)
		})
	}
}

func TestCheckpointApplyPartialCloneDoesNotFetch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local file URL fixture")
	}
	requireApplyGit(t)
	for _, missing := range []string{"base", "target", "attributes"} {
		t.Run(missing, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", home)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			repo, dir := checkpointFixture(t)
			remote := filepath.Join(t.TempDir(), "remote.git")
			remoteURL := "file://" + filepath.ToSlash(remote)
			require.NoError(t, repo.run("remote", "set-url", "origin", "https://example.invalid/org/app.git"))
			file := filepath.Join(repo.Path, "README.md")
			attr := filepath.Join(repo.Path, ".gitattributes")
			require.NoError(t, os.WriteFile(file, []byte("base\n2\n3\n4\n5\n6\n7\nlast\n"), 0600))
			require.NoError(t, os.WriteFile(attr, []byte("# base\n"), 0600))
			require.NoError(t, repo.run("add", "README.md", ".gitattributes"))
			require.NoError(t, repo.run("commit", "-m", "base"))
			g := git.NewCapture(t.Context(), repo.Path)
			baseBlob, err := g.RunCommand("rev-parse", "HEAD:README.md")
			require.NoError(t, err)
			baseAttr, err := g.RunCommand("rev-parse", "HEAD:.gitattributes")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(file, []byte("saved\n2\n3\n4\n5\n6\n7\nlast\n"), 0600))
			saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "edit", nil)
			require.NoError(t, err)
			cp, err := OpenCheckpoint(dir, saved.ID)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(file, []byte("base\n2\n3\n4\n5\n6\n7\ntarget\n"), 0600))
			require.NoError(t, os.WriteFile(attr, []byte("# target\n"), 0600))
			require.NoError(t, repo.run("commit", "-am", "target"))
			targetBlob, err := g.RunCommand("rev-parse", "HEAD:README.md")
			require.NoError(t, err)
			targetAttr, err := g.RunCommand("rev-parse", "HEAD:.gitattributes")
			require.NoError(t, err)
			run := func(cwd string, args ...string) string {
				t.Helper()
				c := exec.CommandContext(t.Context(), "git", args...)
				c.Dir = cwd
				c.Env = append(os.Environ(), "GIT_ALLOW_PROTOCOL=file")
				out, err := c.CombinedOutput()
				require.NoError(t, err, "git %v: %s", args, out)
				return string(out)
			}
			run(repo.Path, "clone", "--bare", repo.Path, remote)
			run(remote, "config", "uploadpack.allowFilter", "true")
			clone := filepath.Join(t.TempDir(), "clone")
			run(repo.Path, "clone", "--filter=blob:none", "--no-checkout", remoteURL, clone)
			run(clone, "remote", "set-url", "origin", "https://example.invalid/org/app.git")
			run(clone, "config", "url."+remoteURL+".insteadOf", "https://example.invalid/org/app.git")
			// Fetch only the objects needed before the stage under test.
			for _, entry := range []struct{ name, oid string }{{"base", baseBlob}, {"base-attr", baseAttr}, {"target", targetBlob}, {"attributes", targetAttr}} {
				if entry.name == missing {
					continue
				}
				run(clone, "cat-file", "-p", strings.TrimSpace(entry.oid))
			}
			// insteadOf would change the project identity that origin supplies. A
			// second promisor stays reachable, so only kwt's environment prevents a
			// lazy fetch.
			run(clone, "config", "--unset", "url."+remoteURL+".insteadOf")
			run(clone, "remote", "add", "lazy", remoteURL)
			run(clone, "config", "remote.lazy.promisor", "true")
			missingOID := map[string]string{"base": baseBlob, "target": targetBlob, "attributes": targetAttr}[missing]
			_, err = git.NewCapture(t.Context(), clone).RunCommand("--no-lazy-fetch", "cat-file", "-e", strings.TrimSpace(missingOID))
			require.Error(t, err, "the intended object must be missing before the preview")
			before := checkpointObjectInventory(t, clone)
			p, err := PreviewApply(t.Context(), clone, cp, "HEAD")
			require.NoError(t, err)
			require.Equal(t, "unable", p.Status, "%s", p.Message)
			if missing == "base" {
				require.Equal(t, "checkpoint_unusable", p.Reason)
			} else {
				require.Equal(t, "merge_failed", p.Reason, "%s", p.Message)
			}
			require.Equal(t, before, checkpointObjectInventory(t, clone))
		})
	}
}

func TestCheckpointApplyPrivateMergeIgnoresDrivers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper")
	}
	requireApplyGit(t)
	for _, source := range []string{"repository", "global", "system", "count", "parameters"} {
		t.Run(source, func(t *testing.T) {
			repo, cp := applyFixture(t)
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte("TARGET\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".gitattributes"), []byte("README.md merge=union\n"), 0600))
			require.NoError(t, repo.run("add", "README.md", ".gitattributes"))
			require.NoError(t, repo.run("commit", "-m", "conflicting target"))
			scratch := t.TempDir()
			sentinel := filepath.Join(scratch, "sentinel")
			driver := "touch '" + sentinel + "'; cp %B %A"
			switch source {
			case "repository":
				require.NoError(t, repo.run("config", "merge.union.driver", driver))
			case "global", "system":
				name := filepath.Join(scratch, "config")
				require.NoError(t, os.WriteFile(name, []byte("[merge \"union\"]\n driver = "+driver+"\n"), 0600))
				if source == "global" {
					t.Setenv("GIT_CONFIG_GLOBAL", name)
				} else {
					t.Setenv("GIT_CONFIG_SYSTEM", name)
					t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
				}
			case "count":
				t.Setenv("GIT_CONFIG_COUNT", "1")
				t.Setenv("GIT_CONFIG_KEY_0", "merge.union.driver")
				t.Setenv("GIT_CONFIG_VALUE_0", driver)
			case "parameters":
				t.Setenv("GIT_CONFIG_PARAMETERS", "'merge.union.driver="+strings.ReplaceAll(driver, "'", "'\\''")+"'")
			}
			g := git.NewCapture(t.Context(), repo.Path)
			indexEnv := map[string]string{"GIT_INDEX_FILE": filepath.Join(scratch, "index")}
			_, err := g.RunBytesWithEnvironment(indexEnv, "read-tree", cp.Base)
			require.NoError(t, err)
			require.NoError(t, cp.apply(g, indexEnv, "--cached"))
			tree, err := g.RunBytesWithEnvironment(indexEnv, "write-tree")
			require.NoError(t, err)
			commit, err := g.RunCommand("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit-tree", strings.TrimSpace(string(tree)), "-p", cp.Base, "-m", "saved")
			require.NoError(t, err)
			_, err = git.NewWithContext(t.Context(), repo.Path).RunCommand("--attr-source=HEAD", "merge-tree", "--write-tree", "--merge-base="+cp.Base, "HEAD", strings.TrimSpace(commit))
			require.NoError(t, err)
			require.FileExists(t, sentinel, "the configured driver must run in the real repository")
			require.NoError(t, os.Remove(sentinel))
			real, err := exec.LookPath("git")
			require.NoError(t, err)
			wrapper := filepath.Join(scratch, "git")
			// Bypass only the refusal to exercise isolation at the private merge itself.
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = config ] && [ \"$2\" = -z ]; then exit 1; fi\nexec '%s' \"$@\"\n", real)
			require.NoError(t, os.WriteFile(wrapper, []byte(script), 0700))
			t.Setenv("PATH", scratch+string(os.PathListSeparator)+os.Getenv("PATH"))
			p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
			require.NoError(t, err)
			require.Equal(t, "clean", p.Status, p.Message) // built-in union, without the configured program
			require.NoFileExists(t, sentinel)
		})
	}
}

func TestCheckpointApplyRejectsMergeDrivers(t *testing.T) {
	requireApplyGit(t)
	for _, tc := range []struct{ key, value string }{{"merge.ours.driver", "false"}, {"merge.union.driver", "false"}, {"merge.union.name", "false"}, {"merge.x.recursive", "false"}, {"merge.renormalize", "false"}, {"merge.renormalize", "true"}} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			repo, cp := applyFixture(t)
			require.NoError(t, repo.run("config", tc.key, tc.value))
			p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
			require.NoError(t, err)
			require.Equal(t, "unable", p.Status)
			require.Equal(t, "unsupported_merge_config", p.Reason)
			require.Contains(t, p.Message, strings.ToLower(tc.key))
		})
	}
}

// Only merge.directoryRenames changes a preview on every supported Git. Git
// 2.45's merge-ort always detects renames and always diffs with histogram, so
// merge.renames and diff.algorithm show no difference there, and
// merge.conflictStyle changes only conflict markers, which a preview omits.
func TestCheckpointApplyMergeSettingsMatchGit(t *testing.T) {
	requireApplyGit(t)
	isolateApplyGit(t)
	repo, dir := checkpointFixture(t)
	require.NoError(t, repo.run("checkout", "--", "README.md"))
	require.NoError(t, os.Mkdir(filepath.Join(repo.Path, "z"), 0755))
	for _, name := range []string{"b", "c"} {
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "z", name), []byte(name+"\n"), 0644))
	}
	require.NoError(t, repo.run("add", "z"))
	require.NoError(t, repo.run("commit", "-m", "base"))
	// The saved edits add a file to the directory that the target renames.
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "z", "d"), []byte("d\n"), 0644))
	require.NoError(t, repo.run("add", "z/d"))
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "edit", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.NoError(t, repo.run("reset", "--hard"))
	require.NoError(t, repo.run("mv", "z", "y"))
	require.NoError(t, repo.run("commit", "-m", "rename directory"))
	// Git's default, "conflict", would report the moved addition.
	require.NoError(t, repo.run("config", "merge.directoryRenames", "true"))
	g := git.NewCapture(t.Context(), repo.Path)
	// Reconstruct the saved tree in this disposable repository as Git's oracle.
	env := map[string]string{"GIT_INDEX_FILE": filepath.Join(t.TempDir(), "index")}
	_, err = g.RunBytesWithEnvironment(env, "read-tree", cp.Base)
	require.NoError(t, err)
	require.NoError(t, cp.apply(g, env, "--cached"))
	tree, err := g.RunBytesWithEnvironment(env, "write-tree")
	require.NoError(t, err)
	oracle, err := g.RunCommand("merge-tree", "--write-tree", "--merge-base="+cp.Base, "HEAD", strings.TrimSpace(string(tree)))
	require.NoError(t, err)
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", p.Status, "%s", p.Message)
	require.Equal(t, strings.TrimSpace(oracle), p.Result)
}

func TestCheckpointApplyInvalidMergeSettings(t *testing.T) {
	requireApplyGit(t)
	for _, tc := range []struct {
		key, value string
		valueless  bool
	}{{"diff.algorithm", "not-an-algorithm", false}, {"merge.renames", "", true}} {
		t.Run(tc.key, func(t *testing.T) {
			repo, cp := applyFixture(t)
			if tc.valueless {
				f, err := os.OpenFile(filepath.Join(repo.Path, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0600)
				require.NoError(t, err)
				_, err = f.WriteString("\n[merge]\n renames\n")
				require.NoError(t, err)
				require.NoError(t, f.Close())
			} else {
				require.NoError(t, repo.run("config", tc.key, tc.value))
			}
			p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
			require.NoError(t, err)
			require.Equal(t, "unable", p.Status, "%s", p.Message)
			require.Equal(t, "merge_failed", p.Reason)
		})
	}
}

func TestCheckpointApplyAttributePolicies(t *testing.T) {
	requireApplyGit(t)
	cases := []struct{ name, attrs, source, reason string }{
		{"global", "README.md merge=union\n", "global", "unsupported_merge_attributes"},
		{"macro", "[attr]custom merge=union\nREADME.md custom\n", "info", "unsupported_merge_attributes"},
		{"untouched", "other merge=union\n", "info", ""},
		{"named", "README.md merge=ours\n", "target", "unsupported_merge_attributes"},
		{"target-only driver", "*.lock merge=ours\n", "modify", ""},
		{"target rename into driver", "*.lock merge=ours\n", "rename", "unsupported_merge_attributes"},
		{"set", "README.md merge\n", "target", ""},
		{"unset", "README.md -merge\n", "target", ""},
		{"text", "README.md merge=text\n", "target", ""},
		{"binary", "README.md merge=binary\n", "target", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, cp := applyFixture(t)
			want := "README.md"
			switch tc.source {
			case "target", "modify", "rename":
				require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".gitattributes"), []byte(tc.attrs), 0600))
				require.NoError(t, repo.run("add", ".gitattributes"))
				require.NoError(t, repo.run("commit", "-m", "attributes"))
				switch tc.source {
				case "modify":
					require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "pkg.lock"), []byte("v2\n"), 0600))
					require.NoError(t, repo.run("commit", "-am", "bump lock"))
				case "rename":
					want = "moved.lock"
					require.NoError(t, repo.run("mv", "README.md", want))
					require.NoError(t, repo.run("commit", "-m", "rename"))
				}
			case "info":
				require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".git", "info", "attributes"), []byte(tc.attrs), 0600))
			case "global":
				path := filepath.Join(t.TempDir(), "attributes")
				require.NoError(t, os.WriteFile(path, []byte(tc.attrs), 0600))
				require.NoError(t, repo.run("config", "core.attributesFile", path))
			}
			p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
			require.NoError(t, err)
			if tc.reason != "" {
				require.Equal(t, "unable", p.Status, p.Message)
				require.Equal(t, tc.reason, p.Reason)
				require.Contains(t, p.Message, want)
			} else {
				require.NotEqual(t, "unable", p.Status, p.Message)
			}
		})
	}
}

func TestCheckpointApplyNonUTF8Conflict(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("filesystem does not support non-UTF-8 filenames")
	}
	requireApplyGit(t)
	repo, dir := checkpointFixture(t)
	require.NoError(t, repo.run("checkout", "--", "README.md"))
	name := "conflict-" + string([]byte{0xff})
	file := filepath.Join(repo.Path, name)
	require.NoError(t, os.WriteFile(file, []byte("base\n"), 0600))
	require.NoError(t, repo.run("add", "--", name))
	require.NoError(t, repo.run("commit", "-m", "base"))
	require.NoError(t, os.WriteFile(file, []byte("saved\n"), 0600))
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "edit", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte("target\n"), 0600))
	require.NoError(t, repo.run("commit", "-am", "target"))
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "conflicted", p.Status)
	require.Equal(t, []string{`"conflict-\xff"`}, p.Conflicts)
	require.Equal(t, "go-quoted", p.ConflictPathEncoding)
}

func TestCheckpointApplyConflictPathEncoding(t *testing.T) {
	paths, encoding, err := parseConflictPaths([][]byte{[]byte("plain"), {'x', 0xff}, []byte(`"x\xff"`), {'x', 0xff}})
	require.NoError(t, err)
	require.Equal(t, "go-quoted", encoding)
	require.Equal(t, []string{`"\"x\\xff\""`, `"plain"`, `"x\xff"`}, paths)
	paths, encoding, err = parseConflictPaths([][]byte{[]byte("plain")})
	require.NoError(t, err)
	require.Equal(t, []string{"plain"}, paths)
	require.Empty(t, encoding)
}

func TestCheckpointApplyMergeMessageRecords(t *testing.T) {
	records := [][]byte{[]byte("2"), []byte("old"), []byte("new"), []byte("CONFLICT (rename)"), []byte("rename message\n"), []byte("0"), []byte("notice"), {'b', 0xff, 0x1b}}
	message, err := parseMergeMessages(records)
	require.NoError(t, err)
	require.Equal(t, "rename message\n\"b\\xff\\x1b\"", message)
	for _, bad := range [][][]byte{{[]byte("2"), []byte("only-one")}, {[]byte("-1")}, {[]byte("not-a-count")}} {
		_, err := parseMergeMessages(bad)
		require.Error(t, err)
	}
}

func TestCheckpointApplyDirectorySplitConflictMessage(t *testing.T) {
	requireApplyGit(t)
	isolateApplyGit(t)
	repo, dir := checkpointFixture(t)
	require.NoError(t, repo.run("checkout", "--", "README.md"))
	require.NoError(t, os.Mkdir(filepath.Join(repo.Path, "z"), 0755))
	for _, name := range []string{"b", "c"} {
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "z", name), []byte(name+"\n"), 0644))
	}
	require.NoError(t, repo.run("add", "z"))
	require.NoError(t, repo.run("commit", "-m", "base"))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "z", "d"), []byte("d\n"), 0644))
	require.NoError(t, repo.run("add", "-N", "z/d"))
	saved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "edit", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, saved.ID)
	require.NoError(t, err)
	require.NoError(t, repo.run("checkout", "-b", "saved-side"))
	require.NoError(t, repo.run("add", "z/d"))
	require.NoError(t, repo.run("commit", "-m", "saved"))
	require.NoError(t, repo.run("checkout", "-"))
	for _, name := range []string{"y", "w"} {
		require.NoError(t, os.Mkdir(filepath.Join(repo.Path, name), 0755))
	}
	require.NoError(t, repo.run("mv", "z/b", "y/b"))
	require.NoError(t, repo.run("mv", "z/c", "w/c"))
	require.NoError(t, repo.run("commit", "-m", "split"))
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "conflicted", p.Status, p.Message)
	require.Empty(t, p.Conflicts)
	require.Contains(t, p.Message, "directory rename split")
	require.Contains(t, p.Message, "rename z to")
}

func TestCheckpointApplyChecksNestedLiteralAttributesAcrossChunks(t *testing.T) {
	requireApplyGit(t)
	repo, _ := checkpointFixture(t)
	dir := filepath.Join(repo.Path, "z[brackets]", "nested")
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.txt merge=union\n"), 0644))
	require.NoError(t, repo.run("add", "--", "."))
	require.NoError(t, repo.run("commit", "-m", "nested attributes"))
	g := git.NewCapture(t.Context(), repo.Path)
	oid, err := g.RunCommand("rev-parse", "HEAD:z[brackets]/nested/.gitattributes")
	require.NoError(t, err)
	oid = strings.TrimSpace(oid)
	paths := make([]string, 0, 201)
	for i := 0; i < 200; i++ {
		paths = append(paths, fmt.Sprintf("a%03d/file.txt", i))
	}
	paths = append(paths, "z[brackets]/nested/file.txt")
	require.NoError(t, checkLocalMergeAttributes(t.Context(), g, nil, "HEAD", paths))
	require.NoError(t, os.Remove(filepath.Join(repo.Path, ".git", "objects", oid[:2], oid[2:])))
	err = checkLocalMergeAttributes(t.Context(), g, nil, "HEAD", paths)
	require.ErrorContains(t, err, "target merge attributes are not available locally")
}

func TestCheckpointApplyRejectsUnforkableMerge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("colon is not a valid Windows filename")
	}
	requireApplyGit(t)
	repo, cp := applyFixture(t)
	require.NoError(t, repo.run("mv", "README.md", "renamed:invalid"))
	require.NoError(t, repo.run("commit", "-m", "rename"))
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "unable", p.Status, p.Message)
	require.Equal(t, "merge_failed", p.Reason)
	require.Contains(t, p.Message, "invalid handoff path")
	_, _, err = p.Fork()
	require.Error(t, err)
}
