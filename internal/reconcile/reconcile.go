package reconcile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/kratecorg/kompensator/internal/config"
	"github.com/kratecorg/kompensator/internal/gitsync"
	"github.com/kratecorg/kompensator/internal/proxy"
	"github.com/kratecorg/kompensator/internal/repo"
	"github.com/kratecorg/kompensator/internal/runtime"
	"github.com/kratecorg/kompensator/internal/secrets"
)

// healthTimeout bounds how long a deploy waits for new containers to become
// healthy before giving up and reporting the project as failed.
const healthTimeout = 5 * time.Minute

// Options controls a reconcile run.
type Options struct {
	Home    string
	Env     string // empty means: every environment (in the selected repos)
	Repo    string // empty means: every configured repo; else only this repo
	Stack   string // empty means: every stack the env places here; else only this one
	Project string // empty means: every project of the selected stack; else only this one
	Force   bool   // redeploy even when the desired images are already running; a full run also rewrites files (see forceFiles)
	Prune   bool   // tear down kompensator-managed containers no longer placed here

	// IgnorePause runs even while this home is paused. The pause keeps the cron
	// tick out of a change an operator is driving by hand; a step of that very
	// change must still be able to act, and says so explicitly rather than
	// lifting the pause and racing the scheduler for the rest of the operation.
	IgnorePause bool

	JSONLog bool // pass -json through to node agents (controller mode)
	Logger  *slog.Logger
}

// isNarrowed reports whether the run was restricted to a part of the
// environment. Such a run promises to touch only what it was named, which is
// why it neither prunes nor rewrites the environment's status document: neither
// statement would be true of the environment as a whole.
func (o Options) isNarrowed() bool {
	return o.Stack != ""
}

// forceFiles reports whether --force also rewrites file secrets and managed
// files and re-runs their reload hooks. Only a full run does: a narrowed run
// forces the redeploy of what it named, and a reload hook reaches containers
// beyond that (a proxy reload, a connection-dropping repoint), so there the
// files keep following change detection alone.
func (o Options) forceFiles() bool {
	return o.Force && !o.isNarrowed()
}

// describeScope names a run's narrowing arguments for an error message.
func describeScope(opts Options) string {
	if opts.Project != "" {
		return fmt.Sprintf("project %q of stack %q", opts.Project, opts.Stack)
	}
	return fmt.Sprintf("stack %q", opts.Stack)
}

// Result summarises a reconcile run, counted per project.
type Result struct {
	Deployed int
	InSync   int
	Reloaded int
	Skipped  int
	Failed   int
}

// Run performs a reconcile. On a node agent (node.yml) it does a single local
// pass per environment: sync the followed repo, resolve the stacks/projects
// placed on this node, and deploy any that have drifted. On a controller
// (controller.yml) it instead triggers each participating node's agent —
// locally by re-executing itself with the node's home, or remotely over ssh.
//
// When opts.Env is empty it reconciles every environment found in the selected
// repos; when opts.Repo is empty it acts on every configured repo. opts.Stack
// and opts.Project narrow the run further, down to a single project. The home
// lock is held for the whole run so all environments reconcile atomically with
// respect to other runs.
func Run(ctx context.Context, opts Options) (Result, error) {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	cfg, err := config.Load(opts.Home)
	if err != nil {
		return Result{}, err
	}

	unlock, held, err := lock(opts.Home)
	if err != nil {
		return Result{}, err
	}
	if !held {
		log.Info("another reconcile is in progress, skipping")
		return Result{}, nil
	}
	defer unlock()

	// Checked while holding the lock, not before: an operator who observes an
	// idle lock after setting the marker can then be sure no run is about to
	// start with a stale view of the pause.
	paused, err := isPaused(log, opts.Home)
	if err != nil {
		return Result{}, err
	}
	if paused && !opts.IgnorePause {
		return Result{}, nil
	}
	if paused {
		log.Info("home is paused, running anyway on request", "env", opts.Env)
	}

	envs := []string{opts.Env}
	if opts.Env == "" {
		envs, err = resolveEnvs(ctx, log, opts, cfg)
		if err != nil {
			return Result{}, err
		}
		if len(envs) == 0 {
			log.Info("no environments to reconcile")
			return Result{}, nil
		}
		log.Info("reconciling all environments", "envs", strings.Join(envs, ","))
	}

	var total Result
	for _, env := range envs {
		o := opts
		o.Env = env
		var res Result
		if cfg.IsController() {
			res, err = runController(ctx, log, o, cfg)
		} else {
			res, err = runNode(ctx, log, o, cfg)
		}
		total.add(res)
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// filterRepos returns the configured repos, narrowed to one by name when repo
// is non-empty. An unknown name is an error.
func filterRepos(repos []config.Repo, repo string) ([]config.Repo, error) {
	if repo == "" {
		return repos, nil
	}
	for _, r := range repos {
		if r.Name == repo {
			return []config.Repo{r}, nil
		}
	}
	return nil, fmt.Errorf("repo %q not configured", repo)
}

// resolveEnvs syncs the selected repos and returns the union of environments
// they define, deduplicated and sorted.
func resolveEnvs(ctx context.Context, log *slog.Logger, opts Options, cfg *config.Config) ([]string, error) {
	repos, err := filterRepos(cfg.Repos, opts.Repo)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var envs []string
	for _, r := range repos {
		dest := filepath.Join(config.ReposDir(opts.Home), r.Name)
		commit, err := gitsync.Sync(ctx, r.URL, r.Branch, dest)
		if err != nil {
			return nil, fmt.Errorf("sync repo %q: %w", r.Name, err)
		}
		log.Info("repo synced", "repo", r.Name, "commit", commit)
		es, err := repo.ListEnvironments(dest)
		if err != nil {
			return nil, fmt.Errorf("repo %q: %w", r.Name, err)
		}
		for _, e := range es {
			if !seen[e] {
				seen[e] = true
				envs = append(envs, e)
			}
		}
	}
	sort.Strings(envs)
	return envs, nil
}

// runNode is the node-local reconcile pass (cron and manual entrypoint). The
// home lock is already held by Run.
func runNode(ctx context.Context, log *slog.Logger, opts Options, cfg *config.Config) (Result, error) {
	log = log.With("node", cfg.NodeName, "env", opts.Env)
	log.Info("reconcile started")

	repos, err := filterRepos(cfg.Repos, opts.Repo)
	if err != nil {
		return Result{}, err
	}

	var total Result
	scopeFound := false
	for _, r := range repos {
		dest := filepath.Join(config.ReposDir(opts.Home), r.Name)
		commit, err := gitsync.Sync(ctx, r.URL, r.Branch, dest)
		if err != nil {
			return total, fmt.Errorf("sync repo %q: %w", r.Name, err)
		}
		log.Info("repo synced", "repo", r.Name, "commit", commit)

		names := runtime.Names{
			Repo: r.Name, Node: cfg.NodeName,
			IncludeRepo: cfg.Naming.UseRepo(), IncludeNode: cfg.Naming.UseNode(),
		}
		res, found, rerr := reconcileRepo(ctx, log, names, opts, dest)
		total.add(res)
		scopeFound = scopeFound || found

		// A narrowed run looked at one part of the environment. Pruning would tear
		// down projects it never considered, and the status document would record a
		// convergence of the whole environment that was never attempted — the very
		// two statements a pipeline reads. Both are left as the last full run wrote
		// them.
		if opts.isNarrowed() {
			if rerr != nil {
				return total, fmt.Errorf("reconcile repo %q: %w", r.Name, rerr)
			}
			continue
		}

		// Prune runs after convergence so a Blue/Green switch has already stopped
		// the idle color; only whole projects the desired state no longer places
		// here remain to tear down. It is best-effort cleanup: a failure is logged
		// but does not fail the reconcile.
		if opts.Prune {
			if err := pruneOrphans(ctx, log, names, opts, dest); err != nil {
				log.Warn("prune orphans failed", "repo", r.Name, "env", opts.Env, "error", err)
			}
		}

		// Finalise the environment's status document regardless of outcome, so a
		// partial failure is recorded as unhealthy for the pipeline to observe.
		// Publishing to git is gated on the node opting in.
		if err := finalizeNodeStatus(ctx, log, opts, cfg, r, dest, names, commit, total); err != nil {
			log.Error("write status failed", "error", err)
		}
		if rerr != nil {
			return total, fmt.Errorf("reconcile repo %q: %w", r.Name, rerr)
		}
	}

	// A narrowing argument that named nothing is a typo, not a no-op: reporting
	// success here would tell an operator their surgical step ran when it did not.
	if opts.isNarrowed() && !scopeFound {
		return total, fmt.Errorf("%s is not declared in env %q", describeScope(opts), opts.Env)
	}

	log.Info("reconcile finished",
		"deployed", total.Deployed,
		"in_sync", total.InSync,
		"reloaded", total.Reloaded,
		"skipped", total.Skipped,
		"failed", total.Failed,
	)
	if total.Failed > 0 {
		return total, fmt.Errorf("%d project(s) failed to reconcile", total.Failed)
	}
	return total, nil
}

// finalizeNodeStatus records the run-level outcome of a node reconcile into the
// environment's status document: the reconciled repo commit, a timestamp, the
// overall health, and a fresh per-service running snapshot. It preserves the
// per-project config fingerprints written incrementally during the reconcile.
//
// Healthy is the deploy signal a pipeline waits on: it is true only when no
// project failed to reconcile (every project either deployed and became
// healthy, was already in sync, or had nothing to deploy). The per-service
// detail is recorded for observability and is not part of that signal.
//
// When the node enables status write-back, the saved document is also published
// to git so a CI pipeline can observe DesiredCommit and Healthy.
func finalizeNodeStatus(ctx context.Context, log *slog.Logger, opts Options, cfg *config.Config, r config.Repo, repoRoot string, names runtime.Names, commit string, res Result) error {
	d, err := loadStatusDoc(opts.Home, opts.Env)
	if err != nil {
		return err
	}
	d.Node = cfg.NodeName
	d.Env = opts.Env
	d.DesiredCommit = commit
	d.ReconciledAt = time.Now().UTC().Format(time.RFC3339)
	d.Healthy = res.Failed == 0

	// Refresh the per-service running snapshot. A best-effort collection: if the
	// docker query fails we still persist the run-level fields (commit, health)
	// rather than lose the whole document.
	rows, err := statusEnv(ctx, repoRoot, names, statusTarget{node: cfg.NodeName}, opts.Env)
	if err != nil {
		log.Warn("collect status snapshot failed, recording run-level fields only", "error", err)
	} else {
		byProject := map[string]map[string][]ServiceStatus{}
		for _, r := range rows {
			key := deployKey(r.Stack, r.Project)
			if byProject[key] == nil {
				byProject[key] = map[string][]ServiceStatus{}
			}
			byProject[key][r.Service] = append(byProject[key][r.Service], r)
		}
		for key, svcs := range byProject {
			p := d.project(key)
			p.Services = make(map[string]serviceState, len(svcs))
			for svc, srows := range svcs {
				p.Services[svc] = summarizeService(srows)
			}
		}
	}

	if err := d.save(opts.Home, opts.Env); err != nil {
		return err
	}
	log.Info("status written", "env", opts.Env, "commit", commit, "healthy", d.Healthy)

	if cfg.StatusWriteback {
		if err := publishStatus(ctx, log, opts, cfg, r); err != nil {
			return fmt.Errorf("publish status: %w", err)
		}
	}
	return nil
}

// summarizeService folds the per-container status rows of a single service into
// one observed state: the serving color when in sync, otherwise whatever is
// running, otherwise the desired tag with InSync false.
func summarizeService(rows []ServiceStatus) serviceState {
	for _, r := range rows {
		if r.State() == "in-sync" {
			return serviceState{Tag: refTag(r.Desired), Color: r.Color, Health: r.Health, InSync: true}
		}
	}
	for _, r := range rows {
		if r.Running != "" {
			return serviceState{Tag: refTag(r.Running), Color: r.Color, Health: r.Health, InSync: false}
		}
	}
	st := serviceState{InSync: false}
	for _, r := range rows {
		if r.Desired != "" {
			st.Tag = refTag(r.Desired)
		}
	}
	return st
}

// refTag returns the tag portion of an "image:tag" reference, or the whole
// string when it carries no tag.
func refTag(ref string) string {
	if i := strings.LastIndex(ref, ":"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// statusKeepCommits bounds the node's status branch to a small rolling window of
// recent reconciles: enough to debug the last few runs, never growing without
// bound.
const statusKeepCommits = 10

// statusBranch is the git branch a node publishes its status to. It derives
// from the deployed branch so a repo can carry several deploy lines, each with
// its own per-node status, e.g. "kompensator-status/customer03". A "-status"
// suffix (rather than nesting under the branch name) is required: git stores
// refs as files, so "github.com/kratecorg/kompensator/status/customer03" would collide with the
// existing "kompensator" ref (directory/file conflict).
func statusBranch(deployBranch, node string) string {
	if deployBranch == "" {
		deployBranch = "main"
	}
	return deployBranch + "-status/" + node
}

// gatherStatusFiles reads the node's local status documents, returning them
// keyed by their path on the status branch ("status/<env>.yml"). Publishing the
// whole set keeps the branch a faithful mirror of the node's local status, so
// one env's publish never drops another's.
func gatherStatusFiles(home string) (map[string][]byte, error) {
	dir := statusDir(home)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string][]byte{}, nil
		}
		return nil, err
	}
	files := map[string][]byte{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		files["status/"+e.Name()] = data
	}
	return files, nil
}

// publishStatus pushes the node's local status documents to its status branch.
// It is a no-op for content that has not changed since the last publish.
//
// Unless the node opts into StatusWritebackAlways, a run whose only change is the
// refreshed reconciledAt timestamp is skipped, so a node reconciling on a tight
// schedule does not force-push an otherwise identical status every run.
func publishStatus(ctx context.Context, log *slog.Logger, opts Options, cfg *config.Config, r config.Repo) error {
	files, err := gatherStatusFiles(opts.Home)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	branch := statusBranch(r.Branch, cfg.NodeName)
	gitDir := filepath.Join(opts.Home, "status-git", r.Name)
	if !cfg.StatusWritebackAlways {
		changed, err := statusChangedSincePublish(gitDir, files)
		if err != nil {
			return err
		}
		if !changed {
			log.Debug("status unchanged since last publish, skipping", "branch", branch)
			return nil
		}
	}
	if err := gitsync.PublishStatusBranch(ctx, gitDir, r.URL, branch, files, statusKeepCommits); err != nil {
		return err
	}
	log.Info("status published", "branch", branch)
	return nil
}

// statusChangedSincePublish reports whether the freshly gathered status files
// differ from the ones last published to gitDir, ignoring the reconciledAt
// timestamp so a mere heartbeat does not count as a change. A missing gitDir
// (first publish) counts as changed.
func statusChangedSincePublish(gitDir string, files map[string][]byte) (bool, error) {
	published, err := gatherStatusFiles(gitDir)
	if err != nil {
		return false, err
	}
	if len(published) != len(files) {
		return true, nil
	}
	for path, content := range files {
		old, ok := published[path]
		if !ok {
			return true, nil
		}
		if !bytes.Equal(stripReconciledAt(old), stripReconciledAt(content)) {
			return true, nil
		}
	}
	return false, nil
}

// stripReconciledAt removes the reconciledAt line from a status document so two
// documents that differ only in their timestamp compare equal.
func stripReconciledAt(doc []byte) []byte {
	lines := bytes.Split(doc, []byte("\n"))
	kept := lines[:0]
	for _, line := range lines {
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte("reconciledAt:")) {
			continue
		}
		kept = append(kept, line)
	}
	return bytes.Join(kept, []byte("\n"))
}

