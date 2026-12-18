package cmd

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/herdrcore"
)

type herdrClient interface {
	Run(context.Context, herdrcore.RunOptions) (*herdrcore.Terminal, error)
	List(context.Context, bool, bool) ([]herdrcore.Terminal, error)
	Get(context.Context, string) (*herdrcore.Terminal, error)
	Watch(context.Context, bool, bool, func([]herdrcore.Terminal) error) error
	Attach(context.Context, string) error
	Read(context.Context, string, int) (*herdrcore.Read, error)
	Send(context.Context, string, string, string) (*herdrcore.SendResult, error)
	Interrupt(context.Context, string, float64) (*herdrcore.InterruptResult, error)
	Kill(context.Context, string) error
	Stop(context.Context, string) (*herdrcore.Terminal, bool, error)
	Remove(context.Context, string) error
	Rename(context.Context, string, string) error
}

func init() { rootCmd.AddCommand(newHerdrCommand(herdrcore.NewClient())) }

func newHerdrCommand(client herdrClient) *cobra.Command {
	parent := &cobra.Command{
		Use: "herdr", Short: "Manage Herdr Core terminals for long-running commands",
		Long: `Run, list, read, send to, interrupt, attach to, stop, and rename local Herdr Core terminals.
Listing can include terminals kwt did not start; read, send, interrupt, attach, stop, rm, kill, and rename act only on kwt-managed terminals.
Requires hc (Herdr Core), separate from the older herdr multiplexer.
Terminals outlive kwt. Finished commands retain Core's history by default.
Workspace commands use workspace.backend; tmux remains the default.`,
		Example: `  kwt herdr run -w feature/auth --id dev "npm run dev"
  kwt herdr list --all --json
  kwt herdr read t7 --lines 80
  kwt herdr send t7 --if idle -- 'Review the parser tests'
  kwt herdr interrupt t7 --timeout 5 --json
  kwt herdr attach dev
  kwt herdr attach --pattern t7
  kwt herdr stop t7
  kwt herdr rm t7
  kwt herdr kill dev
  kwt herdr rename t7 -- api`,
	}
	parent.AddCommand(newHerdrRunCommand(client), newHerdrListCommand(client), newHerdrReadCommand(client), newHerdrSendCommand(client), newHerdrInterruptCommand(client), newHerdrAttachCommand(client), newHerdrKillCommand(client), newHerdrRecordCommand(client, "stop"), newHerdrRecordCommand(client, "rm"), newHerdrRenameCommand(client), newHerdrHelperCommand())
	return parent
}

func newHerdrInterruptCommand(client herdrClient) *cobra.Command {
	var timeout float64
	var asJSON bool
	command := &cobra.Command{
		Use: "interrupt <address>", Short: "Interrupt the current turn without killing the session", Args: cobra.ExactArgs(1),
		Long: "Ask Core to press the stop key once and observe the effect. The program may exit.",
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			result, err := client.Interrupt(commandContext(cmd), args[0], timeout)
			if err != nil {
				return err
			}
			if asJSON {
				err = json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Core terminal %s: %s (%s)\n", result.Address, result.Outcome, result.Key)
			}
			if err != nil {
				return fmt.Errorf("interrupt completed, but displaying the result failed; inspect the terminal before retrying: %w", err)
			}
			return nil
		}),
	}
	command.Flags().Float64Var(&timeout, "timeout", 10, "Seconds to observe the effect")
	command.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return command
}

