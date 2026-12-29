package forkspace

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The exact expression is pinned, not a file or function exemption: adding a
// second call (even in the same wrapper), or changing an allowed call, must be
// reviewed. TrustedGitCommand additionally needs caller-owned metadata; ordinary
// new call sites use GitCommand, which constructs the trusted view itself.
var reviewedGitConstructors = map[string]string{
	`internal/forkspace/maintenance.go:PackEditorHistory:TrustedGitCommand(ctx, repo, env, "count-objects", "-v")`:                   "Read native Git store sizes through pinned refs and the trusted view.",
	`internal/forkspace/maintenance.go:packHistory:TrustedGitCommand(ctx, view.workTree, privatePackEnv(view, env, packs), args...)`: "Pack pinned refs into private storage. Install completed pack and index in a held directory.",

	`internal/forkspace/check_copy.go:copyCheckGit:TrustedGitCommand(ctx, source, env, "update-index", "--no-split-index", "--no-fsmonitor", "--no-untracked-cache", "--force-write-index")`:                                                     "Normalize only the observation view's copied index before exporting a check checkout.",
	`internal/forkspace/check_copy.go:copyCheckGit:TrustedGitCommand(ctx, source, env, "ls-files", "-z")`:                                                                                                                                        "List exact names from that private index to identify withheld inputs.",
	`internal/forkspace/check_copy.go:copyCheckGit:TrustedGitCommand(ctx, source, env, "update-index", "--skip-worktree", "-z", "--stdin")`:                                                                                                      "Mark withheld names via NUL-separated stdin in the copied index only.",
	`internal/forkspace/check_copy.go:copyCheckGit:TrustedGitCommand(ctx, source, env, "rev-parse", "--verify", "HEAD^{commit}")`:                                                                                                                "Require the expected pinned commit before building an independent checkout.",
	`internal/forkspace/check_copy.go:copyCheckGit:TrustedGitCommand(ctx, source, env, "rev-parse", "--quiet", "--verify", module.target+"^{commit}")`:                                                                                           "Check the parent gitlink in the disposable child view before packing a detached revision.",
	`internal/forkspace/gitobserve.go:observeBase:TrustedGitCommand(ctx, repo, env, "hash-object", "-t", "tree", "--stdin")`:                                                                                                                     "Find the empty tree identifier for an unborn branch in the selected object format.",
	`internal/forkspace/gitobserve.go:capture:TrustedGitCommand(ctx, repo, env, args...)`:                                                                                                                                                        "Read staged paths and flags in a copied index with literal records, without external drivers.",
	`internal/forkspace/gitindex.go:CapturePrivateIndex:TrustedGitCommand(ctx, repo, original, args...)`:                                                                                                                                         "Read stages, sparse flags and intent from the generation-checked index copy in the isolated metadata view.",
	`internal/forkspace/gitindex.go:CapturePrivateIndex:TrustedGitCommand(ctx, repo, env, args...)`:                                                                                                                                              "Build the candidate tree in an independent index using the snapshot environment.",
	`internal/forkspace/check_copy.go:copyGitStore:TrustedGitCommand(ctx, source, env, "pack-objects", "--quiet", "--revs", "--all", "--indexed-objects", "--window=0", "--compression=1", "--delta-base-offset", filepath.Join(packs, "pack"))`: "Read the pinned view's refs, index and alternate objects. Create both temporary and final packs in the new private store.",
	`internal/forkspace/service_git.go:snapshotServiceGit:TrustedGitCommand(ctx, source, env, "ls-files", "--stage", "-v", "-z")`:                                                                                                                "Read entries in the observation view for the service stamp and child list, without entering modules.",
	`internal/forkspace/service_git.go:copyTo:TrustedGitCommand(ctx, s.view.workTree, env, "update-index", "--no-split-index", "--no-fsmonitor", "--no-untracked-cache", "--force-write-index")`:                                                 "Normalize only the service's copied index in its pinned observation view.",
	"internal/box/service_relay.go:start:exec.Command(exe, ServiceRelayCommand)":                                                                                                                                                                 "Re-executes the current co:op binary to relay service writes with the inherited private lease and pinned runtime.",
	"internal/box/apple_publish.go:detach:exec.Command(self, ApplePublishCommand)":                                                                                                                                                               "Re-executes this binary with the fixed Apple loopback publisher subcommand.",
	"internal/applevm/init/main_linux.go:supervise:exec.Command(argv[0], argv[1:]...)":                                                                                                                                                           "Workload entrypoint inside the service VM after mount, cgroup and network admission.",
	"internal/box/supervisor/main.go:run:exec.Command(args[1], args[2:]...)":                                                                                                                                                                     "Container-only supervisor launches the explicit provider command; never a host Git inspection path.",
	"internal/box/lifeline.go:startLifeline:exec.Command(self, LifelineCommand, rt.Name, label, serviceSupervisor(spec), spec.Repo)":                                                                                                             "Starts co:op's own box-lifeline helper; it runs only runtime removal commands, never Git.",
	"internal/sessionsvc/acp.go:startChildWithRunID:exec.Command(executable, \"fork\", bound.ForkName, \"acp\", bound.Target)":                                                                                                                   "Direct co:op child launch; optional test injection has no production constructor alias.",

	"tools/releasenotes/main.go:remoteTags:forkspace.TrustedGitCommand(ctx, dir, env, \"init\", \"--bare\", \"--quiet\", \"--template=\")":               "Initializes empty private metadata with isolated configuration.",
	"tools/releasenotes/main.go:remoteTags:forkspace.TrustedGitCommand(ctx, dir, env, \"ls-remote\", \"--exit-code\", \"--\", remote, ref, ref+\"^{}\")": "Explicit workflow remote and private metadata; no checkout config or transport settings.",

	"internal/cli/acp_cmd.go:spawnBox:exec.Command(self, inner...)":                                                                                  "Reexecutes os.Executable for the editor child; argv invokes co:op.",
	"internal/cli/eval_loop.go:runLoopTrial:exec.Command(self, args...)":                                                                             "Reexecutes os.Executable for a co:op loop trial.",
	"internal/forkctl/worktree_clean.go:runTrackedStatus:forkspace.TrustedGitCommand(ctx, ws, cmd.Env, args...)":                                     "Read cached LFS attributes and pointer blobs using the same private index and settings as the tracked merge status.",
	"internal/forkctl/review.go:openInEditor:exec.Command(parts[0], parts[1:]...)":                                                                   "Explicit editor launch selected from host settings/global config, never repository config.",
	"internal/forkctl/supervise.go:DetachForkLoop:exec.Command(self, reExec...)":                                                                     "Reexecutes os.Executable as the detached co:op fork worker.",
	"internal/cli/up_serve_watch.go:newServeChild:exec.Command(self, args...)":                                                                       "Reexecutes os.Executable for a coop up --serve --watch dev-server child; argv invokes co:op.",
	"internal/cli/loop_background.go:detachLoop:exec.Command(self, reExec...)":                                                                       "Reexecutes os.Executable as the background coop loop worker.",
	"internal/loop/keepawake.go:keepAwakeCommand:exec.Command(argv[0], argv[1:]...)":                                                                 "sleepInhibitorCmd supplies only the platform caffeinate executable.",
	"internal/runtime/docker.go:runWorkload:exec.Command(d.binary, argv...)":                                                                         "Bound Docker client with validated run argv.",
	"internal/runtime/docker_lifecycle.go:StartAttached:exec.Command(d.binary, append(args, ref.ID)...)":                                             "Bound Docker client with fixed container start argv.",
	"internal/runtime/project_build.go:RunProjectBuild:exec.Command(docker.binary, argv...)":                                                         "Bound Docker client with validated build argv.",
	"internal/runtime/runtime.go:Run:exec.Command(r.Name, args...)":                                                                                  "Configured host container runtime CLI, not Git workspace inspection.",
	"internal/runtime/runtime.go:contextCommand:exec.CommandContext(ctx, name, args...)":                                                             "Runtime and bound Docker callers supply the host container runtime CLI.",
	"internal/runtime/runtime.go:RunContext:exec.Command(r.Name, args...)":                                                                           "Configured host container runtime CLI, not Git workspace inspection; a canceled context stops it.",
	"internal/runtime/runtime.go:RunInterruptible:exec.Command(r.Name, args...)":                                                                     "Configured host container runtime CLI, not Git workspace inspection.",
	"internal/runtime/runtime.go:StartHelper:exec.Command(r.Name, withSELinuxLabel(r.selinuxFor(args), args)...)":                                    "Configured host container runtime CLI starts a helper container.",
	"internal/tasks/lease_cmd.go:holdTaskLease:exec.CommandContext(ctx, req.command[0], req.command[1:]...)":                                         "Explicit user-requested lease command; arbitrary execution is the user-facing operation.",
	"tools/lifecyclebench/cases.go:coopCommand:exec.Command(b.coop, args...)":                                                                        "User-selected co:op benchmark binary; not a Git runner.",
	"tools/lifecyclebench/main.go:describeWorkspace:b.executeCommand(60*time.Second, \"git\", \"-C\", b.repo, \"ls-files\")":                         "Benchmark lists the files of the repository it measures; no content conversion.",
	"tools/lifecyclebench/main.go:describeWorkspace:b.executeCommand(30*time.Second, \"git\", \"-C\", b.repo, \"rev-parse\", \"--short\", \"HEAD\")": "Benchmark reads the measured HEAD; metadata only.",
	"tools/lifecyclebench/main.go:runCommand:exec.CommandContext(ctx, name, args...)":                                                                "Benchmark runtime/system queries; Git callers only list files or read HEAD metadata.",
	"tools/servicesbench/main.go:step:exec.CommandContext(bounded, b.coop, verb)":                                                                    "User-selected co:op benchmark binary runs up/down.",
	"tools/servicesbench/main.go:launch:exec.Command(b.coop, \"run\", \"--\", \"sh\", \"-c\", \": > ./\"+mark)":                                      "User-selected co:op benchmark binary launches the benchmark container.",

	"internal/box/image.go:ignoredBuildPaths:exec.Command(\"git\", \"-C\", repo,\n\t\"-c\", \"core.fsmonitor=\", \"-c\", \"core.hooksPath=/dev/null\",\n\t\"ls-files\", \"--others\", \"--ignored\", \"--exclude-standard\", \"--directory\", \"-z\", \"--\")": "Lists ignored paths; no recursive submodule option or content conversion.",
	"internal/cli/doctor.go:fixtureGit:exec.Command(\"git\", args...)":                                                                                                                                                                                                               "Fresh generated doctor fixture only, before box execution, with the person's git config kept out; remote URL is data.",
	"internal/cli/init_plan.go:gitInitFolder:exec.Command(\"git\", append([]string{\"-C\", dir, \"init\", \"-q\"}, extra...)...)":                                                                                                                                                    "Initializes metadata in a folder with no repository: the project on the person's yes, or a preview's private copy with an empty template. No content inspection.",
	"internal/eval/workspace.go:runGit:exec.CommandContext(ctx, \"git\", args...)":                                                                                                                                                                                                   "Fresh eval fixture with all nested .git metadata excluded before initialization.",
	"internal/forkspace/git.go:GitCloneContext:TrustedGitCommand(ctx, \"\", env, \"clone\", \"--quiet\", \"--no-hardlinks\", \"--\", src, dst)":                                                                                                                                      "New destination; shared policy disables recursive clone. env is the process's, with or without the Git LFS skip.",
	"internal/forkspace/git.go:GitClonePinnedContext:TrustedGitCommand(ctx, \"\", env, \"clone\", \"--quiet\", \"--template=\", \"--no-local\", \"--no-checkout\", \"--\", view.dir, dst)":                                                                                           "Private source view and new destination; no checkout.",
	"internal/forkspace/git.go:GitCopyPinnedHistoryContext:TrustedGitCommand(ctx, \"\", env, args...)":                                                                                                                                                                               "Fresh destination metadata; explicit object transfer only.",
	"internal/forkspace/gitcommand.go:boundedGitCommand:exec.CommandContext(ctx, \"git\", args...)":                                                                                                                                                                                  "The sole guarded subprocess constructor: TrustedGitCommand and GlobalGitConfig, stopped at gitStallLimit.",
	"internal/forkspace/gitfsck.go:RunGitFsck:TrustedGitCommand(ctx, dir, view.observationEnv(env), append([]string{\"fsck\", \"--no-reflogs\"}, args...)...)":                                                                                                                       "Fresh trusted reference snapshot.",
	"internal/forkspace/gitindex.go:revealLocalChanges:TrustedGitCommand(ctx, v.workTree, v.observationEnv(IndependentGitEnv()), args...)":                                                                                                                                           "Only ls-files and update-index against the fresh review index and its private split base. Paths arrive on NUL-delimited stdin.",
	"internal/forkspace/gitobserve.go:IgnoreInputs:TrustedGitCommand(ctx, repo, view.observationEnv(IndependentGitEnv()), \"ls-files\", \"--stage\", \"-z\")":                                                                                                                        "Only names and modes in the inert copied index; no submodule recursion or content conversion.",
	"internal/forkspace/gitobserve.go:observeBase:TrustedGitCommand(ctx, repo, env, \"rev-parse\", \"--verify\", \"--quiet\", \"HEAD\")":                                                                                                                                             "Checks a fixed ref in the trusted snapshot with its own index.",
	`internal/forkspace/gitobserve.go:observeBase:TrustedGitCommand(ctx, repo, env, "merge-base", "--is-ancestor", base, "HEAD")`:                                                                                                                                                    "Read-only ancestry check between a validated object ID and fixed HEAD in the same private snapshot as the index.",
	"internal/forkspace/review_source.go:ObserveReviewSource:TrustedGitCommand(ctx, repo, env, args...)":                                                                                                                                                                             "Fixed tracked status arguments in a fresh snapshot with private refs, config and index.",
	`internal/forkspace/reviewed_recovery.go:PublicationHead:TrustedGitCommand(ctx, repo, env, "rev-parse", "--revs-only", "HEAD^{commit}", "--symbolic-full-name", "HEAD")`:                                                                                                         "Resolve the revision and branch in the same independent snapshot as logical replacements.",
	"internal/forkspace/reviewed_recovery.go:Apply:TrustedGitCommand(ctx, repo, view.observationEnv(IndependentGitEnv()), args...)":                                                                                                                                                  "Two prevalidated trees, empty initialization and split conversion in a disposable index.",
	"internal/forkspace/gitobserve.go:replacementDigest:TrustedGitCommand(ctx, repo, env, \"for-each-ref\", \"--sort=refname\", \"--format=%(refname)%00%(objectname)%00%(symref)\", \"refs/replace/\")":                                                                             "Only the private review snapshot supplies replacement names and targets.",
	"internal/forkspace/gitobserve.go:observeBase:TrustedGitCommand(ctx, repo, env, append(args, names...)...)":                                                                                                                                                                      "Fixed ls-files and cached diff queries on that snapshot use literal paths after --.",
	"internal/forkspace/hooksfolder.go:gitPathTracked:TrustedGitCommand(ctx, repo, view.observationEnv(IndependentGitEnv()), args...)":                                                                                                                                               "Fixed ls-files and rev-list queries in the copied view with literal paths and a literal descendant exclusion for ancestors.",
	"internal/forkspace/gitobserve.go:snapshotCommandWithEnv:TrustedGitCommand(ctx, repository, view.observationEnv(env), args...)":                                                                                                                                                  "Fresh trusted metadata snapshot and copied index.",
	"internal/forkspace/gitobserve.go:ImportIsolatedObjects:TrustedGitCommand(ctx, repository, dst.envFrom(pinnedTransferEnv()),\n\t\"fetch\", \"--quiet\", \"--no-write-fetch-head\", \"--no-tags\", \"--recurse-submodules=no\", \"--\", src.dir, commit)":                         "Trusted source and destination snapshots; recursion explicitly off.",
	"internal/forkspace/gitobserve.go:CheckoutIsolatedTree:TrustedGitCommand(ctx, repository, view.envFrom(IndependentGitEnv()),\n\t\"update-index\", \"-q\", \"--refresh\", \"--ignore-submodules\")":                                                                               "Trusted metadata snapshot; refresh and checkout do not descend into children.",
	"internal/forkspace/gitobserve.go:CheckoutIsolatedTree:TrustedGitCommand(ctx, repository, view.envFrom(IndependentGitEnv()),\n\t\"read-tree\", \"--no-sparse-checkout\", \"--no-recurse-submodules\", \"-u\", \"-m\", before, publication)":                                      "Trusted metadata snapshot; refresh and checkout do not descend into children.",
	"internal/forkspace/gitview.go:GitCommandWithEnv:TrustedGitCommand(ctx, dir, noRepository, args...)":                                                                                                                                                                             "Constructs the trusted view, or verifies no repository is present and runs git with a git dir that cannot exist, so it never searches.",
	"internal/forkspace/sparse_checkout.go:LeftOut:TrustedGitCommand(ctx, files, env, args...)":                                                                                                                                                                                      "Runs in a new repository of co:op's own that holds only file names; IndependentGitEnv leaves out all other config.",
	"internal/forkspace/sparse_checkout.go:MergeCommand:TrustedGitCommand(ctx, repo, viewEnv, append(s.gitArgs(), args...)...)":                                                                                                                                                      "Constructs the trusted view and adds only the project's validated sparse settings.",
	"internal/forkspace/gitview.go:GitCommandWithEnv:TrustedGitCommand(ctx, dir, viewEnv, args...)":                                                                                                                                                                                  "Constructs the trusted view, or verifies no repository is present.",
	"internal/forkspace/gitview.go:GitRefCommand:TrustedGitCommand(ctx, dir, withoutGitEnv(os.Environ()), args...)":                                                                                                                                                                  "Runtime ref-only argument policy; never content conversion.",
	"internal/forkspace/gitview_config.go:includeTrustedCheckoutConfig:exec.CommandContext(ctx, \"git\", \"config\", \"--\"+scope,\n\t\"--includes\", \"--null\", \"--type=bool-or-str\", \"--get-regexp\", `^core\\.(autocrlf|eol|safecrlf)$`)":                                     "Reads checkout config values as data only.",
	"internal/forkspace/lfs.go:startLFSReaderAt:TrustedGitCommand(ctx, repository, command.Env, \"read-tree\", commit)":                                                                                                                                                              "Read-tree uses the observation snapshot private index.",
	"internal/forkspace/lfs_storage.go:QualifyDefaultLFSStorage:exec.CommandContext(ctx, \"git\", \"--no-pager\", \"--git-dir=\"+roots[0], \"--work-tree=\"+canonical,\n\t\"config\", \"--includes\", \"--null\", \"--get\", \"lfs.storage\")":                                       "Reads lfs.storage as data; no filter execution.",
	"internal/scaffold/scaffold.go:GitRoot:exec.Command(\"git\", \"-C\", repo, \"rev-parse\", \"--show-toplevel\")":                                                                                                                                                                  "Metadata-only repository lookup.",
	"internal/scaffold/scaffold.go:ReadHooksPath:exec.Command(\"git\", \"-C\", repo, \"config\", \"--null\", \"--get\", \"core.hooksPath\")":                                                                                                                                         "Reads config values as data.",
	"internal/scaffold/scaffold.go:gitConfigSet:exec.Command(\"git\", \"-C\", repo, \"config\", \"--local\", key, value)":                                                                                                                                                            "Writes config values; no content processing.",
	"internal/sessionsvc/checkpoint_repository.go:writePortableRepository:forkspace.TrustedGitCommand(ctx, workspace, env, args...)":                                                                                                                                                 "Caller owns private snapshot metadata/index.",
	"internal/sessionsvc/checkpoint_repository.go:checkpointUpstream:forkspace.TrustedGitCommand(ctx, workspace,\n\tappend(slices.Clip(env), \"GIT_ALTERNATE_OBJECT_DIRECTORIES=\"+filepath.Join(common, \"objects\")),\n\t\"merge-base\", head, defaultHead)":                       "Caller owns private snapshot metadata/index; the job source's objects join read-only for one merge-base.",
	"internal/sessionsvc/checkpoint_restore.go:initializeCheckpointRepository:exec.CommandContext(ctx, \"git\", append(append([]string{}, forkspace.GitHardening...),\n\t\"init\", \"--quiet\", \"--template=\", \"--object-format=\"+format, repository)...)":                       "Initializes fresh private metadata only.",
	"internal/sessionsvc/companion.go:sessionPinnedStatus:forkspace.TrustedGitCommand(ctx, binding.Workspace, env, []string{\n\t\"status\", \"--porcelain=v2\", untracked, \"--no-renames\",\n\t\"--ignore-submodules=all\", \"-z\",\n}...)":                                         "Caller owns private pinned metadata/index. Only a fixed choice of --untracked-files=all or --untracked-files=no varies.",
	"internal/sessionsvc/companion.go:withSessionPrivateIndex:exec.CommandContext(ctx,\n\t\"git\", \"init\", \"--bare\", \"--quiet\", \"--object-format=\"+objectFormat,\n\t\"--template=\"+emptyTemplate, gitDir,\n)":                                                               "Initializes fresh private metadata only.",
	"internal/sessionsvc/review_candidate.go:retainReviewCandidate:exec.CommandContext(ctx, \"git\", args...)":                                                                                                                                                                       "Initializes fresh private retained-candidate metadata only.",
	"internal/sessionsvc/tracked_snapshot.go:streamSessionTrackedPatch:forkspace.TrustedGitCommand(ctx, workspace, env, []string{\n\t\"diff\", \"--no-ext-diff\", \"--no-textconv\", \"--ignore-submodules=dirty\", \"--submodule=short\", \"--binary\", base, tree, \"--\",\n}...)": "Private snapshot metadata; compares two trees.",
	"internal/sessionsvc/tracked_snapshot.go:withSessionTrackedTree:forkspace.TrustedGitCommand(ctx, workspace, env, args...)":                                                                                                                                                       "Private snapshot metadata/index; literal paths staged with update-index.",
	"internal/sessionsvc/workspace.go:runSessionPrivateGitContext:forkspace.TrustedGitCommand(ctx, workspace, env, args...)":                                                                                                                                                         "Caller owns private snapshot metadata/index.",
	"internal/cli/selfupdate.go:verifyReleaseSignature:exec.CommandContext(ctx, cosign, args...)":                                                                                                                                                                                    "Runs the cosign found on PATH to verify a downloaded release's checksums.txt signature; never git.",
	"internal/tasks/merges.go:execForkCommand:exec.Command(self, append([]string{\"fork\"}, args...)...)":                                                                                                                                                                            "Runs coop's own binary as coop fork review or merge for the decisions browser; never git.",
	"tools/gateslot/main.go:gate:exec.Command(argv[0], argv[1:]...)":                                                                                                                                                                                                                 "Runs only the gate command its Makefile target passes (make full-gate) while holding a host gate slot; it never runs git on repository content itself.",
	"tools/livequal/main.go:qualify:exec.Command(argv[0], argv[1:]...)":                                                                                                                                                                                                              "Runs only the test command its Makefile target passes (make live-qualification) and records its output; it never runs git on repository content itself.",
	"internal/workerconnector/job_sources.go:sourceGitCommand:forkspace.TrustedGitCommand(ctx, directory, nil, args...)":                                                                                                                                                             "Worker owns fresh source staging metadata; shared policy prevents recursion.",
}