// environment. Nodes are processed one at a time so a Blue/Green rollout never
// runs on two nodes simultaneously. A failure on one node is recorded and the
// rest still run. The home lock is already held by Run.
func runController(ctx context.Context, log *slog.Logger, opts Options, cfg *config.Config) (Result, error) {
	clog := log.With("controller", true, "env", opts.Env)
	clog.Info("controller reconcile started")

	targets, err := reconcileTargets(ctx, clog, opts, cfg)
	if err != nil {
		return Result{}, err
	}
	if len(targets) == 0 {
		clog.Info("no nodes participate in env")
		return Result{}, nil
	}

	var failed int
	for _, t := range targets {
		nlog := clog.With("node", t.name)
		nlog.Info("triggering node reconcile", "location", t.loc.Path, "remote", !t.loc.Local)
		if err := triggerReconcile(ctx, t.loc, opts); err != nil {
			nlog.Error("node reconcile failed", "error", err)
			failed++
			continue
		}
		nlog.Info("node reconcile ok")
	}

	clog.Info("controller reconcile finished", "nodes", len(targets), "failed", failed)
	if failed > 0 {
		return Result{Failed: failed}, fmt.Errorf("%d of %d node(s) failed to reconcile", failed, len(targets))
	}
	return Result{}, nil
}

// reconcileTarget is one node the controller will trigger.
type reconcileTarget struct {
	name string
	loc  repo.Location
}

// reconcileTargets syncs the controller's repos and returns the nodes that run
// at least one stack of the environment, deduplicated by LOCATION (host+path).
// Two repos that share a node name but point at different homes are distinct
// targets; the same home reached via two repos is triggered once. Every such
// node must declare a location so the controller can reach it.
func reconcileTargets(ctx context.Context, log *slog.Logger, opts Options, cfg *config.Config) ([]reconcileTarget, error) {
	repos, err := filterRepos(cfg.Repos, opts.Repo)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var targets []reconcileTarget
	for _, r := range repos {
		dest := filepath.Join(config.ReposDir(opts.Home), r.Name)
		commit, err := gitsync.Sync(ctx, r.URL, r.Branch, dest)
		if err != nil {
			return nil, fmt.Errorf("sync repo %q: %w", r.Name, err)
		}
		log.Info("repo synced", "repo", r.Name, "commit", commit)

		env, err := repo.LoadEnvironment(dest, opts.Env)
		if err != nil {
			// This repo does not define the environment; nothing to trigger.
			log.Info("env not defined in repo, skipping", "repo", r.Name, "env", opts.Env)
			continue
		}
		inv, err := repo.LoadInventory(dest)
		if err != nil {
			return nil, fmt.Errorf("repo %q: %w", r.Name, err)
		}
		for _, n := range inv.Nodes {
			if !opts.Prune && !env.RunsOnNode(n.Name) {
				continue // every stack pinned away from this node
			}
			// With --prune, trigger every node of the env — including those that
			// now run none of its stacks — so each can tear down its own orphans
			// (e.g. a stack pinned entirely away leaves a node running nothing but
			// still holding the old containers).
			if n.Location == "" {
				return nil, fmt.Errorf("node %q has no location; controller cannot trigger reconcile", n.Name)
			}
			loc, err := repo.ParseLocation(n.Location)
			if err != nil {
				return nil, fmt.Errorf("node %q: %w", n.Name, err)
			}
			key := loc.String()
			if seen[key] {
				continue
			}
			seen[key] = true
			targets = append(targets, reconcileTarget{name: n.Name, loc: loc})
		}
	}
	return targets, nil
}