func newHerdrSendCommand(client herdrClient) *cobra.Command {
	var expected string
	var asJSON bool
	command := &cobra.Command{
		Use: "send <address> --if idle -- <message>", Short: "Send a follow-up when an agent is idle",
		Long: `Send a follow-up guarded by Core's terminal-level idle status.
kwt refuses if a child record is blocked or waiting on permission, but child
status can change after this check. Core's atomic guard does not cover child
records, so a message may still reach a child permission prompt.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 2 || cmd.ArgsLenAtDash() != 1 {
				return fmt.Errorf("provide one address and one message after --")
			}
			return nil
		},
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			result, err := client.Send(commandContext(cmd), args[0], expected, args[1])
			if err != nil {
				return err
			}
			if asJSON {
				err = json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Sent to Core terminal %s (turn %d); delivery does not confirm work started\n", result.Address, result.Turn)
			}
			if err != nil {
				return fmt.Errorf("delivery succeeded, but displaying the result failed; inspect the terminal before retrying: %w", err)
			}
			return nil
		}),
	}
	command.Flags().StringVar(&expected, "if", "", "Required expected agent status: idle")
	command.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return command
}

func newHerdrReadCommand(client herdrClient) *cobra.Command {
	var lines int
	var asJSON bool
	command := &cobra.Command{
		Use: "read <address>", Short: "Read a managed standalone terminal screen", Args: cobra.ExactArgs(1),
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			result, err := client.Read(commandContext(cmd), args[0], lines)
			if err != nil {
				return err
			}
			if !result.Complete {
				warning := fmt.Sprintf("Warning: partial terminal read (%s)", escapeTerminalControls(result.How))
				if result.Why != "" {
					warning += ": " + escapeTerminalControls(result.Why)
				}
				if _, err := fmt.Fprintln(cmd.ErrOrStderr(), warning); err != nil {
					return err
				}
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			}
			text := escapeTerminalControls(result.Text)
			if text != "" && !strings.HasSuffix(text, "\n") {
				text += "\n"
			}
			_, err = io.WriteString(cmd.OutOrStdout(), text)
			return err
		}),
	}
	command.Flags().IntVar(&lines, "lines", 0, "History lines above the screen")
	command.Flags().BoolVar(&asJSON, "json", false, "Output JSON with raw text")
	return command
}

func newHerdrRunCommand(client herdrClient) *cobra.Command {
	var worktree, identifier, sessionContext string
	var attach, cleanup bool
	command := &cobra.Command{
		Use: "run [flags] [--] command", Short: "Run a shell command in a persistent Core terminal",
		Long: `Start a detached Core terminal in the current directory or a selected worktree.
Quote shell syntax as one command. Use --no-detach to attach immediately;
Ctrl+\ detaches. An ordinary exit retains a finished record and output, not a
replacement shell. On a launch error, inspect list --all before retrying.`,
		Args: cobra.MinimumNArgs(1),
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			directory, err := os.Getwd()
			if err != nil {
				return err
			}
			if worktree != "" {
				directory, err = resolveWorktreePath(worktree, cfg)
				if err != nil {
					return err
				}
			}
			executable, err := os.Executable()
			if err != nil {
				return fmt.Errorf("resolve kwt executable: %w", err)
			}
			line := strings.Join(args, " ")
			id := identifier
			if id == "" {
				id = generateIdentifierFromCommand(line, directory)
			}
			terminal, err := client.Run(commandContext(cmd), herdrcore.RunOptions{
				Executable: executable, Directory: directory, Identifier: id, Context: sessionContext, Command: line,
				ProtectedNames: credentials.ProtectedNames(cfg), AutoCleanup: cleanup,
			})
			if err != nil {
				return err
			}
			if attach {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created Core terminal: %s (%s)\nWorking directory: %s\n", terminal.Address, id, directory)
				return client.Attach(commandContext(cmd), terminal.Address)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created Core terminal: %s\nWorking directory: %s\n", id, directory)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Attach with 'kwt herdr attach %s' (Ctrl+\\ detaches).\n", terminal.Address)
			return nil
		}),
	}
	command.Flags().StringVarP(&worktree, "worktree", "w", "", "Run in a specific worktree")
	command.Flags().StringVar(&identifier, "id", "", "Custom identifier label")
	command.Flags().StringVar(&sessionContext, "context", "run", "Session context label (workspace and protected-workspace are reserved)")
	command.Flags().BoolVar(&attach, "no-detach", false, "Attach immediately after creation")
	command.Flags().BoolVar(&cleanup, "auto-cleanup", false, "Remove the record when Core observes exit")
	return command
}

func newHerdrListCommand(client herdrClient) *cobra.Command {
	var all, unmanaged, asJSON, asCSV, watch bool
	command := &cobra.Command{
		Use: "list", Short: "List local Core terminals", Args: cobra.NoArgs,
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			ctx := commandContext(cmd)
			render := func(out io.Writer, terminals []herdrcore.Terminal) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if terminals == nil {
					terminals = []herdrcore.Terminal{}
				}
				switch {
				case asJSON:
					return json.NewEncoder(out).Encode(terminals)
				case asCSV:
					writer := csv.NewWriter(out)
					if err := writer.Write([]string{"address", "identifier", "context", "state", "cwd"}); err != nil {
						return err
					}
					for _, terminal := range terminals {
						if err := writer.Write(herdrTerminalColumns(terminal)); err != nil {
							return err
						}
					}
					writer.Flush()
					return writer.Error()
				default:
					writer := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
					if _, err := fmt.Fprintln(writer, "ADDRESS\tIDENTIFIER\tCONTEXT\tSTATE\tDIRECTORY"); err != nil {
						return err
					}
					for _, terminal := range terminals {
						if _, err := fmt.Fprintln(writer, strings.Join(herdrTerminalColumns(terminal), "\t")); err != nil {
							return err
						}
					}
					return writer.Flush()
				}
			}
			// A listing identical to the last one printed is skipped.
			var previous []byte
			print := func(terminals []herdrcore.Terminal) error {
				var output bytes.Buffer
				if err := render(&output, terminals); err != nil || bytes.Equal(previous, output.Bytes()) {
					return err
				}
				previous = output.Bytes()
				_, err := cmd.OutOrStdout().Write(previous)
				return err
			}
			if watch {
				return client.Watch(ctx, all, unmanaged, print)
			}
			terminals, err := client.List(ctx, all, unmanaged)
			if err != nil {
				return err
			}
			return print(terminals)
		}),
	}
	command.Flags().BoolVar(&all, "all", false, "Include finished terminal records")
	command.Flags().BoolVar(&unmanaged, "include-unmanaged", false, "Also list local terminals kwt did not start")
	command.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	command.Flags().BoolVar(&asCSV, "csv", false, "Output CSV")
	command.Flags().BoolVarP(&watch, "watch", "w", false, "Print again after each change Core reports, until canceled")
	command.MarkFlagsMutuallyExclusive("json", "csv")
	return command
}

func herdrTerminalColumns(terminal herdrcore.Terminal) []string {
	return []string{terminal.Address, terminal.Identifier(), terminal.Context(), terminal.State, terminal.Directory}
}

const herdrPatternHelp = "Search identifiers, contexts and names even if the pattern looks like a Core address"

func newHerdrAttachCommand(client herdrClient) *cobra.Command {
	var patternOnly bool
	command := &cobra.Command{
		Use: "attach <address-or-pattern>", Short: "Attach to one kwt-managed Core terminal (Ctrl+\\ detaches)", Args: cobra.ExactArgs(1),
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			// A pending launch may be absent from the live list. Attach
			// checks ownership and protection on the current record.
			if !patternOnly && herdrcore.IsAddress(args[0]) {
				return client.Attach(commandContext(cmd), args[0])
			}
			terminals, err := client.List(commandContext(cmd), false, false)
			if err != nil {
				return err
			}
			terminal, err := herdrcore.Resolve(terminals, args[0], patternOnly)
			if err != nil {
				return err
			}
			if err := terminal.CheckAttach(); err != nil {
				return err
			}
			return client.Attach(commandContext(cmd), terminal.Address)
		}),
	}
	command.Flags().BoolVar(&patternOnly, "pattern", false, herdrPatternHelp)
	return command
}

func newHerdrKillCommand(client herdrClient) *cobra.Command {
	var all, force, patternOnly bool
	command := &cobra.Command{
		Use: "kill [address-or-pattern]", Short: "Stop kwt-managed Core terminals and remove their records", Args: cobra.MaximumNArgs(1),
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			if all && (len(args) > 0 || patternOnly) {
				return fmt.Errorf("choose a pattern or --all")
			}
			if !all && len(args) == 0 {
				return fmt.Errorf("a terminal address or pattern, or --all, is required")
			}
			terminals, err := client.List(commandContext(cmd), true, false)
			if err != nil {
				return err
			}
			if !all {
				terminal, err := herdrcore.Resolve(terminals, args[0], patternOnly)
				if err != nil {
					return err
				}
				terminals = []herdrcore.Terminal{*terminal}
			}
			if len(terminals) == 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No kwt-managed Core terminals found")
				return nil
			}
			if !force && !confirmHerdr(cmd, "Stop and remove these Core terminals?", terminals) {
				return nil
			}
			for _, terminal := range terminals {
				if err := client.Kill(commandContext(cmd), terminal.Address); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Removed Core terminal: %s\n", terminal.Address)
			}
			return nil
		}),
	}
	command.Flags().BoolVar(&all, "all", false, "Select all kwt-managed local terminals, including finished records")
	command.Flags().BoolVar(&patternOnly, "pattern", false, herdrPatternHelp)
	command.Flags().BoolVar(&force, "force", false, "Skip confirmation")
	return command
}

func confirmHerdr(cmd *cobra.Command, question string, terminals []herdrcore.Terminal) bool {
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), question)
	for _, terminal := range terminals {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  %s %s\n", terminal.Address, terminal.Identifier())
	}
	_, _ = fmt.Fprint(cmd.OutOrStdout(), "Continue? (y/N): ")
	var response string
	_, _ = fmt.Fscan(cmd.InOrStdin(), &response)
	if !strings.EqualFold(response, "y") && !strings.EqualFold(response, "yes") {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Operation cancelled")
		return false
	}
	return true
}

func newHerdrRecordCommand(client herdrClient, action string) *cobra.Command {
	var force bool
	short := "Stop a terminal and keep its record"
	if action == "rm" {
		short = "Remove a finished terminal record"
	}
	command := &cobra.Command{
		Use: action + " <address>", Short: short, Args: cobra.ExactArgs(1),
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			address := args[0]
			terminal, err := client.Get(commandContext(cmd), address)
			if err != nil {
				return err
			}
			question := "Stop this Core terminal?"
			if action == "rm" {
				question = "Remove this Core terminal record?"
			}
			if !force && !confirmHerdr(cmd, question, []herdrcore.Terminal{*terminal}) {
				return nil
			}
			if action == "rm" {
				if err := client.Remove(commandContext(cmd), address); err != nil {
					return err
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Removed Core terminal record: %s\n", address)
				return err
			}
			stopped, already, err := client.Stop(commandContext(cmd), address)
			if err != nil {
				return err
			}
			if already {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Core terminal %s already finished; nothing to stop\n", address)
				return err
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Stopped Core terminal %s (%s: %s)\n", address, stopped.State, stopped.Reason); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Records started with --auto-cleanup are removed when the program exits")
			return err
		}),
	}
	command.Flags().BoolVar(&force, "force", false, "Skip confirmation")
	return command
}

func newHerdrRenameCommand(client herdrClient) *cobra.Command {
	var patternOnly bool
	command := &cobra.Command{
		Use: "rename <address-or-pattern> -- <identifier>", Short: "Rename a kwt-managed Core terminal",
		Args: cobra.ExactArgs(2),
		RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
			terminals, err := client.List(commandContext(cmd), true, false)
			if err != nil {
				return err
			}
			terminal, err := herdrcore.Resolve(terminals, args[0], patternOnly)
			if err != nil {
				return err
			}
			if err := client.Rename(commandContext(cmd), terminal.Address, args[1]); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Renamed Core terminal %s to %s\n", terminal.Address, args[1])
			return nil
		}),
	}
	command.Flags().BoolVar(&patternOnly, "pattern", false, herdrPatternHelp)
	return command
}

// This helper is launched directly by Core, before any shell or repository
// command. Filtering hc's client environment alone cannot sanitize the daemon's
// already-captured environment. Never initialize kwt configuration here.
func newHerdrHelperCommand() *cobra.Command {
	var stripNames []string
	var workspace bool
	command := &cobra.Command{
		Use: "_run-command [--workspace] [--strip NAME]... [-- command]", Hidden: true, Args: cobra.MaximumNArgs(1),
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, args []string) error {
			if workspace == (len(args) == 1) {
				return fmt.Errorf("give either --workspace or one command")
			}
			var shell *exec.Cmd
			if workspace {
				shell = herdrLoginShellCommand(commandContext(cmd), stripNames)
			} else {
				shell = herdrShellCommand(commandContext(cmd), args[0], stripNames)
			}
			shell.Stdin = os.Stdin
			shell.Stdout = os.Stdout
			shell.Stderr = os.Stderr
			err := shell.Run()
			if _, exited := errors.AsType[*exec.ExitError](err); exited {
				// The terminal already shows the program's own output; pass on
				// its exit status without an extra error line.
				cmd.SilenceErrors = true
			}
			return err
		},
	}
	command.Flags().BoolVar(&workspace, "workspace", false, "Start a sanitized workspace login shell")
	command.Flags().StringArrayVar(&stripNames, "strip", nil, "Credential variable name to remove before invoking the shell")
	return command
}

// herdrLoginShellCommand starts the user's login shell in the working
// directory Core launched the helper in.
func herdrLoginShellCommand(ctx context.Context, stripNames []string) *exec.Cmd {
	env := credentials.StripEnvironment(os.Environ(), append(credentials.ProtectedNames(nil), stripNames...))
	if runtime.GOOS == "windows" {
		command := exec.CommandContext(ctx, "cmd.exe", "/d")
		command.Env = env
		return command
	}
	path := "/bin/sh"
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "SHELL="); ok && value != "" {
			path = value
		}
	}
	command := exec.CommandContext(ctx, path, "-l")
	command.Env = env
	return command
}

func isHerdrRunHelper(command *cobra.Command) bool {
	return command.Name() == "_run-command" && command.Parent() != nil && command.Parent().Name() == "herdr"
}

func herdrShellCommand(ctx context.Context, line string, stripNames []string) *exec.Cmd {
	var command *exec.Cmd
	if runtime.GOOS == "windows" {
		command = exec.CommandContext(ctx, "cmd.exe", "/d", "/s", "/c", line)
	} else {
		command = exec.CommandContext(ctx, "/bin/sh", "-c", line)
	}
	names := append(credentials.ProtectedNames(nil), stripNames...)
	command.Env = credentials.StripEnvironment(os.Environ(), names)
	return command
}
