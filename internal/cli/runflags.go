package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"job/internal/core"
	"job/internal/model"
	"job/internal/notify"
)

// RunFlags holds the flags shared between the root run command and subcommands like retry that also
// launch jobs (foreground, watch, alias, deps).
type RunFlags struct {
	Foreground bool
	Watch      bool
	Notify     bool
	Quiet      bool
	Alias      string
	Deps       []model.Dep // accumulates -a/-A in declaration order
	Automated  bool
}

// depFlag is a pflag.Value that appends a dep of a fixed kind to a Deps slice.
type depFlag struct {
	kind model.DepKind
	deps *[]model.Dep
}

func (d depFlag) String() string { return "" }
func (d depFlag) Type() string   { return "string" }
func (d depFlag) Set(val string) error {
	*d.deps = append(*d.deps, model.Dep{Key: val, Kind: d.kind})
	return nil
}

// buildRunOptions resolves deps and notifiers from f and returns a fully populated RunOptions.
// workDir may be empty, in which case the cwd is used for context resolution (but WorkDir in
// the returned options stays empty so CreateAndSpawn/CreateAndRunForeground can apply their own
// default).
func buildRunOptions(command []string, workDir string, f RunFlags) (core.RunOptions, error) {
	resolvedWorkDir := workDir
	if resolvedWorkDir == "" {
		resolvedWorkDir, _ = os.Getwd()
	}
	ctx := core.ResolveContext(resolvedWorkDir, globalConfig.Context.Resolvers)

	depCtx := ctx
	if anyScope {
		depCtx = ""
	}
	deps, err := resolveDeps(f.Deps, depCtx)
	if err != nil {
		return core.RunOptions{}, err
	}
	// Build the list of notifier programs to call when the job completes. "always" notifiers fire
	// unconditionally; "explicit" (or unset) notifiers fire only when the user passed -n/--notify.
	var notifiers []notify.Notifier
	for _, n := range globalConfig.Notifiers {
		if n.Notify == "always" || ((n.Notify == "" || n.Notify == "explicit") && f.Notify) {
			timeout := n.Timeout
			if timeout == 0 {
				timeout = notify.DefaultTimeout
			}
			notifiers = append(notifiers, notify.Notifier{Program: n.Program, Timeout: timeout})
		}
	}
	return core.RunOptions{
		Alias:     f.Alias,
		Deps:      deps,
		WorkDir:   workDir,
		Notifiers: notifiers,
		Context:   ctx,
		Automated: f.Automated,
	}, nil
}

// launchJob creates and starts a job using command and workDir (empty = cwd), honouring the
// foreground/background choice in f. It is shared by the root run path and retry.
func launchJob(command []string, workDir string, f RunFlags) error {
	opts, err := buildRunOptions(command, workDir, f)
	if err != nil {
		return err
	}
	if f.Foreground {
		exitCode, err := core.CreateAndRunForeground(globalDB, stateDir(), command, opts)
		if err != nil {
			return err
		}
		if exitCode != 0 {
			os.Exit(exitCode)
		}
		return nil
	}
	key, err := core.CreateAndSpawn(globalDB, stateDir(), command, opts)
	if err != nil {
		return err
	}
	if f.Watch {
		j, err := watchJob(globalDB, key, os.Stdout, 100*time.Millisecond)
		if err != nil {
			return err
		}
		if exitCode := j.ExitCode; exitCode != nil && *exitCode != 0 {
			os.Exit(*exitCode)
		}
		return nil
	}
	if !f.Quiet {
		if len(opts.Deps) > 0 {
			fmt.Fprintf(os.Stderr, "%s (%s)\n", key, model.FormatDeps(opts.Deps))
		} else {
			fmt.Fprintln(os.Stderr, key)
		}
	}
	return nil
}