// triggerReconcile runs the node agent for one node. A local node is reached by
// re-executing this binary with the node's home; a remote node over ssh, where
// the agent binary lives next to its config inside the node home
// (<home>/kompensator). The agent's own logs stream to the controller's stderr.
func triggerReconcile(ctx context.Context, loc repo.Location, opts Options) error {
	global := []string{"-home", loc.Path}
	if opts.JSONLog {
		global = append(global, "-json")
	}
	sub := []string{"reconcile"}
	if opts.Force {
		sub = append(sub, "--force")
	}
	if opts.Prune {
		sub = append(sub, "--prune")
	}
	if opts.IgnorePause {
		sub = append(sub, "--ignore-pause")
	}
	sub = append(sub, opts.Env)
	if opts.Stack != "" {
		sub = append(sub, opts.Stack)
	}
	if opts.Project != "" {
		sub = append(sub, opts.Project)
	}

	var cmd *exec.Cmd
	if loc.Local {
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve own binary: %w", err)
		}
		cmd = exec.CommandContext(ctx, self, append(global, sub...)...)
	} else {
		agentBin := loc.Path + "/kompensator"
		sshArgs := []string{"-o", "BatchMode=yes"}
		if loc.Port != "" {
			sshArgs = append(sshArgs, "-p", loc.Port)
		}
		target := loc.Host
		if loc.User != "" {
			target = loc.User + "@" + loc.Host
		}
		remote := append([]string{agentBin}, append(global, sub...)...)
		sshArgs = append(sshArgs, target, strings.Join(remote, " "))
		cmd = exec.CommandContext(ctx, "ssh", sshArgs...)
	}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// reconcileRepo reconciles the stacks this environment places on the node,
// narrowed to opts.Stack and opts.Project when they are set. The bool reports
// whether the narrowing named a stack this repo declares, so the caller can
// tell a typo apart from a repo that simply does not define the environment.
func reconcileRepo(ctx context.Context, log *slog.Logger, names runtime.Names, opts Options, repoRoot string) (Result, bool, error) {
	var res Result

	env, err := repo.LoadEnvironment(repoRoot, opts.Env)
	if err != nil {
		// This repo does not define the environment; nothing to do here.
		log.Info("env not defined in this repo, skipping repo", "repo", repoRoot, "env", opts.Env)
		return res, false, nil
	}
	if !env.RunsOnNode(names.Node) {
		log.Info("node runs no stack of this env, skipping repo", "repo", repoRoot, "node", names.Node)
		return res, false, nil
	}
	if len(env.Stacks) == 0 {
		log.Info("env hosts no stacks")
		return res, false, nil
	}

	// A narrowed run is validated before anything is touched: a mistyped stack or
	// project must fail without having written a file or run a reload hook.
	if opts.isNarrowed() {
		found, err := checkScope(repoRoot, env, opts)
		if err != nil {
			return res, found, err
		}
		if !found {
			log.Info("stack not declared in this repo's env, skipping repo", "repo", repoRoot, "stack", opts.Stack)
			return res, false, nil
		}
	}

	// Phase 0: create the environment's shared networks/volumes before any stack
	// deploys, so no project has to own a cross-stack resource.
	if err := ensureResources(ctx, log, names, opts.Env, "", env.Networks, env.Volumes); err != nil {
		return res, false, fmt.Errorf("env %q resources: %w", opts.Env, err)
	}

	// Phase 0b: materialise file secrets before any project deploys, so a bind-
	// mounted secret is on disk when its consumer starts and a "recreate" reload
	// can invalidate the consumer's fingerprint ahead of the deploy loop. This
	// runs for a narrowed run too: delivering a declared value to a consumer that
	// can reread it is what lets an operator repoint a running container without
	// deploying anything around it.
	if err := materializeFileSecrets(ctx, log, names, opts, repoRoot, env); err != nil {
		return res, false, fmt.Errorf("env %q file secrets: %w", opts.Env, err)
	}
	if err := materializeManagedFiles(ctx, log, names, opts, env); err != nil {
		return res, false, fmt.Errorf("env %q managed files: %w", opts.Env, err)
	}

	scopeFound := false
	for _, placement := range env.Stacks {
		stackName := placement.Name
		if opts.Stack != "" {
			if stackName != opts.Stack {
				continue
			}
			// Recorded on the declaration, not on the placement: a stack that this
			// node does not host is a legitimate no-op, not a mistyped argument.
			scopeFound = true
		}
		if !placement.StackRunsOn(names.Node) {
			log.Info("stack not placed on this node, skipping", "stack", stackName, "node", names.Node)
			continue
		}

		// Ensure the stack's reverse-proxy dynamic-config directory exists before
		// its projects deploy: the stack's managed proxy bind-mounts it (PROXY_DIR)
		// and Blue/Green projects write color-switch files into it.
		if err := os.MkdirAll(proxyDir(opts.Home, names.Repo, opts.Env, stackName), 0o755); err != nil {
			return res, scopeFound, fmt.Errorf("create proxy dir: %w", err)
		}

		stack, err := repo.LoadStack(repoRoot, stackName)
		if err != nil {
			return res, scopeFound, fmt.Errorf("stack %q: %w", stackName, err)
		}
		if err := requireProject(stack, opts.Project); err != nil {
			return res, scopeFound, fmt.Errorf("stack %q: %w", stackName, err)
		}
		if err := validateProxyBindings(stack); err != nil {
			return res, scopeFound, err
		}
		// A stack whose every project is pinned away from this node has nothing to
		// run here — not even its managed proxy, which exists only to front the
		// stack's local projects. The stack-level pin (StackRunsOn) alone is too
		// coarse: it stays true when the projects carry their own (excluding) pins,
		// so without this check the proxy would deploy on a node with no backends.
		if !stackHasProjectOn(placement, stack, names.Node) {
			log.Info("stack has no project on this node, skipping (incl. managed proxy)", "stack", stackName, "node", names.Node)
			continue
		}
		// Phase 0 (per stack): create the stack's networks/volumes before any of
		// its projects — or its managed proxy — deploy, so projects only ever join
		// them as external and deploy order no longer encodes who owns a network.
		if err := ensureResources(ctx, log, names, opts.Env, stackName, stack.Networks, stack.Volumes); err != nil {
			return res, scopeFound, fmt.Errorf("stack %q resources: %w", stackName, err)
		}
		state, err := repo.LoadStackState(repoRoot, opts.Env, stackName)
		if err != nil {
			return res, scopeFound, fmt.Errorf("stack %q: %w", stackName, err)
		}
		// Variables resolve in nested scopes, broad to narrow, each layer
		// overriding the previous (see repository-layout.md):
		//   stack defaults < env < env+node < stack-placement < stack-placement+node
		//   < project-placement < project-placement+node < secrets.
		// The declared-variable layers are folded per project by ResolveVariables;
		// the stack's decrypted secrets win over all of them.
		var proxyNets []string
		if stack.Proxy != nil {
			for _, n := range stack.Proxy.Networks {
				proxyNets = append(proxyNets, expandIdentity(n.Name, names, opts.Env, stackName))
			}
		}
		secretVars, err := loadSecretVars(opts.Home, repoRoot, opts.Env, stackName)
		if err != nil {
			return res, scopeFound, fmt.Errorf("stack %q secrets: %w", stackName, err)
		}
		for _, p := range stack.Projects {
			if opts.Project != "" && p.Name != opts.Project {
				continue
			}
			if !placement.ProjectRunsOn(p.Name, names.Node) {
				log.Info("project not placed on this node, skipping", "stack", stackName, "project", p.Name, "node", names.Node)
				continue
			}
			vars := repo.ResolveVariables(stack.Variables, env, placement, p.Name, names.Node)
			for k, v := range secretVars {
				vars[k] = v
			}
			if err := reconcileProject(ctx, log, names, opts, repoRoot, stackName, p, vars, state[p.Name], proxyNets, &res); err != nil {
				log.Error("project reconcile failed", "stack", stackName, "project", p.Name, "error", err)
				res.Failed++
			}
		}

		// The stack's managed proxy is deployed last: it routes to the projects
		// above, so they (and the network a project owns) must exist first. A run
		// narrowed to one project leaves it alone: the proxy is a project of its own
		// and fronts siblings this run was told not to touch.
		if stack.Proxy != nil && opts.Project == "" {
			// The proxy is not a project, so it sees only the stack-wide variable
			// layers (stack defaults < env < env+node < placement < placement+node).
			proxyVars := repo.ResolveVariables(stack.Variables, env, placement, "", names.Node)
			if err := reconcileManagedProxy(ctx, log, names, opts, stackName, *stack.Proxy, proxyVars, &res); err != nil {
				log.Error("managed proxy reconcile failed", "stack", stackName, "proxy", stack.Proxy.Name, "error", err)
				res.Failed++
			}
		}
	}
	return res, scopeFound, nil
}

// checkScope validates a narrowed run's arguments against the repo before the
// run has any effect. The bool reports whether the environment declares the
// named stack at all; an error means the stack is declared but cannot be
// loaded or does not declare the named project.
func checkScope(repoRoot string, env repo.Environment, opts Options) (bool, error) {
	declared := false
	for _, placement := range env.Stacks {
		if placement.Name == opts.Stack {
			declared = true
			break
		}
	}
	if !declared {
		return false, nil
	}
	stack, err := repo.LoadStack(repoRoot, opts.Stack)
	if err != nil {
		return true, fmt.Errorf("stack %q: %w", opts.Stack, err)
	}
	if err := requireProject(stack, opts.Project); err != nil {
		return true, fmt.Errorf("stack %q: %w", opts.Stack, err)
	}
	return true, nil
}

// requireProject checks the stack declares the named project, so a mistyped
// narrowing argument fails the run instead of quietly reconciling nothing. An
// empty name selects the whole stack and always passes.
func requireProject(stack repo.Stack, project string) error {
	if project == "" {
		return nil
	}
	for _, p := range stack.Projects {
		if p.Name == project {
			return nil
		}
	}
	return fmt.Errorf("project %q not declared", project)
}

// ensureResources creates the docker networks and volumes declared on a stack
// or environment before its projects deploy (Phase 0). Resource names carry the
// identity built-ins (${STACK_PREFIX} etc.), resolved here. Creation is
// idempotent; an already-existing resource is left untouched and nothing is
// ever deleted (a removed declaration just stops being asserted — a stray
// network/volume is harmless and a volume may hold data). For an env-level
// resource stack is "".
func ensureResources(ctx context.Context, log *slog.Logger, names runtime.Names, env, stack string, networks, volumes []repo.ManagedResource) error {
	for _, n := range networks {
		name := expandIdentity(n.Name, names, env, stack)
		if name == "" {
			continue
		}
		created, err := runtime.EnsureNetwork(ctx, "", name, n.Driver, n.Options)
		if err != nil {
			return err
		}
		if created {
			log.Info("network created", "network", name)
		}
	}
	for _, v := range volumes {
		name := expandIdentity(v.Name, names, env, stack)
		if name == "" {
			continue
		}
		created, err := runtime.EnsureVolume(ctx, "", name, v.Driver, v.Options)
		if err != nil {
			return err
		}
		if created {
			log.Info("volume created", "volume", name)
		}
	}
	return nil
}

