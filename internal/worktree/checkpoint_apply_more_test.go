package worktree

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
)

func applyFixture(t *testing.T) (*TestRepository, *Checkpoint) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "global"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo, dir := checkpointFixture(t)
	f := filepath.Join(repo.Path, "README.md")
	require.NoError(t, os.WriteFile(f, []byte("one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"), 0600))
	require.NoError(t, repo.run("add", "README.md"))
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
			if !func() bool {
				deadline := time.After(10 * time.Second)
				for {
					if _, err := os.Stat(marker); err == nil {
						return true
					}
					select {
					case got := <-result:
						t.Errorf("preview exited before blocking: %+v, %v", got.preview, got.err)
						return false
					case <-deadline:
						t.Error("git did not reach the requested command")
						return false
					case <-time.After(20 * time.Millisecond):
					}
				}
			}() {
				return
			}
			cancel()
			select {
			case got := <-result:
				require.Nil(t, got.preview)
				require.ErrorIs(t, got.err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("preview did not stop after cancellation")
			}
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
			run(clone, "config", "--unset", "url."+remoteURL+".insteadOf")
			missingOID := map[string]string{"base": baseBlob, "target": targetBlob, "attributes": targetAttr}[missing]
			_, err = git.NewCapture(t.Context(), clone).RunCommand("cat-file", "-e", strings.TrimSpace(missingOID))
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

func TestCheckpointApplyMergeSettingsMatchGit(t *testing.T) {
	requireApplyGit(t)
	for _, tc := range []struct {
		key, value string
		rename     bool
	}{{"merge.renames", "false", true}, {"merge.directoryRenames", "conflict", true}, {"merge.conflictStyle", "diff3", false}, {"diff.algorithm", "histogram", false}} {
		t.Run(tc.key, func(t *testing.T) {
			repo, cp := applyFixture(t)
			if tc.rename {
				require.NoError(t, repo.run("mv", "README.md", "moved.md"))
				require.NoError(t, repo.run("commit", "-m", "rename"))
			}
			if tc.key == "merge.conflictStyle" {
				require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte("TARGET\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"), 0600))
				require.NoError(t, repo.run("commit", "-am", "conflicting target"))
			}
			require.NoError(t, repo.run("config", tc.key, tc.value))
			g := git.NewCapture(t.Context(), repo.Path)
			// Reconstruct the saved tree in this disposable repository as Git's oracle.
			env := map[string]string{"GIT_INDEX_FILE": filepath.Join(t.TempDir(), "index")}
			_, err := g.RunBytesWithEnvironment(env, "read-tree", cp.Base)
			require.NoError(t, err)
			require.NoError(t, cp.apply(g, env, "--cached"))
			tree, err := g.RunBytesWithEnvironment(env, "write-tree")
			require.NoError(t, err)
			target, err := g.RunCommand("rev-parse", "HEAD")
			require.NoError(t, err)
			args := []string{"merge-tree", "--write-tree", "--no-messages", "--name-only", "-z", "--merge-base=" + cp.Base}
			if tc.key == "diff.algorithm" {
				args = append(args, "-Xdiff-algorithm="+tc.value)
			}
			args = append(args, strings.TrimSpace(target), strings.TrimSpace(string(tree)))
			var raw patchBuffer
			err = g.RunWithStreams(nil, &raw, nil, args...)
			code := 0
			if err != nil {
				code = exitCode(err)
			}
			require.Contains(t, []int{0, 1}, code)
			parts := strings.Split(string(raw.buf.Bytes()), "\x00")
			p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
			require.NoError(t, err)
			want := "clean"
			if code == 1 {
				want = "conflicted"
			}
			require.Equal(t, want, p.Status, "%s", p.Message)
			if p.Status == "clean" {
				require.Equal(t, parts[0], p.Result)
			} else {
				require.Empty(t, p.Result)
			}
			if code == 1 {
				require.Equal(t, parts[1:len(parts)-1], p.Conflicts)
			}
		})
	}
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
		{"set", "README.md merge\n", "target", ""},
		{"unset", "README.md -merge\n", "target", ""},
		{"text", "README.md merge=text\n", "target", ""},
		{"binary", "README.md merge=binary\n", "target", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, cp := applyFixture(t)
			switch tc.source {
			case "target":
				require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".gitattributes"), []byte(tc.attrs), 0600))
				require.NoError(t, repo.run("add", ".gitattributes"))
				require.NoError(t, repo.run("commit", "-m", "attributes"))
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
				require.Contains(t, p.Message, "README.md")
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
	raw, err := json.Marshal(ApplyPreview{Status: "conflicted", Conflicts: paths, ConflictPathEncoding: encoding})
	require.NoError(t, err)
	var decoded ApplyPreview
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, "conflicted", decoded.Status)
	require.Equal(t, "go-quoted", decoded.ConflictPathEncoding)
	name, err := strconv.Unquote(decoded.Conflicts[2])
	require.NoError(t, err)
	require.Equal(t, string([]byte{'x', 0xff}), name)
	paths, encoding, err = parseConflictPaths([][]byte{[]byte("plain")})
	require.NoError(t, err)
	require.Equal(t, []string{"plain"}, paths)
	require.Empty(t, encoding)
}