// runSteps spawns each step in order, remapping intra-set deps (via ID) to the newly
// assigned keys as they're produced. extraDeps are prepended to any step that has no intra-set
// deps of its own (i.e. a root of the step set), so external dependencies still apply. Returns
// the new keys in step order.
func runSteps(steps []core.RunStep, extraDeps []model.Dep, notify bool) ([]string, error) {
	newKeys := make([]string, len(steps))
	origToNew := make(map[string]string, len(steps))
	localIDs := make(map[string]bool, len(steps))
	for _, step := range steps {
		localIDs[step.ID] = true
	}
	// Resolve external references before creating jobs. In particular, a root
	// with automated=false must not change what '.' means for a later root.
	options := make([]core.RunOptions, len(steps))
	for i, step := range steps {
		var external []model.Dep
		if len(step.Deps) == 0 {
			external = extraDeps
		} else {
			for _, dep := range step.Deps {
				if !localIDs[dep.Key] {
					external = append(external, dep)
				}
			}
		}
		opts, err := buildRunOptions(step.Command, step.WorkDir, RunFlags{
			Notify: notify, Deps: external, Automated: step.Automated,
		})
		if err != nil {
			return nil, fmt.Errorf("step %q: %w", step.ID, err)
		}
		options[i] = opts
	}

	for i, step := range steps {
		opts := options[i]
		if len(step.Deps) > 0 {
			external := opts.Deps
			opts.Deps = make([]model.Dep, len(step.Deps))
			externalIndex := 0
			for j, dep := range step.Deps {
				if localIDs[dep.Key] {
					dep.Key = origToNew[dep.Key]
				} else {
					dep = external[externalIndex]
					externalIndex++
				}
				opts.Deps[j] = dep
			}
		}
		key, err := core.CreateAndSpawn(globalDB, stateDir(), step.Command, opts)
		if err != nil {
			return nil, fmt.Errorf("spawning step %q: %w", step.ID, err)
		}
		origToNew[step.ID] = key
		newKeys[i] = key
	}
	return newKeys, nil
}

// printStepKeys writes each key to w, one per line, alongside its command (looked up via
// globalDB) for display purposes. Falls back to just the key if the job can't be loaded.
func printStepKeys(w io.Writer, keys []string) {
	for _, key := range keys {
		j, err := globalDB.Get(key)
		if err != nil {
			fmt.Fprintln(w, key)
			continue
		}
		fmt.Fprintf(w, "%-36s  %s\n", key, displayCmd(j.Command))
	}
}

// addCwdFlag registers --cwd onto cmd, writing into v.
func addCwdFlag(cmd *cobra.Command, v *string, usage string) {
	cmd.Flags().StringVar(v, "cwd", "", usage)
	cmd.Flags().Lookup("cwd").NoOptDefVal = "."
}

// resolveCwdFlag resolves a --cwd flag value to an absolute path, expanding
// leading ~ or ~/. Returns "" when the flag was not set.
func resolveCwdFlag(val string) (string, error) {
	if val == "" {
		return "", nil
	}
	if val == "~" || strings.HasPrefix(val, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expanding home directory: %w", err)
		}
		if val == "~" {
			val = home
		} else {
			val = filepath.Join(home, val[2:])
		}
	} else if strings.HasPrefix(val, "~") {
		return "", fmt.Errorf("cannot expand %q: only ~ and ~/... are supported", val)
	}
	return filepath.Abs(val)
}

// addRunFlags registers the shared job-launch flags onto cmd, writing into f.
func addRunFlags(cmd *cobra.Command, f *RunFlags) {
	cmd.Flags().BoolVarP(&f.Foreground, "foreground", "f", false, "run in foreground")
	cmd.Flags().BoolVarP(&f.Watch, "watch", "w", false, "run in background and tail log")
	cmd.Flags().BoolVarP(&f.Notify, "notify", "n", false, "notify on completion")
	cmd.Flags().BoolVarP(&f.Quiet, "quiet", "q", false, "suppress job key output")
	cmd.Flags().StringVarP(&f.Alias, "key", "k", "", "explicit job key/alias")
	cmd.Flags().VarP(depFlag{model.DepAfter, &f.Deps}, "after", "a", "run after job completes (any exit code)")
	cmd.Flags().VarP(depFlag{model.DepAfterSuccess, &f.Deps}, "after-success", "A", "run only if job succeeds (exit 0)")
	cmd.Flags().BoolVar(&f.Automated, "automated", false, "mark job as automated (not human-initiated); skips '.' tracking")
	addAnyFlag(cmd)
	cmd.MarkFlagsMutuallyExclusive("foreground", "watch")
	cmd.MarkFlagsMutuallyExclusive("foreground", "quiet")
}