// validateProxyBindings checks that every project proxy binding in the stack
// resolves to the stack's managed proxy. A binding without a managed proxy, or
// targeting a name the stack does not provide, is a configuration error caught
// here rather than producing routes nothing serves.
func validateProxyBindings(stack repo.Stack) error {
	for _, p := range stack.Projects {
		for _, b := range p.Proxy {
			if stack.Proxy == nil {
				return fmt.Errorf("stack %q project %q declares a proxy binding but the stack has no managed proxy", stack.Name, p.Name)
			}
			if t := b.TargetName(); t != stack.Proxy.Name {
				return fmt.Errorf("stack %q project %q proxy binding targets %q but the stack only provides proxy %q", stack.Name, p.Name, t, stack.Proxy.Name)
			}
		}
	}
	return nil
}

// loadSecretVars decrypts the stack's secrets file for the environment, if one
// exists, using the node's own age identity. It returns nil when no secrets
// file is present. A present file with no usable identity (e.g. the node was
// provisioned before secrets support, or is not a recipient) is an error so a
// missing secret never silently degrades a deploy.
func loadSecretVars(home, repoRoot, env, stack string) (map[string]string, error) {
	path := repo.SecretsFile(repoRoot, env, stack)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return secrets.DecryptMap(secrets.KeyPath(home), data)
}

