package reconcile

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/kratecorg/kompensator/internal/repo"
	"github.com/kratecorg/kompensator/internal/runtime"
)

// materializeManagedFiles writes every managed file the node needs to its host
// path and runs each one's reload hook, but only for files whose content
// changed. Like file secrets it runs before the stack deploy loop, so a newly
// written file is in place when a project that bind-mounts it starts.
//
// A run narrowed to a stack delivers that stack's files and the environment's
// own. A file declared for a different stack, or whose reload hook targets one,
// is left alone: the hook would reach into a scope the run promised not to
// touch.
func materializeManagedFiles(ctx context.Context, log *slog.Logger, names runtime.Names, opts Options, env repo.Environment) error {
	for _, file := range env.Files {
		if opts.Stack != "" && file.Stack != "" && file.Stack != opts.Stack {
			continue
		}
		if reloadOutsideScope(opts, file.Reload) {
			continue
		}
		if err := materializeManagedFile(ctx, log, names, opts, env, file); err != nil {
			return fmt.Errorf("managed file %q: %w", file.Name, err)
		}
	}
	return nil
}

// materializeManagedFile resolves one declared file's variable for this node
// and — only when the value differs from what is already on disk — writes it
// atomically and triggers the reload hook.
func materializeManagedFile(ctx context.Context, log *slog.Logger, names runtime.Names, opts Options, env repo.Environment, file repo.ManagedFile) error {
	if !file.TargetsNode(names.Node) {
		return nil
	}
	if err := file.Validate(); err != nil {
		return err
	}
	value, err := file.ResolveValue(env, names.Node)
	if err != nil {
		return err
	}

	// A trailing newline makes the file readable by line-oriented consumers
	// (shell $(cat), read) without changing the value they see.
	content := []byte(value + "\n")
	hash := hashBytes(content)

	unchanged := readFileHash(opts.Home, opts.Env, file.Name) == hash
	if unchanged && fileExists(file.Path) && !opts.forceFiles() {
		return nil
	}

	mode, err := file.FileMode()
	if err != nil {
		return err
	}
	if err := writeNodeFile(file.Path, mode, content); err != nil {
		return err
	}
	l := log.With("file", file.Name)
	l.Info("managed file materialised", "path", file.Path, "variable", file.Variable, "value", value)

	if err := runReload(ctx, l, opts, file.Reload); err != nil {
		return fmt.Errorf("reload: %w", err)
	}
	return writeFileHash(opts.Home, opts.Env, file.Name, hash)
}