func TestCheckpointApplyMergeMessageRecords(t *testing.T) {
	records := [][]byte{[]byte("2"), []byte("old"), []byte("new"), []byte("CONFLICT (rename)"), []byte("rename message\n"), []byte("0"), []byte("notice"), []byte{'b', 0xff, 0x1b}}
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
	command := exec.CommandContext(t.Context(), "git", "merge-tree", "--write-tree", "--name-only", "-z", "--merge-base="+cp.Base, "HEAD", "saved-side")
	command.Dir = repo.Path
	raw, mergeErr := command.Output()
	var exit *exec.ExitError
	require.ErrorAs(t, mergeErr, &exit)
	require.Equal(t, 1, exit.ExitCode())
	records := strings.Split(string(raw), "\x00")
	require.GreaterOrEqual(t, len(records), 6)
	require.Empty(t, records[1], "directory split has no conflicted-file entries")
	require.Equal(t, "1", records[2], "Git -z informational record starts with its path count")
	require.Contains(t, records[4], "directory rename")
	require.Contains(t, records[5], "directory rename split")
	t.Logf("Git -z records after tree: %#v", records[1:])
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "conflicted", p.Status, p.Message)
	require.Empty(t, p.Conflicts)
	require.Contains(t, p.Message, "directory rename split")
	require.Contains(t, p.Message, "rename z to")
}

func TestCheckpointApplyAttributesAvoidWholeTreeScan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("git wrapper uses a shell")
	}
	requireApplyGit(t)
	repo, cp := applyFixture(t)
	real, err := exec.LookPath("git")
	require.NoError(t, err)
	dir := t.TempDir()
	// Only reject a recursive ls-tree, not diff-tree -r.
	script := fmt.Sprintf("#!/bin/sh\ntree=; recursive=\nfor arg in \"$@\"; do case \"$arg\" in ls-tree) tree=y;; -r) recursive=y;; esac; done\n[ \"$tree$recursive\" != yy ] || exit 91\nexec '%s' \"$@\"\n", real)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", p.Status, p.Message)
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

func TestCheckpointApplyCaptureEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper")
	}
	requireApplyGit(t)
	repo, cp := applyFixture(t)
	real, err := exec.LookPath("git")
	require.NoError(t, err)
	dir := t.TempDir()
	log := filepath.Join(dir, "env")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = version ]; then printf 'git version 2.45.0\n'; exit 0; fi
case "$1" in --attr-source=*) attr=yes;; *) attr=no;; esac
if [ -n "$GIT_DIR" ] || { [ "$1" = config ] && [ "$2" = -z ]; } || [ "$1" = init ] || [ "$attr" = yes ]; then
 printf '%%s|%%s|%%s|%%s\n' "$1" "${GIT_NO_LAZY_FETCH-unset}" "${GIT_CONFIG_COUNT-unset}" "${GIT_CONFIG_PARAMETERS-unset}" >> '%s'
