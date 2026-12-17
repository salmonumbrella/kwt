package cmd

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
)

func TestAddPreview(t *testing.T) {
	resetAddCommandFlags(t)
	root := newShortTUITestRoot(t)
	repo := newTUITestRepoAt(t, filepath.Join(root, "repo"))
	dst := filepath.Join(root, "absent", "checkout")
	t.Chdir(repo)
	initCommandTestConfig(t, filepath.Join(root, "trees"))
	runTUITestGit(t, repo, "remote", "add", "origin", "https://github.com/example/widget")
	runTUITestGit(t, repo, "branch", "existing")
	runTUITestGit(t, repo, "update-ref", "refs/remotes/origin/topic", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "local.env"), []byte("PRIVATE_CONTENT"), 0600))
	file, err := os.OpenFile(filepath.Join(os.Getenv("KWT_HOME"), "config.toml"), os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.WriteString(`
[[repository_settings]]
repository = "**"
copy_files = ["*.env", "local.env", "README.md", "missing*", "["]
setup_commands = ["echo SECRET_SENTINEL > setup-ran"]
`)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	old := configInitErr
	t.Cleanup(func() { configInitErr = old })
	snapshot := func() string {
		var paths strings.Builder
		require.NoError(t, filepath.WalkDir(filepath.Join(repo, ".git"), func(name string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(filepath.Join(repo, ".git"), name)
			if err == nil {
				paths.WriteString(relative)
				paths.WriteByte('\n')
			}
			return err
		}))
		return runTUITestGitOutput(t, repo, "show-ref") + runTUITestGitOutput(t, repo, "worktree", "list", "--porcelain") + paths.String()
	}
	before := snapshot()
	for _, tc := range []struct {
		branch, from, mode, reason string
		count                      int
	}{
		{"spike", "", "new", "tracked_destination", 2},
		{"existing", "", "existing", "unreviewed", 0},
		{"topic", "origin/topic", "tracking", "unreviewed", 0},
		{"later", "origin/unfetched", "tracking", "unreviewed", 0},
	} {
		t.Run(tc.branch, func(t *testing.T) {
			resetAddCommandFlags(t)
			cmd := addCmd
			flags := cmd.Flags()
			for _, name := range []string{"dry-run", "json", "explain-path"} {
				f := flags.Lookup(name)
				require.NotNil(t, f, name)
				orig, changed := f.Value.String(), f.Changed
				t.Cleanup(func() { require.NoError(t, f.Value.Set(orig)); f.Changed = changed })
			}
			require.NoError(t, flags.Set("dry-run", "true"))
			require.NoError(t, flags.Set("json", "true"))
			require.NoError(t, flags.Set("explain-path", "README.md"))
			addBranch = tc.mode == "new"
			addFrom = tc.from
			var out bytes.Buffer
			cmd.SetOut(&out)
			t.Cleanup(func() { cmd.SetOut(nil) })
			initConfig()
			require.NoError(t, runAdd(cmd, []string{tc.branch, dst}))
			var plan struct {
				Mode, Destination, Base string
				Copies, SetupCommands   int
				Explanation             struct {
					Reason string
					Rule   int
				}
			}
			require.NoError(t, json.Unmarshal(out.Bytes(), &plan), out.String())
			require.Equal(t, tc.mode, plan.Mode)
			if tc.mode == "new" {
				require.Contains(t, out.String(), `"provisional":true`)
			} else {
				require.NotContains(t, out.String(), `"provisional"`)
			}
			require.Equal(t, dst, plan.Destination)
			require.Equal(t, tc.count, plan.Copies)
			require.Equal(t, tc.reason, plan.Explanation.Reason)
			if tc.mode == "new" {
				require.Equal(t, 3, plan.Explanation.Rule)
				require.Contains(t, out.String(), `"setup_commands":1`)
				require.Contains(t, out.String(), "invalid_glob")
				require.Contains(t, out.String(), "unmatched")
				require.Contains(t, out.String(), "duplicate")
			}
			if tc.branch == "later" {
				require.Equal(t, "unknown", plan.Base)
			} else {
				require.Equal(t, strings.TrimSpace(runTUITestGitOutput(t, repo, "rev-parse", "HEAD")), plan.Base)
			}
			require.NotContains(t, out.String(), "SECRET_SENTINEL")
			require.NotContains(t, out.String(), "PRIVATE_CONTENT")
			require.NoDirExists(t, filepath.Dir(dst))
			require.NoFileExists(t, filepath.Join(os.Getenv("KWT_HOME"), "registry.json"))
			require.Equal(t, before, snapshot())
		})
	}
}