// computeConfigHash fingerprints everything that influences a deploy but is not
// captured by the image tags: the compose file content, the effective deploy
// environment (sorted KEY=value entries: variables, secrets and image refs) and
// mountHash, the content of bind-mounted repo files ("" when not applicable).
// Two deploys with the same fingerprint are equivalent. The secret values feed
// the one-way hash only, so the fingerprint never leaks them.
//
// "Effective" means: only the variables the compose file actually interpolates.
// The deploy env holds every variable of the stack, but compose passes on just
// the ones its model references, so a variable outside that set cannot reach a
// container and must not force a recreate. That is what lets a stack-wide
// variable steer kompensator itself — e.g. the source of a managed file — while
// leaving unrelated projects untouched.
func computeConfigHash(ctx context.Context, composeFile string, extraEnv []string, mountHash string) (string, error) {
	data, err := os.ReadFile(composeFile)
	if err != nil {
		return "", err
	}
	used, err := runtime.ComposeVariables(ctx, composeFile, append(os.Environ(), extraEnv...))
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write(data)
	h.Write([]byte{0})
	for _, e := range selectUsedEnv(extraEnv, used) {
		h.Write([]byte(e))
		h.Write([]byte{0})
	}
	// Only folded in when present, so projects without repo mounts keep their hash.
	if mountHash != "" {
		h.Write([]byte("mounts=" + mountHash))
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// selectUsedEnv keeps the KEY=value entries whose key the compose model
// references, preserving the caller's ordering.
func selectUsedEnv(extraEnv []string, used map[string]bool) []string {
	kept := make([]string, 0, len(extraEnv))
	for _, e := range extraEnv {
		key, _, found := strings.Cut(e, "=")
		if found && used[key] {
			kept = append(kept, e)
		}
	}
	return kept
}

// proxyDir is the node-local directory a file-based reverse proxy watches for
// dynamic configuration, scoped per deployment-repo, environment and stack.
// kompensator writes Blue/Green color-switch files here, exposes it to compose
// as PROXY_DIR, and bind-mounts it into the stack's managed proxy. The repo
// segment keeps multiple deployment repos from colliding; the per-stack scope
// keeps stacks fully isolated (one stack can never see or overwrite another's
// routes). A synthesized managed proxy's compose file lives in a ".proxy"
// subdirectory of this path.
func proxyDir(home, repo, env, stack string) string {
	return filepath.Join(home, "proxy", repo, env, stack)
}

// deployKey identifies a project's fingerprint within an environment's status
// document. It is color-independent so a Blue/Green project keeps one entry
// across color switches.
func deployKey(stack, project string) string {
	return stack + "/" + project
}

// readDeployHash returns the last deployed config fingerprint for a project, or
// "" when none was recorded yet (treated as drift so the next reconcile
// re-establishes the baseline). The fingerprint lives in the environment's
// status document.
func readDeployHash(home, env, stack, project string) string {
	d, err := loadStatusDoc(home, env)
	if err != nil {
		return ""
	}
	if p := d.Projects[deployKey(stack, project)]; p != nil {
		return p.ConfigHash
	}
	return ""
}

// writeDeployHash records the config fingerprint of the deploy just performed,
// updating only that project's entry in the environment's status document and
// leaving every other field (and other projects) untouched, so a partial
// reconcile still persists the progress it made.
func writeDeployHash(home, env, stack, project, hash string) error {
	d, err := loadStatusDoc(home, env)
	if err != nil {
		return err
	}
	if d.Env == "" {
		d.Env = env
	}
	d.project(deployKey(stack, project)).ConfigHash = hash
	return d.save(home, env)
}

// readActiveColor returns the Blue/Green color the proxy was last pointed at
// for a project, or "" when none is recorded.
func readActiveColor(home, env, stack, project string) string {
	d, err := loadStatusDoc(home, env)
	if err != nil {
		return ""
	}
	if p := d.Projects[deployKey(stack, project)]; p != nil {
		return p.ActiveColor
	}
	return ""
}

// recordSwitch records that the proxy now points at color and which config
// fingerprint that color was deployed with, in one write: a reader never sees
// the new color with the old fingerprint. It leaves the document alone when
// both are already recorded, so an in-sync run does not rewrite it.
func recordSwitch(home, env, stack, project, color, hash string) error {
	d, err := loadStatusDoc(home, env)
	if err != nil {
		return err
	}
	if p := d.Projects[deployKey(stack, project)]; p != nil && p.ActiveColor == color && p.ConfigHash == hash {
		return nil
	}
	if d.Env == "" {
		d.Env = env
	}
	p := d.project(deployKey(stack, project))
	p.ActiveColor = color
	p.ConfigHash = hash
	return d.save(home, env)
}

// invalidateDeployHash clears a project's recorded config fingerprint so the
// next deploy pass treats it as drifted and recreates it. It is used by the
// "recreate" secret reload strategy: after a bind-mounted file secret changed,
// the consuming project must be recreated to pick it up. A missing fingerprint
// makes the deploy recreate every container (see mustRecreateAll).
func invalidateDeployHash(home, env, stack, project string) error {
	d, err := loadStatusDoc(home, env)
	if err != nil {
		return err
	}
	if p := d.Projects[deployKey(stack, project)]; p != nil && p.ConfigHash != "" {
		p.ConfigHash = ""
		return d.save(home, env)
	}
	return nil
}

// readSecretHash returns the content hash of the file secret last materialised
// on this node, or "" when it has never been written.
func readSecretHash(home, env, name string) string {
	d, err := loadStatusDoc(home, env)
	if err != nil {
		return ""
	}
	return d.Secrets[name]
}

// writeSecretHash records the content hash of a just-materialised file secret,
// leaving every other field of the status document untouched.
func writeSecretHash(home, env, name, hash string) error {
	d, err := loadStatusDoc(home, env)
	if err != nil {
		return err
	}
	if d.Env == "" {
		d.Env = env
	}
	if d.Secrets == nil {
		d.Secrets = map[string]string{}
	}
	d.Secrets[name] = hash
	return d.save(home, env)
}

// readFileHash returns the content hash of the managed file last written on
// this node, or "" when it has never been written.
func readFileHash(home, env, name string) string {
	d, err := loadStatusDoc(home, env)
	if err != nil {
		return ""
	}
	return d.Files[name]
}

// writeFileHash records the content hash of a just-written managed file,
// leaving every other field of the status document untouched.
func writeFileHash(home, env, name, hash string) error {
	d, err := loadStatusDoc(home, env)
	if err != nil {
		return err
	}
	if d.Env == "" {
		d.Env = env
	}
	if d.Files == nil {
		d.Files = map[string]string{}
	}
	d.Files[name] = hash
	return d.save(home, env)
}

// reconcileProject brings one compose project to its desired state, using its
// Blue/Green or recreate strategy.
func reconcileProject(ctx context.Context, log *slog.Logger, names runtime.Names, opts Options, repoRoot, stack string, p repo.Project, vars map[string]string, desired map[string]repo.ServiceImage, proxyNets []string, res *Result) error {
	plog := log.With("stack", stack, "project", p.Name, "strategy", p.Strategy)

	if len(desired) == 0 {
		plog.Warn("no desired state for project, skipping")
		res.Skipped++
		return nil
	}
	for svc, si := range desired {
		if si.Image == "" || si.Tag == "" {
			plog.Warn("service has no image/tag, skipping project", "service", svc)
			res.Skipped++
			return nil
		}
	}

	extraEnv, desiredRefs := buildEnv(names, opts.Env, stack, p.Name, proxyDir(opts.Home, names.Repo, opts.Env, stack), vars, desired)
	composeFile := repo.ComposeFile(repoRoot, stack, p)

	// The config hash folds the compose file and the effective deploy env
	// (variables, secrets and image refs) into one fingerprint. It lets a
	// reconcile detect changes that leave the image tags untouched — a changed
	// variable, secret or compose file — which image comparison alone misses.
	// Bind-mounted repo files are part of it too, unless the project reloads
	// them live; then they are tracked separately so a change signals instead.
	mounts, err := repoBindMounts(ctx, repoRoot, composeFile, extraEnv)
	if err != nil {
		return fmt.Errorf("bind mounts: %w", err)
	}
	mountHash, err := hashMounts(repoRoot, mounts)
	if err != nil {
		return err
	}
	hashedMounts := mountHash
	if p.Reload != nil {
		hashedMounts = ""
	}
	configHash, err := computeConfigHash(ctx, composeFile, extraEnv, hashedMounts)
	if err != nil {
		return fmt.Errorf("config hash: %w", err)
	}

	deployedBefore := res.Deployed
	if p.BlueGreen() {
		stopDelay, delayErr := p.StopDelayDuration()
		if delayErr != nil {
			return delayErr
		}
		err = blueGreenProject(ctx, plog, names, opts, composeFile, stack, p.Name, extraEnv, desiredRefs, configHash, p.Proxy, proxyNets, stopDelay, res)
	} else {
		err = recreateProject(ctx, plog, names, opts, composeFile, stack, p.Name, extraEnv, desiredRefs, configHash, mountHash, p.Proxy, proxyNets, res)
	}
	if err != nil {
		return err
	}
	deployed := res.Deployed > deployedBefore
	if p.Reload == nil {
		if !deployed {
			return nil
		}
		// Record the mount content the containers now run on, so the next
		// deploy can tell whether it changed (see mustRecreateAll).
		return writeMountHash(opts.Home, opts.Env, stack, p.Name, mountHash)
	}
	return reloadOnMountChange(ctx, plog, opts, stack, p, mounts, mountHash, deployed, res)
}

// mustRecreateAll reports whether a recreate deploy has to recreate every
// container of the project instead of leaving the choice to Compose, which only
// recreates the services whose definition changed. That is the case for
// everything Compose cannot see:
//
//   - --force, which asks for exactly that;
//   - no recorded fingerprint: a first deploy, a lost status document, or a
//     file secret / managed file that invalidated it to get its consumer
//     recreated (see invalidateDeployHash);
//   - changed content of bind-mounted repo files since the last deploy.
//
// Any other drift — an image tag, a variable, the compose file itself — shows
// in the service definitions, so Compose recreates just the affected services
// and the rest of the project keeps running.
func mustRecreateAll(force bool, deployedConfigHash, deployedMountHash, mountHash string) bool {
	return force || deployedConfigHash == "" || deployedMountHash != mountHash
}

// recreateProject deploys a project in place (no color). Used for projects that
// cannot run two colors at once, e.g. a database. A recreate project may still
// declare proxy bindings; its single (color-less) set of containers is the
// proxy backend, re-asserted on every reconcile.
//
// A deploy recreates only the services Compose sees a change in, unless the
// drift is one Compose cannot see (mustRecreateAll): then every container of
// the project is recreated.
func recreateProject(ctx context.Context, log *slog.Logger, names runtime.Names, opts Options, composeFile, stack, project string, extraEnv []string, desiredRefs map[string]string, configHash, mountHash string, proxyBindings []repo.ProxyBinding, proxyNets []string, res *Result) error {
	proj := names.Project(opts.Env, stack, project, "")

	running, err := runtime.ProjectImages(ctx, "", proj)
	if err != nil {
		return err
	}
	imagesInSync := imagesMatch(running, desiredRefs)
	deployedHash := readDeployHash(opts.Home, opts.Env, stack, project)
	if imagesInSync && deployedHash == configHash && !opts.Force {
		log.Info("in sync", "images", describeRefs(desiredRefs))
		// Re-assert the proxy route (idempotent, repairs a lost dynamic file).
		if err := switchProxy(ctx, log, names, opts, stack, project, "", proxyBindings, proxyNets); err != nil {
			return err
		}
		res.InSync++
		return nil
	}

	recreateAll := mustRecreateAll(opts.Force, deployedHash, readMountHash(opts.Home, opts.Env, stack, project), mountHash)
	reason := "drift detected, deploying"
	switch {
	case opts.Force:
		reason = "force redeploy (recreate)"
	case imagesInSync:
		reason = "config changed, deploying"
	}
	scope := "changed services"
	if recreateAll {
		scope = "all services"
	}
	log.Info(reason, "recreate", scope, "running", describeImages(running), "desired", describeRefs(desiredRefs))

	labels := runtime.Labels{Repo: names.Repo, Node: names.Node, Env: opts.Env, Stack: stack, Project: project}
	if err := runtime.Deploy(ctx, composeFile, proj, labels, extraEnv, recreateAll); err != nil {
		return err
	}
	if err := runtime.WaitHealthy(ctx, proj, healthTimeout); err != nil {
		return fmt.Errorf("project not healthy: %w", err)
	}
	got, err := runtime.ProjectImages(ctx, "", proj)
	if err != nil {
		return err
	}
	if !imagesMatch(got, desiredRefs) {
		return fmt.Errorf("after deploy, running images %s != desired %s", describeImages(got), describeRefs(desiredRefs))
	}
	// Point the proxy at the freshly deployed containers (no-op without bindings).
	if err := switchProxy(ctx, log, names, opts, stack, project, "", proxyBindings, proxyNets); err != nil {
		return err
	}
	if err := writeDeployHash(opts.Home, opts.Env, stack, project, configHash); err != nil {
		return err
	}

	log.Info("deployed", "images", describeRefs(desiredRefs))
	res.Deployed++
	return nil
}

// blueGreenProject deploys a project into the idle color, waits for it to
// become healthy, points the environment's reverse proxy at it (when the
// project declares one), waits stopDelay for the proxy to apply the route, then
// stops the previously active color.
func blueGreenProject(ctx context.Context, log *slog.Logger, names runtime.Names, opts Options, composeFile, stack, project string, extraEnv []string, desiredRefs map[string]string, configHash string, proxyBindings []repo.ProxyBinding, proxyNets []string, stopDelay time.Duration, res *Result) error {
	running, err := runningByColor(ctx, "", names, opts.Env, stack, project)
	if err != nil {
		return err
	}

	// A color that fully serves the desired images AND matches the deployed
	// config means we are in sync; re-assert the proxy route (idempotent, and
	// repairs a lost dynamic file) and stop any stale other color left behind by
	// a prior switch. The fingerprint is tracked per project, independent of the
	// active color, so a config change forces a switch to the idle color just
	// like an image change. --force overrides.
	plan := planBlueGreen(running, desiredRefs, readActiveColor(opts.Home, opts.Env, stack, project),
		readDeployHash(opts.Home, opts.Env, stack, project), configHash, opts.Force)
	active, target := plan.active, plan.target
	if plan.inSync {
		log.Info("in sync", "images", describeRefs(desiredRefs), "color", active)
		if err := switchProxy(ctx, log, names, opts, stack, project, active, proxyBindings, proxyNets); err != nil {
			return err
		}
		if err := recordSwitch(opts.Home, opts.Env, stack, project, active, configHash); err != nil {
			return err
		}
		if err := stopOtherColors(ctx, log, names, opts.Env, stack, project, active, running); err != nil {
			return err
		}
		res.InSync++
		return nil
	}

	targetProject := names.Project(opts.Env, stack, project, target)

	reason := "drift detected, deploying to idle color"
	switch {
	case opts.Force:
		reason = "force redeploy to idle color"
	case plan.unfinished:
		reason = "earlier switch did not finish, deploying to idle color again"
	case active != "":
		reason = "config changed, deploying to idle color"
	}
	log.Info(reason, "running", describeColors(running), "desired", describeRefs(desiredRefs), "target_color", target)

	// COLOR lets the compose file tag the new color's container (e.g. a network
	// alias "<service>-<color>") so the reverse proxy can address it. It is not
	// part of the config hash: alternating colors are intended, not drift.
	colorEnv := append(append([]string(nil), extraEnv...), "COLOR="+target)
	labels := runtime.Labels{Repo: names.Repo, Node: names.Node, Env: opts.Env, Stack: stack, Project: project, Color: target}
	if err := runtime.Deploy(ctx, composeFile, targetProject, labels, colorEnv, true); err != nil {
		return err
	}
	log.Info("waiting for new color to become healthy", "color", target, "project", targetProject)
	if err := runtime.WaitHealthy(ctx, targetProject, healthTimeout); err != nil {
		return fmt.Errorf("new color %q not healthy: %w", target, err)
	}

	got, err := runtime.ProjectImages(ctx, "", targetProject)
	if err != nil {
		return err
	}
	if !imagesMatch(got, desiredRefs) {
		return fmt.Errorf("after deploy, running images %s != desired %s", describeImages(got), describeRefs(desiredRefs))
	}
	log.Info("new color healthy", "color", target, "images", describeRefs(desiredRefs))

	// Cut traffic over to the new color before stopping the old one: the proxy
	// switch is the atomic moment users experience the new version.
	if err := switchProxy(ctx, log, names, opts, stack, project, target, proxyBindings, proxyNets); err != nil {
		return err
	}
	// From here on the deploy has happened, whatever becomes of the old color:
	// recording it now lets a run that breaks off below be finished by the next
	// one, which finds itself in sync and only stops the old color.
	if err := recordSwitch(opts.Home, opts.Env, stack, project, target, configHash); err != nil {
		return err
	}
	if stopDelay > 0 && hasOtherColor(running, target) {
		log.Info("waiting for the proxy to apply the route before stopping the old color", "delay", stopDelay.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(stopDelay):
		}
	}
	if err := stopOtherColors(ctx, log, names, opts.Env, stack, project, target, running); err != nil {
		return err
	}

	log.Info("deployed", "images", describeRefs(desiredRefs), "color", target)
	res.Deployed++
	return nil
}

// switchProxy points the environment's reverse proxy at the given color for
// every service the project routes. It is a no-op for projects without a proxy
// binding. For each binding it resolves the active color's replica containers
// and hands them to the Router as concrete backends, so the proxy load-balances
// across every replica.
func switchProxy(ctx context.Context, log *slog.Logger, names runtime.Names, opts Options, stack, project, color string, bindings []repo.ProxyBinding, proxyNets []string) error {
	if len(bindings) == 0 {
		return nil
	}
	colorProject := names.Project(opts.Env, stack, project, color)
	for _, binding := range bindings {
		router, err := proxy.New(binding.Kind)
		if err != nil {
			return fmt.Errorf("proxy %q: %w", binding.Kind, err)
		}
		servers, err := runtime.ServiceEndpoints(ctx, "", colorProject, binding.Service, proxyNets...)
		if err != nil {
			return fmt.Errorf("resolve %s replicas: %w", binding.Service, err)
		}
		t := proxy.Target{
			Env:        opts.Env,
			Stack:      stack,
			Project:    project,
			Router:     binding.RouterName(project),
			Service:    binding.Service,
			Port:       binding.Port,
			Servers:    servers,
			Rule:       expandIdentity(binding.Rule, names, opts.Env, stack),
			Color:      color,
			EntryPoint: binding.EntryPoint,
			DynamicDir: proxyDir(opts.Home, names.Repo, opts.Env, stack),
		}
		if err := router.Switch(ctx, t); err != nil {
			return fmt.Errorf("proxy %q switch: %w", binding.Kind, err)
		}
		log.Info("proxy switched", "proxy", binding.Kind, "router", t.Router, "service", binding.Service, "color", color, "replicas", len(servers))
	}
	return nil
}

// reconcileManagedProxy synthesizes and deploys a stack's internal reverse
// proxy. kompensator renders the proxy's compose file from the ManagedProxy
// declaration (the user never writes one), stores it under the stack's
// dynamic-config directory, and deploys it as a recreate project. The deploy
// env is just ENV_NAME — the only variable the generated compose references —
// so stack/env variable churn never recreates the proxy; only a change to the
// declaration itself (networks, publish, dynamic dir) does.
func reconcileManagedProxy(ctx context.Context, log *slog.Logger, names runtime.Names, opts Options, stack string, mp repo.ManagedProxy, vars map[string]string, res *Result) error {
	project := "proxy-" + mp.Name
	plog := log.With("stack", stack, "project", project, "strategy", "recreate", "proxy", mp.Kind)

	router, err := proxy.New(mp.Kind)
	if err != nil {
		return err
	}
	prov, ok := router.(proxy.Provisioner)
	if !ok {
		return fmt.Errorf("proxy kind %q cannot be managed by kompensator", mp.Kind)
	}

	dynDir := proxyDir(opts.Home, names.Repo, opts.Env, stack)
	nets := make([]proxy.ManagedNetwork, len(mp.Networks))
	for i, n := range mp.Networks {
		aliases := make([]string, len(n.Aliases))
		for j, a := range n.Aliases {
			aliases[j] = expandIdentity(a, names, opts.Env, stack)
		}
		nets[i] = proxy.ManagedNetwork{Name: expandIdentity(n.Name, names, opts.Env, stack), Aliases: aliases}
	}
	image, err := expandProxyImage(mp.Image, names, opts.Env, stack, vars)
	if err != nil {
		return err
	}
	if image != "" {
		plog = plog.With("image", image)
	}
	composeYAML, err := prov.Compose(proxy.ManagedSpec{
		Image:      image,
		Name:       mp.Name,
		Env:        opts.Env,
		Stack:      stack,
		DynamicDir: dynDir,
		Networks:   nets,
		Publish:    mp.Publish,
	})
	if err != nil {
		return fmt.Errorf("render managed proxy: %w", err)
	}

	composePath := filepath.Join(dynDir, ".proxy", mp.Name+".yml")
	if err := os.MkdirAll(filepath.Dir(composePath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(composePath, composeYAML, 0o644); err != nil {
		return fmt.Errorf("write managed proxy compose: %w", err)
	}

	proj := names.Project(opts.Env, stack, project, "")
	extraEnv := []string{"ENV_NAME=" + opts.Env}
	configHash, err := computeConfigHash(ctx, composePath, extraEnv, "")
	if err != nil {
		return fmt.Errorf("config hash: %w", err)
	}

	running, err := runtime.ProjectImages(ctx, "", proj)
	if err != nil {
		return err
	}
	if len(running) > 0 && readDeployHash(opts.Home, opts.Env, stack, project) == configHash && !opts.Force {
		plog.Info("in sync")
		res.InSync++
		return nil
	}

	reason := "managed proxy drift, deploying"
	switch {
	case opts.Force:
		reason = "force redeploy managed proxy"
	case len(running) > 0:
		reason = "managed proxy config changed, recreating"
	}
	plog.Info(reason)

	labels := runtime.Labels{Repo: names.Repo, Node: names.Node, Env: opts.Env, Stack: stack, Project: project}
	if err := runtime.Deploy(ctx, composePath, proj, labels, extraEnv, true); err != nil {
		return err
	}
	if err := runtime.WaitHealthy(ctx, proj, healthTimeout); err != nil {
		return fmt.Errorf("managed proxy not healthy: %w", err)
	}
	if err := writeDeployHash(opts.Home, opts.Env, stack, project, configHash); err != nil {
		return err
	}
	plog.Info("deployed")
	res.Deployed++
	return nil
}

// expandIdentity substitutes the stack-scoped built-in variables in a string
// taken from stack.yml, e.g. a managed proxy's network name or alias. Variables
// in compose files are expanded by docker compose at deploy time, but stack.yml
// is parsed by kompensator itself, so kompensator resolves these here. Only the
// variables known before a concrete project/color exists are available (no
// PROJECT_PREFIX/COLOR); an unknown variable expands to empty, as in a shell.
func expandIdentity(s string, names runtime.Names, env, stack string) string {
	repl := map[string]string{
		"ENV_NAME":     env,
		"STACK_NAME":   stack,
		"STACK_PREFIX": names.StackPrefix(env, stack),
		"NODE_NAME":    names.Node,
		"REPO_NAME":    names.Repo,
	}
	return os.Expand(s, func(k string) string { return repl[k] })
}

// expandProxyImage resolves a managed proxy's image override. Identity
// built-ins win over stack/env variables, mirroring buildEnv. An expansion that
// yields the empty string (no override, or e.g. ${TRAEFIK_IMAGE} unset in this
// environment) returns "" so the proxy kind's default applies; a variable left
// unset inside an otherwise non-empty value (e.g. "traefik:${TRAEFIK_TAG}") is
// an error rather than a broken image reference.
func expandProxyImage(image string, names runtime.Names, env, stack string, vars map[string]string) (string, error) {
	if image == "" {
		return "", nil
	}
	identity := map[string]string{
		"ENV_NAME":     env,
		"STACK_NAME":   stack,
		"STACK_PREFIX": names.StackPrefix(env, stack),
		"NODE_NAME":    names.Node,
		"REPO_NAME":    names.Repo,
	}
	var missing []string
	out := strings.TrimSpace(os.Expand(image, func(k string) string {
		if v, ok := identity[k]; ok {
			return v
		}
		if v, ok := vars[k]; ok {
			return v
		}
		missing = append(missing, k)
		return ""
	}))
	if out != "" && len(missing) > 0 {
		return "", fmt.Errorf("managed proxy image %q: undefined variable(s) %s", image, strings.Join(missing, ", "))
	}
	return out, nil
}

// buildEnv assembles the compose env vars for a deploy: the stack/env variables
// (lowest precedence), the built-in identity vars (ENV_NAME, REPO_NAME,
// STACK_NAME, PROJECT_NAME, STACK_PREFIX, PROJECT_PREFIX, PROXY_DIR) and the
// per-service <SERVICE>_IMAGE / <SERVICE>_TAG values (highest precedence, so user
// variables can never break image injection). NODE_NAME is added separately by
// Deploy, and COLOR by blueGreenProject. STACK_PREFIX is shared by every project
// of a stack and PROJECT_PREFIX is the color-independent compose project name, so
// a compose file can name a resource (e.g. a shared network) stably across
// projects of a stack or across color switches. It also returns the desired
// image ref per service.
func buildEnv(names runtime.Names, envName, stack, project, proxyDir string, vars map[string]string, desired map[string]repo.ServiceImage) (extraEnv []string, refs map[string]string) {
	merged := make(map[string]string, len(vars)+len(desired)*2+8)
	for k, v := range vars {
		merged[k] = v
	}
	merged["ENV_NAME"] = envName
	merged["STACK_NAME"] = stack
	merged["PROJECT_NAME"] = project
	// STACK_PREFIX is the name prefix shared by every project of this stack
	// (color-independent and project-independent), so one project can own a
	// resource (e.g. a network) and another project of the same stack can
	// reference it by the same stable name.
	merged["STACK_PREFIX"] = names.StackPrefix(envName, stack)
	// PROJECT_PREFIX is the deploy's compose project name without the Blue/Green
	// color suffix: globally unique on the host yet stable across color switches,
	// so it is the safe handle for naming color-independent resources.
	merged["PROJECT_PREFIX"] = names.Project(envName, stack, project, "")
	if names.Repo != "" {
		merged["REPO_NAME"] = names.Repo
	}
	// PROXY_DIR is the node-local directory a file-based reverse proxy watches
	// for dynamic configuration. The proxy stack bind-mounts it; kompensator
	// writes color-switch files into it (see internal/proxy).
	merged["PROXY_DIR"] = proxyDir

	refs = make(map[string]string, len(desired))
	for svc, si := range desired {
		v := repo.EnvVarName(svc)
		merged[v+"_IMAGE"] = si.Image
		merged[v+"_TAG"] = si.Tag
		// A one-shot job exits after running, so it never appears in the
		// running-image set. Keep it out of the refs compared against running
		// containers (its tag still lands in extraEnv above and thus the config
		// hash, so a new tag still triggers a redeploy that re-runs it).
		if si.OneShot {
			continue
		}
		refs[svc] = si.Ref()
	}

	extraEnv = make([]string, 0, len(merged))
	for k, v := range merged {
		extraEnv = append(extraEnv, k+"="+v)
	}
	sort.Strings(extraEnv)
	return extraEnv, refs
}

// runningByColor returns, for each Blue/Green color that has running
// containers, the service->image map it serves.
func runningByColor(ctx context.Context, host string, names runtime.Names, env, stack, project string) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	for _, color := range runtime.Colors {
		proj := names.Project(env, stack, project, color)
		imgs, err := runtime.ProjectImages(ctx, host, proj)
		if err != nil {
			return nil, err
		}
		if len(imgs) > 0 {
			out[color] = imgs
		}
	}
	return out, nil
}

// colorServing returns the color whose running images fully match the desired
// refs, or "" if none does. When both do (a config-only change that has not
// stopped its old color yet) it is the one the proxy points at, prefer.
func colorServing(running map[string]map[string]string, desiredRefs map[string]string, prefer string) string {
	if prefer != "" && imagesMatch(running[prefer], desiredRefs) {
		return prefer
	}
	for _, color := range runtime.Colors {
		if imagesMatch(running[color], desiredRefs) {
			return color
		}
	}
	return ""
}

// currentColor returns the color to treat as currently active, or "" when
// nothing is running (so the first deploy lands in blue).
func currentColor(running map[string]map[string]string) string {
	for _, color := range runtime.Colors {
		if len(running[color]) > 0 {
			return color
		}
	}
	return ""
}

// blueGreenPlan is what a Blue/Green reconcile does with a project.
type blueGreenPlan struct {
	// active is the color serving the desired images, "" when none does.
	active string
	// inSync means active stays: only the route is re-asserted and a leftover
	// other color stopped. Otherwise target is deployed and switched to.
	inSync bool
	target string
	// unfinished marks a deploy that repeats one which broke off before its
	// switch (see planBlueGreen).
	unfinished bool
}

// planBlueGreen decides between staying on the active color and deploying to
// the idle one. recorded is the color the proxy was last pointed at ("" when
// unknown), deployedHash the config fingerprint recorded with it.
func planBlueGreen(running map[string]map[string]string, desiredRefs map[string]string, recorded, deployedHash, configHash string, force bool) blueGreenPlan {
	routed := routedColor(running, recorded)
	plan := blueGreenPlan{active: colorServing(running, desiredRefs, routed)}
	// The desired images run, but in the color the proxy does not point at: an
	// earlier run broke off before its switch. That color was never confirmed
	// healthy, so it is deployed again instead of being switched to.
	plan.unfinished = plan.active != "" && routed != "" && plan.active != routed
	plan.inSync = plan.active != "" && !plan.unfinished && deployedHash == configHash && !force
	current := routed
	if current == "" {
		current = currentColor(running)
	}
	plan.target = runtime.OtherColor(current)
	return plan
}

// routedColor returns the recorded color the proxy points at, or "" when there
// is no record or that color no longer runs (then the record says nothing
// about the containers that do).
func routedColor(running map[string]map[string]string, recorded string) string {
	if recorded != "" && len(running[recorded]) > 0 {
		return recorded
	}
	return ""
}

// hasOtherColor reports whether a color other than keep is running.
func hasOtherColor(running map[string]map[string]string, keep string) bool {
	for color, images := range running {
		if color != keep && len(images) > 0 {
			return true
		}
	}
	return false
}

// stopOtherColors tears down every running color except keep.
func stopOtherColors(ctx context.Context, log *slog.Logger, names runtime.Names, env, stack, project, keep string, running map[string]map[string]string) error {
	for _, color := range runtime.Colors {
		if color == keep || len(running[color]) == 0 {
			continue
		}
		proj := names.Project(env, stack, project, color)
		log.Info("stopping old color", "color", color, "project", proj)
		if err := runtime.Stop(ctx, proj); err != nil {
			return err
		}
	}
	return nil
}

// imagesMatch reports whether running serves exactly the desired refs for every
// desired service. running must be non-empty.
func imagesMatch(running map[string]string, desiredRefs map[string]string) bool {
	if len(running) == 0 {
		return false
	}
	for svc, ref := range desiredRefs {
		if running[svc] != ref {
			return false
		}
	}
	return true
}

func describeRefs(refs map[string]string) string {
	parts := make([]string, 0, len(refs))
	for svc, ref := range refs {
		parts = append(parts, svc+"="+ref)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func describeImages(imgs map[string]string) string {
	if len(imgs) == 0 {
		return "<none>"
	}
	return describeRefs(imgs)
}

func describeColors(running map[string]map[string]string) string {
	if len(running) == 0 {
		return "<none>"
	}
	parts := make([]string, 0, len(running))
	for _, color := range runtime.Colors {
		if imgs, ok := running[color]; ok {
			parts = append(parts, color+"["+describeRefs(imgs)+"]")
		}
	}
	return strings.Join(parts, ",")
}

func (r *Result) add(o Result) {
	r.Deployed += o.Deployed
	r.InSync += o.InSync
	r.Reloaded += o.Reloaded
	r.Skipped += o.Skipped
	r.Failed += o.Failed
}

// ServiceStatus is the desired vs. running state of one service of one project,
// on one node. One ServiceStatus is emitted per running container (replica); a
// service with nothing running yields a single row with empty Container/Running.
type ServiceStatus struct {
	Node      string
	Repo      string
	Env       string
	Stack     string
	Project   string
	Service   string
	Desired   string // "image:tag", or "" if absent from the stack state
	Color     string // Blue/Green slot, or "" (recreate / not running)
	Container string // short container name, e.g. "frontend-1", or ""
	Running   string // "image:tag" of this container, or "" if not running
	Health    string // concise health token
	OneShot   bool   // a job that runs to completion and exits by design
	Orphan    bool   // a kompensator-managed container the desired state no longer places here
}

// State summarises the row's status as a short word.
func (s ServiceStatus) State() string {
	switch {
	case s.Orphan:
		return "orphan"
	case s.OneShot:
		// A one-shot runs to completion and exits by design; its running image is
		// intentionally left out of drift detection (its tag may even differ from
		// the desired ref, e.g. a build flavor prefix). So a one-shot that produced
		// a container is done, not drift; one that never ran is still missing.
		if s.Running == "" {
			return "missing"
		}
		return "done"
	case s.Desired == "":
		return "no-target"
	case s.Running == "":
		return "missing"
	case s.Running == s.Desired:
		return "in-sync"
	default:
		return "drift"
	}
}

// Status collects the desired vs. running state for every service, without
// changing anything. It refreshes the repo(s) first when no reconcile is
// currently running; if one is, it reports the last-synced state.
//
// When the inventory declares node locations, Status acts as a controller and
// aggregates every node (querying each node's docker daemon via its location).
// Otherwise it reports only this node, against the local daemon. When opts.Env
// is empty, every environment a node participates in is reported.
func Status(ctx context.Context, opts Options) ([]ServiceStatus, error) {
	cfg, err := config.Load(opts.Home)
	if err != nil {
		return nil, err
	}

	unlock, held, err := lock(opts.Home)
	if err != nil {
		return nil, err
	}
	if held {
		defer unlock()
	}
	canPull := held

	repos, err := filterRepos(cfg.Repos, opts.Repo)
	if err != nil {
		return nil, err
	}

	var out []ServiceStatus
	for _, r := range repos {
		dest := filepath.Join(config.ReposDir(opts.Home), r.Name)
		if canPull {
			if _, err := gitsync.Sync(ctx, r.URL, r.Branch, dest); err != nil {
				return out, fmt.Errorf("sync repo %q: %w", r.Name, err)
			}
		}

		var targets []statusTarget
		if cfg.IsController() {
			inv, err := repo.LoadInventory(dest)
			if err != nil {
				return out, fmt.Errorf("repo %q: %w", r.Name, err)
			}
			targets, err = statusTargets(inv, cfg.NodeName)
			if err != nil {
				return out, fmt.Errorf("repo %q: %w", r.Name, err)
			}
		} else {
			if cfg.NodeName == "" {
				return out, fmt.Errorf("node config has no node name")
			}
			targets = []statusTarget{{node: cfg.NodeName}}
		}

		envs, err := statusEnvs(dest, opts.Env)
		if err != nil {
			return out, fmt.Errorf("repo %q: %w", r.Name, err)
		}
		for _, t := range targets {
			names := runtime.Names{
				Repo: r.Name, Node: t.node,
				IncludeRepo: cfg.Naming.UseRepo(), IncludeNode: cfg.Naming.UseNode(),
			}
			for _, env := range envs {
				rows, err := statusEnv(ctx, dest, names, t, env)
				if err != nil {
					return out, err
				}
				out = append(out, rows...)
			}
			orphans, err := statusOrphans(ctx, dest, names, t, envs, opts.Env)
			if err != nil {
				return out, err
			}
			out = append(out, orphans...)
		}
	}
	return out, nil
}

// statusEnv reports every service of every stack placed in one environment on
// one node. It is a no-op when the node runs no stack of the environment.
func statusEnv(ctx context.Context, repoRoot string, names runtime.Names, t statusTarget, env string) ([]ServiceStatus, error) {
	e, err := repo.LoadEnvironment(repoRoot, env)
	if err != nil {
		return nil, fmt.Errorf("repo %q env %q: %w", names.Repo, env, err)
	}
	if !e.RunsOnNode(t.node) {
		return nil, nil // every stack pinned away from this node
	}

	var out []ServiceStatus
	for _, placement := range e.Stacks {
		if !placement.StackRunsOn(t.node) {
			continue // stack pinned away from this node
		}
		stackName := placement.Name
		stack, err := repo.LoadStack(repoRoot, stackName)
		if err != nil {
			return nil, fmt.Errorf("repo %q stack %q: %w", names.Repo, stackName, err)
		}
		state, err := repo.LoadStackState(repoRoot, env, stackName)
		if err != nil {
			return nil, fmt.Errorf("repo %q stack %q: %w", names.Repo, stackName, err)
		}
		for _, p := range stack.Projects {
			if !placement.ProjectRunsOn(p.Name, t.node) {
				continue // project pinned away from this node
			}
			rows, err := statusProject(ctx, t, names, env, stackName, p, state[p.Name])
			if err != nil {
				return nil, err
			}
			out = append(out, rows...)
		}
	}
	return out, nil
}

// statusProject reports every service of one project: the desired image, and a
// row per running container (or a single missing row).
func statusProject(ctx context.Context, t statusTarget, names runtime.Names, env, stack string, p repo.Project, desired map[string]repo.ServiceImage) ([]ServiceStatus, error) {
	containers, err := projectContainers(ctx, t.dockerHost, names, env, stack, p)
	if err != nil {
		return nil, fmt.Errorf("node %q: %w", t.node, err)
	}

	bySvc := map[string][]runtime.Container{}
	for _, c := range containers {
		bySvc[c.Service] = append(bySvc[c.Service], c)
	}

	// Report the union of declared (desired) and actually running services.
	serviceNames := map[string]bool{}
	for svc := range desired {
		serviceNames[svc] = true
	}
	for svc := range bySvc {
		serviceNames[svc] = true
	}
	sorted := make([]string, 0, len(serviceNames))
	for svc := range serviceNames {
		sorted = append(sorted, svc)
	}
	sort.Strings(sorted)

	var out []ServiceStatus
	for _, svc := range sorted {
		si, hasDesired := desired[svc]
		desiredRef := ""
		if hasDesired && si.Image != "" && si.Tag != "" {
			desiredRef = si.Ref()
		}
		base := ServiceStatus{
			Node: t.node, Repo: names.Repo, Env: env,
			Stack: stack, Project: p.Name, Service: svc, Desired: desiredRef,
			OneShot: hasDesired && si.OneShot,
		}
		cs := bySvc[svc]
		if len(cs) == 0 {
			out = append(out, base)
			continue
		}
		for _, c := range cs {
			st := base
			st.Color = c.Color
			st.Container = c.Name
			st.Running = c.Image
			st.Health = c.Health
			out = append(out, st)
		}
	}
	return out, nil
}

// statusOrphans reports kompensator-managed compose projects present on a node
// that the desired state (git) no longer places there — e.g. a project pinned
// to another node, or an environment removed from git. Discovery is scoped to
// the managed marker, so foreign containers are never reported. Volumes are
// deliberately ignored: removing them stays a manual step.
func statusOrphans(ctx context.Context, repoRoot string, names runtime.Names, t statusTarget, envs []string, envFilter string) ([]ServiceStatus, error) {
	desired, err := desiredIdentities(repoRoot, t.node, envs)
	if err != nil {
		return nil, err
	}
	managed, err := runtime.ListManagedProjects(ctx, t.dockerHost, names.Repo, t.node, envFilter)
	if err != nil {
		return nil, fmt.Errorf("node %q: list managed projects: %w", t.node, err)
	}

	var out []ServiceStatus
	for _, mp := range managed {
		if desired[identityKey(mp.Env, mp.Stack, mp.Project)] {
			continue
		}
		containers, err := runtime.ProjectContainers(ctx, t.dockerHost, mp.Name)
		if err != nil {
			return nil, fmt.Errorf("node %q: %w", t.node, err)
		}
		base := ServiceStatus{
			Node: t.node, Repo: names.Repo, Env: mp.Env,
			Stack: mp.Stack, Project: mp.Project, Color: mp.Color, Orphan: true,
		}
		if len(containers) == 0 {
			out = append(out, base)
			continue
		}
		for _, c := range containers {
			st := base
			st.Service = c.Service
			st.Container = c.Name
			st.Running = c.Image
			st.Health = c.Health
			out = append(out, st)
		}
	}
	return out, nil
}

// pruneOrphans tears down the kompensator-managed containers on this node that
// the desired state no longer places in the reconciled environment — a project
// pinned to another node, or a stack pinned entirely away. It is scoped three
// ways so it can never touch anything it should not: to this env (the env
// label), to kompensator's own containers (the managed label, via
// ListManagedProjects), and to containers only — it runs `docker compose down`
// WITHOUT -v, so named/external volumes survive for a deliberate manual step.
//
// When the env is not defined in this repo, prune does nothing: without a
// desired set it cannot tell an orphan from a legitimate container.
func pruneOrphans(ctx context.Context, log *slog.Logger, names runtime.Names, opts Options, repoRoot string) error {
	if _, err := repo.LoadEnvironment(repoRoot, opts.Env); err != nil {
		log.Info("env not defined in this repo, skipping prune", "repo", names.Repo, "env", opts.Env)
		return nil
	}
	desired, err := desiredIdentities(repoRoot, names.Node, []string{opts.Env})
	if err != nil {
		return err
	}
	managed, err := runtime.ListManagedProjects(ctx, "", names.Repo, names.Node, opts.Env)
	if err != nil {
		return fmt.Errorf("list managed projects: %w", err)
	}

	var pruned, failed int
	for _, mp := range managed {
		if desired[identityKey(mp.Env, mp.Stack, mp.Project)] {
			continue
		}
		log.Info("pruning orphan project", "project", mp.Name, "stack", mp.Stack, "compose_project", mp.Project, "color", mp.Color)
		if err := runtime.Down(ctx, "", mp.Name); err != nil {
			log.Error("prune orphan failed", "project", mp.Name, "error", err)
			failed++
			continue
		}
		pruned++
	}
	if pruned > 0 || failed > 0 {
		log.Info("prune finished", "env", opts.Env, "pruned", pruned, "failed", failed)
	}
	if failed > 0 {
		return fmt.Errorf("%d orphan project(s) failed to tear down", failed)
	}
	return nil
}

// desiredIdentities returns the (env, stack, project) identities the desired
// state places on the node across the given environments, including the
// synthetic "proxy-<name>" project of every stack that runs a managed proxy. It
// is the reference statusOrphans diffs the running managed projects against.
func desiredIdentities(repoRoot, node string, envs []string) (map[string]bool, error) {
	desired := map[string]bool{}
	for _, env := range envs {
		e, err := repo.LoadEnvironment(repoRoot, env)
		if err != nil {
			return nil, fmt.Errorf("env %q: %w", env, err)
		}
		for _, placement := range e.Stacks {
			if !placement.StackRunsOn(node) {
				continue
			}
			stack, err := repo.LoadStack(repoRoot, placement.Name)
			if err != nil {
				return nil, fmt.Errorf("stack %q: %w", placement.Name, err)
			}
			hasProject := false
			for _, p := range stack.Projects {
				if placement.ProjectRunsOn(p.Name, node) {
					desired[identityKey(env, placement.Name, p.Name)] = true
					hasProject = true
				}
			}
			// The managed proxy runs (and is thus desired) only where at least one
			// of the stack's projects runs — it fronts those local projects. Without
			// this, a node with every project pinned away would count the proxy as
			// desired and never flag a leftover proxy container as an orphan.
			if hasProject && stack.Proxy != nil {
				desired[identityKey(env, placement.Name, "proxy-"+stack.Proxy.Name)] = true
			}
		}
	}
	return desired, nil
}

// stackHasProjectOn reports whether at least one of the stack's projects is
// placed on the node. A stack whose every project is pinned away has nothing to
// run there, so neither its managed proxy nor its shared networks are needed.
func stackHasProjectOn(placement repo.StackPlacement, stack repo.Stack, node string) bool {
	for _, p := range stack.Projects {
		if placement.ProjectRunsOn(p.Name, node) {
			return true
		}
	}
	return false
}

// identityKey builds the comparison key for a (env, stack, project) identity,
// using a separator that cannot occur in any of the segments.
func identityKey(env, stack, project string) string {
	return env + "\x00" + stack + "\x00" + project
}

// projectContainers lists a project's containers across the relevant compose
// projects: both colors for Blue/Green, the single colorless project otherwise.
func projectContainers(ctx context.Context, host string, names runtime.Names, env, stack string, p repo.Project) ([]runtime.Container, error) {
	if !p.BlueGreen() {
		proj := names.Project(env, stack, p.Name, "")
		return runtime.ProjectContainers(ctx, host, proj)
	}
	var all []runtime.Container
	for _, color := range runtime.Colors {
		proj := names.Project(env, stack, p.Name, color)
		cs, err := runtime.ProjectContainers(ctx, host, proj)
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			c.Color = color
			all = append(all, c)
		}
	}
	return all, nil
}

// statusTarget is one node to report on, with the docker endpoint to query.
type statusTarget struct {
	node       string
	dockerHost string // "" = local daemon
}

// statusTargets decides which nodes to report. When the inventory declares node
// locations we are a controller: report every node, querying each via its
// location's docker endpoint (the self node uses the local daemon). Without
// locations we report only the configured node against the local daemon.
func statusTargets(inv repo.Inventory, selfNode string) ([]statusTarget, error) {
	hasLocations := false
	for _, n := range inv.Nodes {
		if n.Location != "" {
			hasLocations = true
			break
		}
	}

	if !hasLocations {
		if selfNode == "" {
			return nil, fmt.Errorf("no node locations in inventory and no node.name in config: nothing to report")
		}
		return []statusTarget{{node: selfNode}}, nil
	}

	targets := make([]statusTarget, 0, len(inv.Nodes))
	for _, n := range inv.Nodes {
		if n.Location == "" {
			return nil, fmt.Errorf("node %q has no location (all or no nodes must declare one)", n.Name)
		}
		loc, err := repo.ParseLocation(n.Location)
		if err != nil {
			return nil, fmt.Errorf("node %q: %w", n.Name, err)
		}
		host := loc.DockerHost()
		if n.Name == selfNode {
			host = "" // we are this node: query the local daemon directly
		}
		targets = append(targets, statusTarget{node: n.Name, dockerHost: host})
	}
	return targets, nil
}

// statusEnvs returns the environments to report. When env is set it is used
// as-is; otherwise every environment defined in the repo is returned.
func statusEnvs(repoRoot, env string) ([]string, error) {
	if env != "" {
		return []string{env}, nil
	}
	return repo.ListEnvironments(repoRoot)
}

// lock takes an exclusive, non-blocking flock on <home>/kompensator.lock so a
// cron tick and a manual/SSH-triggered run never reconcile concurrently.
func lock(home string) (unlock func(), held bool, err error) {
	if err := os.MkdirAll(home, 0o755); err != nil {
		return nil, false, fmt.Errorf("create home dir: %w", err)
	}
	path := filepath.Join(home, "kompensator.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("flock: %w", err)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, true, nil
}