fi
exec '%s' "$@"
`, log, real)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "test.key")
	t.Setenv("GIT_CONFIG_VALUE_0", "fixture")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'test.other=fixture'")
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	require.Equal(t, "clean", p.Status, p.Message)
	data, err := os.ReadFile(log)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Greater(t, len(lines), 5)
	for _, line := range lines {
		parts := strings.Split(line, "|")
		require.Len(t, parts, 4)
		require.Equal(t, []string{"1", "unset", "unset"}, parts[1:], line)
	}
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

func TestCheckpointApplyDiffAlgorithmMatchesOrdinaryMerge(t *testing.T) {
	requireApplyGit(t)
	version, err := git.NewCapture(t.Context(), "").RunCommand("version")
	require.NoError(t, err)
	t.Logf("using %s", strings.TrimSpace(version))
	repo, dir := checkpointFixture(t)
	base := "int f(int x, int y)\n{\n\tif (x == 0)\n\t{\n\t\treturn y;\n\t}\n\treturn x;\n}\n\nint g(size_t u)\n{\n\twhile (u < 30)\n\t{\n\t\tu++;\n\t}\n\treturn u;\n}\n"
	target := "int g(size_t u)\n{\n\twhile (u < 30)\n\t{\n\t\tu++;\n\t}\n\treturn u;\n}\n\nint h(int x, int y, int z)\n{\n\tif (z == 0)\n\t{\n\t\treturn x;\n\t}\n\treturn y;\n}\n"
	saved := strings.ReplaceAll(strings.ReplaceAll(base, "u < 30", "u > 34"), "u++;", "u--;")
	file := filepath.Join(repo.Path, "README.md")
	require.NoError(t, os.WriteFile(file, []byte(base), 0600))
	require.NoError(t, repo.run("add", "README.md"))
	require.NoError(t, repo.run("commit", "-m", "base"))
	require.NoError(t, os.WriteFile(file, []byte(saved), 0600))
	cpSaved, err := SaveCheckpoint(t.Context(), repo.Path, dir, "edit", nil)
	require.NoError(t, err)
	cp, err := OpenCheckpoint(dir, cpSaved.ID)
	require.NoError(t, err)
	require.NoError(t, repo.run("checkout", "-b", "saved-edits"))
	require.NoError(t, repo.run("commit", "-am", "saved"))
	require.NoError(t, repo.run("checkout", "-"))
	require.NoError(t, os.WriteFile(file, []byte(target), 0600))
	require.NoError(t, repo.run("commit", "-am", "target"))
	require.NoError(t, repo.run("config", "diff.algorithm", "myers"))
	p, err := PreviewApply(t.Context(), repo.Path, cp, "HEAD")
	require.NoError(t, err)
	mergeErr := repo.run("merge", "--no-commit", "--no-ff", "saved-edits")
	t.Logf("preview status=%s reason=%s; ordinary merge error=%v", p.Status, p.Reason, mergeErr)
	if mergeErr != nil {
		require.Equal(t, "conflicted", p.Status, p.Message)
	} else {
		require.Equal(t, "clean", p.Status, p.Message)
		tree, err := git.NewCapture(t.Context(), repo.Path).RunCommand("write-tree")
		require.NoError(t, err)
		require.Equal(t, strings.TrimSpace(tree), p.Result)
	}
	require.NoError(t, repo.run("merge", "--abort"))
	// This fixture distinguishes algorithms on Git versions where ordinary
	// merges honor diff.algorithm; earlier versions may always use histogram.
	require.NoError(t, repo.run("-c", "diff.algorithm=histogram", "merge", "--no-commit", "--no-ff", "saved-edits"))
	require.NoError(t, repo.run("merge", "--abort"))
}