func TestAddPreviewDestinationValidation(t *testing.T) {
	resetAddCommandFlags(t)
	root := newShortTUITestRoot(t)
	repo := newTUITestRepoAt(t, filepath.Join(root, "repo"))
	t.Chdir(repo)
	initCommandTestConfig(t, filepath.Join(root, "trees"))
	runTUITestGit(t, repo, "remote", "add", "origin", "https://github.com/example/widget")
	old := configInitErr
	t.Cleanup(func() { configInitErr = old })
	initConfig()
	addBranch, addDryRun, addJSON = true, true, true
	var out bytes.Buffer
	addCmd.SetOut(&out)
	t.Cleanup(func() { addCmd.SetOut(nil) })
	require.NoError(t, runAdd(addCmd, []string{"spike"}))
	var plan struct{ Destination string }
	require.NoError(t, json.Unmarshal(out.Bytes(), &plan))
	dst := plan.Destination
	require.NotEmpty(t, dst)
	require.NoError(t, os.MkdirAll(dst, 0755))
	marker := filepath.Join(dst, "keep")
	require.NoError(t, os.WriteFile(marker, []byte("keep"), 0600))

	for _, tc := range []struct {
		name            string
		explicit, force bool
	}{
		{"generated", false, false},
		{"explicit", true, false},
		{"generated force", false, true},
		{"explicit force", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addForce = tc.force
			out.Reset()
			args := []string{"spike"}
			if tc.explicit {
				args = append(args, dst)
			}
			err := runAdd(addCmd, args)
			if tc.force {
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(out.Bytes(), &plan))
				require.Equal(t, dst, plan.Destination)
			} else {
				require.ErrorContains(t, err, "directory is not empty: "+dst)
			}
			require.FileExists(t, marker)
		})
	}
	require.NoError(t, os.Remove(marker))
	for _, explicit := range []bool{false, true} {
		args := []string{"spike"}
		if explicit {
			args = append(args, dst)
		}
		addForce = false
		out.Reset()
		require.NoError(t, runAdd(addCmd, args), "empty directory, explicit=%t", explicit)
	}
	require.NoError(t, os.Remove(dst))
	require.NoError(t, os.WriteFile(dst, []byte("keep"), 0600))
	for _, explicit := range []bool{false, true} {
		args := []string{"spike"}
		if explicit {
			args = append(args, dst)
		}
		addForce = false
		out.Reset()
		require.ErrorContains(t, runAdd(addCmd, args), "path exists and is not a directory: "+dst)
	}
}

func TestAddPreviewTemplateErrorsArePrivate(t *testing.T) {
	resetAddCommandFlags(t)
	root := newShortTUITestRoot(t)
	repo := newTUITestRepoAt(t, filepath.Join(root, "repo"))
	t.Chdir(repo)
	initCommandTestConfig(t, filepath.Join(root, "trees"))
	runTUITestGit(t, repo, "remote", "add", "origin", "https://github.com/example/widget")
	file, err := os.OpenFile(filepath.Join(os.Getenv("KWT_HOME"), "config.toml"), os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.WriteString("\n[[repository_settings]]\nrepository = \"**\"\nsetup_commands = ['echo PRIVATE_SENTINEL {{', 'echo PRIVATE_SENTINEL {{.Nope}}']\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	oldInit := configInitErr
	t.Cleanup(func() { configInitErr = oldInit })
	initConfig()
	addBranch, addDryRun, addJSON = true, true, true
	var out bytes.Buffer
	addCmd.SetOut(&out)
	t.Cleanup(func() { addCmd.SetOut(nil) })
	stderr, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	oldStderr := os.Stderr
	os.Stderr = stderr
	t.Cleanup(func() { os.Stderr = oldStderr; _ = stderr.Close() })
	require.NoError(t, runAdd(addCmd, []string{"spike", filepath.Join(root, "dest")}))
	require.NoError(t, stderr.Sync())
	captured, err := os.ReadFile(stderr.Name())
	require.NoError(t, err)
	require.NotContains(t, out.String(), "PRIVATE_SENTINEL")
	require.NotContains(t, string(captured), "PRIVATE_SENTINEL")
	require.Contains(t, out.String(), `"setup_template_errors":2`)
}

func TestAddPreviewUsesNonPromptingConfigMerge(t *testing.T) {
	resetAddCommandFlags(t)
	oldNormal, oldPreview, oldInit := mergeCwdLocal, mergeCwdLocalNoPrompt, configInitErr
	t.Cleanup(func() { mergeCwdLocal, mergeCwdLocalNoPrompt, configInitErr = oldNormal, oldPreview, oldInit })
	configInitErr = nil
	normal, preview := 0, 0
	mergeCwdLocal = func() error { normal++; return nil }
	mergeCwdLocalNoPrompt = func() error { preview++; return nil }
	addDryRun = true
	require.NoError(t, rootCmd.PersistentPreRunE(addCmd, nil))
	require.Equal(t, 0, normal)
	require.Equal(t, 1, preview)
	addDryRun = false
	require.NoError(t, rootCmd.PersistentPreRunE(addCmd, nil))
	require.Equal(t, 1, normal)
	require.Equal(t, 1, preview)
}

func TestAddPreviewSkipsUntrustedLocalConfig(t *testing.T) {
	resetAddCommandFlags(t)
	root := newShortTUITestRoot(t)
	repo := newTUITestRepoAt(t, filepath.Join(root, "repo"))
	t.Chdir(repo)
	initCommandTestConfig(t, filepath.Join(root, "trees"))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".kwt.toml"), []byte("[[repository_settings]]\nrepository = '**'\nsetup_commands = ['echo PRIVATE_SENTINEL']\n"), 0600))
	oldInit := configInitErr
	t.Cleanup(func() { configInitErr = oldInit })
	initConfig()
	addBranch, addDryRun, addJSON = true, true, true
	stderr, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	previous := os.Stderr
	os.Stderr = stderr
	t.Cleanup(func() { os.Stderr = previous; _ = stderr.Close() })
	require.NoError(t, rootCmd.PersistentPreRunE(addCmd, nil))
	var out bytes.Buffer
	addCmd.SetOut(&out)
	t.Cleanup(func() { addCmd.SetOut(nil) })
	require.NoError(t, runAdd(addCmd, []string{"spike", filepath.Join(root, "dest")}))
	require.NoError(t, stderr.Sync())
	captured, err := os.ReadFile(stderr.Name())
	require.NoError(t, err)
	require.NotContains(t, string(captured), "PRIVATE_SENTINEL")
	require.NotContains(t, out.String(), "PRIVATE_SENTINEL")
	require.Contains(t, out.String(), `"local_config":"untrusted"`)
	require.Contains(t, out.String(), `"setup_commands":0`)
}