func TestHostGitCommandsUseSharedBoundary(t *testing.T) {
	found := map[string]int{}
	root := filepath.Join("..", "..")
	if override := os.Getenv("COOP_TEST_GIT_BOUNDARY_ROOT"); override != "" {
		root = override
	}
	forbidden, wrapperSites, err := forbiddenConstructorValues(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, violation := range forbidden {
		t.Error(violation)
	}
	for _, site := range wrapperSites {
		found[site]++
		if reviewedGitConstructors[site] == "" {
			t.Errorf("unreviewed Git constructor: %q", site)
		}
	}
	err = walkGitSources(root, func(path string, data []byte) error {
		sites, err := gitConstructorSites(path, data)
		if err != nil {
			return err
		}
		for _, site := range sites {
			found[site]++
			if reviewedGitConstructors[site] == "" {
				t.Errorf("unreviewed Git constructor: %q", site)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for site := range reviewedGitConstructors {
		if found[site] != 1 {
			t.Errorf("reviewed Git constructor occurs %d times, want exactly once: %s", found[site], site)
		}
	}
}

func gitConstructorSites(path string, source []byte) ([]string, error) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, path, source, 0)
	if err != nil {
		return nil, err
	}
	aliases := map[string]string{}
	dotExec := false
	for _, imp := range file.Imports {
		value, _ := strconv.Unquote(imp.Path.Value)
		name := filepath.Base(value)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		aliases[name] = value
		if name == "." && value == "os/exec" {
			dotExec = true
		}
	}
	// Unknown executable expressions require review, regardless of their spelling.
	// Constructor values are separately forbidden before the reviewed-call check.
	constructor := func(expr ast.Expr) string {
		switch fun := expr.(type) {
		case *ast.Ident:
			if fun.Name == "TrustedGitCommand" || dotExec && (fun.Name == "Command" || fun.Name == "CommandContext") {
				return fun.Name
			}
		case *ast.SelectorExpr:
			pkg, ok := fun.X.(*ast.Ident)
			if !ok {
				return ""
			}
			if aliases[pkg.Name] == "github.com/AndrewDryga/coop/internal/forkspace" && fun.Sel.Name == "TrustedGitCommand" ||
				aliases[pkg.Name] == "os/exec" && (fun.Sel.Name == "Command" || fun.Sel.Name == "CommandContext") {
				return fun.Sel.Name
			}
		}
		return ""
	}
	var sites []string
	for _, decl := range file.Decls {
		name := "package-level"
		if function, ok := decl.(*ast.FuncDecl); ok {
			name = function.Name.Name
		}
		record := func(node ast.Node) {
			var expression bytes.Buffer
			_ = format.Node(&expression, set, node)
			sites = append(sites, path+":"+name+":"+expression.String())
		}
		ast.Inspect(decl, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			kind := constructor(call.Fun)
			if kind == "" {
				return true
			}
			if kind != "TrustedGitCommand" {
				index := 0
				if kind == "CommandContext" {
					index = 1
				}
				if len(call.Args) > index {
					if literal, ok := call.Args[index].(*ast.BasicLit); ok && literal.Kind == token.STRING {
						executable, err := strconv.Unquote(literal.Value)
						base := strings.ToLower(filepath.Base(executable))
						if err == nil && base != "git" && base != "git.exe" {
							return true // only a literal proves this executable is not Git
						}
					}
				}
			}
			record(call)
			return true
		})

	}
	return sites, nil
}

func TestHostGitBoundaryScannerRejectsNewCalls(t *testing.T) {
	for _, body := range []string{
		`exec.Command("git", "status")`,
		`exec.CommandContext(ctx, "git", args...)`,
		`exec.Command(gitBinary, args...)`,
		`binary := "git"; exec.Command(binary, "status")`,
		`binary := "git"; exec.CommandContext(ctx, binary, "status")`,
		`forkspace.TrustedGitCommand(ctx, repo, os.Environ(), "status")`,
	} {
		source := `package p; import "os/exec"; import "github.com/AndrewDryga/coop/internal/forkspace"; func newCall() { ` + body + ` }`
		sites, err := gitConstructorSites("new.go", []byte(source))
		if err != nil || len(sites) != 1 {
			t.Fatalf("missed %s: %v, %v", body, sites, err)
		}
		if reviewedGitConstructors[sites[0]] != "" {
			t.Fatal("new constructor was exempted")
		}
	}
}

func TestHostGitBoundaryScannerIncludesPackageInitializers(t *testing.T) {
	for _, source := range []string{
		`package p; import "os/exec"; var cmd = exec.Command("git", "status")`,
		`package p; import "github.com/AndrewDryga/coop/internal/forkspace"; var cmd = forkspace.TrustedGitCommand(ctx, repo, env, "status")`,
		`package p; import . "os/exec"; func f() { Command("git", "status") }`,
		`package p; import . "os/exec"; import . "fmt"; func f() { Command("git", "status"); Println() }`,
	} {
		sites, err := gitConstructorSites("new.go", []byte(source))
		if err != nil || len(sites) != 1 || reviewedGitConstructors[sites[0]] != "" {
			t.Fatalf("unreviewed constructor escaped: %v, %v", sites, err)
		}
	}
}

func TestHostGitBoundaryScannerRecognizesLiteralNonGit(t *testing.T) {
	source := `package p; import "os/exec"; func f() { exec.Command("docker", "ps"); exec.CommandContext(ctx, "/usr/bin/ssh", "host") }`
	sites, err := gitConstructorSites("new.go", []byte(source))
	if err != nil || len(sites) != 0 {
		t.Fatalf("literal non-Git constructors: %v, %v", sites, err)
	}
}

func TestHostGitBoundaryScannerRejectsConstructorValues(t *testing.T) {
	for _, source := range []string{
		`package p; import e "os/exec"; var run = e.Command`,
		`package p; import . "os/exec"; func f() { run := CommandContext; run(ctx, "git", "status") }`,
		`package p; import "os/exec"; func f() { use(exec.Command) }`,
		`package p; import "os/exec"; func f() { (exec.Command)("git", "status") }`,
	} {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "new.go"), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
		violations, _, err := forbiddenConstructorValues(root)
		if err != nil || len(violations) == 0 {
			t.Fatalf("forbidden constructor value escaped: %v, %v", violations, err)
		}
	}
}