func TestAddPreviewFlagValidation(t *testing.T) {
	resetAddCommandFlags(t)
	root := newShortTUITestRoot(t)
	repo := newTUITestRepoAt(t, filepath.Join(root, "repo"))
	t.Chdir(repo)
	initCommandTestConfig(t, filepath.Join(root, "trees"))
	oldInit := configInitErr
	t.Cleanup(func() { configInitErr = oldInit })
	initConfig()
	for _, tc := range []struct {
		dry, json, interactive bool
		explain                string
		takes                  []string
	}{
		{dry: true}, {json: true}, {explain: "file"}, {dry: true, json: true, interactive: true}, {dry: true, json: true, takes: []string{":file"}},
	} {
		addDryRun, addJSON, addInteractive, addExplainPath, addTakes = tc.dry, tc.json, tc.interactive, tc.explain, tc.takes
		require.Error(t, runAdd(addCmd, []string{"spike"}))
	}
}

func TestPreviewRemoteResolutionAmbiguous(t *testing.T) {
	branches := []models.Branch{
		{IsRemote: true, Source: "refs/remotes/origin/x"},
		{IsRemote: true, Source: "refs/remotes/refs/remotes/origin/x"},
	}
	_, err := resolveRemoteBranchSource(branches, "refs/remotes/origin/x")
	require.ErrorContains(t, err, "ambiguous")
	require.NotErrorIs(t, err, errRemoteRefNotFound)
	_, err = resolveRemoteBranchSource(branches, "x")
	require.ErrorIs(t, err, errRemoteRefNotFound)
}

func TestAddPreviewAmbiguousRemoteRefs(t *testing.T) {
	resetAddCommandFlags(t)
	root := newShortTUITestRoot(t)
	repo := newTUITestRepoAt(t, filepath.Join(root, "repo"))
	t.Chdir(repo)
	initCommandTestConfig(t, filepath.Join(root, "trees"))
	runTUITestGit(t, repo, "update-ref", "refs/remotes/origin/x", "HEAD")
	runTUITestGit(t, repo, "update-ref", "refs/remotes/refs/remotes/origin/x", "HEAD")
	oldInit := configInitErr
	t.Cleanup(func() { configInitErr = oldInit })
	initConfig()
	addDryRun, addJSON = true, true
	addFrom = "refs/remotes/origin/x"
	require.ErrorContains(t, runAdd(addCmd, []string{"topic", filepath.Join(root, "dest")}), "ambiguous")
	addFrom = "x"
	var out bytes.Buffer
	addCmd.SetOut(&out)
	t.Cleanup(func() { addCmd.SetOut(nil) })
	require.NoError(t, runAdd(addCmd, []string{"topic", filepath.Join(root, "dest")}))
	require.Contains(t, out.String(), `"base":"unknown"`)
}
