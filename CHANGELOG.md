# Changelog

## Unreleased

<!-- Add entries here as you ship; this heading is renamed to the version on the next release. -->

- **Know when the project you are looking at was moved or deleted.** The Mac app said **No project yet** and offered to add one, beside your other projects. It now shows all projects and names the one that is gone.
- **Use less of the Mac while the app is idle.** The app read the whole network history every minute, asked for account status every 5 seconds behind other apps, and started a program every 2 seconds to see whether the Mac was online. It now reads the history when a run changes it, checks accounts once a minute behind other apps, and lets macOS tell it about network changes.
- **See projects in a `tmp` or `private` folder of your own in the Mac app.** A project such as `~/tmp/api` or `~/work/private/api` was missing from the list, and one you added by hand never updated. The app now leaves out only the Mac's own temporary folders.
- **Keep an agent's conversation when its output has bytes that are not UTF-8.** One such byte, for example from a package installer while the box is built, ended the conversation in the Mac app. The app now replaces the byte and goes on.
- **See when the Mac app could not stop a loop.** If co:op did not answer, **Stop loop** said that no loop was running while the loop went on. It now says that co:op did not answer and that the loop was not stopped.
- **Keep the Mac app up to date after Docker or co:op hangs.** One `docker ps` or co:op read that never ended, as when a container runtime stalls while the Mac wakes, stopped updates on its page until you opened the app again. The app now ends such a read and tries again.
- **Scan a project for secrets faster.** `coop secrets find` takes about half as long in a project with thousands of files in folders.
- **Claim a task faster in a project with a long history.** `coop tasks claim` and `coop tasks unblock` read every commit to look for one that names the task. Now Git looks first, and almost always finds none.
- **Work in a project folder whose name starts with two dots.** In a folder such as `..cache`, `coop context` left out the instructions of that folder, and printed paths were long.
- **Close a finished task that was busy.** When another process held a task, or the disk was full, just as an editor or shell session's commit reached your project, the task stayed open for good. co:op now tries again when the session publishes or ends, and when the next editor or loop starts. If you amended or removed that commit first, the session can now go on, and the task stays open with that reason.
- **Keep a Git LFS file from boxes also when a fork's pointer to it arrives by `git pull`.** After you pushed a fork, merged its pull request and pulled, new boxes got contents that the fork's agent had only named. They now get the pointer. When Git cannot read a fork, only the project's Git LFS contents wait, and the message names the fork.
- **Open and sync sessions beside a fork that is slow to read.** In a project with Git LFS files, one fork could hold up every session for up to 10 minutes at a time. co:op now stops after 10 seconds and gives boxes pointers until `coop lfs` or a later look has read the fork.
- **Keep every form of a Git LFS pointer from filling a box's file.** After an agent saved a pointer with Windows line ends, extra blank lines or an old version line, and you filled the file, running and new sessions got the contents.
- **Keep Git LFS contents that an agent's pointer would make Git LFS delete.** With the right hash and a wrong size in a pointer, `git checkout` removed the contents from your project's Git LFS storage. If they were on no server, they were lost. co:op now keeps such a pointer out of your project and names the file.
- **Keep your `coop lfs release` when an agent names the file again.** A later merge or commit with the same pointer put the file back on the list without a message.
- **Treat a pointer in a protected file that you approve like any other.** Boxes could get the contents that such a file only named.
- **Keep another branch's Git LFS files from an agent that only names them.** An agent can write a Git LFS pointer to contents it never had. When you committed such a file from an editor session, later boxes got the contents from your project. The file still syncs at once, and boxes now get it as a pointer. A picture that an agent restores from your branch's history arrives with its contents, and one from another local branch does after you merge that branch.
- **List and release the Git LFS files that boxes get as pointers.** The desktop app lists them under **Loadout → Secrets → Hidden files**. Press **Release** twice to give new boxes the contents. On the command line, `coop lfs` lists them, and `coop lfs release <file>` asks you to confirm in a terminal. A program reads each file's digest from `coop lfs --json` and answers with `coop lfs release <sha256> --digest <digest> --yes`.
- **Keep syncing when co:op cannot read its list of Git LFS files to keep from boxes.** Only the LFS files of a running session wait, and the message names the damaged file and what to do. Before, no file of the project synced.
- **Sync a Git LFS file over 128 MiB that boxes get as a pointer.** After you filled it in your project, neither side's edits to it arrived.
- **See no changed file that nobody changed in an agent's copy.** When you had filled a Git LFS file that boxes get as a pointer, `git status` in a new session listed that file as modified.
- **Keep withheld Git LFS files in submodules from boxes.** A filled one was copied into private copies with its contents. Boxes now get its pointer.
- **Restore Maven and NuGet packages in two boxes at once.** Boxes of a project share these downloads, but the locks that keep two installs apart did not work between boxes. The Dockerfile `coop init` writes for Java and .NET now sets them up in the shared cache, for Maven 3.9 and NuGet 6.2 or later.
- **Get disk space back from killed runs on Apple Container.** When co:op was killed, the files it had made for that box stayed in co:op's state folder. The daily cleanup now removes them once the box is gone too. It keeps your unsaved personal agent files, as it does with Docker.
- **Get disk space back from deleted projects on Apple Container.** Their download caches and private folders stayed in co:op's state folder for good. co:op now removes them once the project has been missing for 30 days, as it does with Docker volumes. A folder that no box has used since an earlier version stays until you remove it.
- **Download packages in two Apple Container boxes at once.** Boxes there do not see each other's file locks, so two boxes of a project could damage the Cargo registry they shared, or delete a Go module the other was unpacking. Now one box at a time uses the project's shared downloads of Bundler, Cargo, Go modules, Gradle, Maven, NuGet, pnpm and uv. A box that starts meanwhile downloads its own, says so in its launch output, and removes them when it ends. An offline one has only what the project itself holds. Docker boxes still share them all.
- **Merge a fork into a sparse checkout.** `coop fork merge` no longer writes files that your project's `git sparse-checkout` leaves out of the folder. It names the changed files it left out; the commits hold them all. Reviews and checks still read every file, and the fork's own sparse settings never count. If your selection changed after the fork's review, the merge stops until you accept it: `coop fork review` in a terminal and the Mac app’s merge question name the files it leaves out.
- **Put files back after an interrupted merge from any folder.** The command that `coop fork merge` prints to remove files an interrupted merge added now works from a subfolder. It removes files your project ignores too, never follows a link out of the project, and removes nothing when one of the files changed since. `coop fork merge` also recognizes an interrupted merge that had written only new files, or had only removed a file to replace it. With more than 20 files it gives a command that lists them, and it says that a file you added yourself can be among them.
- **Get an Antigravity answer that quotes its own error line.** When an answer ended with a line such as `⚠ agent executor error: RESOURCE_EXHAUSTED`, co:op took it for a failed turn. It dropped the answer, or marked the account as limited and sent your message again on the next one. The answer now arrives. A real usage limit still moves the turn to the next account.
- **Reset a damaged record of shown files in the Mac app.** When co:op cannot read its record of the hidden files you showed to boxes, the **Hidden files** panel now has a **Reset** button. It used to name a command to run in a terminal. `coop approve --reset-hidden-files` does the same.
- **Ask a peer a long question.** `coop-consult` accepts prompts up to 512 KB, but a peer could not start with one of 128 KB or more, also when a follow-up started again from its saved transcript. Claude, Codex and Grok peers now start with up to 512 KB. Antigravity takes 180 KB, because its CLI cuts a longer prompt without saying so: a role moves to its next target, and a direct peer names both sizes.
- **Get your agent's commits after a file-sharing change.** When file sharing changed in an editor session and its commits conflicted with your project, they stayed in a private checkout that no longer opens. The thread now gives the commands that read and apply them in your project, without the files your project does not share. You settle the conflict there. `coop shell --list-checkouts` shows the commands again, and discarding the checkout removes the saved commits.
- **Start a box or service next to a folder co:op cannot read.** A data folder of a database container no longer stops a box, a loop or a service that uses your project folder directly, when Git ignores the folder. The box sees an empty read-only folder there, and the launch names it. It also names each file it hides because the file may be a hard link to a hidden file in that folder. A closed folder with agent settings, such as `.claude`, still stops the launch.
- **See why packages are missing next to a folder co:op cannot read.** pnpm can link every file in `node_modules` to its store, and the box gets none of them when your project also has an unreadable folder. The notice now gives the number of files and the folder that holds most of them. It says that listing the folder in `box.private` and installing in the box gives the box its own copy.
- **Share a hidden file next to a folder co:op cannot read.** `coop approve --share-file` and the approval of a session’s changes no longer stop at a data folder that Git ignores. When a fork has a folder co:op cannot read, the review of its commits still stops, and now names the folder and what to do.
- **Start a database again after it closes its data folder.** On Linux, a database can make its data folder readable only by itself. The next start of your services used to fail, and file sync with your project stopped. Both now go on when Git ignores the folder. Files in it stay with the service.
- **Run a database on a data folder co:op cannot read.** When a service’s own volume names an unreadable folder that Git ignores, such as `./pgdata`, `coop up` and the Mac app ask whether the service may use the real folder. After your yes it does, with the access in the Compose file. The box and every other service still see an empty folder there. co:op does not hide secret files in it. A change of the Compose file, or another folder under that name, asks again.
- **Publish commits beside a hard-linked file.** When a file in your project had a second name, as package managers and build tools make, every commit of an editor or `coop shell` session stayed in its private checkout, with an error that the file had changed. The commits now arrive, and the linked file stays as it is on both sides. When the agent changes such a file, its work still waits in the checkout, and the error now names the hard link.
- **See why a very long command does not start.** Linux refuses one argument of 128 KB or more, so `coop run -- bash -c` with a long script, or an agent with a long `-p` prompt, started a box and printed only `argument list too long`. co:op now refuses it before anything starts and names the argument, its size and the limit. A loop also starts a task whose saved answers in `decision.md` are that long.
- **Work next to a folder co:op cannot read.** A data folder of a database container no longer stops an editor session, when Git ignores the folder. The session goes on without it, and the thread names it. The thread also names a file the agent does not get because it may be a hard link to a hidden file in that folder.
- **Sync a file once its folder is out of the way.** When one side replaced a folder with a file, and a link or a read-only folder kept the old folder in place, the file now syncs as soon as that is gone. It used to wait until you saved it again.
- **Skip an account folder whose name starts with a dash.** A folder you made by hand, such as `--yes`, was listed with commands that read its name as an option. No co:op command can use such an account, so it is no longer listed or tried in runs.
- **See a loop start as running while it builds the box.** The Mac app's output header said "The loop has ended" over a start that was still building the box image.
- **Read the right tooltip on a button that needs a second press.** In the Mac app, a quick first press could leave the old tooltip over the button. It now asks for the second press.
- **Keep the Mac app quick after a box prints very long lines.** The notice about a failed box start or build copied the whole log on every redraw. It now reads the log when you press **Copy details**.
- **Show a box one tracked file that its name hides.** `coop approve --share-file` now takes a file Git tracks, such as a public certificate list in a `.pem` file. New boxes and image builds can read the version you approved, and another version is hidden until you approve it. In the Mac app, open **Loadout**, **Secrets** and **Hidden files**. A private key or another secret needs `--secret` from a program and a second press in the app.
- **Wait for the right reset time in remote sessions.** When a job sets `TZ`, co:op reads a usage limit's reset time in that timezone. It used your computer's, so the wait could end hours off.
- **Build every crate that has its own `target` folder.** A crate with its own `[workspace]` table, as `cargo fuzz` writes, or below a `Cargo.toml` that has none, builds into its own `target`. `coop init` and `coop doctor` now list that folder as private too, so `cargo build` there works in a box.
- **List a tool on several lines of `.tool-versions`.** The box installed only the versions on the first line, also when the lines spelled the tool differently, such as `Node` and `node`. It now installs them all. asdf on your computer still reads only the first line, so `coop init` names the versions on later lines.
- **Read a failed restart without a wall of text.** **Show details** in the Mac app cuts each line co:op printed after 400 characters. **Copy details** still copies the whole lines.
- **Take an agent's recommendations in one press.** In the Mac app an agent can mark the choice it recommends in its questions. **Use recommendations** picks the marked choices of every question you left open and sends nothing.
- **Read a blocked task's conversation without a button under every message.** The Mac app no longer puts **Use as answer** under each of the agent's messages. An answer the agent offers itself still has its button.
- **Read a service's state in one place.** On the Mac app's Boxes page the mark before a service's name shows its state, and pointing at it explains the state. The address stands alone in its column. A stopped or starting project shows only its button, which moves while the services start.
- **Close a terminal tab and keep its command running.** In the Mac app, closing the tab of a dev server or another running command no longer stops it. **Background work** opens its output again, and **Stop** in the output ends it on the second press. Closing a sign-in's tab still cancels the sign-in.
- **See why a box could not restart.** When co:op cannot save or reopen a session's private checkout, the conversation names the cause, such as a project on another branch, a busy fork, an unfinished Git operation or a full disk. In the Mac app, **Try again** starts the box again, and **Show details** lists what co:op printed when it does not know the cause.
- **Know which Apple Container release to install.** On a running release that co:op does not support, services and filtered runs now name that release and the one to install. They used to say only that the runtime is unavailable.
- **Learn that `docker` is Podman.** `coop doctor` warns when the `docker` command is Podman's, or talks to Podman's engine. co:op is not tested on Podman, and its errors there were unclear.
- **Drop a killed run from `coop status`.** When a program killed a `coop` client and never collected its exit, `coop status` kept listing the run until `coop stop`. Such a run now leaves the list by itself, and its boxes and services are cleaned up.
- **Keep the dev server's link.** In a project with a `serve.command`, only the box of `coop up --serve` takes the project's stable host ports. A `coop run` or `coop claude` box that started first used to take them, and the dev server then had no link. Such a box now publishes on free ports of its own and prints those links.
- **Find the dev server's address from a program.** `coop status --json` says which `serve_ports` a running box publishes. `coop help up` shows how to read them.
- **Choose the box's timezone.** A `TZ` under `box.env` in `.agent/project.yaml`, or in `agents/env`, now wins over the timezone of your computer. co:op reads a usage limit's reset time in the same timezone. Without a `TZ`, a box still uses your computer's timezone.
- **Stop at once on services that can never start.** `coop loop` no longer retries a service image reference that cannot name an image, or service settings that Compose cannot read. It stops and says why. It still retries a registry that did not answer.
- **Take your time at an approval.** A filtered box that waits more than an hour to start, such as at an approval prompt, no longer loses the file it starts its project services from.
- **Finish a stuck task from the Mac app.** When a session ended before its work reached your project, the task now says so. **Add to project** publishes the work and closes the task. If it conflicts with your project, **Resolve with an agent** gives the saved commits to the task's agent. **Free this task** keeps the saved work.
- **Get the work of an ended session without reopening it.** When a session ended before its commits reached your project, they stayed in its private checkout, and its tasks stayed open. co:op now tries again when the next editor session starts, after each publication and before `coop loop`. `coop shell --publish-checkout ID` tries at once, and `coop status --json` lists what still waits and why under `saved_work`.
- **Use a task again after its session ended.** `coop tasks` and the Mac app now free a task whose session is gone. It used to stay claimed until `coop loop --preflight`. A task keeps its claim while its session's checkout still holds work, and the same editor takes its tasks back when you reopen the thread.
- **See why a finished task stayed open.** An editor agent's task no longer stays in progress because a note or a screenshot was added after the agent finished it, or because someone committed before co:op closed it. When a task really cannot close, the thread says why and the session goes on.
- **Edit or stage a file an editor agent also commits.** The agent's commit of that file waited in the private checkout for the rest of the session, and so did its task. It now reaches your branch, and what you staged stays staged. A real conflict still waits.
- **Rename a file by letter case only while other work is open.** On a Mac disk, a loop task that commits `readme.md` as `README.md` now lands, and an open editor session or a waiting loop task follows such a commit of yours. All three were refused.
- **Run `git gc` or `git worktree` while a task or a private checkout waits.** `coop loop` and `--resume-checkout` then refused with “the project or sharing rules changed”. They now go on.
- **Commit after an interrupted `coop loop`.** When a run stopped right after it put a task's commit in your project and you then committed on top, every later run stopped too. The next run now starts from your commit and lets the agent close the task. A run also goes on after you reset the project while it was moving a task to a newer commit.
- **See when a loop task follows rewritten history.** After a reset, an amend or a rebase, `coop loop` names the old and the new commit in the terminal and in the task's `log.md`. An error while it adds a waiting update to new commits is now shown as that error. It used to say that the project had moved.
- **Amend or rebase while `coop loop` has a task in progress.** The task now follows your rewritten commit, also when co:op signed it again. It used to be set aside in every later run. A task also follows while its update waits for `coop approve`, and when you keep editing a file you just committed.
- **Edit the same file as a loop task without ending the run.** When a finished task changes a file that you edited and did not commit, `coop loop` sets that task aside, names the file and works on the others. It used to stop.
- **Get past a merge an agent left open.** `coop loop` tells the task's next agent about the unfinished merge, cherry-pick or revert. If that agent leaves it open too, the report names a command that ends it and keeps the files.
- **Close a task whose session ended after the commit.** `coop tasks` now says that the work is committed and names the `coop tasks done` command. It used to say only that the owner's process had stopped.
- **Reuse the rules and CI checks your project has.** `coop init --plan --json` now lists `.cursor/rules`, `.github/copilot-instructions.md`, `CONTRIBUTING.md` and the CI workflow files under `detected`, and the setup guide tells your agent to propose context routes and a gate from them.
- **Keep a Dockerfile you never edited up to date.** When an earlier co:op wrote `.agent/Dockerfile`, `coop init --check-tools` now gives the `.tool-versions` line for a missing tool and the commands that write the file again. It used to tell you to edit the file, and co:op then stopped offering the newer version.
- **Find tools named in mise's `conf.d` folders.** `coop init` now reads the `conf.d` folders in `mise/`, `.mise/` and `.config/mise/` too, and offers or names the tools the box lacks.
- **Write a tool's name with a capital letter.** A line such as `Go 1.26.5` in `.tool-versions` counted as installed, but the box build failed on it. The build now installs it.
- **Build a crate your Cargo workspace excludes.** A crate named in `exclude`, such as `fuzz`, builds into its own `target` folder. `coop init` now makes that folder private too, or shows the line to add, so `cargo build` there works in a box.
- **Set up a project with folders that differ only by letter case.** On Linux, `Api/Cargo.toml` beside `api/Cargo.toml` made `coop init` write a `.agent/project.yaml` that every later command refused. It now lists the build folder of the first one.
- **Recover from an interrupted merge after the fork changed.** If `coop fork merge` was killed and the fork’s commit was then amended or rebased, the advice still put the old commit on your branch. It now puts your files back, so the next merge brings the fork’s present work.
- **Keep an agent's work when you hide a file.** Adding a `.env` file or changing `.coopignore` while an editor agent had commits or finished tasks waiting left them in a saved private checkout. They now reach your project first. Changes to files you no longer share stay in the saved checkout. The thread names the files, the tasks whose commits lost them, and the command that shows the original commits.
- **Keep the part of an edit you did not commit.** When an editor agent committed a file with your edit in it and you then committed only some of those lines, the rest could reach your branch in the agent's commit. The agent's commit now waits, and the thread names the file.
- **See when files sync again.** After a thread says that files stopped syncing with its agent, it now also says when they sync again.
- **Rename a folder by letter case only.** On a Mac disk, `docs` renamed to `Docs` now gets the new name in an editor agent’s copy too, and the other way round. A folder that holds a hidden file, a link or a protected setting keeps its name on the other side while that is there. Its files still sync.
- **Commit a rename that changes only letter case.** On a Mac disk, an editor agent’s commit that renamed `readme.md` to `README.md` waited in the private checkout. It now reaches your branch, and the file gets the new name.
- **Replace a folder with a file of the same name.** When `parser/main.go` became `parser` in your project or in an editor agent’s box, both versions stayed and the commit waited in the private checkout. The change now arrives. A folder that still holds an edited or hidden file stays, and the thread names it.
- **Find the image an interrupted build could not remove.** When Docker does not answer in time after Ctrl-C, or a container still holds the new image, `coop build --egress filtered` now prints the image's ID and how to remove it. An unnamed image of several gigabytes could stay with no word.
- **Refresh Codex's models while a server is your default.** `coop models` now reads Codex's list with another signed-in Codex account when your default account holds OpenRouter or your own server. It used to refuse.
- **Copy an account's command as printed.** The `coop credentials` and `coop <agent>@<account>` commands that co:op prints now quote an account name with spaces or shell characters, as `coop login` already did.
- **Tell a wrong run ID from a failed command in scripts.** `coop net inspect`, `watch`, `export` and `recover`, and `coop net check` and `blocked` with `--run`, now exit 2, not 1, for a run ID that co:op did not record. The message is the same.
- **Ask why a project service was blocked.** `coop net blocked db` now finds a refused lookup of a project service; it called the name an invalid address. It says which rule to add. A plain lookup of such a service is now recorded as not approved, no longer as an invalid hostname.
- **See why a lookup of a project service was refused.** `coop net` said that no rule can allow a refused lookup such as `_postgres._tcp.cache`. It now says that no approved rule covers a project service with that name. `coop net blocked` can also explain such a refusal by its ID; it failed before.
- **Clean up fully on a Mac without Docker.** With Apple's container tool, the daily cleanup now also removes the records co:op keeps for projects you deleted, and the temp folder with service settings that a killed `coop up` left. It runs once a day there too, no longer at every launch.
- **Get your terminal back after Ctrl-C.** An interrupted `coop build` now waits at most 15 seconds for each cleanup step when Docker does not answer. It could wait a minute for each.
- **Keep seeing activity after several large refused results.** Four or more results of nearly 256 KB that a controller refuses no longer fill every message a worker sends. They now take turns, so session activity still goes out.
- **Get help while your settings are broken.** When co:op cannot read `coop.conf` or the default accounts’ file, `coop help`, any `--help` and `coop doctor` name the problem and still run. They used to stop there.
- **Build a project with submodules faster.** Files a submodule ignores, such as `node_modules`, no longer enter the box's build, and a change there no longer asks for a new approval. A project that has such files is asked to approve its build once more.
- **Add a missing tool in the right file.** When `coop init` wrote your `.agent/Dockerfile`, `coop init --check-tools` names the `.tool-versions` line to add for a missing tool, and the Mac app can add it. It used to point at the Dockerfile.
- **See missing tools when setting up a project again.** In a project whose `.agent/Dockerfile` came from `coop init`, the setup plan in the Mac app and `coop init --plan` list the languages and versions the box lacks, as `coop init` does, and can pin them.
- **Find more versions the box lacks.** `coop init` also reads mise files in `mise/`, `.mise/` and `.config/`, takes the tools of all of them as mise does, offers Bun, and names a Node.js range in `.nvmrc` and the folders of a monorepo whose `.nvmrc` the box does not follow.
- **Find a version the box cannot install.** mise accepts `python 3.12` or `node 20` in `.tool-versions`, but the box build needs a whole version and failed. `coop init` now names such a line and what to write, such as `python latest:3.12`.
- **Add a tool that needs system packages.** When `.tool-versions` gains a tool such as PHP or Yarn, `coop init` says that the `.agent/Dockerfile` it wrote lacks what the tool needs, and prints the commands that write it again. The build used to fail.
- **Never run on the wrong account.** When `~/.config/coop/agents/defaults` cannot be read, as in a settings folder that is still syncing, commands stop and name the file. They used to run the account called `default`.
- **See which base image is missing.** When a `FROM` in your box Dockerfile names an image that is gone, such as one your project builds locally, `coop build` and runs that rebuild the box now name that image and say to build it first. They used to say only that the build failed.
- **Sign in to OpenRouter again with the command co:op shows.** `coop usage`, `coop credentials`, runs and the Mac app's **Sign in** button named `coop login codex@openrouter` for a refused key, which started a ChatGPT sign-in. They now name `coop login openrouter`, or your own server's name. `coop login codex@<account>` refuses an account that holds a server, so it cannot replace the saved key.
- **See that an OpenRouter key expired.** `coop usage` and the Mac app's account card now say "OpenRouter says this API key expired". They used to say only "401: sign-in required".
- **Merge a fork that changes Git LFS files.** `coop fork merge` and `coop fork review --gate` no longer fail with a Git LFS download error once your branch has moved on. A failed merge also no longer leaves LFS files missing in the fork. An LFS file whose contents the fork never had arrives as a pointer, and the merge names it. It stays a pointer in later forks and private copies until a fork brings the contents, also after you fill the file in your project with `git lfs pull`. co:op refuses to merge a pointer that Git LFS reads but co:op does not, such as one with Windows line ends.
- **Keep a rebase you finished by hand.** When `coop fork merge` was killed during its rebase and you then rebased the fork yourself, the next merge could put the branch back and drop your conflict resolutions. It now merges your commits.
- **Put back only the Git LFS files that an interrupted merge emptied.** `coop fork merge` now prints a `git lfs checkout` command with those files. Without file names, that command also fills pointers that a fork added without having the contents.
- **Know when a checkout has a Git LFS file you cannot send to a fleet worker.** Sending your checkout to a worker now stops at an LFS pointer that a box added without having the contents, and names the file.
- **Merge when Git LFS is set up only in the project.** After `git lfs install --local`, `coop fork merge` no longer calls unchanged LFS files uncommitted changes, and the merged ones arrive with their contents.
- **See only the files you changed when a merge refuses your checkout.** With Git LFS set up only in the project, the refusal of a merge into an uncommitted checkout also listed LFS files that nobody changed. So did the list of uncommitted files that an agent gets when it resumes an interrupted task.
- **Review a fork when an LFS file was never downloaded.** `coop fork review --gate` no longer stops when your project lacks the contents of a Git LFS file.
- **Read a fork refusal without a long command in the sentence.** When a fork has changes that stop its rebase, checks or recovery, the message now puts the Git command to check it on its own line.
- **Keep a review branch you committed to.** The box of a fork can no longer make your commits on `review/<name>` look like the fork's own, which let co:op move or delete that branch.
- **Keep the pause between polls.** A worker keeps its normal pause between polls when a controller sends commands again that it already answered. Each one used to start the next poll at once.
- **Keep seeing activity after a refused result.** A result that a controller refuses for good no longer stops the activity of every session on that worker. New results still go out before activity.
- **Paste recovery commands safely.** When `coop loop` prints a Git command for a task's private checkout, the command now ignores hooks and programs that the box put into that checkout. co:op also needs you less often there: a file changed again after the task's commit no longer sets the task aside.
- **Stop a loop at any moment.** A `coop loop` run that stops while it brings a paused task to a new project commit no longer ends every later run with "the proposed host files changed" when the project got another commit in between.
- **See that a provider is full.** `coop tasks watch` says "provider at capacity" while a loop waits for a provider that is full. It said "usage limit". In `--json` the reason is `at_capacity`.
- **Lose one task, not the night.** When an agent ends without a commit and without closing its task, `coop loop` now sets that task aside, says why in its `log.md` and works on the others. It used to stop the whole run. Three such tasks in a row still stop it.
- **Get a final review beside work that waits.** When another agent holds a task and one more waits for it or needs a host session, `coop loop` now still reviews what it finished before it stops. That review used to wait for the next run.
- **Commit while `coop loop` works, also in the same file.** When you commit a file that the running task changed too, co:op now joins both changes in the task’s checkout and its agent checks the result. If you both changed the same lines, the agent sees both versions and resolves them. The task used to be set aside in every run.
- **Keep the old box Dockerfile when `coop init` writes it again.** The offer now says whether your last commit has the current file. If not, co:op keeps it as `.agent/Dockerfile.old`. When you say no, `coop init` does not ask again until the recipe it offers changes.
- **Build Rust and Python projects that sit below the root.** `coop init` now also gives a project such as `api/Cargo.toml` its private `api/target` folder, and `ml/pyproject.toml` its `ml/.venv`. For a project already set up, `coop init` and `coop doctor` show the line to add.
- **Leave no image behind after Ctrl-C.** Interrupting `coop build --egress filtered` while it checked the new image left an unnamed image of several gigabytes that no cleanup found. co:op now removes it.
- **See which host a refused service lookup was for.** `coop net` listed a refused lookup such as `_http._tcp.example.com` with no name. It now names `example.com`, so you know which host to approve.
- **See no false denials for your own services in network reports.** In a filtered box, a service lookup such as `_postgres._tcp.db` now gets an empty answer when `db` is one of the project's own Compose services. co:op used to refuse it and list it as a denial.
- **Leave no temp files behind with Apple's container tool.** On a Mac without Docker the daily cleanup skipped the temp folder, so what a killed command or editor session left stayed there. That cleanup now removes what is over an hour old.
- **Follow a label over time in the Mac app.** The Tasks page now has two controls: one picks Board, Timeline or Screens, the other how tasks are grouped. With Timeline and Label each label is one row: a mark where each task finished, a bar for work in progress, one slot for what is queued, then who works on it, when it is expected to finish, its changes and its cost. Click a row to list its tasks. An arrow runs from the label that holds a blocker to the label that waits for it. The Timeline also groups by state and by fork.
- **Let an agent finish reading a very large message.** co:op could restart an editor agent that needed more than a minute to read one message, as if it had stopped reading. It now counts every megabyte the agent reads.
- **See why co:op restarted an agent.** When co:op ends an editor agent that stopped reading messages, or that sent one message over 256 MiB, the open threads now say so. Before, the agent restarted with no reason given.
- **Reopen a session in a very large project.** With more than about half a million files, a private checkout could be made but not opened again. It now reopens, up to the limit of one million files.
- **Reclaim every private copy a crash leaves behind.** If co:op stopped at one exact moment while it prepared an editor or `coop shell` session, the unused copy stayed on disk for good. It is now removed after a day like any other unused copy.
- **Keep saves moving during a build.** A build that makes and removes folders could hold an editor agent’s saves back for up to five seconds. They now arrive in about a third of a second.
- **See which files stopped syncing with an editor agent.** The thread now names a file that changed on both sides, or that co:op does not carry: a symbolic link, a file with another hard link, one larger than 128 MiB. It also says when co:op cannot read the project at all. You used to learn this only when the session’s work was published or closed.
- **Replace a file with a folder of the same name.** When `parser` became `parser/main.go` in your project or in an editor agent’s box, neither the removal nor the new files reached the other side, and the commit stayed in the private checkout. Both now arrive.
- **Rename a file by letter case only.** On a Mac disk, renaming `readme.md` to `README.md` and editing it used to stop that file from syncing with an editor agent for the rest of the session. The new name and later saves now reach both sides.
- **Read a large repository's status sooner.** `coop status --json` keeps a slow search of the history for the commits that closed done tasks, and the next command reads only the commits since. With 300,000 commits a repeated read takes 0.06 seconds instead of about 1.
- **See a new repository's branch.** `coop status --json` now names `branch` before the first commit and marks it `unborn`. The Mac app says **No commits yet** there and doesn't offer **Push**.
- **List every matching task past one that cannot be read.** `coop tasks ls` with a search, a label or `--all` now prints the finished tasks after a damaged one too, then names the damaged one.
- **See why a task command cannot start its bookkeeping.** When co:op cannot open its folder of task leases, the error now names that folder. It used to be only `mkdir …: permission denied`.
- **Leave no session data behind after a crash.** An editor session that ended while it restarted left its handoff file in the temp folder. The daily cleanup now removes that file, and what a killed image build or commit message draft left.
- **Socket folders do not pile up with Apple’s container tool.** A killed co:op left its `coop-socket-*`, `coop-ports-*`, `coop-tls-*` and `coop-ssh-mount-*` folders behind. The next launch now removes them once they are an hour old.
- **Stop waiting an hour on a host you lost.** After sleep or a network change, a filtered box's connection to an approved host now ends within about six minutes when nothing answers. HTTP/1 requests had no such check.
- **See fewer false denials from `apt` in network reports.** In a filtered box, a service lookup such as `_http._tcp.deb.debian.org` now gets an empty answer when the host itself is approved. co:op used to refuse it and list it as a denial.
- **Delete a merged fork in half the time.** co:op deletes a fork's folder with four workers: 3.7 seconds instead of 6.7 for 50,000 files. When it takes more than a second, `coop fork merge` and `coop fork rm` say what they are doing.
- **Keep your own commits on a `review/<name>` branch.** A box could point its fork at your project's objects, and co:op then took your commits on that branch for the fork's and moved the branch. It now stops and asks you to rename the branch.
- **Clean up a fork with a pinned submodule commit.** When your project named a submodule commit that is on no branch of the submodule's remote, `coop fork merge` took it for the fork's own work and kept the fork. It now deletes such a fork, unless the fork added submodule commits.
- **Keep a fork whose commits only a tag or a worktree holds.** `coop fork merge` and `coop fork rm` looked at branches, the stash and submodules, and deleted a fork with such commits. They now name the tag or the worktree and keep the fork.
- **Read the reason when a fork cannot be rebased.** `coop fork merge` put a Git command with about 25 flags inside its sentence. The conflicting files now come first, and each command has its own line.
- **Finish an interrupted merge without committing half of it.** If `coop fork merge` was killed while it wrote the fork's files into your checkout, the next merge told you to commit or stash them. It now names the files and the command that finishes the merge.
- **Merge a fork whose commit your branch already has.** A fork with a merge commit was refused as losing changes when you had cherry-picked one of its commits. `coop fork merge` now merges it.
- **Keep an edit made in a merge commit when a merge is interrupted.** If co:op was killed right after `coop fork merge` rebased a fork, the next merge could land the fork without that edit. It now compares with the fork's earlier commits, stops and gives the edit back. After an update of co:op in between, it stops once, names the merge commit and leaves the fork as it is.
- **Keep an editor agent's work when someone else commits.** A commit by you or another agent, or co:op signing your commits, used to leave an editor or `coop shell` session's own commits and its finished task on hold in a private checkout. The session now continues from the new commit by itself: its commits land on top, the task completes, and its agent sees the project's latest files. Only a change to the same lines, or to a file the agent has edited and not committed, waits, and the thread says what to ask the agent. A message to an agent is also no longer refused with `could not reopen the private checkout` after someone committed between its replies.
- `coop doctor` on Linux also notes a nearly full disk that holds Docker's data, when that is not the disk that holds your home folder.
- **Find a broken project file during setup.** `coop init` beside a `.agent/project.yaml` that co:op cannot read now fails and names the problem. It used to report success, though no box could start.
- **See everything `coop down` could not stop.** When it cannot stop both the services and a dev server or dependency that `coop up` started, it shows both reasons.
- **Know that a runtime is missing.** `coop update` without Docker or Apple Container tells you to install one. It used to tell you to fix a build error.
- **Check the box in less time.** `coop doctor` runs two of its checks at a time, which takes about 12 seconds where it took 19. The report is the same.
- **List forks with services faster.** `coop fork ls --json` asks the runtime about the services of eight workspaces at a time instead of one after another.
- **Update the box's Dockerfile from an earlier co:op.** When an earlier co:op wrote `.agent/Dockerfile` and nobody edited it, `coop init` offers to write it again, so the box gets later fixes, such as those for PHP, pnpm and Yarn. `coop doctor` and `coop init --plan` say so too.
- **See Elixir's own version in `coop init --check-tools`.** The Elixir row showed the Erlang/OTP line that `mix --version` prints first.
- **See what `coop build` is doing after the last build step.** Before it checks the agent clients in a new filtered image, which can take over a minute, it now says so.
- **Create a `.venv` in the box.** `coop init` now gives a Python project a private `.venv` folder (`box.private`). `python3 -m venv .venv` used to end with `Permission denied` when Git ignores the folder. For a project already set up, `coop init` and `coop doctor` show the line to add, and agents are told the reason.
- **Download crates once per project.** A box that pins `rust` in `.tool-versions` keeps Cargo's index and crates in the project's cache volume. Each run used to download them again, and an offline build failed. An `.agent/Dockerfile` you already have stays as it is.
- **Build Rust projects in the box.** `coop init` now gives a project with a `Cargo.toml` a private `target` folder (`box.private`). `cargo build` used to end with an error, because co:op cannot copy the programs Cargo hard-links back to your checkout. For a project already set up, `coop init` and `coop doctor` show the line to add.
- **Merge forks into a project with its own Git LFS storage.** `coop fork merge` puts the fork's Git LFS files in the `lfs.storage` your global Git config names. If only the project's config names one, the merge says where the files are, so you can copy them before `git lfs push`.
- **Free the disk space of extra Git LFS copies.** Checking your checkout for changes left co:op a second copy of the Git LFS files it read. `coop fork merge` now deletes those copies; your own files and Git LFS store stay.
- **Review and merge a fork faster in a project with a long history.** co:op now reads the fork's commits and what your branch added since, not every commit of the project.
- **Never open a half-made fork.** If co:op or your computer stopped while it made a fork, `coop fork <name>` took the folder for a finished fork, without its branch or your commit name. It now says so and names `coop fork rm <name>`, and `coop fork ls` shows it.
- **Read a task on the whole page.** In the Mac app, the panel button beside the **Tasks** title (⌘\\) hides the board and shows the open task's file in the centre: **Task**, **Plan**, **Log**, **State**, **Decision** or **Screens**, with the task's panel and message box on the right. A reply mark on each paragraph of a task's text quotes it into the message box. Task files now draw code with its colours, tables, equations, pictures from the task's folder and Mermaid diagrams, and a Mermaid state diagram is drawn wherever a flowchart is.
- **Keep a fleet controller's disk from filling.** `coop sessions fleet serve` now keeps only the last answer while it follows a running job. It used to keep one every two seconds, each with up to 32 MB of output, for good. When it starts, it also removes the old answers and returns their space to the disk. The first start can take longer with a large database.
- **See why a fleet controller refuses a worker's report.** `coop sessions fleet serve` now answers a result or event that conflicts with its records with the reason, and `coop sessions connect` prints it. The worker used to print only `HTTP 503`. The worker's other results, events and commands go on; one such report used to stop them all. The controller prints each conflict once too.
- **See why a worker takes no work.** `coop sessions connect` now says when it cannot read its own free capacity. The controller used to see only a busy worker. A local service that does not answer delays a poll for two seconds at most, not a minute.
- **Keep a worker working under a newer controller.** A command this worker does not know now fails on its own, with `update co:op on the worker` as the reason. It used to stop every other command until the worker was updated.
- **Start a worker while its controller is being updated.** A first `coop sessions connect` now waits and tries again when the controller or its proxy answers that it is not ready (HTTP 502, 503 or 504) or asks it to slow down (429). It used to stop, although it already waited for a controller it could not reach. If the token is refused after an answer was lost, it says to remove the worker that try may have enrolled.
- **Keep a worker session's activity flowing.** When a worker may not send what one activity event holds, the controller now gets the event without its content and the ones after it. That session's activity used to stop there for good.
- **See why a new repository can’t have a fork yet.** `coop fork` on a branch with no commits now says so and what to run, instead of `exit status 128`.
- **Keep commits you made on a `review/<name>` branch.** co:op puts fork `<name>`’s commits on that branch and deletes it with the fork. If the branch holds commits of yours, `coop fork <name>`, `coop fork review` and `coop fork merge` now stop and give the rename command, and `coop fork rm` keeps the branch. They also name a branch such as `review` that blocks it.
- **Keep your ignored files when a fork merges.** When a fork commits a file that you have locally but Git ignores, such as `.env.local`, `coop fork merge` now stops and names it. Before, it overwrote your copy.
- **Keep fork commits that a merge didn't take.** `coop fork merge` no longer deletes a fork that has commits on another branch, on no branch, in a stash or in a submodule. It names what is left, and `coop fork rm` asks for `--force` before it discards them.
- **Keep edits made inside a merge commit.** When a fork's merge commit holds a change that is in none of its other commits, `coop fork merge` now stops and says how to keep it. Before, it merged without the change and deleted the fork.
- **Merge forks that change Git LFS files.** `coop fork merge` now brings the fork's Git LFS files into your checkout. Before, the merge failed and left files missing, or landed only the pointers and deleted the fork with the files.
- **Keep the network record in Apple Container boxes while tests churn connections.** A test suite that leaves thousands of closed local connections no longer makes the record incomplete.
- **Keep the network records folder from growing.** co:op now removes what it remembered of images that are gone, a project's builds on earlier co:op images that are gone, and every build record of a deleted project, 90 days after they were written.
- **Stop waiting on a secret's host you lost.** After sleep or a network change, a request that uses a `box.secrets` value over HTTP/2 now fails within about eight minutes. It could wait forever.
- **Stop waiting on an MCP server you lost.** After sleep or a network change, a call to a remote MCP server over HTTP/2 now fails within about six minutes. It could wait forever.
- **Keep quiet connections open in a filtered box.** An SSH session, WebSocket or slow tool call to an approved host is closed after an hour without traffic instead of five minutes.
- **Get slow DNS answers over TCP.** In a filtered box, a lookup over TCP that took almost three seconds closed the connection without an answer. The answer now has its own three seconds.
- **Reach an approved host behind a CDN name with an underscore.** A host whose DNS alias looks like `_x.cdn.example` could not be reached from a filtered box, even when approved. The final address is still checked as before.
- **See only real denials in network reports.** A browser or `curl` that also asks for an approved host's HTTPS record now gets an empty answer. co:op used to refuse the lookup and list the host as denied.
- **Read a long task without filling the agent's context.** `tasks_get` returns the newest 32 KB of a longer `log.md` and says where the rest is.
- **Keep finished tasks out of an agent's context.** `tasks_list` in the box lists the open tasks and counts the finished ones. `state: done` lists the 20 finished last, and a search finds older ones.
- **Create a fork when a finished task cannot be read.** `coop fork` no longer refuses a project because of an archived task's damaged `task.md`, and starts sooner in a project with thousands of finished tasks. `coop tasks lint` names the damaged task.
- **Wait for a task in another queue.** In a monorepo, `coop tasks edit <id> --waits-on <id>` takes a task from any of the project's queues, as the loop and agents already did. It used to accept only the same queue.
- **List tasks in the box when one queue is broken.** In a monorepo, `tasks_list` lists the other queues' tasks and names the queue it could not read. It used to refuse the whole list.
- **Count tasks in `coop prompt` when one queue is broken.** In a monorepo, a queue that cannot be read no longer empties the counts of every other queue.
- **Check a large task queue faster.** `coop tasks lint` takes less than half the time in a project with thousands of finished tasks.
- **Start each `coop loop` task sooner in a project with many finished tasks.** The check that no finished task changed reads the archive in less than half the time.
- **Keep a working `coop` when an update cannot run.** `install.sh` starts the new binary before it replaces the old one, and leaves the old one in place if the new one does not run on your system.
- **Never install over an unchecked connection.** `install.sh` stops when the only download tool is a BusyBox `wget` that does not check HTTPS certificates, and asks you to install curl.
- **Download only over HTTPS.** With `curl`, `install.sh` refuses a redirect to plain HTTP instead of following it.
- **Leave no partial download beside `coop`.** An install killed at the last step left a `.coop.new.*` file in the bin folder. The next install now removes one more than a day or two old.
- **See when `wget` is too limited to install with.** `install.sh` now asks you to install curl when `wget` has no time limits. It used to show the last line of `wget`'s help as the error.
- **Learn that a download stalled.** `install.sh` stops with an error when the server sends nothing for a minute, or for three tries of a minute with `wget`. It used to wait forever.
- **Install only a real release version.** `install.sh` refuses a version with characters no release tag has, whether it comes from `COOP_VERSION` or the release's checksums.
- **Watch a repository with a long history.** After each commit, `coop status --watch` reads only the new commits for the done tasks they closed. In a repository of 300,000 commits it searched the whole history each time.
- **See why an MCP server is missing in the editor.** When a shared server's token or `${VAR}` has no value, a Claude session starts without it. The first thread now names the server, the variable and the file to add it to.
- **Leave no box behind when you close the editor.** A box that stopped reading while over 128 MB of messages waited for it kept running after the editor quit. co:op now restarts it after a minute.
- **Finish turns of a long Codex session sooner.** After each `coop sessions` turn, co:op read the whole Codex session record to count its tokens. It now reads from the end back to where the turn began.
- **Keep your computer's memory when an agent prints without end.** In the editor, a box that sends one line over 256 MB is now restarted instead of filling the computer's memory.
- **Do not take Antigravity's error for its answer.** When Antigravity reports a usage limit in a `coop sessions` turn, the turn now moves to the next account or agent. A refused sign-in or another failure fails the turn instead of completing it with the error text as the reply.
- **Get past a service that never becomes ready.** A box launch, such as a loop's, now waits up to 15 minutes for project services, then names the ones that were not ready. It used to wait for as long as a service kept restarting, its healthcheck stayed in its start period or a service it depends on kept running. `coop up` still waits until you stop it.
- **Stop waiting on a hung Docker in `coop down --delete-volumes`.** When Docker stops answering while it deletes the volumes, the command ends and says so. A large volume can still take as long as it needs.
- **See why `coop up` is waiting.** When it downloads a service's image after its review, it now names the image and the service.
- **Find out that Apple Container is too old.** A release that cannot report its status is no longer called stopped. The error shows what it said and names the release to install.
- **Read the runtime's own error.** When Docker or Apple Container fails to list, create or remove something, the message includes what it said instead of only `exit status 1`.
- **Stop boxes and services that are already ending.** A container that exits by itself during `coop down`, `coop fork stop` or cleanup no longer fails the command and leaves the other containers running.
- **Find out that Docker runs on another machine.** When `DOCKER_HOST` or a Docker context selects a remote Docker, the error names its address and the setting to change.
- **See why Docker did not answer.** When your user may not use Docker, or Docker takes too long to answer, commands say so and name the fix instead of telling you to start it.
- **Tell a busy provider from a used-up account.** When a provider is at capacity, `coop loop` now says the agent "is at capacity" as it switches or waits. It used to say the account had reached its usage limit.
- **Get past a merge an agent left unfinished.** When a `coop loop` agent died in the middle of a merge and your branch then got a commit, every later run stopped with "the proposed host files changed after the review". The task's next agent now ends the merge itself, and its work then moves onto your commit.
- **Finish the other tasks when one ends unconfirmed.** An agent that commits but never closes its task no longer stops the whole `coop loop`. co:op sets that task aside in progress, keeps its commit out of your branch, writes how to finish it in its `log.md`, and works the other tasks.
- **Keep `coop loop` running through a short outage.** After a failed attempt the loop now waits 10 seconds, then 1, 5 and 15 minutes before it gives up. It used to stop after four waits of 10 seconds, so a router restart could end an overnight run.
- **Build Gradle projects in the box.** Every build stopped because Gradle writes a `.gradle` folder that projects ignore in Git and the box refuses. A box that pins `java` now keeps that folder outside the project, and Gradle's and Maven's downloads between runs.
- **Create Python virtual environments in the box.** `python3 -m venv` failed because the box lacked Debian's package for it. For a `.venv` in your project that Git ignores, list `.venv` under `box.private`.
- **Install Yarn 2 or later in the box.** `coop init` offered the Yarn 4 version that `package.json` names, and the build then failed because the asdf plugin has only Yarn 1. The box now installs later versions from npm and keeps their packages between runs.
- **Use pnpm in a filtered box.** pnpm 12 downloads its program on first use, which a filtered box blocked. The box image now has it. pnpm also keeps its store in the project's cache volume, where it used to leave a `.pnpm-store` folder in your checkout.
- **Keep downloaded packages between runs.** A box built from `.tool-versions` keeps Go modules, NuGet packages and Bundler's gems in the project's cache volume. They used to vanish with each box, so the next filtered or offline run could not build. An `.agent/Dockerfile` you already have stays as it is: remove it and run `coop init` to write the new one.
- **Scan for secrets faster.** `coop secrets find` and the scan before a fork merge read a large project in about a quarter of the processor time.
- **Edit `coop.conf` in any editor.** A file saved with a byte order mark no longer stops every command with an unknown setting on line 1.
- **See each subproject's tasks once.** A folder listed twice under `subprojects:` in `.agent/project.yaml`, such as `api` and `./api`, no longer shows its tasks twice.
- **Keep your notes in the default accounts file.** `coop credentials <agent> <account> default` changes only that agent's line in `~/.config/coop/agents/defaults`. It used to drop comments, and when it could not read the file, the other agents' defaults.
- **Find the versions a monorepo's box lacks.** `coop init` lists each `.tool-versions` below the root that names a version the root file does not.
- **Get pnpm and Yarn in the box.** The box has npm alone. `coop init` offers the exact version `packageManager` in `package.json` names, or says that a project with a pnpm or Yarn lock file needs one.
- **Use your mise, nvm or nodenv versions in the box.** `coop init` reads `mise.toml`, `.nvmrc` and `.node-version`, and offers the versions they name as `.tool-versions` lines the box installs. A project pinned to Node.js 20 no longer runs on the box's Node.js 26 without a word.
- **See every language your box lacks.** `coop init` now names the `.tool-versions` line to change when it installs nothing in the box, such as `golang system`, and lists a missing language in a project that already has the Dockerfile co:op wrote.
- **Install from a shared network.** `install.sh` finds the latest release without GitHub’s API, which refuses after 60 requests an hour from one address, such as an office or a CI runner.
- **Know when an install did not take effect.** `install.sh` now says when the downloaded `coop` does not run on your system, when an older `coop` comes first on your `PATH`, and how to choose another folder when it cannot write to `~/.local/bin`.
- **Get the native build on Apple silicon.** `install.sh` run in a Rosetta terminal installed the Intel `coop`, which `coop update` then kept. Run the installer again to replace it.
- **Install without curl.** `install.sh` now also downloads with `wget`, so it works on Alpine and other small systems, and it says so when `tar` or both download tools are missing.
- **Never get half an install.** If the download of `install.sh` itself is cut short, `curl | sh` now fails and installs nothing, instead of stopping partway and reporting success.
- **See the languages `coop init` found.** In a Ruby, Python, PHP, .NET or JavaScript project, the format check question now names the language it found. It used to say that co:op couldn't detect any.
- **Set up a project with one approval.** The Mac app's **Copy a setup prompt for your agent** now carries the agent through the whole setup. Its proposal covers the box image, services, merge gate, dev server, loop reviews and commits. After your approval the agent builds the box, runs the project's checks in it, files the failures it does not own as tasks and commits the setup. It used to stop after writing the first files. Access approvals, logins and pushes stay with you.
- **Wait out an overloaded Claude API.** When Claude Code gives up because the API is at capacity, `coop loop` switches to another account or waits and retries, as it does for a usage limit. It used to stop after five quick retries.
- **Skip limited accounts after a failed sign-in.** When an account's credential fails, `coop loop` moves to the next account that can run now instead of one still waiting for its usage limit to reset. When every other account is limited, it takes the one that resets first.
- **Finish `coop loop` tasks whose commands print a lot.** A Codex, Grok or Antigravity command or tool that returned more than 1 MB counted as still running, so a stalled task was not stopped until the two-hour tool limit.
- **Review again when you commit or edit during a loop's review.** A commit, saved file or staged change in the project no longer ends `coop loop` at its review. The loop discards that result and reviews the project as it is now, up to two more times.
- **Keep `coop loop` working when you commit during a task.** A commit you make in the project while a task runs no longer stops the whole loop. co:op moves the task's changes onto your commit, and the agent checks and commits them again before they reach your branch. If you both changed the same file, it sets the task aside with its work kept and does the other tasks.
- **See when a worker's clock is wrong.** `coop sessions connect` now says that the worker's clock is ahead of the controller's. It used to report only that every command's lease had expired.
- **Spend less of an agent's context on task lists.** `tasks_list` answers in the box are about a quarter smaller, and task text keeps `<`, `>` and `&` instead of codes such as `\u003c`.
- **Know which side to update when a worker and its controller do not match.** `coop sessions connect` now says `update co:op on the worker` or `update the controller`, and prints the reason a controller gives when it refuses a poll instead of only `HTTP 400`.
- **Keep a worker busy when a transfer stalls.** When a file transfer with the controller stops moving for a minute, the worker now gives it up and tries again. It used to hold every later change for that worker.
- **Reconnect a worker after sleep or a network change.** `coop sessions connect` drops a connection that stopped working within 30 seconds. It used to keep polling on it until the system gave up, which can take many minutes.
- **Start Claude with an MCP server whose `headers` is `null`.** A server in `mcp.json` with a `bearer_token_env_var` and `"headers": null` no longer crashes `coop claude`.
- **Keep every thread going when an account hits its limit.** In the editor, when one thread's usage limit or expired sign-in moved the session to another account, the other threads' running messages failed. They now continue on the new account by themselves, as they do after a switch you make.
- **Keep an editor session when an agent prints broken text.** A byte that isn't valid UTF-8, or a last line an agent left without a newline, now shows as text instead of making the editor's message stream unreadable.
- **Let a delegate run noisy commands.** `coop-delegate` no longer reports a finished task as failed because the commands it ran, such as a test suite, printed more than 1 MiB. Only the reply and diagnostics count toward the limit.
- **See how to sign in again when Antigravity's login is refused.** In the editor, a rejected Antigravity key or sign-in now shows the `coop login` command to run, or moves an automatic account to the next one, as it does for the other agents.
- **Get an answer to every message you send.** In the editor, when two messages waited in one thread and the first failed on a usage limit or an expired sign-in, its turn never ended. It now shows the error, and the second message moves to your next account as before.
- **Send a large message while another thread works.** In the editor, a long prompt or a pasted screenshot sent while an agent was printing output in another thread could freeze the whole session, and closing the editor left the box running. Both now work.
- **Start boxes faster in projects with services.** co:op resolves the Compose file once per start instead of twice, and reads the state of all services with one listing and one inspection instead of one of each per service.
- **Start services named with digits.** A Compose service with a numeric name, such as `"123"`, and an `expose` port or a hidden file no longer stops every start.
- **Retry a service image that did not download.** When the registry does not answer, `coop loop` keeps going and tries again with its next box instead of stopping, and the error names the image, the service and Docker's reason.
- **Stop a service start with Ctrl-C.** Ctrl-C now ends the wait while `coop up`, a box or a loop starts the project's services. It used to wait until the services were healthy, and `coop up` left Compose running after it exited.
- **Keep a task’s settings when Windows saved the file.** A `task.md` that starts with a byte order mark, as some editors write, keeps its title, priority, labels and the task or time it waits for. co:op used to ignore them, so a loop could start a task that had to wait.
- **Work faster in a project with many finished tasks.** `coop loop` and commands that look up a task by part of its name, list open questions or check what a task waits for no longer open every finished task. With 3,300 finished tasks they take about half the time.
- **Reclaim more interrupted editor copies.** When co:op was stopped just as it finished copying a project for a new editor session, that copy stayed on disk for good. It is now removed after a day, like other interrupted copies.
- **Keep a long-running session worker responsive.** The storage check that runs every minute no longer re-reads the full job of every session the worker ever discarded, which held up all other requests on a worker with thousands of them.
- **Keep editor saves in sync through a build.** If a build replaced a folder while co:op was reading the project, files stopped syncing between your project and the agent until the session ended. co:op now retries, both during the session and when you close it.
- **See that Git is missing.** On a computer without Git, `coop init` and `coop doctor` now say to install it, instead of telling you to run `git init` or to fix folder permissions.
- **Read correct grammar in `coop secrets rm`.** It now says "1 project still uses the value."
- **Find out why no box starts with `coop doctor`.** Doctor now names a `.agent/project.yaml` or MCP file that every launch refuses, with the lines to fix, and warns when the disk that holds your home folder has less than 5 GB free.
- **See a runtime you just started in `coop models`.** After Docker was stopped once, the model list no longer keeps saying for an hour that no container runtime is installed.
- **Sign in to a model server without a container runtime.** `coop login openrouter`, `coop login local` and your own servers no longer need Docker or Apple Container. A mistyped `coop login` or `coop doctor` command is reported as such, instead of as a missing runtime.
- **Read why a `--json` command failed.** `coop up --json` and other commands that draw their failure as a block now also print it as one JSON object on stdout, as every other `--json` failure does.
- **Know when Docker is stopped.** In a project with filtered networking, `coop run`, `coop shell` and agent launches now say that Docker is unavailable and how to start it, instead of “Docker daemon observation failed”.
- **Look up many hosts at once in a filtered box.** When a program looked up more than 32 names together, the rest failed or waited five seconds for a retry. They now wait for a free lookup.
- **Keep the network record during heavy local tests.** A test suite that opens thousands of short local connections in a filtered box no longer makes co:op lose track of the box’s live connections and mark the record incomplete.
- **Get a clear answer for a mistyped host name.** In a filtered box, looking up an approved name that doesn’t exist now fails at once as an unknown host, instead of retrying and reporting a temporary DNS failure.
- **Install many packages at once in a filtered box.** When a package manager opened hundreds of connections together, some to approved hosts failed. They now all get through, and a burst of 32 connects about twice as fast.
- **See why a download was refused.** When the network filter blocks a host, tools such as pip, Go, gem and Java now show `coop: pypi.org:443 is not in the approved network rules` instead of `Forbidden`.
- **Get back to work right after sleep or a network change.** In a filtered box, name lookups recover within seconds instead of failing for minutes, and model requests stop waiting on a connection that no longer works.
- **Get the whole response when a server answers early.** In a filtered or audited box, a server that finished its answer before the client finished sending, such as a rejected large upload, no longer cuts the connection and loses the error message.
- **See why a Dockerfile's `COPY` failed.** When a build fails because co:op left out a copied file, such as `.npmrc`, the error names the file, the reason and what to change.
- **Start boxes faster in large projects with their own Dockerfile.** co:op no longer walks folders the box's `.dockerignore` leaves out, so an unreadable folder there, such as a database's data, no longer stops the build.
- **Set up more kinds of projects with `coop init`.** co:op recognizes a Gradle project with only a `settings.gradle` at its root and a .NET project with an `.slnx` solution or a `.vbproj`, and takes the Rust version from `rust-toolchain.toml`.
- **Build PHP and run .NET in the box.** The Dockerfile `coop init --stack asdf` writes now installs the system libraries that PHP and .NET need, and Ruby builds with `fiddle`.
- **Build the box from more `.tool-versions` files.** A file with a `system` or `path:` version, or with Windows line endings, no longer stops the build. The box installs the other versions and uses its own copy of a `system` tool when it has one. mise's names `go` and `node` install Go and Node.js, and `latest` installs the newest release.
- **Print long logs at once.** `coop fork logs <name>` and `coop loop logs` copy a long log in large pieces instead of line by line.
- **Get project status quickly in a long history.** `coop status --json` no longer searches every commit when the project has no finished tasks.
- **Wait less for long lists.** `coop fork ls`, `coop tasks ls --all`, task searches and `coop net inspect` and its shell completion do less repeated work in projects with many forks, finished tasks or recorded runs.
- **Keep your shell prompt fast in old projects.** `coop prompt` no longer looks at finished tasks, so its time stays the same as the archive grows.
- **See editor saves in both directions.** Save a file locally and the ACP agent sees it in the sandbox. The agent's edits appear in your project folder, even after you stage a draft. Consecutive saves sync faster and your staged copy stays intact. If the agent's commit includes your work, co:op tells you which file synced and keeps the commit in the session.
- **Reconnect after a build.** New logs inside an already hidden folder no longer cause co:op to reject the editor's checkout when it reconnects.
- **See changed pictures before you commit.** In **Review → Uncommitted changes**, a new or modified PNG, JPEG, WebP, GIF, ICO or BMP appears under its file with its size in pixels, and a changed SVG appears rendered above its text diff. A modified picture shows the earlier version beside the new one, and a deleted picture shows what was removed. Click a picture to open the viewer, where the two versions are compared.
- **Read changed Markdown as a page.** In **Review → Uncommitted changes**, turn on **Rendered** in a Markdown file’s heading to see the page instead of its diff lines. Turn it off to comment on lines or stage parts of the file.

## 20.1.0

- **Plan parallel work in Tasks → Forks.** Name a fork, drag in Todo tasks from the same project and press **Start** to run its loop. You can rearrange a draft until you start it. Running forks and forks under review keep their task lists.
- **Let the Super Agent run and merge forks.** Turn on **Auto forks** in a project chat’s **Quick settings** to let the agent run groups of tasks in parallel. Each group merges locally after review and project checks pass. The agent can try one conflict repair and asks for help if it still needs a decision. This setting starts off, applies to the current conversation and never pushes. You can also use `coop fork` with `--auto-merge` and selected tasks.
- **Keep project conversations separate.** Each project’s Super Agent sees and acts on that project alone. Use **All projects** to coordinate work across the projects you include. After upgrading, older project conversations remain visible. Restate any details you want the agent to use in its new conversation.
- **Start fresh without rebuilding an idle box.** Project and task chats can reuse the private checkout when ownership and permissions still match. Earlier messages stay on screen and out of the new conversation, even if you switch agents later. Ordinary project edits and commits are less likely to interrupt active work.
- **Spend less time waiting for boxes.** co:op prioritizes the selected project, prepares independent parts of a box in parallel and does less copying for large task archives. Editor sessions can prepare Git history in the background. Apple Container and Docker load filesystem protections in parallel. The Startup log shows local and elapsed time for each step.
- **Keep build output out of private copies.** New editor checkouts leave wholly Git-ignored folders named `target`, `build`, `_build`, `dist`, `coverage` and `.next` on the host. Tracked files and explicitly shared inputs stay available. The Mac app waits for disk space before starting a box in anticipation of a message.
- **See how much storage you can reclaim.** In **Boxes**, hover over **Containers** to see saved and reclaimable checkout storage across all projects. co:op cleans up abandoned preparations and can remove a stopped checkout after verifying that nothing changed. It keeps uncertain copies. After recovering your work, you can discard a stopped checkout with `coop shell --discard-checkout <key>`. Confirming deletes any unpublished work in that copy.
- **Start Docker boxes on more Linux hosts.** On older kernels, co:op loads filesystem checks one at a time to stay within the controller’s memory limit. All filesystem checks stay in place.
- **Start services in more existing projects.** co:op handles more nested Git ignore rules and generated directory links under hidden build folders. Docker services that mount no project files can start even when unrelated files in the project would prevent a workspace mount. Refusals list the links that need attention.
- **Choose models and accounts for preset helpers.** In **Loadout → Presets**, give Codex helpers different sign-ins or use a configured model server such as OpenRouter. **Join the lead** uses the lead’s client and account. The chat picker explains when each role is used and opens the preset editor.
- **Follow subagents in chat.** See reported activity, progress and message routes alongside expandable steps. Code blocks have syntax highlighting, callouts are easier to spot and supported equations render inline or on their own line. If you’re at the bottom, chat keeps the last line visible as the queue grows.
- **Find work that needs a decision.** The Project, Forks and Label boards put pending decisions and active work first. Open screenshots directly from task details, start a project’s Todo queue from its column and check project access in Loadout. Large boards, search results and reviews refresh faster.
- **Understand failed requests.** Network shows the method, host, port, redacted path and query names when available. Query values and request bodies stay private. The blocked-site count matches the activity list, and co:op distinguishes connection failures from policy refusals. Managed Codex sessions skip optional background feature checks.
- **Recover from a failed turn.** The Mac app shows more specific Codex errors, keeps declined messages available to edit and shows what a box rebuild is waiting for. Approved builds pick up changes to the client image.
- **Inspect workers without changing them.** Use `coop sessions inspect` to check worker health, capacity, disk use, session progress, services and network activity. Use matching worker and inspector versions for live checks. Filtered controller jobs now use the model accounts selected for the job.

## 20.0.5

- **Close editor sessions without waiting for a spare box.** On Apple Container, a box still starting when you closed the editor could wait three minutes for permission to run. co:op now cancels that wait. If the runtime stops responding during cleanup, co:op reports the failed check instead of saying the installation changed.
- **Avoid false cleanup errors on Docker.** If Docker removes a box automatically as an editor session ends, co:op checks the original Docker daemon for that exact box before reporting a failure.

## 20.0.4

- **Keep sign-in codes private on Mac.** The Claude and Antigravity sign-in fields mask what you type or paste. A code echoed by the provider stays out of the console and copied output. A new paste replaces the previous entry.
- **Retry sign-in with a fresh link.** Selecting the same account again returns to its active sign-in. When an attempt ends, its old link is disabled. If it failed, choose **Sign in again** to start a new attempt for that account.

## 20.0.3

- **Sign in with Apple Container.** Adding an account or signing in again now starts the provider with network filtering enabled. This works in the Mac app and with `coop login`.

## 20.0.2

- **Old build requests stay in chat history.** Reopening the Mac app no longer asks you to review a build that already finished. An open chat also retires the button when the project is ready, even if you have no message waiting.

## 20.0.1

- **co:op builds can overlap on Apple Container.** Starting a build in the terminal could interrupt a build in the Mac app with “Stream unexpectedly closed.” Both now use the same color settings for the shared builder.

## 20.0.0

- **Agents and commands use private checkouts.** Ordinary edits sync while you work. co:op checks Git changes before bringing them back and keeps the private copy if the two sides conflict. Use `coop shell --list-checkouts` to find interrupted work and `--resume-checkout KEY` to continue it. See [Migrating to v20](MIGRATING.md#v2000) before upgrading.
- **Review access to accounts and previously private folders.** An approval script must show the requested changes before using the new `--use-accounts` and `--share-folders` flags. Git-ignored hidden files stay private by default. Use `coop approve --share-file PATH` to share an individual file.
- **Apple Container keeps files readable during saves.** When a host save replaces a file, a reader in the box can briefly see a stale path. The guest now looks it up again and checks permissions before reopening it. The first Apple box after upgrading builds the updated kernel once.
- **Delete a backlog idea from its panel.** Open the arrow beside **Move to Todo** and choose **Delete…**. The confirmation names the idea. Press Return or Escape to keep it.
- **New workspaces keep the branch you selected.** A clock adjustment could make co:op read the previous branch while opening a session. It now checks the branch before filling the workspace.
- **Updated agents.** Boxes now include Claude Code 2.1.358, Codex 0.180.0 and Antigravity 1.6.5. The model menu and cost estimates include Claude Opus and Sonnet 5.6. Antigravity now defaults to Gemini 4 Neon at high effort. New presets use Opus 5.6. Existing presets keep their model choices.
- **Codex usage stays inside the session folder.** co:op skips linked folders, linked files and special files when counting tokens. If it cannot read a safe record, it keeps the usage the agent reported.
- **Box startup checks the Git author for this checkout.** A repository that already sets the author starts quietly. If a name or email is missing, co:op shows the command to set it for this repository.
- **Large source edits reach your checkout again.** co:op streams ordinary files over 1 MiB and verifies the new copy. Startup files still need a complete review.
- **Projects with nested Git ignore files can start again.** co:op skips redundant checks under folders that already have their own protection. Individual file permissions still cover only the named file.
- **Restarting a worker on Docker Desktop for Mac.** Shorter paths for read-only files help workers restart on disks that ignore letter case. When Docker still holds a finished checkout, co:op waits for it to be released before deleting it.
- **Task helpers need one fewer shared file.** co:op sends its built-in script directly to Node. Only the private socket volume needs mounting.
- **Private checkouts start faster on large projects.** co:op copies and checks up to four regular files at a time. Each new checkout still has its own Git state and checks for changes on both sides.
- **Docker Desktop on Mac respects hidden sockets and private key ownership.** A box can still create a key and restrict its permissions. co:op also recognizes Docker Desktop’s spelling of Mac folders when deciding what is still in use.
- **Box images now use tar 7.5.24 inside npm.** This fixes one archive handling issue. The remaining 21 findings still need a compatible npm release. Avoid extracting untrusted archives with it.

- **Desktop: an approval shows only what changes.** Each kind of approval asks one plain question and lists what is added, removed or changed, with one Approve or Decline for all of it: the project’s access and every agent’s settings and plugins together. What stays the same is folded away. Agent settings, plugins and files on your computer show their changed lines there, with values that look like keys hidden. A new empty settings file is no longer asked about, in the app or in `coop approve`. Neither is a counter one of Claude’s built-in plugins keeps, or a change another session proposed already. `coop approve` asks about every group in one run, and `coop approve --json` lists the others in `more_host_files`.
- **Desktop: sign in to an account in a side panel.** Grok, OpenRouter and your own model servers get the same short form with a name and, where one is needed, a key. A sign-in or another command that runs in a tab has Cancel, and each command tab has a close button.
- **Desktop: a box that could not start is one short message.** It says why in a sentence, with Try again and Copy details, and becomes a quiet line once the problem is over. Other editors still get co:op’s full message.
- **Desktop: box settings are only about the box.** The process limit shows its default of 4096, and network access is set only on the Network page. The project’s secrets show beside its variables, locked, with the stand-in value the box gets.
- **Desktop: Loadout, one page for what agents are given.** It replaces Secrets and adds MCP servers, skills and SSH servers. Each tile shows a count, its use over 24 hours, and what was refused; a press opens its table with a chart of the last 7 days. Add, change and delete servers there, see an MCP server’s tools when you open it, and choose which projects get each one. A new SSH server is saved after its sign-in test passes.
- **Desktop: an agent can ask for an MCP server.** Its message shows a card with the server’s name, address and reason, and a field for a token. Only you can add it. The agent’s box then starts again with the server, and the agent is told.
- **Desktop: the Network chart marks MCP requests and SSH sign-ins.** Secrets, MCP servers and SSH servers each have their own colour. Point at a mark to see which server or secret it was.
- **Desktop: edit presets in Loadout.** Its Presets table lists your own and each project’s. Open one to choose the agent, model, effort and rights of the lead and each helper, write when to call a helper and its instructions, and copy, rename or delete the preset. Comments in the files stay.
- **Desktop: Settings has pages and a search.** General, Keyboard and Dictation.
- **Desktop: share skills between projects.** Loadout has a Skills table. Write a skill once or import it from a GitHub address, read its text and scripts first, and choose which projects get it. An imported skill stays at the commit you read until you update it. Edit a skill of a project’s own repository there too, with a preview of its Markdown.
- **Desktop: scrolling inside a panel or text box no longer moves the page behind it.**
- **Desktop: read Markdown files in the app.** A Markdown file an agent leaves with a task opens as a page, with tables, code and links. Mermaid flowcharts and sequence diagrams are drawn there and in chat; other diagrams show as code.
- **Give an MCP server only to the projects you choose.** `coop mcp projects <server> <folder>...` limits a server from your shared MCP file. Other projects get neither the server nor its token. Servers you don’t limit still go to every project.
- **Desktop: edit a project’s checks in the app.** Review shows them as one “Project checks” row with a line per check. Edit changes them in place, and “Edit checks” in a project’s menu opens the same fields in a side panel. With no checks yet, add them yourself or have an agent set them up.
- **Desktop: change box settings in Boxes.** The button beside a project’s name sets memory, CPU cores, processes and environment variables.
- **The loop repairs a badly formatted review in projects with service rules.** The repair refused to start when the approved network rules named a Compose service.
- **Temporary image tags do not pile up with Apple’s container tool.** A co:op killed while it started a box left its tags for good. They now go after a day.
- **AI commit messages work with Apple’s container tool.** Drafting one crashed when the project’s network was restricted. The loop’s repair of a badly formatted review ran the same way and is fixed too.
- **Desktop: the GitHub Actions card closes when the pointer leaves it.** It could stay open when the page redrew while you rested the pointer on a commit's checks mark. In a bar chart, Right no longer jumps to the oldest bar when the hour turns.
- **Desktop: cancelling dictation gives back the text it replaced.** Dictating over selected text and cancelling deleted the selection. One dictation is now also one Undo, a phrase as long as the one before a pause no longer replaces it, and a shortcut with Option or Control no longer starts dictation or the key guide when the other key is let go first.
- **Desktop: a quoted table shows in chat.** A Markdown table inside a quote disappeared; its rows now show as lines of the quote.
- **Desktop: Stage and Discard stay on a file whose last line is "Preview truncated".** The app took that line for its own notice and removed the buttons.
- **Desktop: an agent that stops mid-answer no longer reads as the app closing.** An undone update from the remote also says that staged changes may be unstaged, and a conversation reopened after the agent summarized it gets the project instructions again.
- **Desktop: a damaged screenshot says so.** The viewer and the tiles say "Picture could not be read" instead of showing an empty box, and a picture that cannot be read is not marked seen.
- **Desktop: a quieter screenshot viewer.** Comparing two pictures of different sizes shows both sizes, and arrows, counters and Differences appear only when they have something to do.
- **Desktop: a plainer Uncommitted changes page.** Hunk arrows show only when there is another hunk, an added file always reads New, and hints and notices are shorter.
- **Desktop: shorter Settings, shortcuts, setup and project forms.** One line per setting, short shortcut names, a refused clone address in one line under its field, and buttons right under the form. The setup page offers each step once.
- **Desktop: a lighter Review page.** A finding whose file changed after it was found says so and is no longer counted. The button for your own note reads Comment, a clean fork shows no Uncommitted changes button, and an unpublished branch says so once.
- **Desktop: Overview and Network say each thing once.** A running row counts its subtasks once, box builds of three or more projects are one row, the Network panel leaves out zeros, Blocked activity names plain sites, and the Project board hides projects with no open task.
- **Desktop: quieter commands in chat.** A slash command the agent answers with nothing gets a quiet line such as “Goal cleared”, and codex’s plan mode shows beside the pickers. An empty All projects chat offers questions to start with.
- **Plain words where commands and paths showed.** A running command reads “Running a command”, a log drawer is named for what it follows, and a comment on a picture is one tag in the message. Diff headers no longer repeat a line of the file.
- **Desktop: an offline project says at once that its agent cannot answer.** The message waits in the queue with a link to Network settings, instead of failing after minutes.
- **Desktop: an answer is confirmed once.** No toast repeats what the panel shows, the activity list has one step for a question and one for its answer, and two tasks that ask the same question name their task.
- **`coop init --plan` and `--apply` add a service to a project already set up.** They reported success and changed nothing.
- **The loop's closing summary counts every reopening.** Tasks the review between tasks sent back were left out.
- **Desktop: an update that is undone keeps what you had staged.** A file staged and then edited again lost its staged version.
- **A waiting check reports when both slots stay busy for 90 minutes.** Checks already running keep their own timeouts. Isolated forks and their checks share two slots per project.
- **Isolated forks keep separate caches.** Reopening a fork reuses its downloads. Recreating it starts a fresh cache. Reviewing and merging the same candidate tree reuse a separate cache for checks.
- **The desktop project agent reads live, read-only summaries under both kinds of protection.** The window can refresh the project summary and conversation copies between messages while the box keeps using the rest of its scratch directory.

- **Kernel protection works on more Linux 6.12 hosts.** With BPF enabled and both file-attribute controls available, boxes also protect ignored hidden names that do not exist yet.
- **Docker services keep Git changes private under mount protection.** A service mounting the writable project or its Git directory can stage files, change local settings and install hooks without changing the host’s Git store. Source edits stay live. Restarting the same container keeps its Git state. Creating a new one starts from the host checkout. co:op keeps changed history and staging for recovery when the old container goes away.
- **Mount protection keeps ordinary Git settings and Git LFS hooks in the box.** For a regular top-level Git store, the launcher uses private settings and the box works in a copy of the existing hooks folder. Other Git metadata and services still need care.
- **Mount protection keeps a linked worktree attached to its main checkout.** When the project is a registered worktree with a single-link `.git` file pointing outside it, the box and its services get that file read-only. Source edits still reach the host.
- **Generated Git hooks stay in the box.** When Git has no record of a hooks folder such as Husky’s `.husky/_`, the box uses a private writable copy. You can still run `npm install` and commit. A folder tracked in local history stays shared so branch changes reach your checkout. See [Git hooks in the checkout](docs/box.md#git-hooks-in-the-checkout) for limits under mount protection.

- **The loop reviews uncommitted changes to project checks.** A worker that changes a Makefile, workflow or other gate file now triggers the same review whether it commits the change or leaves it on disk. The loop compares files across the whole attempt, including worker corrections. Pre-existing edits left alone do not trigger review. Another session editing a writable check during that attempt can still trigger it.

- **Desktop: a click on a link in an agent's text opens only what its file really is.** A box could name a link `report.html` and point it at another file, and the app chose how to open it by the link's name. The app now follows the link first and decides by the real file's name, so only a real `.html` or `.htm` file inside the project goes to the browser, and it goes to your default browser whatever app the file itself is set to open with. A file link whose text shows one file name and opens another shows the real name after it, as in "README.md (.envrc)". A code block's copy button, a selection copied from a message or a log, and "Copy details" leave out control characters and the marks that turn text around, so what you paste into a terminal is what you read. The console prints again from the next line after a terminal code that never ends, which used to hide every later line. A long host, address or path in the "Allow access to this destination" panel, in a proposed file change and on a secret's card now wraps and is not cut at its end, and the secret's card lists every request the value may go to, with their count, in a list that scrolls when it is long. An agent's offer to undo a commit shows the commit's subject when you rest the pointer on it.
- **Desktop: quieter chat and a plain Activity list.** The reply mark after a paragraph shows only while the pointer is near its line, the message box's placeholder is one short line, and one row past a list's limit is shown where "+1 more" stood. A task's Activity reads "Moved to Todo" with a relative time where it showed "Task entered todo from new at 2026-12-23T08:24:22.772254Z".
- **co:op lists the Git state that changed while a box ran.** A box with a shared Git folder can move a tag, delete a branch, drop a stash, repoint a submodule or leave a rebase whose next step runs a command, and none of that shows in `git diff`. When a box with shared Git storage ends, `coop run`, an agent session and `coop acp` now print `Git state changed while this box ran` with one row for each: a ref that is gone or rewritten with its earlier commit, a dropped stash entry, a changed submodule `.git` file, and an unfinished rebase with the number of `exec` lines `git rebase --continue` would run. The command that puts the earlier state back, such as `git update-ref` or `git stash store`, is on its own line under the row. `coop loop` prints the same rows after each task attempt. Nothing is removed or blocked, new refs and new commits on any branch are not listed, and a box that changed none of this prints nothing. See [What changed in Git while a box ran](docs/box.md#what-changed-in-git-while-a-box-ran).
- **A task's decision no longer repeats a `waits_on` line that isn't a task id.** A box can write the `waits_on` line of a task, and when the loop handed such a task to you, the question it wrote quoted that line, so a box could put its own sentence into a decision that co:op wrote. The decision now says that the task's `waits_on` line is not a task id and how to set or drop the wait. The docs also name two limits: a network rule for a host approves every request to it, and a secret's `POST` line allows other methods on a server that reads `_method` from a form.
- **Desktop: a project's name is no longer cut by its waiting figures.** A project with three kinds of things waiting showed three figures and a shortened name. It now shows the first and the rest as one number, and the bottom bar says "+6 tabs in other projects".
- **`Runs on this computer` lists the startup files of more build and package tools.** `coop fork merge`, `coop fork review` and `coop loop` now also list a changed `.cargo/config.toml`, `rust-toolchain.toml`, `CMakeLists.txt`, `CMakePresets.json`, `.npmrc`, `.yarnrc.yml`, `.pnpmfile.cjs`, `bunfig.toml`, `conftest.py`, `tox.ini`, `noxfile.py`, `.Rprofile`, `Brewfile`, `mise.toml`, `.tool-versions`, `flake.nix`, `shell.nix` and `default.nix`, each with the tool that runs it, as in `conftest.py — pytest`. Four files are listed only when the part that runs or selects a program changed: the `tasks` of a `deno.json`, the `[build-system]` table of a `pyproject.toml`, and the `go` or `toolchain` line of a `go.mod` or `go.work`. Nothing new is refused or asked. [Files that run on your computer](docs/forks.md#files-that-run-on-your-computer) has the whole table.
- **Desktop: a short notice no longer covers the message box of a side panel.** It shows beside an open task or approval panel, over the page. One-line notices end without a period, "Agent stopped" and "Box stopped" replace two-sentence ones, and a running command shows "Working…", not its command line.
- **Desktop: the secret card in chat does not warn while you type.** A value shorter than 8 characters showed a red line under the field from the first key. The Save button now says why it is off, and the field keeps one placeholder.
- **A run that Apple's container runtime cannot guard no longer crashes.** Writing a commit message in the desktop app, and the loop's repair of a review's format, crashed coop with a nil pointer on a Mac that uses Apple's container runtime. Both now work with restricted networking. If a run cannot be protected, co:op reports the problem.
- **Desktop: an agent's question has a Send button and less to read.** The question card shows the text field only when you ask to write another answer, and sends the chosen options with one button. An answered card lists only what you chose. "Use recommendation" is gone where an option is already marked Recommended.
- **Desktop: dictation ends quietly.** Stopping the microphone with no words heard showed a red notice each time. It now says something only when the microphone gave no sound at all for four seconds.
- **Desktop: a task an agent offers to file is always filed.** A title over 256 bytes failed with "task title must be one safe line". Agents are now told to keep the title to one line of at most 200 characters, and a longer one is filed with a shortened title and its whole text in the task's context.
- **Desktop: an error says what failed in plain words.** A failed action showed "Could not finish the request" over whatever the program printed: Git's own lines, a crash trace or a picture decoder's message. The notice is now titled with the action ("Could not commit", "Could not write the commit message"), says the cause in one sentence, and has a "Copy details" link for the full text. A failed commit message draft has "Try again", a fork that changed under the page has "Refresh", and the notice can be closed.
- **Desktop: fewer and calmer notices.** A fork's summary no longer carries a yellow "No project checks are configured" banner and a warning mark on its Checks tab: that tab says it once, on its own row. An app that closed while a message was being sent gets one notice, not two. "Changed in the project folder" is a plain line and leaves out co:op's own task files. A task card shows a short reason, and results older than the fork are not ticked green.
- **Desktop: the buttons an agent offers in chat are shorter.** "Open the review of X" is "Review X", "Sign and push the commits…" is "Push…", and a box is named by its agent, not its id. One that names a task or fork that does not exist is not shown, and one that cannot be pressed now is dim and says why on hover. A stop button keeps its words and width and turns red for its second press, in chat and on Stop preview, Stop the build, Stop and Stop review.
- **Kernel protection no longer stops working after a state folder is lost.** A filesystem guard whose folder under `~/.local/state/coop/filesystem-controllers` was deleted kept its programs attached in the kernel after co:op removed its container. The kernel takes 38 programs per hook, so enough of them made every new box under kernel protection fail with "failed to attach: Argument list too long" until the Docker VM or the host restarted. The daily cleanup now detaches such a guard's programs before it removes the container. It does so only when no container could run under that guard again, and it keeps both when anything cannot be checked. The filesystem helper image is rebuilt once for this, which restarts kept services once.
- **co:op tells you when a change brings a file that runs on your computer.** A Git hook, a `Makefile`, the `scripts` of a `package.json`, `.envrc`, an editor task file, a CI workflow or a Dockerfile runs a command the next time you commit, build or push, and an agent edits these files in ordinary work. `coop fork merge` now lists the ones a fork changes under `Runs on this computer` before it asks, each with what runs it, as in `package.json — npm scripts`. `coop loop` prints the same rows under a task's completion line and in its closing summary, for the commits it made. `coop fork review` already listed some of these files; it now also lists a `package.json` whose scripts changed, `build.rs`, `setup.py`, `lefthook.yml`, `opencode.json`, a Dockerfile or Compose file in any folder, and files in the folder your `core.hooksPath` names, and `coop fork review --json` adds `when` to each entry of `attention.review`. A changed dependency or a lock file is not listed. Nothing new is refused or asked.
- **Security: the loop reviews a task that changes a preset, and a merge says when its checks are not the committed ones.** A commit that changes a file under `.agent/presets/`, which holds the prompts and models of the agents that do and review the work, now gets the same review before the next task as a change to the Makefile or `.agent/project.yaml`. `coop fork merge` reads `gate:` from your checkout, and a file marked skip-worktree or assume-unchanged can differ from your last commit without Git reporting it. When the commands differ, the merge still runs them and prints one line with the committed ones.
- **Security: a box cannot pass its own text off as your answer, and a loop worker changes only its own task.** A box can write a blocked task's `decision.md`, and the next worker was told "The human resolved this task's decision" for whatever the file held. co:op now notes each answer you give with `coop tasks unblock`, `coop tasks decisions -i` or the desktop app outside the project, where no box can write, and only such an answer is given to the worker as yours. An answer written into the file still returns the task to todo, so answering by hand keeps working: the loop prints `Answer read from decision.md; not given through coop tasks unblock`, and the worker's prompt quotes it as text from the file that co:op could not confirm. To confirm such an answer, run `coop tasks unblock <id>` with no answer: co:op records the answers the file holds as yours and prints each one. An answer saved before this version has no such record and reads as unconfirmed until you confirm it the same way, which also works for a task already back in todo or in progress. An answer an editor or terminal session passes on with `tasks_unblock` is worded as passed on by that session, and a task that blocks again starts without the earlier answers. In a `coop loop` worker's box, `tasks_update_state`, `tasks_append_log`, `tasks_set_subtasks`, `tasks_complete` and `tasks_block` now refuse every task but the assigned one; before, a worker could close or block a task it was never given. Interactive sessions are unchanged.
- **Desktop: a picture a box wrote is read once.** The app checked a picture's size and then opened the file a second time to draw it, so a box could replace the file in between and get an unchecked picture decoded, or one from outside the project shown. The app now opens the file one time to draw it, checks the bytes it read and decodes those, in a conversation, in a task's screenshots, in the viewer and in a comparison. A file that replaced the checked one, or a link moved out of the project after the folder check, is not decoded.
- **Desktop: a button that answers a task's decision still works after a restart.** The app kept the question each button was for only in memory, so every such button in an earlier conversation stopped working when the app restarted, and so did one that arrived while its conversation was off screen once you wrote again. The question is now kept with the conversation and noted when the message arrives. A button still never answers a question the task asked later.
- **A box start no longer prints a note for every `npx` server.** A hook or MCP server that runs a tool by name through `npx`, `bunx`, `pnpx`, `bun run` or `uv run` printed "command not read, its scripts stay writable" at every launch, though it names no file in the project. co:op now prints the note only when the command may run a file of the project, as `npx nodemon server.js` or `uv run -m pkg.mod` does. In `.codex/config.toml` co:op now also protects the script a server's `http_headers_helper` runs and the program `js_repl_node_path` names, and a `config.toml` it cannot parse prints one note. The docs now say that Claude Code and Codex also read settings folders in subfolders, which a box can still change.
- **Security: a box cannot switch its project to mount protection with a Dockerfile line.** A box can write `.agent/Dockerfile`. A `HEALTHCHECK` line there made every later box of the project start under mount protection after the next `coop build`, where a box can write `.git/config`, Git hooks and the Claude Code and Codex settings that run on your computer. co:op now starts an agent's box with the image's healthcheck off and keeps eBPF protection. Services keep their healthchecks. A box image that declares a `VOLUME` at `/` or `/.coop-fs` no longer starts under mount protection either: the launch stops and names the line to remove.
- **Security: a box cannot change the Codex files that run on the host.** Codex on your computer runs the hooks and MCP servers a trusted project's `.codex/config.toml` and `.codex/hooks.json` name, and its `.codex/rules/` folder lets commands run without a question. Under eBPF protection, in a checkout that is not a fork, a box now reads these files, `.codex/hooks/` and the scripts the settings name, and cannot change or create them. An agent proposes a change under `/coop/host-files/.codex/`, and you apply it in the desktop app or with `coop approve`, as with the Claude Code files. `.codex/skills`, `.codex/agents` and the rest of `.codex` stay writable. A kept service starts again once after the update. The same change fixes a gap in the Claude Code and Git rules: a file or folder beside a protected one with a longer name, such as `.claude-old` beside `.claude` or `hooks.bak` beside `hooks`, could leave the protected files writable in co:op's rules.
- **Desktop: what an agent writes can mislead you less.** Resting the pointer on a web link shows the whole address it opens, and a link whose text names one host while it opens another shows the real host after the text. A picture an agent names is shown only from the project's own folders. A picture a box wrote is not decoded when it is over 16 MiB or 32 megapixels, counting every frame of an animation, or when the pictures of one message pass 256 megapixels together: its place says why, as in "Picture too large to show". Pictures you attach yourself are shown at any size. Action buttons show hidden characters as their codes, a "File task" button shows its whole title, and a button that answers a task's decision stops working once the task asks its next question. The conversation copies the app writes for the project agent are written again when a box changes them.
- **A fork's preview is offered only when the fork itself has a dev server.** A fork made before the project got its `serve.command` showed a working Start preview button that could start nothing. `coop fork ls --json` and `coop status --json` now report `dev_server` for each workspace, and the desktop app reads the fork's own.
- **An editor session tells you when a server's model does not take the effort you asked for.** `coop acp codex:<model>/xhigh@openrouter` on a model that offers only low, medium and high ran at medium without a word. The conversation now says which level it runs at and which levels the model takes.
- **Desktop: the app keeps fetching a project by itself after two fetches ran at once.** Two projects fetched at the same moment could make the app forget that one of them had been fetched before, and it then stopped updating that project until you pressed Fetch.
- **Desktop: the stop button beside the agent pickers shows only while an agent runs.**
- **Desktop: stopping the project agent's own box no longer starts a new one.** A "Stop box" action in the project conversation, aimed at the box that conversation runs in, now stops the agent. The next message starts it again.
- **A task a loop is working on is no longer reported as missing.** `coop status` and the desktop app showed "no task in the queue matches" for a task a running loop had claimed. The task was there; one of the two queue readings had not read the project's own queue.
- **Desktop: an agent's approve action shows beside a secret the project file does not list.** It was hidden, and that secret's card has no way to the approval.
- **Desktop: Show the screenshots opens them in view.** Pressed in an expanded conversation, they opened behind it; and an agent's pick of pictures no longer stays on screen after you choose another project.
- **Desktop: a task a finished fork holds counts as "to merge", not as running,** in the agent panel.
- **Desktop: expanding the Super Agent conversation keeps the keyboard in the message box.**
- **Desktop: a reply to an agent's note goes to that note.** Two notes about the same file line shared one reply, which went out about the wrong one.
- **Desktop: answers picked in a `~~~ask` block are sent.** The choices showed, and Send did nothing.
- **Desktop: two questions with the same words keep their own answers** in the answered card.
- **Desktop: each link in a table cell opens its own target.** Every click opened the first one.
- **Desktop: a renamed file is one row in Uncommitted changes.** After `git mv`, the two paths were two rows with two boxes. The row's box now takes both paths into the commit, and its menu can still stage one alone.
- **Desktop: the simulated fork that turns ready agrees with its Checks tab.** In the demo, a fork that finished read "Ready to merge" beside "Checks out of date".
- **Desktop: more fixes from the test of 19.0.0.** In Uncommitted changes, Git's own index reads "Staged in Git" and the footer says "1 file in this commit". The setup page says that co:op is building its client image and why. The Tasks done tile counts tasks, not commits, and opens the Tasks page. The Project view of Tasks lists projects with open tasks first. A branch with nothing to push says "All commits are pushed". New project and Clone put the cursor in their first field, show a bad name under the field, and close on Escape while empty. A task card in a project with several queues names its queue. Screenshot tiles show the whole picture, and Return opens the outlined pair.
- **Desktop: fixes from a test of 19.0.0 on a second Mac.** Command-F in an open checkout puts the cursor in its file filter. A task that waits until a date in another year shows the year. A new task form opens at its title, not where the last one was scrolled. The form's main button says "Create with an agent" while an agent will write the details. Choosing an answer in Needs you brings the Send answer button into view. Settings keeps its title and close button while it scrolls. The sidebar says "1 needs sign-in" when other accounts still work. A build you stopped reads "Stopped", not "Failed with exit status 130". `coop-gui --help` lists every page with its key.
- **Mount protection explains the limits of shared Git folders.** The startup notice warns when a box may still be able to change Git settings and hooks. Before, the line named only secrets saved later.
- **Desktop: the build review buttons work while your message waits.** "Review the files" and "Build these files" in a conversation did nothing when a message of yours was waiting for the box. They now send their command beside the waiting message.
- **Desktop: Send now waits for the box.** While a conversation's box is still starting, Send now on a queued message is off and its tooltip says why. Before, a press swapped out the message that was waiting for the box.
- **Desktop: a conversation says "Building the box" during a rebuild.** Before, it stayed on "Checking the project" for the whole build. Cancel on a slow start is a quiet link.
- **Security: eBPF protects files included by Git settings in shared checkouts.** This applies outside forks. A file `include.path` or an `includeIf` names, `core.attributesFile`, `core.excludesFile` and what a linked `.git/hooks`, `.git/info` or `.git/config` leads to are read-only in the box. An agent proposes a change under `/coop/host-files/`, and `coop approve` or the desktop app shows it under "Files that run on this computer". A kept service of a project with such a file starts again once. The folder `core.hooksPath` names, such as `.githooks` or Husky's `.husky/_`, stays writable in a box. See [Settings files in the checkout](docs/box.md#settings-files-in-the-checkout).
- **Security: eBPF protects files Claude Code runs on the host in shared checkouts.** This applies outside forks. `.claude/settings.json`, `.claude/settings.local.json`, `.claude/hooks/`, `.mcp.json` and each script a command in those settings or a server in `.mcp.json` names are read-only in the box, and the `.claude` folder cannot be renamed or replaced. An agent proposes a change by writing the new version under `/coop/host-files/` in its box; `coop approve` and the desktop app's approval panel show each proposed file with every changed line and ask about them apart from network access. A yes writes exactly those files, all of them or none. `coop approve --json` lists them in `host_files` with a digest of their own, and a program answers with `--host-files-digest <digest> --yes` or `--no`. `coop status --json` names the waiting files in `host_files`. A kept service starts again once after this update, because its protection now covers the new names. This rule excludes forks and mount protection. In private sessions you can edit and test the files in the box and review the changes before they reach your computer. See [Files Claude Code runs on the host](docs/box.md#files-claude-code-runs-on-the-host).
- **Security: eBPF protects the Git settings that run commands on the host in shared checkouts.** `.git/config`, `.git/hooks/`, `.git/info/`, `.git/remotes/` and `.git/branches/` are read-only in the box, `.git/config.worktree` and `.git/commondir` cannot be created, and the `.git` folder cannot be renamed or replaced; the same holds for each submodule's Git folder, and for `commondir` in each linked worktree's. Before this, an agent could set `core.fsmonitor` or add a hook, and the next `git status` you ran in the project ran its command on your machine. Commits, rebases, fetches and pushes in the box work as before. `git config`, `git remote add`, `git branch -u` and `git push -u` work there too, under every protection: each box gets its own copy of the project's Git settings, and your `.git/config` does not change. When a box ends, co:op keeps the remotes, upstreams, submodule addresses, `user.name` and `user.email` it changed for the next box of that checkout, until you change that setting yourself; no other setting outlasts its box, and `git sparse-checkout set` stays refused in shared Git folders. Private checkouts support sparse checkout. See [Git metadata in shared mounts](docs/box.md#git-metadata-in-shared-mounts) for the limits of mount protection.


## 19.0.0

- Desktop: the Todo column's Start names the agent it runs in its tooltip, and an arrow beside it opens the agent, model and effort pickers for the project's queue. It starts from the choice made in the task pickers.
- `coop usage` shows what an OpenRouter account has left: the account's credit and the key's own limit, read from OpenRouter on this computer with the saved key. The desktop app shows both on the account's card and beside the account in the agent menu.
- Desktop: when an agent's open question is out of view in a conversation, the Up or Down arrow over the message box turns amber and a press goes to the question's own line. It covers an ask card nobody answered, a line of the agent's last answer that ends in a question mark, and a command co:op asks you to run.
- Desktop: a paused queue says why once, in a header band of its own, and the conversation no longer repeats the failure in a second box above it.
- Desktop: a message sent while its conversation's box is still starting waits in the queue under the conversation, marked "Goes when the box is ready", and can be changed or removed there while the box goes on starting. It moves into the conversation when it is sent.
- Desktop: a message that did not reach the agent, or whose answer failed before the agent ran a step, goes back to the front of the conversation's queue, where it can be changed, removed or sent again. A failure that usually passes (502, 503, 429, a dropped connection) is sent once more by itself after five seconds. When the agent had already run steps, the message stays in the conversation and a Continue button asks the agent to go on.
- Desktop: changing the model of a session on a server such as OpenRouter no longer fails with "Agent settings were not confirmed" and restarts the agent. It failed when the chosen effort was one the model does not take; the session now keeps the level it runs at, and the effort menu for a server offers only low, medium and high.
- Desktop: dictation starts and stops sooner. Holding Option starts it after a quarter of a second, the microphone counts as on as soon as it runs, the first dictation no longer waits for the recognizer to load, and the icon is idle again the moment you stop. Diagnostics lists how long the microphone took to turn on.
- Desktop: a selection dragged out of one paragraph of an agent's answer goes on into the paragraphs, headings and lists beside it, and Copy takes all of it.
- Desktop: Control-] and Control-[ step through the views of the Tasks page. Escape closes the new task form and keeps what was typed as a draft.
- Desktop: the dictation key plays a short quiet sound when the microphone starts to listen. Holding the key again right after letting go no longer fails with "The microphone stopped".
- Desktop: a web address in the console or in a container's log is a link. A click opens it in the browser; only `http` and `https` addresses are links, and a link opens exactly the letters shown.
- Desktop: on the Accounts page a server such as OpenRouter is a group of its own, not a card under Codex. Its card shows what it spent in 30 days and how many models it offers.
- Desktop: Option alone is the dictation key. Two taps start dictation in the text box that has the keyboard, or in the open conversation's message box; one tap stops it. Holding Option talks until you let go. Option with any other key, modifier or click stays an ordinary Option.
- Desktop: an agent that takes over a conversation is told which target it runs as, so it no longer repeats an earlier model's name as its own. The Speed choice is hidden for a server such as OpenRouter. An empty list with the keyboard on it shows a thin frame inside its empty card, where the ring around the whole page was cut by the window's edge.
- Desktop: on the Tasks timeline, Left and Right on the row the arrows are on step over the parts of its bar (each state, wait and stage) and show that part's card. Past the last part the bar's own card shows again.
- Desktop: the effort menu lists the levels the open session's model takes and marks the one in use, so it no longer offers a level the model refuses.
- Desktop: a whole task can be dictated. The New task form's title and its subtask field have the microphone too.
- Desktop: a tooltip shows a control's keys as small key caps under its words. Command-N with the New task form open puts the keyboard back in its title. The line along the top of the panel that has the keyboard is gone.
- Desktop: the waiting messages over a message box are quieter. "Send again" and "Send all now" are icons, and a paused queue says one sentence, such as "2 messages queued before the window closed". A note that another agent answers from here has the agent's icon, and a setting the agent refused is one quiet line with the adapter's words in its tooltip.
- Desktop: the secret form's projects are chips. A chip's × takes a project off, and "Add project" opens a searchable list.
- Desktop: a notification says what kind of thing waits and in which project, then the question on one line.
- Blocked decisions are written for the person who answers them: the task guide and the `tasks_block` tool ask for simple English and one small real example of each option's tradeoff.
- Desktop: more of what the pointer shows is there for the keyboard. The row the arrows rest on says its whole title and when it changed, a timeline row shows its bar's card, and a blocked try, a setup hint and a Network figure show their cards while the keyboard is on them. On a conversation, Left and Right go from link to link with the file preview and Return opens the link. A toast with a button is the next Tab stop and stays while the keyboard is on it.
- Desktop: the Tasks timeline works from the keyboard. Up and Down move a ring over its rows, Return opens the task, Space and Shift-Space select rows, Option-Up and Option-Down move a queued task in its queue, and Control-Return opens the row's menu, where a queued task can be run in one of the project's forks or in a new fork.
- Desktop: the blocked activity bars and the Secrets page's use chart are one Tab stop each. Left and Right go from bar to bar and show the bar's card; Return on an activity bar shows only its tries.
- Desktop: a task's panel with a conversation is one Tab stop. Up, Down, Page Up, Page Down, Home and End scroll it, Return puts the caret in the message nearest the middle, and Escape comes back.
- A session on a server's model (OpenRouter and the like) no longer fails when the model takes no such effort level or fast mode: the model keeps its own default.
- Desktop: holding Control alone for 300 ms shows a guide to the page's keys over the window until the key is let go: each panel outlined and numbered in Control-Tab order with its keys. Nothing is pressed from it, and Settings can turn it off. The keys line in the bottom bar is now off unless you turn it on, and Tab is written "Tab". Queued messages sit in one tray that touches the message box, and a paused queue says why in the tray's header. Dictation's microphone is in the bottom left corner of every text area that has it. co:op's own notes in a conversation are quiet single lines.
- Desktop: after you approve an access request, a conversation's agent is told once co:op has moved its session to a box with the approved access, not before. In a conversation, co:op's own notes are one quiet line each, the approval wait is one small card with a Review button, and a secret's card lists every request that may carry it. The Network map names the project's mode (Filtered, Open or Offline), the Blocked sites tile says how many were blocked in the last 15 minutes, a box's Memory tile has a chart like CPU, and the empty Secrets page shows a request's path as a moving dot.
- Desktop: a letter typed in an open task's or fork's panel starts the message to its agent, as a letter over a list starts its search. Control-5 opens Secrets and Control-6 Network, in the sidebar's order. The self-test now runs nine whole flows with keys alone and counts them: answering a decision two ways, starting the loop, testing and merging a fork, approving a network request, messaging a task's agent, switching project, creating a task and changing a setting.
- Desktop: more of the app works without the pointer. The throughput chart is a Tab stop where Left and Right go from mark to mark and show what was blocked or which secret was used. A timeline row's commit marks and the release labels are one Tab stop each, with arrows between marks and the mark's card shown where the keyboard rests. The drawer's top edge is a Tab stop: Up and Down size the drawer and Return resets it. In the screenshot viewer Option with an arrow moves a zoomed picture, `[` and `]` move the divider, Return puts a comment box on the picture that the arrows move and Shift with an arrow sizes, and a second Return starts the comment. Each conversation's message box has an Attach files button beside the microphone, where before only a dropped file worked.
- Desktop: Space picks the task card the arrows are on, or the changed file the diff shows, as a Command-click does; Shift-Space picks every card from the last one picked to it. Option with Up or Down moves the sidebar's project one place.
- Desktop: in a diff, Shift with Up or Down selects more lines, Return comments on the selected lines and Command-C copies them as the file has them. A console, a fork's output and a container log are one Tab stop each: the arrows, Page Up, Page Down, Home and End scroll it, Return puts a caret in its text to select and copy, and Escape comes back.
- Desktop: while you use the keyboard, the right end of the bottom bar names the keys of what has the keyboard that you would not guess, at most four. Settings → Keyboard turns the line off. The shortcut guide starts with a Moving around group, and a one-time note names Control-Tab and the key list after three Tab presses in a row.
- Desktop: a control the keyboard is on shows its tooltip after the keyboard has rested there for 0.6 seconds, under the control, as the pointer's tooltip does.
- Desktop: typing a letter or a digit over the Tasks board or the Review list starts its search with that character in it. Return or Down in the search field goes back to the list.
- Desktop: one stray key can no longer approve or destroy. The app never puts the keyboard on Approve, a confirming Discard or Delete, or Start. Return or Space presses such a button only after your own Tab put the keyboard there and 0.4 seconds passed; a held key, a changed request, and Command-Return within a second of typing in a field do nothing.
- Desktop: Return on a row puts the keyboard in its panel, and Escape brings it back one step. Escape in a text field keeps the text and gives the keyboard to the list; a second Escape clears the search. A page key and Down in a search field also go to the page's list.
- In the desktop app, Tab from a list goes to the buttons of the row the arrows are on, and Shift-Tab comes back; the row shows the buttons it shows under the pointer. Control-Return opens the row's menu where it has one, with the keyboard on its first entry: today that is a changed file in a checkout.
- In the desktop app, a tab bar, a segmented control and a row of filter chips are one Tab stop each. Tab lands on the chosen one; Left, Right, Home and End move the ring without choosing, and Return or Space chooses. A decision's options are one stop as well, with Up and Down. One round of Tab is now 16 stops on Tasks and 21 on Review, down from 26.
- In the desktop app, the Tasks board is one Tab stop and the arrows move a ring through its cards without opening them: Up and Down in the column, Left and Right to the column beside it at the same height, Home and End to its top and bottom. Return opens the card and moves the keyboard into its panel. A fresh press of Up on the top Todo card reaches **Start**, and Down returns. Needs you and the Boxes table are one Tab stop each as well, with the same ring; on Boxes, Return folds a group or shows a box's log.
- In the desktop app, the rows of the sidebar and of Review are no longer one Tab stop each: a list is one stop, and Up and Down move through its rows. Home, End, Page Up and Page Down jump in it, Return chooses the row, and Left and Right fold or unfold a project in the sidebar. In the sidebar the arrows only move the ring; the page changes at Return.
- In the desktop app, Control-Tab and Control-Shift-Tab move the keyboard between the parts of the window: the sidebar, the page, the panel a row opened and the drawer. Each part gives the keyboard back to the control that had it last, and a cyan line on its top edge marks the part that has the keyboard. Under a menu, a sheet or the screenshot viewer the two keys do nothing.
- In the desktop app, the focus ring is drawn only while you use the keyboard: a key brings it, a mouse press or the wheel takes it away, and moving the mouse no longer hides it.
- In the desktop app, a signed-in server is a provider of its own: it has a row in the Agent menu, a model menu with a search field, and a card under "Other servers" on Accounts, where **Add OpenRouter** and **Add a server** sign in.
- In the desktop app, Diagnostics is a page of its own. Its Activity tab lists the background work that runs or waits now, records finished commands, branch changes and secret saves, and puts the time in the first column.
- In the desktop app, the commit message, the pull request summary and the review comment boxes can be dictated. A project with no GitHub remote shows why its pull request button is off, the branch menu stays open after a delete, and the Projects "+" menu lists the five folders removed last.
- Fixed: Codex's model list could be replaced by a signed-in server's models after an editor session used that server.
- **Removing a secret needs no approval.** A project file that only drops approved secrets starts runs without them at once. A new secret, changed requests or a changed `optional` mark still wait for `coop approve`. In the desktop app, Decline also takes a request's new secrets out of the project file.
- **Secret use over time.** co:op records each secret's use by the hour for seven days, and the desktop Secrets page draws the last 24 hours as a bar chart by secret. A use reaches the app within a few seconds.
- **A secret can have several values, each for the projects you choose.** `coop secrets add` now saves the value for the project you run it in, and another project uses it only after `coop secrets use <NAME>` there. A project has one value of a name at most, so two projects can each hold their own `GH_TOKEN`. `coop secrets add --own` gives a project a value of its own, `coop secrets rm <NAME>` makes the project stop using its value, and `coop secrets rm <NAME> --all` deletes every value of the name. `coop secrets` prints one row per value with its projects, and `coop secrets ls --json` is version 2 with a `projects` list. Before, one value served every project that listed the name. A secrets file an older version saved is not read: save the secrets again (see MIGRATING.md).
- In the desktop app, Secrets is a page of its own, with one row per saved value and the projects that use it. A press on a row opens one panel for the value, the requests that may carry it and its projects. You edit the requests there, an optional secret's too, add a project, untick one to take the secret out of its file, or delete the value. A site a project file adds to a saved value needs your tick before the value goes there. An agent can show a card for a secret in its conversation: you paste the value there, the agent never sees it, and co:op tells the agent when it is saved.
- An editor or desktop conversation whose box cannot start now says why, in co:op's own words, such as a listed secret with no saved value. Before, it said only that the reason was in the agent log. The desktop app also lists it under Background work.
- `coop net` and its JSON no longer list an approved secret the project file has dropped, since a box does not get it.
- In the desktop app, Network settings lists what is approved now: the sites agents can reach, each agent's provider and the secrets.
- Fixed: an editor or desktop session whose box could not start tried a new box every 30 seconds for as long as it stayed open, so the Network page showed a new run each time. It now waits 30 seconds, then twice as long after each failure in a row, up to 8 minutes. A change to the project, its approval or the saved secrets still brings the next try at once.
- In the desktop app, an agent whose saved session is gone after the app restarts is given the conversation so far with your next message. Before, it answered as if the conversation were new. `coop acp` marks such a reopened session in its answer to `session/load`.
- In the desktop app, Settings has a Dictation microphone list: the Mac's default input or one microphone you choose. Dictation shows the microphone it listens to and a live input level. When no sound arrives, it says so and names the microphone, where it said "Nothing was heard".
- Fixed: in the desktop app, a task's Activity showed a log sentence wrapped over several lines as several entries. A wrapped line now stays with its entry.
- In the desktop app, an agent's startup time is no longer shown in its conversation. Its row in the Background work list opens the steps and the time each took, with a link to its output.
- In the desktop app, the preview of a handoff from the All projects Super Agent is a card in the conversation's drawer, above the message box, so the conversation stays in view. Send and Cancel work as before.
- In the desktop app, the Projects list beside the All projects conversation is one line per project, with its figures in aligned columns. In the sidebar, a project with open tasks and nothing waiting shows the Tasks icon and a count, and the icons beside a project are drawn as quietly as the page icons.
- Fixed: in the desktop app, the agent drawer no longer slides open again when you return to the window from another app.
- In the desktop app, a project's secrets are managed on its Network page. It lists each name under `box.secrets` with whether a value is saved, for which sites, and whether its request lines are approved. A form saves or replaces a value: you tick each site yourself, the form names every other project whose approval already holds the name, and the value goes to co:op's store and nowhere else. Saving approves nothing; the request lines keep their own approval.
- An agent can tell you its work needs a secret the project lists, with the new `secrets_request` tool. The request shows in the desktop app under Needs you. The tool grants nothing and tells the agent only how far your answer has come.
- **Breaking:** `coop tasks rm --old-locks` is removed. co:op no longer creates the empty unnamed lock files it deleted.
- co:op can run on OpenRouter or on a server you run, named like an agent. `coop login openrouter`, `coop login local` or `coop login <name> <url>` signs in to `https://openrouter.ai/api/v1`, to `http://127.0.0.1:11434/v1` on this computer, or to `https://<domain>/v1`; then `coop openrouter:<model>` or `coop <name>:<model>` runs on it, in `coop loop`, presets and the app too. OpenRouter asks for your key and, without `--model`, gets every model it lists, such as `gpt-mini-latest`; `coop models openrouter` lists them, and `coop models --json` and `coop credentials` report servers apart from the agents. The program in the box is Codex. The key stays on your computer: a broker outside the box sends only the server's Responses request for the server's models and adds the key. A server is used only by a target that names it, is never a failover step, and a server that doesn't answer stops the run. The gateway image is rebuilt once after this update.
- In the desktop app, a message can be dictated. The message box of a task, a fork and the Super Agent has a microphone: it shows what it hears beside Stop and Cancel, and Stop puts the text at the caret, where it stays yours to edit and send. Speech is recognized on the Mac itself; no audio is kept or sent, and a Mac that cannot do that for its language gets no dictation. macOS asks for the microphone and for speech recognition the first time you use it. Leaving the conversation, Cancel or Escape ends it with nothing inserted.
- In the desktop app, when macOS has speech recognition or the microphone turned off for co:op, the message box says so beside the microphone and offers "Open Settings", which opens that switch in System Settings. It was an alert before. macOS shows its own question only once, so after a refusal only that switch turns the permission on.
- In the desktop app, dictation works with an input that has several channels, such as an audio interface or a virtual cable: the recognizer gets the channel that carries sound. When sound arrives and no words are recognized, the app says so and names the input. `make desktop-install` signs with this Mac's Developer ID when it has one, so macOS keeps the app's microphone, speech and folder permissions between installs; `CODESIGN_ADHOC=1` signs ad hoc.
- In the desktop app, dictation is one microphone icon and types as you speak. A click starts it: the icon lights up and fills from its foot with the microphone's level, and your words appear in the message at the caret while you talk. A click stops it and the words stay; Escape takes them out again. Editing the words yourself ends the dictation. When you chose no microphone and the Mac's default input is a virtual cable or an aggregate device, dictation listens to the built-in microphone instead. A right click on the icon chooses the microphone. With a virtual default input and the lid closed, dictation listens to an external microphone, because the built-in one is off.
- In the desktop app, a project's Network page always has its Secrets panel, and **Add** lists a new secret in the project: a form beside the page takes its name and one row per request (a method and a URL), and co:op adds the entry under `box.secrets` in `.agent/project.yaml` without changing another line. Adding grants nothing: the app opens the access request for your approval next, and the secret has no value until you add one. **Remove** on a secret with no saved value takes its entry out of the file again.

- In the desktop app, a text search hit in a conversation opens the conversation at the message that holds the words and marks it for a moment. A message that is gone leaves the conversation at its end.
- In the desktop app, a picture link in a message is not opened when its file has become a link leading out of its project folder. Pictures you attached from elsewhere still open.

- In the desktop app, All projects has a Super Agent of its own. With no project selected, Command-J opens one conversation about every project, with its own history, draft and queued messages. Its agent runs in an empty folder with no repository and reads only summaries the app writes there: each project's queue, forks and what waits for you, how fresh that is, and every task in a file per project. A Projects list beside the conversation chooses which projects take part; one left out is never named to the agent. Its offers must name a project. `handoff <project> <message>` shows the project, its folder and the message first, and only Send gives it to that project's own agent.
- In the desktop app, a `?` at the start of the palette (Command-P) searches text: task files, saved conversations, review notes, commit messages and the project's files. It takes words, `"quoted phrases"`, `in:tasks|chats|notes|commits|files` and `project:name`, shows each match with the words around it under a heading per source, and opens the task, conversation, fork, commit or file. It searches only the projects in view and only what the app lists; ignored files, dot files and files named like credentials are left out. Nothing is indexed or stored.
- In the desktop app, `@` in a message also lists the project's folders. A pick puts one folder tag in the message, and the agent gets the folder's path from the checkout; nothing in the folder is copied or attached. A folder that is gone or leads outside the checkout is refused when it is picked and again when the message is sent.
- In the desktop app, the Review row in the sidebar shows how many files have uncommitted changes (`±N`) beside its forks and unpushed commits, for the project in scope or all projects. A read that failed shows `±?`, not a clean checkout.
- In the desktop app, the Account menu shows how much of each limit every account has left; a project's sidebar row shows an icon and a count per kind of thing waiting for you; the Done column lists the task finished last first; the Boxes row counts boxes, not their containers; Show Diagnostics moved into the Background work list; and a right-click in any text field opens Cut, Copy, Paste and Select All.
- In the desktop app, an agent error that says only "Internal error" now also shows the cause the agent reported with it.
- The desktop app can review file access. Where co:op hides files with mount protection (not eBPF) and refuses a launch because it cannot cover every spelling of their names, Needs you lists the review, and its panel shows the paths `coop approve --case-exposure --json` reports and approves exactly that review. A terminal is no longer needed for it.
- **Breaking:** a worker's session store must already be at schema 27. co:op no longer converts a schema 26 store: it refuses a store at any older schema with one sentence that names the database and both versions, and leaves it unchanged. `coop sessions check` no longer exits 3 for "will convert"; it exits 0 or 4. A worker event stream with no create origin is reported as a damaged record and is not sent, and settled create origins left directly in `create-origins/` are no longer moved into `settled/` when the worker starts. A stored session with no saved job, no network mode or another execution mode than `normal` is still quarantined, with a message that no longer names an older build. Open a store from before v15.0.0 once with a version from v15.0.0 to v18.2.0 before you upgrade; see MIGRATING.md.
- An agent can no longer have its own message shown as a notice from co:op: the editor connection renames a message id an agent sends under the prefix co:op keeps for its notices.
- In the desktop app, a worktree whose branch was pushed under its own name but follows the base branch shows its pull request. Creating one from such a branch is refused until the branch follows its own branch on origin.
- In the desktop app, Review lists a new folder with more than 200 files as one row with a "List N files" button, so a checkout with tens of thousands of new files opens at once. Its files are listed, and can be staged or discarded, after you open it.
- A record of hidden files in the older format, without the project's path, is no longer read. The next launch hides what the project's rules name and remembers from there (see `MIGRATING.md`).
- In the desktop app, each paragraph, list item and code block of an agent's message ends with a faint reply mark: press it to quote that paragraph after your draft in that conversation, with the caret under the quote. To quote selected words, press Return or choose "Reply to selection" in the right-click menu. Nothing is sent until you send it.
- In the desktop app, two project folders with the same name are two projects: each has its own row, tasks and network records. Before, only the first was shown.
- In the desktop app, a tool step that failed shows a red mark and a folded run of steps says how many failed; an answer the agent stopped early (a token limit, a turn limit or a refusal) says so under it.
- In the desktop app, a Codex command step shows its output and exit code.
- In the desktop app, an approval says why it is needed, names a changed service definition, marks an optional secret and lists a rule's ICMP types.
- In the desktop app, a draft pull request is marked "Draft", a worktree keeps its pull request after the merged branch is deleted on the remote, and a pull request is opened against the repository's default branch only when the checkout follows it.
- In the desktop app, Review reads a diff correctly when a symlink became a file, when a file name needs quoting and when a file has Windows line endings.
- In the desktop app, when one task id is done in two queues of a project, each task shows only its own commit. `coop status --json` lists `closing_commits` the same way: a commit belongs to the task that was done first at or after the commit was written.
- In the desktop app, the Network page counts a record's connections from its rows when the counter is lower, shows dropped packets as "N packets dropped" and does not count a refused provider request as a blocked site.
- The desktop app no longer builds its window again 15 times a second while an agent, a command or an operation only works: the working dot is animated by the GPU, and the window is built again twice a second for elapsed times. Container figures are read every 10 seconds when no page shows them.
- `COOP_RUNTIME` accepts only `docker` and `container`. Any other name is refused before anything runs; before, only `podman` was refused by name.
- `coop fork logs --follow` and a followed task log end when the process that started them is gone, when the log file is deleted or when nothing reads their output. Before, a follower could outlive the app that started it.
- A first `coop status` read of a project with thousands of done tasks uses about a third less CPU: each task folder is opened once. `coop status --watch` no longer parses `.agent/project.yaml` at every check.
- Host Git commands check a repository's loose-object folders for links with one folder listing, not 256 separate checks, and refuse any link directly in `objects/`.
- `coop net runs --help` says that `--json --all-projects` prints every run of every project.
- In the desktop app, the message box to an agent completes files and commands. Type `@` and part of a name to pick one of the project's files, which is attached as a file chip; type `/` at the start of a message to pick one of the agent's commands or the project's skills. Up and Down move, Return or Tab picks, Escape closes.
- In the desktop app, Command-P opens the palette (it was Command-K). It is wider, lists the app's commands with their keys, puts the current project's tasks and forks before those of other projects, and narrows by prefix: `#` tasks, `@` projects and forks, `>` commands.
- In the desktop app, Command-Shift-[ and Command-Shift-] go to the page before and after.
- In the desktop app, a command's output in the console is drawn much faster and more faithfully: a line is shaped once, the command's terminal is as wide as the panel and follows a resize, tabs stop at every eighth column, underline, inverse and strikethrough are drawn, 256-colour and 24-bit colours show as the nearest named colour, and character-set codes no longer print stray letters.
- The desktop app uses much less CPU: a moving icon redraws the window 30 times a second instead of at the display's rate, a window behind another app redraws at most 10 times a second and reads containers every 15 seconds, network records are read when a run starts or ends instead of every ten seconds, and the app ends its log followers when it quits.
- The desktop app's status watcher reads a project whose box sits idle less often: after 30 seconds, then 60, then every 2 minutes while nothing changes.
- In the desktop app, dialogs, the screenshot viewer and tooltips fade in, progress bars move to their new value, and every running dot pulses together at a slower pace. Reduce Motion turns all of it off.
- In the desktop app, the sidebar's Review row shows the forks waiting for you or, with none, the unpushed commits; the Network row shows the access waiting for approval or, with none, the sites blocked in the last 15 minutes.
- In the desktop app, a view's Before and After screenshots have a compare button between them, a compared picture says which of its versions it is, and a running GitHub Actions job has its own moving icon.
- In the desktop app, the setup page no longer asks which agents to set up, explains Services in a tooltip, and its buttons read "Review the files" and "Commit the files"; a folder's setup page hides the agent tab of the project behind it.
- In the desktop app, fixes found against real projects: a worktree counts its commits against its real base, a commit with two task trailers is listed under the first, containers are recognized by labels asked for by name, a code-scanning run counts as one of a pull request's checks, a co:op notice with several parts keeps all of them, and a provider rule is listed on the Network page.
- `coop fork ls --json` no longer has the `legacy_generation` field, and no fork has the state `legacy` ("older fork format"). A fork folder with no generation record, such as one whose creation stopped partway, is listed as `idle`, and `coop fork rework` says it has never started. `coop fork rm` no longer removes the Git worktree entry of a fork that is a linked worktree of the project; run `git worktree prune` after removing one.
- **Records from older versions are not read.** co:op reads one version of each record it keeps on disk and refuses any other with a message that names the file; the messages no longer name an older version that could convert it. Session data on a worker still converts the schema before the current one. See MIGRATING.md.
- **Retired settings and flags get the ordinary refusals.** A `coop.conf` line for `COOP_AGENT_PACKAGES`, `COOP_NO_ASDF`, `COOP_LOOP_CMD`, `COOP_LOOP_MODEL`, `COOP_MAX_REVIEW_ROUNDS`, `COOP_PREFLIGHT`, `COOP_REPO` or `COOP_REVIEW_MODEL` reads `Unknown setting` instead of `Setting "…" was retired.`; an `approve:` line under `box.ssh` in `.agent/project.yaml` reads `unknown setting "approve"`; and `--readonly` and `--bare` read `Unknown option` with no advice. `COOP_REPO` in the environment is ignored instead of refused: co:op works on the project of the folder it runs from. co:op no longer moves caches and ACP traces an older version kept in `~/.config/coop` and no longer tightens permissions on ACP traces an older version wrote; delete leftover `image-inputs`, `image-meta`, `image-use`, `usage-cache`, `update-check`, `temp-reap` and `acp-trace-*.log*` there by hand.
- A box launch no longer refuses an agent home whose history import an older version left unfinished. A filesystem protection record or an interrupted credential renewal that co:op does not read is still refused and left as it is, with a message that names no older version.
- **Network records from older versions are no longer looked for.** `coop approve` and box launches no longer refuse a project because co:op's network folder holds an approval, withdrawal or run record filed under an older name, and `coop net forget` removes only the current approval. An approval, withdrawal, run record or setup record of another version is refused with its file, the version found and the version co:op reads. A filtered launch no longer removes a service network that lets services reach this computer; if Compose leaves such a network in place, the launch refuses it and says to run `coop down` first.
- The desktop app's status watcher uses about half the CPU on a project with a large task archive: it keeps what it read of each done task while that task's files are unchanged, and reads a task again in full when any of them changes or after five minutes. On an archive of 3,020 done tasks one read went from about 0.54 to 0.25 CPU seconds.
- In the desktop app, the setup page's file review says less: one list of what setup adds, each group with what it is for and its file count, which narrows beside a file's change once you open one. The headline, the hints beside Agents and Services (now tooltips), the line about the project's history and the project name beside Save are gone, and the commit check's Git setting is no longer listed apart from its group.
- In the desktop app, the page keys are Control-1 to 7 (Overview to Accounts). Command-1 to 7 are no longer taken by the app.
- `coop init` and the desktop app's setup page offer MySQL, MariaDB, MongoDB, Valkey, Memcached, RabbitMQ, OpenSearch and Mailpit beside Postgres and Redis. Each comes with a pinned major image tag, a healthcheck, a named volume for its data and its connection string in the file's comments, and a filtered box's network rule allows the ports agents use. MinIO is not offered: its images are no longer published on Docker Hub. A service's `COOP_SERVICE_<NAME>_URL` uses the scheme its clients expect, such as `mysql://`, `mongodb://` or `amqp://`.
- In the desktop app, Reduce Motion also holds the red border of a host just blocked on the Network page: it shows at one strength for its time and then is gone, with no fade.
- In the desktop app, Up and Down in the screenshot viewer opened from a task go to the task's next or previous view, on its latest picture; Left and Right still step through one view's versions, and Command-Up and Command-Down through the marked changes.
- In the desktop app, Reduce Motion holds the network charts on Overview and Network still: a chart moves when a new sample arrives, not with the clock.
- In the desktop app, the items of a numbered list in an agent's message start at one place, the caret at the start of an empty field stands before the placeholder instead of on its first letter, a decision's row in Needs you separates its project with the same dim dot as the rows above it, an agent's notes in Review use the font's own word spacing, and accounts with and without the "default" tag line up.
- In the desktop app, a file link in a message is checked again when you press it: a file that became a symbolic link out of its project folder since the message was drawn does not open.
- In the desktop app, a fork's Loop output tab shows the loop's own moving track while it runs, and a merge or checks still running on a fork's activity list move their own icon instead of a pulse.
- In the desktop app, icons that looked alike at small sizes are told apart: Review's icon is a page with a plus and a minus, unlike a pull request; a fork splits in a Y into the project and a box, unlike a branch or a merge; and the Overview card for tasks done today shows a done task, not a commit.
- In the desktop app, words of two sizes or a name in the code face beside words sit on one baseline, paths are cut at their start so the file name stays, and an agent's message or a task file stops at about 80 characters a line in a wide window.
- In the desktop app, the app's own sentences use real punctuation: ’ for an apostrophe, “ and ” around a name, − in the approval legend. Shortcut keys in a tooltip, a page or step count, "PR #12" and the end of the welcome line no longer break across lines. Commands, YAML and what an agent, a project or Git wrote keep their marks as they came.
- In the desktop app, every count, time and column of numbers keeps one width, so a changing number no longer shifts its row; titles use the site's single-storey a; numbers read one way everywhere ("1,307", "12m 05s", "1.50 MB" that never breaks before its unit, seven-character commit IDs); a state is no longer shown by bolder text; and words are no longer set in the fixed-width face, which is kept for what you copy or type.
- In the desktop app, every text sets its size and line height together from one scale, so no line sits between pixel rows on a 1x screen. Task files and the decision panel read at the size of an agent's message, a markdown title is set in the display face, and the welcome line uses the tile figure's size.
- In the desktop app, a file an agent names by its bare name opens when the message names its folder first, as in a list under "saved in docs/shots/". A path whose symbolic link leads out of the project folder does not open.
- The desktop app builds a project's box while the app is in the background, one box at a time, and only a box whose files you already approved. Settings has the switch "Build boxes while co:op is in the background". The Background work list now also shows what waits: boxes that need a build and messages written while an agent works.
- In the desktop app, the agent drawer's side panel shows the queue as it moves: one bar split into done, running, blocked and next, then the last finished tasks, the running ones with their subtask count and the next three. The box build notice in a conversation is two buttons and no command. Choosing a project also shows the clones listed under it, so their unpushed commits appear in Review. The four conversation arrows sit in the row above the message box again.
- The desktop app no longer writes "≥" before a count or a cost it could not read in full. It shows the number it has.
- In the desktop app, work under way moves its own icon instead of a breathing dot: a push sends its arrow up, a pull or a clone brings it down, a merge runs along the merge line, a running loop's mark sends its task round the track, a box that starts draws its seams, an agent working on a task lights its eyes in turn, AI writing grows its spark, and a running check turns the arc of its step mark. An unfocused window and Reduce Motion hold each still in a form of its own.
- In the desktop app, an icon that has an on and an off draws each with its own shape, not only a color: the page you are on fills its rail icon, Needs you shows an empty tray when nothing waits, the side-list, wrap and fold-all buttons show which way they are, Copy turns into a copy with a check, a box's open log, changed run options and an armed stop each have their own drawing, and a screenshot not yet opened has a filled pupil where an opened one has a check. Show more and Show fewer use the fold's chevron.
- The desktop app draws co:op's own things with icons of its own: a box is one cube, a plain run is a box with a play mark, a fork is the project's line with a copy ending in a box, a loop is a track with the task in hand riding on it, the network rules and a waiting approval are shields with written lines or a question, Needs you is a tray with what waits above it, a commit that closed a task shows the task on the commit's line, and the Super Agent has its own head. Passed draws a larger check that breaks its ring, the console's prompt reads at small sizes, and value at API prices is a banknote.
- In the desktop app, icons that only repeated their words are gone (the Network tiles, Cost, two panel headings), and six meanings that borrowed another icon have their own: commits waiting to be signed, a preset of agents, a native role, a discard of several files, collapsing a drawer, and traffic no rule accounts for. A branch's counts to pull and to push draw the fetch and push arrows.
- In the desktop app, when Update from the remote leaves your uncommitted changes overlapping the new commits, the branch's row still names the commit that holds them after you restart the app, until the conflict marks are resolved.
- New boxes carry Claude Code 2.1.353, claude-agent-acp 0.118.1, Codex 0.178.0, codex-acp 2.16.1, Grok 1.0.116, Antigravity CLI 1.6.1 and Playwright 1.66.1, on refreshed Node.js 26.15.1 and Go 1.27.5 base images. Codex stays below 0.179.0 because codex-acp 2.16.1 runs 0.178. In an editor, Codex's speed setting is now one choice of Standard, Fast or Ultrafast. The first launch after upgrading rebuilds the box image, and the next filtered run checks the network setup again.
- Dependencies: `golang.org/x/crypto` 0.62.0 and goldmark 1.8.8 in co:op, and the desktop app's crates at their latest releases, with `notify` 9.
- **Update from the remote keeps your uncommitted changes.** In the desktop app, Update from the remote and the update before a push run `git pull --rebase --autostash`. The button shows "Rebasing N of M…" while it works. When your changes overlap with the update, the branch's row lists the files, names the commit that holds your changes and offers the project's agent to merge them. A push that the remote refuses because it is behind now updates the branch first and pushes again.
- **Review checks the remote on its own.** While Review is open the desktop app fetches every five minutes, so the count to pull stays current. It fetches only from remote addresses that a fetch or an update you pressed has reached before. The counts to pull and to push sit under their icons, and the push icon moves while a push runs.
- **The branch menu is one designed list.** Deleting a branch asks in the branch's own row, a branch with unmerged commits is deleted with `git branch -D` after that question, and an idle agent no longer holds a branch switch.
- **Network figures survive a restart.** The desktop app's Network page loads the last 24 hours of records when it starts, so its tiles, map, Connections and Blocked activity agree after a restart. Every destination reads as an address such as `tls://example.com:443`, and a blocked try names its reason in plain words.
- In the desktop app: Tasks → Screens marks unseen pictures with an eye, keeps a card on screen after you saw its pictures and has Dismiss; an empty Tasks board offers Set up project; a commit list says "Tasks closed N" beside its count; a usage lookup that the provider limits waits 15 to 60 minutes before it asks again.
- `coop status --json` lists up to 2000 unpushed commits instead of 200, so the desktop app no longer shows unpushed commits as shipped, and reports `behind`: how many commits the upstream has that the branch lacks, as of the last fetch.
- While runs use your last approval, `coop net check` says when the rule that would allow a host is not approved yet, and a new `service:` rule that names a service missing from the Compose file no longer stops runs that use the approval.
- The account label Claude and Grok show for a brokered sign-in now reads "co:op broker - account selected in co:op", and Codex's model provider is named "co:op credential broker".
- **Agents keep running while an addition waits for approval.** When `.agent/project.yaml` asks for more than you approved (extra network rules, secrets or SSH hosts, or `open` instead of `filtered`) and keeps everything you approved, new runs no longer stop: they start with the approved access and nothing the request adds. The launch says so, the agent is told which access waits, and `coop net` and the desktop app show "New runs use your last approval". `coop net --json` and `coop status --json` report it as `pending.runs_on_approval`. A request that removes or changes anything approved, and a project with no approval, still stop every launch until `coop approve`.
- **A fork survives a rebase of your unpushed commits.** After `git pull --rebase` or `coop sign` gave your branch's unpushed commits new IDs, a fork with tasks that was made before it listed those commits as its own: its review showed hundreds of commits and files, the merge policy flagged files the fork never changed, and the merge was refused. `coop fork review`, the merge policy scan and `coop fork merge` now read only the fork's own commits, and the merge replays only those. A commit under the fork's work counts as your branch's only when your branch has a commit with the same author, message and line changes.
- **Switch, create and delete branches in the desktop app.** On Review, a project's branch name opens a menu of its local branches: switch to one, create one at the current commit, or delete one. Each names its Git command (`git switch`, `git switch -c`, `git branch -d`), a delete is never forced, and a branch with commits of its own asks first.
- **An agent can resolve a branch's conflict with its remote.** When Update from the remote stops on a conflict in the desktop app, the branch's row on Review lists the conflicting files and offers **Ask the agent to resolve**, which asks the project's Super Agent to rebase the branch and resolve the conflicts. Nothing is pushed: the result shows on the branch for your review.
- **A fork's conflict names its files.** `coop fork review --gate` on a fork that does not rebase onto your branch now names the files its commits conflict in, for every fork and not only an isolated one. `--json` lists them in `checks.conflict_files`, and `last_checks` of `coop fork ls --json` and `coop status --json` keeps them. The desktop app's Checks tab lists them under the conflict step.
- **Decline takes back a rule you just added.** In the desktop app, Decline on the review that a blocked site's Allow opened now removes the rule Allow wrote into `.agent/project.yaml`, so the project no longer waits for approval because of it. The new `coop net settings --json --remove-rule <host> <yaml>` previews that removal and `--apply <digest>` saves it. It removes only a rule with the same destination, protocol and port.
- **A blocked site's panel is built around the request.** Its title is the destination as an address, such as `tls://example.com:443`, it lists the project's tries of that site with the agent and the time of each, and one line at the foot allows it. A row on Blocked activity opens this panel instead of filtering the list, and Escape closes the panel only. Pages and approval reviews say TLS and TCP instead of "secure web" and "other".
- **A blocked task's question has its own answer field.** The answer field sits in the question's card, and the message box to the agent stays at the foot of the panel with Actions. The Answer and Ask an agent switch is gone.
- Review's long lists fold both ways: **Show N more** and **Show N fewer** share one row. The Shipped row reads enough history to list 40 commits and shows the result of the newest shipped commit's GitHub checks. Network settings explain Filtered, Open and Offline on hover.
- **Review lists each repository on its own.** The Review list groups by repository: its branch, the commits it has not pushed, its worktrees, then a folded Shipped row with the result of the newest shipped commit's GitHub checks. Each branch row has its own icons to undo the last commit, update from the remote and push, in place of the page-wide Push all and Update from the remote. Show more has a Show fewer, and a search still lists by kind.
- **A fork's Checks tab says each thing once.** Run checks and the time of the last run sit in the first check's row in every state, a fork changed since its checks ran says so in yellow in that row, and the lead line and the out-of-date and conflict notices are gone. A checks run that stopped on a conflict says the fork's commits do not apply instead of showing an empty output box.
- **Git buttons name their command.** The branch menu and the tooltips of Update from the remote, Sign, Push, Merge, Run checks, Stop loop and Commit name the `git` or `coop` command they run. Get the latest now runs `git pull --ff-only --no-rebase`, so a `pull.rebase` setting no longer makes it fail with "cannot pull with rebase", and a pull refused for uncommitted changes or a diverged branch says so in one sentence with what to do.
- **The Tasks timeline is plainer.** A label that stands for several close releases lists them on a click, finished tasks are no longer folded into "+N more finished", and the legend and the "finished a day" and "waiting for you" figures are gone.
- A commit's page offers Undo last commit or Undo this change…, never both. A commit's hover card lines its file counts up in columns. Review keeps the diff on screen while it reads a newer one, a fork in the middle of a rebase says so instead of "Could not read changes", and a file's row in Uncommitted changes has no three-dot button: its menu opens with a right click, or from the keyboard with Tab.
- A hunk's Stage and Discard sit on the line just above its first changed line, and the arrows that step between hunks keep them in view.
- A repository cloned with `git clone --reference` from a project shows under that project in the sidebar.
- `coop tasks edit --label` and `--no-label` now work on a finished task. Its priority, place and waits still cannot change.
- A fork's gated review that conflicts with your branch now becomes the fork's last checks run, with state `conflict` in `coop fork ls --json` and `coop status --json`, so a window opened later shows the conflict on the Checks tab instead of an older run's failed check.
- The box that runs a fork's checks no longer publishes the dev server's `serve.ports` or reaches a running dev server, so the checks' output no longer starts with "Could not publish box port" or a `serve:` warning.
- Messages, help and docs call the setting network access instead of internet access, since its rules also reach private addresses, subnets and project services: an open project waiting for approval says "Unrestricted network access is not approved yet.", and an editor thread starts with "Network access is filtered.". The desktop app's access review and Network settings say Network access too.
- **co:op writes its name co:op.** The desktop app and every message, help page, prompt for agents, template and docs page now write the name co:op, also at the start of a sentence, and `coop init --commit` names its commit "Set up co:op". A script that matches message text must follow: messages are not a stable interface. `--json` field names did not change, and the `Coop-Task:` trailer stays as it is.
- A reopened task closes again with `coop tasks done` when another task's follow-up commit after it repeats that task's `Coop-Task` trailer. Before, every such task was refused with "commit … adds a duplicate task binding".
- **A Reopen that cannot work is offered as a follow-up task.** When the app sees more than two commits carrying a finished task's `Coop-Task` trailer, an agent's Reopen offer reads "File a follow-up task" and files it with the whole feedback, without first running a reopen that co:op would refuse.
- **Reopen takes a task finished in two commits.** `coop tasks reopen`, and Reopen in the app, now reopen a task two commits carry the `Coop-Task` trailer of, as after a follow-up commit outside a loop. The task keeps that pair, its fix is one commit without the trailer, and the final review checks all three. More than two such commits still refuse with exit code 3, and the app offers a follow-up task.
- **Reopen waits out a busy checkout.** `coop tasks reopen` waits up to 20 seconds while another co:op process is landing or checking commits in the checkout, instead of failing at once, and refuses with exit code 4, changing nothing, when it stays busy. In the app, a Reopen pressed in the Super Agent chat says Reopening, Reopened or why it did not go through at the button, with the details to copy, and no longer shows an error over the page.
- **New task names a fork's own task queue by the fork.** A fork started with its own tasks folder shows as "Fork <name>" in New task, with the folder on hover, instead of the folder's path, and the heading reads Queue. `coop status --json` lists those forks in each such queue's new `forks` field.
- **Agents can plan the order of the queue.** The new task tool `tasks_set_waits_on` makes a todo task wait until another task is done, or start without waiting, in a loop and in an interactive session such as the Super Agent, with no question to you. `tasks_propose` takes a `waits_on` too, and `coop tasks edit` takes `--waits-on <id>` and `--no-waits-on`. A wait on the task itself, on a missing or done task, or on a task that waits for it in turn is refused, and the task's `log.md` notes who set or removed the wait.
- `coop status --watch --all-projects` no longer prints a line for a project whose folder was removed while it was being read.
- `coop up --serve` takes `--json` and `--digest <digest> --yes`, so a program can review and start the dev server without a terminal. Every review lists the `uses:` dependencies a start would restart in `restart_uses`. A reviewed start, with or without `--serve`, restarts them only with the new `--restart-uses`. Without it, it asks nothing and prints the command that restarts each.
- Workers expire unused task sources after 30 days and stop copying unmerged PR objects into later jobs.
- New boxes install Debian security updates for the account utilities inherited from the Node image.
- New boxes use Node.js 26.15.1, which fixes CVE-2026-143945.
- `coop net settings --add-rule` also adds one TCP port to a public IPv4 address or to a project service, and its preview shows the rule as `added`, or the rules in the file that already cover the request as `covered_by`. `coop net blocked <address>` finds a connection to an address no looked-up name explains and drafts that rule. `coop approve` says that a rule for an address allows every service at that address on its ports.
- **Create a project in the desktop app.** New project, on the welcome page and in the sidebar's + menu, asks for a name, a parent folder and, optionally, what you want to build. Create makes the folder and opens its setup, which creates the Git repository, and the idea you typed opens in New task when setup finishes. A folder that already holds files is offered as Open it instead.
- **Clone a repository from a URL.** Clone from a URL, on the welcome page and in the sidebar's + menu, copies an https or ssh address into a new folder inside the one you pick and opens it in setup. Local paths, other transports and addresses that carry a password or token are refused with the reason under the field. Stop takes a second press, and a failed or stopped copy removes only the folder it made.
- **Preview a project from Overview.** Start preview in Overview's title row starts the project's dev server through the same review as Boxes, then offers Open preview and Stop preview. A project with no dev server offers Set up preview, which files a task to add one, and with All projects a Previews panel lists the dev servers that run. A failed start shows the server's last lines under the app's own words, with Show the log.
- **Preview a fork's work before you merge it.** A fork's header on Review has the same Start preview control, which starts the dev server from the fork's folder. Merge waits while that preview runs and offers Stop preview, and discarding the fork stops its preview first. The Super Agent can offer to preview a fork of its project. On Boxes, Stop on the preview's row stops that dev server and leaves the fork's loop running.
- **Allow a blocked database or other non-web service on its port.** The blocked panel asks for the port, shows the rule `coop net settings` would add in words, and Allow saves exactly that rule and opens the approval. When rules in the project file already cover the request, the panel lists them instead, and a site tried on several ports names them and waits for the one you type. In the approval panel, a service with no known port gets a Port field and Add this rule.
- **Start the dev server after a review in the app.** Start dev server and Start services show co:op's questions in a panel beside the page: the command, the network mode, volumes from outside the project, secret files and the `uses:` dependencies a start would restart. Also starts lists the dependencies the start starts first, with their folder and ports, and a review that downloads a service image says "Downloading <image> to read what it needs…" while it waits. Your answer starts it in the background, and the bottom bar lists it with its output. If what would start changed after you answered, the panel says Not started and offers Review again; the Boxes table stays to the left of the panel.
- **The app's texts are in plain English.** Network says agents, sites and tries, writes "secure web" or "other" for TLS and TCP, and names the blocked-host figure Blocked sites. Review says "No conflict with the latest main", "Nothing risky found", "Update to the latest main", "Check the remote", "Get the latest" and "Update from the remote", and setup says "Save the setup", "Databases and helpers" and sandbox for what it builds. Buttons name what they do again, such as Try again, Check again or Send again, and a button that shows something reads "Show the …". Undoing the newest commit is called Undo last commit everywhere, and quotes are straight. The diff views and tooltips keep the Git words.
- **Use the keyboard for daily actions.** Cmd-N opens New task, Cmd-Shift-N opens the next item in Needs you, Cmd-R reads the projects again, Cmd-F focuses the page's search, Cmd-M minimizes, and Cmd-/ opens a guide to every shortcut, also under Help > Keyboard Shortcuts. Cmd-W closes the open sheet, panel or tab before the window and asks a second time before it stops a working Super Agent. The menu bar gains Edit and Window, and Cmd-Return approves the open request only while no text field has the keyboard.
- **Reach every control with Tab.** Focus shows as a 2-point ring that stands out on amber and red buttons too. File rows in Uncommitted changes have a More button that opens their stage and discard menu, and queued messages, draft cards, question rows, tab and attachment × marks and Blocked activity rows are Tab stops. A disabled button takes the focus as well and shows why it cannot be pressed, above the button when there is no room below it. Review's Merge, Push, Sign and push all and Update from the remote are Tab stops, and a list scrolls to show the whole row Tab or Shift-Tab moves to, long lists such as activity, jobs, diffs and history included.
- **Undo a shipped change with a task.** Undo this change…, on an opened commit, in a finished task's Actions menu and as a Super Agent offer, files a task that names every commit of the change and starts it in a fork. The agent reverts those commits without rewriting history, and you review and merge its fork like any other. The newest commit that is not pushed offers Undo last commit instead.
- **Send a failed check to the fork's agent.** Fix with the agent, on the failed check's row, in the Summary's notice and as the fork's main button, sends the check's name and the end of its output to the fork's loop, as Request changes does. A loop that stopped says the cause co:op printed and offers Ask why, which sends its last lines to the fork's conversation.
- **A fork's Summary starts with what changes for your users.** The loop asks agents to end a task's log entry with "What changes for your users:" and, when there is something to try, "How to try it:". Review shows those lines first on the fork's Summary. A fork without them offers Ask the agent to describe it, and the Summary says the agent is writing, then shows its answer. On a wide window the Summary keeps to the conversation's reading width.
- **New needs carry an unread dot.** A need that arrived after you last used the app has a small dot over its icon on Overview and in Needs you until you open it. The dot sits over the icon, so no row moves.
- **Get a warning before this Mac's disk fills.** Under 10 GB free on the disk that holds your projects or the container runtime's data, Needs you and Overview say "This Mac is low on disk space" and offer Open storage settings. The warning clears when space returns, and co:op deletes nothing.
- **See when this Mac is offline.** Every page shows "This Mac is offline" while there is no network route, and running agents read Waiting for the network instead of looking stalled. Usage, sign-in and connection-error notices stay quiet until the connection returns.
- **Sign in without leaving the app.** Sign in on an account card, on Overview's account limits and in Needs you opens the app's own sign-in tab instead of a terminal. A signed-out account reads Signed out on every page, and its card shows Sign in once, in view without scrolling.
- **Restart a stopped agent from its notice.** A failed agent's notice offers Open Accounts when the cause is a sign-in, and Start again otherwise. In the run options, a signed-out account says why it cannot be used and opens Accounts.
- **Fix setup problems with a button.** Setup offers a download page, Start Apple Container, Build the sandbox again, Run the fix or Check again where it used to show a command to type. Run the fix runs only the coop and Git commands co:op names, in a tab of the app, and never runs shell text. A tool fix whose check could not run offers the same buttons.
- **Stop a long setup build.** The sandbox image build, the project build and a tool fix's rebuild have Stop the build, which takes a second press and ends only the command the page started. The line shows the build's step and how long it has run, and Back says when a build keeps running in its tab.
- **Undo last commit and set up checks with labelled buttons.** Undo last commit sits at the end of the branch's row in the Review list, where it shows under the pointer or on focus, in the branch's menu and in the opened commit's header. The menu row says why when it cannot run, and the message after it says the changes are in Uncommitted changes. A fork whose project names no checks offers Ask for checks, which files a task for it.
- **Push right after a merge.** The branch a merge opens says the work is merged on this Mac only and offers Push, or Sign and push, with Later beside it. When the remote refuses a push because it has new commits, the main button turns into Update from the remote, and Push waits in the menu until the update succeeds.
- **Push without signing when your Git does not sign commits.** The app reads `commit.gpgsign` from your global Git config only, as the coop command does. Without it, Review shows no unsigned state, Needs you asks for no signature and the main button is Push. A global signing key keeps Sign in the push menu.
- **Start working right after setup.** First setup opens the task it files, "Verify this project in the co:op box", ready to run. An empty Overview offers New task under "Nothing is running" and leaves out tiles that would all read zero.
- **One set of sizes and controls across the app.** Text, spacing, corners, buttons, icon buttons, segmented controls, tabs, chips, checkboxes, cards and side-panel headers each come in a few fixed sizes, so a button keeps its size when it turns busy or disabled. Every menu, popover, tooltip and sheet is drawn on one floating card that stays 8 points inside the window, and a pressed control darkens instead of fading. A menu, the quick switcher or the GitHub Actions jobs list with more rows than fit shows a scrollbar that a press cannot pass to a row, and a menu's filter stays in view while its rows scroll.
- **A chosen row looks the same on every page.** A chosen row or card in the sidebar, the Review list, the Tasks board, decision options and Network cards has a raised fill and a light border, and hover looks different. Chosen chips and ticked checkboxes are cyan, and a picked task card shows its checkbox in its corner without moving its title.
- **Each color has one meaning.** Cyan marks work in progress, green only finished or healthy, and yellow anything that waits for you, such as blocked tasks, questions, sign-ins, reviews, approvals and blocked sites. Red marks failures, and a question that destroys work is a neutral card whose only red is its button. Amber is kept for the main button and the selected tab, and each decision area has one filled amber button.
- **Faint text is readable.** Timeline labels, step counts, run timers, key hints and diff line numbers reach at least 4.5:1 contrast against their background.
- **States show by shape, not color alone.** Bottom-bar tabs show a ring while working, a filled dot for an unread reply and an alert icon after a failure, and "+N more" says when a hidden tab failed. Boxes show a dot, check, clock, x or hollow ring for their state, with the word on hover, and Network rows and the Uncommitted changes sidebar show a dot and a word. A fork's Checks and Files changed tabs mark their state with a check, a warning sign or an x.
- **Disabled controls say why.** Every disabled button, icon button, checkbox, tab, segment and menu row shows its reason on hover, and they share one disabled look. Tooltips say what a control does, then its shortcut.
- **Menus, side panels, the drawer and toasts open with a short motion.** Menus fade in and rise over 160 ms, and side panels and the drawer slide in over 200 ms. Under Reduce Motion, or while the window is not active, every animation is held still, the spinner and the Tasks running bar included.
- **Warnings and failures share one notice.** Review, Network, setup, Discarded changes and the conversation show problems in the same framed notice, with its button inside. Setup marks a failed step with a red x, apart from a step that waits for you, and the stuck-task notice offers Free this task.
- **Times, durations, sizes and counts read one way.** Relative times read "5m ago" with the exact time on hover and keep aging while the window is open, Network's Last activity, an account's refreshed time and the update's Last checked included. Durations leave out a zero part ("2d"), sizes use decimal units, and counts past 9,999 read "25.8k" with the full number on hover.
- **Toasts stay readable.** A toast sits above an open drawer or console instead of over its message box. A failure stays until it is read and is written to Diagnostics, a success waits behind it, and a code block's copy button turns into a check instead of raising a toast.
- **The sidebar lines up.** Counts, steps and buttons end at one edge, a worktree's name starts where its agents' names do, and the update is a sidebar row with Install update. Review's list toggle follows the page title, so the title starts at the same place on every page.
- **Setup shows five fixed lines.** Setup always lists Git repository, Container runtime, AI account, Project files and Sandbox, with the state in each line's mark and sentence. The Sandbox line shows each build step and the tool check with one bar, and the page keeps its width when the files open. Project files says how many of co:op's files are not committed yet, or names .tool-versions while a fork's box waits for it. Every setup failure, a failed .tool-versions commit included, keeps its line and buttons and shows its reason in the shared notice under it.
- **The setup review starts with what co:op adds.** One sentence says what co:op adds, and the files sit folded in groups by purpose, so no script shows before you open it. Fix missing tools shows its files in the same viewer.
- **Other projects stay in reach during setup.** Setting up another project keeps the sidebar, with the folder shown as the selected row marked Setting up, so questions and approvals in other projects show during a long build.
- **Settings name problems by their outcome.** A container runtime problem says what went wrong and offers Show Diagnostics instead of naming a file or variable. Settings that need a restart say "Applies after co:op restarts." with Restart to apply or Quit co:op, and the others say they apply at once.
- **Overview shows problems first.** Notices sit under the tiles, above the panels. The Network panel counts approvals waiting and blocked sites, and the Running panel lists failed, blocked and idle runs first with the reason. When nothing waits for you, Overview leaves out the Needs you panel and Running takes its place.
- **Needs you and Overview list items in one order.** Overview shows the first five rows of the Needs you list, grouped the same way, and a group reads like "2 questions from …" or, with mixed kinds, "1 approval and 1 blocked site in …". Times and buttons line up in their own columns.
- **Agents are named in plain words.** Running rows read "Claude · work", with the model and effort on hover, and show the subtask the agent is on with its number. The model menu marks the configured model "· default", effort names read in full, such as Extra high, and the quick switcher's field reads "Go to a project, fork or task".
- **The drawer and a task's panel share one message box.** Both have the same row of agent pickers, context meter and stop button, and the drawer's scroll buttons float over the conversation. Queued messages show file tags without brackets, and "Super Agent" is spelled one way. A file held over the drawer, or over the part of a task's panel that will take it, lights that area, and a file dropped right after typing is taken.
- **Account usage reads as used everywhere.** The sidebar and the Usage tile count what is used, like the cards and Overview. The estimate is labelled as the 30-day value at API prices and says when your subscription covers it.
- **A blocked site says what it is.** The blocked panel and its Needs you item name a known site or call it an unknown site, name the task that asked, and state the rule in words with one Allow. The file change and Copy rule are under Show file change. Before any agent has run with filtered network access, the panel says "Nothing is recorded for this site yet" instead of an error.
- **Open a blocked site from the map or Connections.** A blocked site on the map and a blocked row in Connections open the blocked panel, a site waiting for approval opens the approval, and an allowed site names its rule on hover. Create rule… on Blocked activity opens the panel beside the list and keeps its filter.
- **Network counts agree.** The figures, the map's Blocked rows, Blocked activity and the blocked panel count the same attempts across every run, leave out co:op's own network checks and leave out destinations coop could not read.
- **Network figures are easier to scan.** The top of the page shows four figure tiles, and the two blocked tiles open Blocked activity. Rates sit right of their small charts in one column, removed and added rules look the same in the settings preview and the review, loading shows placeholder rows, and the Blocked activity chart marks its peak and the selected bar.
- **The approval panel shows its result.** After Approve, the panel stays open with Approved and co:op's last line until you close it, and keeps its layout while it loads and saves. A review only a terminal can answer says why in a warning and copies no command. A refused review reads Not approved, or Declined after your no, shows co:op's reason and keeps the mode and rules it last read, and offers only Review again.
- **The Tasks board stays put when a task opens.** The board scrolls sideways with a scrollbar, scrolls to the opened task's column and marks a cut column, and the toolbar keeps search and New task on its first row. The board starts at the same height with a task's panel open or closed.
- **New task asks one question first.** The form opens with the title and "What do you want?", and the rest folds under Details. The main button always reads Create task or Save idea, and a line over it says whether an agent writes the details first. The new task's panel shows "Opening the task…" until the board lists it, and after 20 seconds says "Filed, not listed yet" with Show the board.
- **Ask before typed text is thrown away.** Discard draft in New task, a draft card's ×, Discard in the Review menu and closing a screenshot comment ask first when something is typed. The draft and comment questions name what they would drop, and Return or Escape keeps it. In the screenshot viewer, Escape in a comment field with text asks too, and Cancel puts the cursor back in the field. The Review menu says how many unsent comments it would delete.
- **Answer a blocked task in its panel.** While a question is open, the foot of the task's panel is where you answer: a field and Send answer, which names the option you chose. The options and Use recommendation choose, and typed words go alone or under the choice. Ask an agent instead sits beside it, and a refused answer shows co:op's reason.
- **Task cards read one way.** Every column shows project and time on the first line, and cost and closing commit on a second line only when there is one. A waiting task reads "Waits for <task>" or "Waits until <time>" on its card, panel and the timeline.
- **The Todo column's Start and Stop after this task are labelled.** The button shows its word in every state, and with All projects, Start opens a menu of projects. Work started outside the app shows why the app cannot stop it.
- **Move a mixed selection in one press.** When the picked tasks include a backlog idea, the panel offers Move to Todo and Move to backlog as buttons. A backlog idea has one Move to Todo, at the panel's foot.
- **A search that matches nothing offers a way back.** On Tasks and Review, a search or labels that match nothing show one empty state with the typed text and Clear search, and on Review also Search older commits. An empty Todo column offers New task, and Review says when the search hides the open item.
- **Zoom the timeline with buttons or a pinch.** Zoom out, Zoom in and Fit sit beside the range chips, and a trackpad pinch over the chart zooms about the pointer. The legend, which names the planned slot, the waits-for arrow and the line for now, sits at the end of the figures row and is left out when the row has no room for it.
- **The screenshot viewer reads better.** Only the current change and the one under the pointer show a number, Escape closes one layer at a time, and a comment says where it goes. Pictures are captioned Before, After and "After, 2nd version" in the viewer, the Screens tiles, the task panel and the pull request gallery, and a loading tile shows a placeholder.
- **A fork's Summary and Checks tab say what went wrong.** The Summary of a fork whose checks failed opens with the failed check, its time and exit code, and Go to checks; a fork in conflict no longer shows a passed rebase. A merge refused for uncommitted edits names the files, and Merge again waits until they are committed or discarded. A fork whose checks never ran says "The checks have not run yet.", and a long list of steps scrolls.
- **The fork list puts what needs you first.** Forks sort by the state their row shows, so failed checks, requested changes and conflicts sit above running forks. Fork and branch states use one word and color each, and a branch reads "N to push", "Signing…", "Pushing…" or "Waiting to push".
- **Read long diff lines with wrap off.** Each file scrolls sideways on its own while the line numbers stay, with a scrollbar at the file's bottom edge, and a cut line ends in an ellipsis with the full line on hover.
- **Every diff draws comments and hunks the same way.** Fork diffs, commit diffs and Uncommitted changes share one comment card and field, and each hunk starts with a row such as "Lines 38–64" and its function, with Git's header on hover. The hunk's Stage and Discard bar sits at the right of that row, so it no longer covers the code.
- **The diff toolbars hold still.** Both toolbars have one height and the same order, and their counts keep their width, so the first comment moves nothing. In the smallest window, Auto review ("2 findings", "Nothing found") and Review stay on one row. Fork diffs gain Collapse all, and the Review menu shows what it will send on its own line.
- **Auto review shows how it ended.** Its button says it is reviewing, how many things it found (a press goes to the first), or that it found nothing, and a failed review shows the agent's reason with Review again. Commit says which cause holds it, such as "Stage files or hunks first."
- **Review's headers and rows share one layout.** Fork, branch, worktree and commit headers keep the main button at one place, and the fork's menu lists every action with a reason when one cannot run, Merge and Sign and push included. Stay, beside the Back to Review countdown, is a button. Every commit row shows subject, then id, time, signing and size, and the agent's notes sit in an Agent notes panel. The pull request panel closes from one button at its top right.
- **Ask once, the same way, before work is lost.** Merging, discarding a fork, deleting a branch, removing a worktree, discarding files in Uncommitted changes and deleting a task or several picked tasks ask in one card that names what is lost. A card that destroys work focuses Cancel, a merge or push card focuses its own button, and focus goes back to the button that opened the card. Push all and Update from the remote ask first when they reach more than one branch or project, and a tab's × on a working agent needs a second press.
- **The Boxes table lines up its numbers.** CPU and Memory sit right-aligned under their headers, and in a narrow window the container id moves to the row's tooltip. The helpers read "co:op's helpers" everywhere.
- **The name field in Add an account shows its whole placeholder.** It was cut to two letters, with the focus ring around the caret.
- **The run options menu stays inside the window.** Opened from a task panel's footer, it grows left from its button instead of past the window's edge.
- **The drawer fits a short window.** A drawer height dragged in a tall window is drawn shorter in a short one, leaving 240 points for the page, and comes back when the window grows.
- **Move through lists with the arrow keys.** Up and Down choose the row above or below in the Review list, the Tasks board and Needs you, and step through the sidebar after a click in it. A Review row or a task opens as it is chosen, and a chosen need scrolls into view and opens with Return. In the agent drawer, the Escape after the one that leaves the text field puts the drawer away instead of closing what is behind it.
- **Start preview opens the network approval when access waits.** When a checkout's network access waits for approval, Start preview opens the approval panel Needs you opens, the fork's own for a fork. After Approve, the app goes back to the page you started from and goes on with the start. Decline or closing the panel starts nothing.
- **Counts match the lists they stand for.** Every count of what needs you counts the rows Needs you lists, so two questions on one task count once. A board column and a label chip count every card they show, a task waiting for its time included, and "queue empties" shows only while a loop, fork or agent works the queue.
- **The timeline lists started tasks under In progress.** A started task that no loop, fork or agent holds sits in an In progress group apart from Todo, and each group counts its rows.
- **Diffs say when a file was added, deleted, renamed or changed its mode.** A commit or fork diff marks a file "New file", "New empty file" or "Deleted", a renamed file's header shows the old path, muted, then the new one, a mode change reads in words such as "Made executable", and a last line with no final newline gets a note. In Uncommitted changes, the two rows of a staged rename say "Renamed from" and "Renamed to" the other path.
- **File names show as they are.** A name with quotes, tabs or letters outside ASCII shows as its real name in diffs, the file list and Viewed, instead of Git's quoted form. Control characters show as their symbols, and invisible or reordering characters show as a replacement mark, so one name cannot pose as another. Open in editor refuses a path that leaves the project's folder. Uncommitted changes shows an unsafe name the same way and keeps that file read only, with a note that says so and asks you to rename it, and diff lines and quotes show each invisible or control character by its code, such as <U+202E>, while emoji stay whole.
- **The pull request panel says what it is doing.** A merged pull request says where it was merged, one that cannot be updated says why, commits waiting to be pushed have a heading, and a summary being drafted says "Writing a summary…". A failed draft offers Try again, and an outdated preview shows a notice with Reload preview. A new pull request for several tasks is titled after the first with "and N more".
- **A fork's header reads its pull request's state in words.** The title and agent stay readable at the default window size, a merged pull request shows in green, and a failed check for updates reads Not checked with Check again. When the versions differ, the header says Versions differ and its main button opens the pull request.
- **Overview fits a narrow window.** With a side panel open in the smallest window, the tiles stand two by two and the panels one under another. The network legend and a busy role's name end in an ellipsis with the full text on hover, a need row's second line stops before its time, and counts read "1 site" and "1 try".
- **The Network map shows whole site names.** A site with no recent traffic gives its chart's room to the name. A name that still does not fit keeps its first part and its owner's domain, such as login.…example.co.uk, and shows in full on hover. With no agent running, the map says "No agent is running" and lists only the project's own rules.
- **Wide tables in conversations stay readable.** A column is never narrower than its longest word, up to 20 characters, and a table wider than the panel scrolls sideways inside its frame.
- **A finished task that cannot be reopened says why in plain words.** The notice says the task was finished in more than one step and that a follow-up task can carry your feedback. The commit details are in the notice's tooltip.
- **Startup steps show on hover.** A conversation's "Startup · 8.3s" line shows its steps and their times in a hover card, which Tab reaches too, instead of unfolding a list.
- **All projects stays above the project list.** In the sidebar only the project rows scroll, so All projects stays in view, with a small gap above the list.
- **Diagnostics rows open the real output.** A row opens the output co:op still keeps, such as a command's terminal, a branch action's log or an agent's startup steps, in a tab. Failures are listed under what you were doing. The history file on this Mac keeps what you were doing and whether it failed, not the message, which can quote paths or tokens.
- **See background work in the bottom bar.** Box builds, service and preview starts, setup's builds and branch actions run without opening a tab. A control at the right of the bottom bar reads "N running" or "N failed" and lists what runs and what ended in the last hour, and a row opens its output. A failure also shows a toast with Show the output.
- **The way back is a small button.** The way back to a branch from an opened commit, and Leave the demo in the sidebar, are small buttons at the left, as wide as their label.
- **Go to the previous unviewed file.** Above a commit's or a fork's diff, a left arrow beside the right one goes to the previous file not marked viewed. Both arrows say why when they cannot move.
- **Task cards and Discarded changes say how long ago.** A task card shows how long ago the task last changed, such as "5m ago", with that time and the filing day on hover. A Discarded changes row says how long ago the change was discarded, with the date and time on hover.
- **See a commit's jobs on hover.** Resting the pointer on a commit's GitHub Actions mark opens the full list of its jobs, the same card a click opens.
- **A scroll moves one area.** An up-and-down scroll over a column of the Tasks board scrolls that column only, and the board and the Boxes table move sideways only for a sideways scroll.
- **Push and publish a branch from the app.** Push in a branch's menu runs in the app, like the Push button. A branch that is not on the remote yet is published and set to follow its remote. A terminal opens only after Git asks for a password or a passphrase, with Push in a terminal. A linked worktree, which shares another checkout's Git folder, is pushed without following its remote, and the notice offers Copy the command that sets it.
- **Fetch the full history in the app.** Setup's Fetch the full history runs in the background without a tab, and a failure for a sign-in offers Fetch in a terminal.
- **A worktree's Tasks page shows its project's tasks.** A worktree with no tasks of its own shows the tasks of its project, New task files there, and Refresh reads that project again.
- **The chosen project's name is left out.** With one project chosen, task cards, drafts, Screens rows, Needs you rows and Needs you group titles leave out its name. A worktree keeps its own name, and All projects names every project.
- **Send a queued message now.** Each queued message has Send now, and two or more have Send all now. The agent stops its current answer, the chosen messages go next and the rest follow in order.
- **Comment on a marked difference with a click.** In a picture comparison with Differences on, a click on a marked change, or Return on the one the arrows chose, opens the comment form on that change.
- **Move between screenshot pairs with Up and Down.** In Tasks → Screens, Up and Down choose the next view's before and after pictures, across tasks, and Return opens them compared. In the viewer, Up and Down go on to the next pair, and Cmd-Up and Cmd-Down move between the marked changes.
- **A Screens card leaves when you have seen all its pictures.** A task whose pictures were all opened leaves the Screens view when the viewer closes.
- **Each icon has one meaning, and type is even.** A done task, merged work, a fork, a push and a discard each have their own icon on every page, failures show an x in a circle and running checks pulse. Page, panel and dialog titles share one face, the code font is kept for hashes, paths and code, and text keeps its weight when its state changes.
- **Links in passing status lines are quiet.** Show the logs beside a startup step and Show the build on a running setup line are muted text with a dashed underline.
- **Small actions look like buttons.** Comment actions such as Edit, Reply and Resolve, Stage all, Ask Super Agent, Show the run and Send all now are small buttons, with hover, focus and a reason when they cannot be pressed.
- **Review rows stay readable in a narrow window.** In the smallest window, a row's Unsigned mark stands beside its line counts, and a long project name keeps its first letters.
- `coop net settings` refusals start with a capitalised headline, such as "Project services are off", and give what to do next as their cause, also in `--json` as `error.headline` and `error.cause`.
- `coop up --json` and `coop up --serve --json` list in `start_uses` the `uses:` dependencies the start starts first, with each one's checkout and ports. A review that downloads a service image to pin it prints `Downloading <image> for service <name>…` on stderr.

## 18.2.0

- **See Mac updates in the sidebar.** Coop checks at launch and every four hours. Settings lets you opt into downloads and restarts when all projects are idle.
- **Choose a container runtime and Super Agent timeout in Settings.** About and Copy Debug Info show the installed app version and build. Help opens diagnostics, local logs, documentation and the issue tracker.

## 18.1.0

- **Count scheduled tasks when they become due.** Future tasks stay visible on the board and timeline. They count toward open work starting on their scheduled date.
- **Stay in the project after removing a worktree.** Removing the selected worktree returns you to its parent project. In Review, Uncommitted changes now sits beside Open in editor.
- **Open Super Agent startup logs from the timer row.** See the build terminal or startup log when output is available. If a step stalls, cancel it from the same row.
- **Recover from a slow Docker startup.** When both runtimes are installed, automatic selection gives Apple Container time to respond if Docker stalls. The desktop groups repeated container errors, and agent processes keep using the runtime selected for their session.
- **Install the Mac CLI without editing your PATH.** Install Command-Line Tool uses a directory your login shell already searches. macOS may ask for permission to create the link in `/usr/local/bin`.
- **Keep long filenames hidden on case-insensitive disks.** Filtered boxes retry a missing image check once so a brief Docker lookup failure no longer prompts you to expose those filenames.
- **Review only the task's commits after a rebase.** Session review skips commits already on the updated default branch so unrelated changes no longer prevent the task from publishing.

## 18.0.0

- **Review local changes before merging.** Select files to inspect, commit or discard in Review. Undo discard can recover the contents and staging for seven days, including after restarting the app.
- **Find related blockers together in Needs you.** Review network access, see box builds and open the corresponding project or task. When only Coop's image changed, the desktop can rebuild approved inputs in the background. `coop build --approved-only` refuses changed inputs.
- **See where Super Agent startup time goes.** Open Startup for step timings or Boxes for diagnostics. The app prepares the restored project in the background, limits concurrent starts and stops an idle Super Agent after 30 minutes.
- **Switch agents and choose a speed.** Super Agent can reuse an open supervisor and warm an alternate provider after the first message. Eligible accounts offer Fast or Ultrafast responses. Faster modes can use more credits.
- **Edit queued messages in the composer.** Add screenshots, change attachments and return to the draft you were writing. Coop keeps unsent messages and flags uncertain delivery after an interruption.
- **See time spent on a task.** The desktop timeline shows recorded work and waiting periods, including repeated attempts. Done lists the most recent completions first.
- **The desktop app stops its thumbnail processes when it quits.** A Quick Look thumbnail still being drawn as the app quits or restarts no longer keeps running in the background.
- **Merge again when your checkout has uncommitted changes.** coop fork merge now exits 3 when it refuses for that reason. The desktop app no longer marks the fork "Checks failed": it lists the uncommitted files, says when a loop runs in that checkout, and offers Merge again.
- **Review again for a fork that changed after its review.** A fork whose branch moved since its review now has a Review again button that runs its loop; when another review cannot help, the Review page shows coop's next step instead. coop fork ls --json and coop status --json carry drift and drift_line.
- **No stuck Quick Look processes.** The desktop app no longer starts a thumbnail for a path that is not a file, which left qlmanage running for hours.
- **Start your project and its dependencies from Boxes.** Start the configured dev server with `coop up --serve`, or use `coop up` for services alone. Follow the output in the bottom terminal and open named ports and logs from the server row. Quitting the app stops services it started when they are no longer shared.
- **Run Coop with Apple Container on Apple silicon.** On macOS 26 or later, the CLI and desktop app can run agents and project services without Docker. Coop reads the project's Compose file directly. If Docker is running, Coop still prefers it. Set `COOP_RUNTIME=container` to choose Apple Container.
- **No repeated project name when one project is selected.** Review's Shipped and fork rows leave out the project name when the window shows only that project; All projects still names the project on every row, and a worktree's rows keep their own name.
- **Review's commit rows stay inside the list.** With large line counts such as +25814 −6815, a Shipped row shows only the numbers and drops the five squares instead of drawing them over the detail pane; a long project name shortens first. Clicking the short sha in a commit's header copies the full sha.
- **Every part of the desktop Tasks timeline is hoverable.** Commits drawn over each other share one tooltip that lists each of them, every task bar says its state, dates and agent, and long tooltip text wraps inside the card instead of painting over the next line.
- **Timeline commit marks show up within seconds of starting the desktop app.** The newest finished tasks get their commits and +N −M counts first and the rest follow; counts are kept between refreshes, so the app no longer re-diffs two weeks of commits every five minutes.
- **coop down in a project, and Stop services on the desktop Boxes page, also stop its dev server when another project's coop up started it for uses:.** A dev server you started yourself keeps running.
- **The desktop Screens feed lets go of thumbnails far off screen.** Scrolling through many screenshots keeps memory bounded: thumbnails more than a view-height away are released and decoded again when they come back.
- **The desktop bottom bar sizes each tab to its label.** A short tab such as "Loop" is no longer padded out to a fixed width; when tabs are crowded they shrink and cut their labels, and the rest fold behind "+N more".
- **coop up succeeds in a project whose only setup is its uses: dependencies.** It starts the projects it uses and stops there, instead of exiting with "No services are configured" after they were ready.
- **coop net runs reads only the runs it shows.** A small index of each run's project and start time picks the rows, so listing one project on a host with thousands of runs no longer reads every run record; a missing, stale or damaged index is rebuilt from the records automatically.
- **The coop `uses:` start tests pick free ports.** They no longer fail on a busy host where another program holds a port in the ephemeral range.
- **coop init --commit commits the setup files it digested.** The commit stores the bytes the digest was computed from, with no .gitattributes conversion, and checks them before committing; a setup file rewritten after the check is refused, a setup file replaced by a FIFO is refused instead of hanging coop init --plan, and each setup file is limited to 1 MiB.
- **The sidebar's Network row counts projects whose services need network rules.** It counts the same rows as the Network page's waiting panel.
- **The desktop setup page no longer fetches inside a fork.** Opened on a coop fork's folder, the page names the fork and its checkout, offers to open the checkout, and disables setup writes there; a fork folder is never added as a project.
- **A coop test no longer fails on a busy host.** The `uses:` start tests open the fake producer's ports only after coop starts it.
- **The desktop app no longer runs programs a project's `.git` names.** Every git command the app runs, the background readers included, uses a coop-owned copy of the repository's settings that keeps only data: hooks, file monitors, filters, diff and merge drivers, and repository-level ssh, credential and password programs never run, while your global settings still apply. Fetch, Pull and Push reach remotes only over https, ssh or git, leave no reflog lines, and a failure names any repository setting the app ignored; a Push of a Git LFS repository runs `git lfs push` first, and a Fetch and rebase that hits a conflict is undone.
- **Turn refused reopen feedback into a task.** When a finished task has more than one commit, the desktop app explains why it cannot reopen it and offers Create follow-up task, which keeps your whole feedback in a new task. coop tasks reopen exits with code 3 for this case.
- **Filter tasks by release.** A Release chip on the Tasks page shows the tasks a release shipped, or Unreleased for those since the last tag, in every view and together with search and labels. A click on a release label on the timeline picks it.
- **Fix missing sandbox tools from desktop setup.** When the tool check finds a language missing from the box and coop can pin it, a Fix missing tools button shows every file that changes and the build, then on your yes writes them, rebuilds and is done only when the next check finds every tool.
- **Commit only .tool-versions from desktop setup.** The fork warning previews the file and commits exactly the bytes shown, as mode 100644, onto the branch HEAD names; coop refuses a .tool-versions with control characters or over 64 KiB or 500 lines.
- **Preview AGENTS.md changes before accepting them.** In desktop setup, Preview changes shows the exact AGENTS.md diff and changes nothing; Accept the change adopts it for the next write, and a project already set up can write an accepted change.
- **The Network page lists projects whose services need network rules.** They appear in the waiting panel with every project in view, and Review opens coop's offer to add the rules; the pill above the map is gone.
- **Demo approval reviews show only their own project's access.** A simulated project's approval panel no longer lists ledger's API secret and SSH host.
- **Pick a subproject from a filtered list.** In the desktop New task form, a project with more than five task queues shows one Subproject button that opens a searchable list of every queue, instead of rows of long path buttons.
- **A stranded consult no longer makes the loop rerun a finished task.** When an agent exited while a coop-consult was still waiting for its answer, the box counted the waiting consult as the agent's own background work and handed the task back to run again. The consult is now stopped and the task stays finished.
- **Go anywhere with cmd-k.** A quick switcher lists every project, fork, command tab and task, finished ones included; type to narrow it, use the arrow keys to move, and press Return to open. Up and Down now also move through any open menu.
- **Search the Review list.** A field above the Review page's list finds forks, worktrees, unpushed branches and shipped commits by name, subject, project, task or sha, and long project names in fork rows are cut short instead of hiding the fork's name.
- **Start services asks `coop up`'s questions before starting services.** It used to run `coop up` in the app's console, where you answered "Allow these Docker volumes?" and "Allow services to read these files?" with y. Now a review in Boxes shows the volumes from outside the project, the secret files and the exact images, asks both questions, and starts the services. `coop up --json` prints that review with a digest of everything a yes saves or a start attaches, and `coop up --digest <digest> --yes [--allow-secret-files]` starts only while the review still has that digest, so a Compose file, image or volume that changed after you saw it starts none of the project's services. A start with neither a terminal nor a digest is still refused for volumes from outside the project.
- **Every file row gets a thumbnail.** A task's file list shows a thumbnail for every picture, not only the first 24, and previews are made only for files inside a project or fork folder.
- **A redrawn screenshot shows its new picture.** When an agent saves a new picture under the same file name, thumbnails and previews show the new one instead of the old.
- **Long conversations stay smooth as projects change.** A new task, fork or commit no longer makes the desktop app parse every shown message again, and task and commit names are linked in one pass.
- **Big projects stay responsive.** Task cards, the Timeline and queued investigations look up closing commits and backlog ideas from an index instead of scanning every task and commit.
- **Tasks with many artifacts and screenshots open faster.** File sizes are read once with the task, and the Compare picker shows thumbnails instead of full-size pictures once they are ready.
- **Charts cost less per frame.** Overview, Boxes and Network add up only the points they draw.
- **Less disk reading while an agent answers.** The open task's files are read at most once a second while its agent streams, and once more when it stops.
- **The Boxes page and project sidebar do less work per frame.** Matching a box to its conversation looks only at open conversations, not every task.
- **The desktop app pairs a view's before and after screenshots however the agent named them.** In a view's folder, `after.png` is now read as that view's result, so `before.png` and `after.png` show side by side, Before first. A before named more fully than its result, such as `before-console.png` beside `after.png`, pairs with it too. Before, these showed as separate views, with the After alone and first.
- **Long text readers stay fast.** A reader shapes its text once and paints only the lines in view, so a 10,000-line reader takes 0.08 ms per frame instead of 93 ms.
- **Every published port is reachable on the Boxes page.** A box with more than one port shows a "+N" menu of links; a port on 0.0.0.0 opens on localhost, and a port range opens at its first port.
- **The network page reaches every recorded run.** Recorded runs page through every kept run in the current scope, and the last row counts the older runs and gives the command that lists them.
- **Waiting and blocked hosts are always drawn on the network map.** The map draws up to 18 hosts, waiting and blocked ones first, and "and N more" opens a list of the rest with their state.
- **The desktop self-test holds the demo still while it checks.** Checks that read what the simulated projects just did pause the simulation first, so a busy computer no longer lets the demo move on before the check reads it.
- **File tags in messages show what they open.** In the desktop app a file named in a sent message shows a picture or page sign. Resting the pointer on it shows a thumbnail for a picture in the project, or the file's type and folder. A click opens it as before, and a tag whose file is gone is struck through and says so.
- **Queue messages while an agent works.** In the desktop app, Return while an agent answers queues the message above the message box. Each goes to its own conversation after the answer before it and can be edited or removed. Stop or a failure pauses the queue until you press Send next, and queued messages survive a restart and wait for Send next.
- **Screenshots in the desktop Screens view open on click.** A click on a screenshot there opened nothing, and the press lit up a screenshot in the task below. Each task's screenshots now open its own pictures.
- **The desktop app's Screens view keeps what you just reviewed.** A task whose screenshots you have all opened stays in the view, dimmed and marked "All N seen", until you leave the view; Mark seen and Mark all seen still remove it at once. A task's title or the line under it opens the task's panel. A screenshot opened from the view has the viewer's Comment tool, and the comment goes to the Super agent of the task's project, naming the task, so notes on several tasks collect in one message. Two screenshots with the same file name both attach, the second with a number.
- **Commit pages say more.** The desktop Review commit page shows the author and co-authors, the message body (folded when long), a link to the GitHub pull request for subjects ending in "(#N)" or starting "Merge pull request #N", and the repository's name instead of a worktree folder's.
- **Pull and Fetch say why they failed.** In the desktop Review push menu, a failed Pull or Fetch shows one line with git's reason, such as the remote branch being deleted, instead of every fetched branch. They run no repository hooks, never ask for a password, stop after five minutes, and the toast's copy button includes git's output.
- **Merge commits show what they brought in.** The desktop Review list and commit page now count and show a merge's changes against the branch it merged into, instead of +0 −0 and "No text changed". Those reads no longer run a repository's text conversion or external diff programs.
- **The desktop self-test points at moving marks until their card opens.** Its chart and Timeline hover checks follow a mark that moves with the clock, so they no longer fail on a busy computer.
- **Git commands Coop prints for a fork can no longer run the fork's transport programs.** A shallow fork's refusal now tells you to run `git fetch --unshallow` in your checkout and start a new fork, naming your checkout's path when you run `coop loop` inside the fork, and it says the old fork's commits stay there to copy. It no longer prints a fetch inside the fork. Every Git command Coop prints for a fork also refuses all network transports, so a fork its agent turned into a partial clone cannot start a hidden fetch that runs a program from the fork's config.
- **No more silent cuts on desktop tiles and links.** Tiles show a +N mark for what they leave out, Overview's links say how many there are, refused approval output scrolls, and the screenshot viewer always marks the current change.
- **The Usage left tile stays readable with many accounts.** Past eleven accounts it draws the fullest nine and counts the rest.
- **Every tab in the bottom bar can be reached.** Tabs that do not fit go under a +N more menu at the end of the bar that marks busy and unread tabs, and the open tabs always stay visible.
- **Long project names no longer crowd need rows.** A long worktree name ends in an ellipsis, so the row's detail stays visible.
- **Projects with many agents stay short in the rail.** Past six agents a project lists five, open and waiting ones first, and a +N more row opens the full list in place.
- **Short toasts after Fetch and rebase.** The toast names each failed project with its reason when there are up to three, and otherwise names three and counts the rest; its copy button holds every project's reason and output.
- **The desktop demo no longer lists a commit twice in Review.** Commits waiting to be pushed in the demo appeared under both Not pushed and Shipped. They now appear only under Not pushed, as they do with real data.
- **The desktop app lists every project in one scrolling list.** Projects past the first 40 now appear in the rail like the rest and open with one click. Git history is still read in the background for at most 40 projects. A project you open, and the last three you opened, are read at once, and Review says the history is being read until it is.
- **The desktop self-test waits for the window instead of timers.** Its wheel, message-box and Timeline tooltip checks now wait until what they check is drawn, so they no longer fail on a busy computer.
- **The desktop app trusts a `box.ssh` server's host keys in its approval panel.** Approving a review with a new `box.ssh` host used to send you to `coop approve` in the app's console. Now the panel lists each host with the client key it uses, and after you press Approve, Coop reads the servers' host keys and the panel shows them against your `~/.ssh/known_hosts`. It asks Coop's questions in a terminal's order: whether to use the one key your SSH agent holds now in place of an approved key it no longer holds, whether to trust the keys, and whether to pin a key that differs from `known_hosts`. The save pins only the keys shown: if a server offers other keys by then, nothing is saved. A host you don't trust stays out of the approval, as in a terminal. For programs, `coop approve --json` lists these hosts in `ssh_after_yes` instead of `needs_terminal`, `coop approve --digest <digest> --host-keys` reads the keys, and `--yes` takes the answers with `--host-keys-digest`, `--trust-host-keys`, `--trust-changed-key` and `--use-agent-key`.
- **A fork's access review opens in the desktop app's approval panel.** Review access on a fork's refused box now shows the fork's own review beside the Network page, titled with the fork, and Approve saves it for the fork's checkout only. Before, it ran `coop approve` in the app's console.
- **The desktop app approves a project's MCP servers and `uses:` dependencies.** When either changed since you approved it, the project shows in Needs you, and its approval panel lists each server's command line and variables and each dependency's checkout, start policy and ports, next to the network review when one waits too. One Approve saves them all. Before, the app did not show them, and only `coop approve` in a terminal could approve them. For a program, `coop approve --json` now carries them as `uses` and `mcp`, which the digest covers, and `coop status --json` names them in `unapproved`. A dependency that does not resolve is in `uses_problem` and in `coop status --json`'s `problems`, and holds no other review up.
- **The desktop app adds a project's missing service rules itself.** When a project's services have no network rules, Add rules now opens the app's approval panel with the rules Coop would add, and Add and approve writes them to `.agent/project.yaml` and approves them. Before, it ran `coop approve` in the app's console and waited for you to type `y`. For a program, `coop approve --json` now carries that offer as `service_rules`, with a digest, and `coop approve --digest <digest> --yes` adds and approves exactly those rules. It refuses with exit 1 when the offer or the approval it adds to changed since, and it saves no approval when anything else in `.agent/project.yaml` changed by then. A service whose port Coop can't tell is listed with the rule to add by hand. The document's `version` is now 2, because a pending review may have neither `approve` nor `file_access`.
- **Sending to the Super agent no longer stalls the window.** The app writes the project's brief on the message's own thread just before it reaches the agent, skips conversations that have not changed, and the daily cleanup reads saved conversations one at a time.
- **The Super agent drawer reaches every need.** When a project has more than eight things waiting for you, the drawer's list ends with a "+N more" link that opens Needs you for that project.
- **The Super agent sees other projects' active work first.** Its brief lists each other project's in-progress and blocked tasks before its todos, and says how many tasks it left out.
- **The Timeline counts and reaches every finished task.** The Done group shows the true count, a "+N more finished in this window" row lists the rest, and only rows on screen are drawn so big projects stay fast.
- **Task Activity shows the newest log entries.** It lists the last 40 entries of log.md, with a row that says how many earlier ones exist and opens the file.
- **The blocked-attempts chart stays right for long histories.** Past 120 days each bar covers several days, so its count and its click filter match.
- **The Timeline stops re-reading old run history.** The desktop app now reads a run file again only when it is new or has changed, instead of parsing every file every 20 seconds.
- **Long fork reviews page their lists.** The file, commit and branch lists in a fork's review draw one page at a time with a way to show more, and the Files section always shows its count.
- **Long check runs no longer grow the desktop app's memory.** The fork review keeps the lines it needs to read each check's result and trims the rest, with a line saying how many earlier lines are not shown, and it reads the output once instead of on every frame.
- **The Review header hides its divider when there is nothing to land.** A fork with no landing action no longer shows an empty line under its header.
- **`coop down` finishes releasing filesystem protection on a busy computer.** Under heavy load, `coop down` could stop the services and then report "Filesystem custody retained … context deadline exceeded" until you ran it again. The release now has its own 60-second limit instead of what the network and volume cleanup left of a shared 15 seconds.
- **Fork advice no longer runs an agent's Git hooks on your computer.** When a fork needs you to rebase, reset or check it by hand, the Git commands Coop prints carry the same `-c` settings Coop's own Git uses, so the fork's hooks, fsmonitor, pager, editor and signing programs don't run. Filter and merge drivers in the fork's Git config still run, and the advice says so.
- **The desktop app remembers which screenshots you opened.** A screenshot you open in the viewer, or compare with another, gets an eye in its corner, and a finished task's card counts its screenshots you have not opened. The new Screens view lists finished tasks with unopened screenshots, newest first, each view's before and after side by side; Mark seen and Mark all seen clear them, and Show seen lists the rest. A screenshot drawn again after you opened it counts as new. The Super agent can open the Screens view on the tasks it names, in its order, instead of building a page of screenshots.
- **`coop doctor` counts network records nothing removes.** It lists, by kind, the files in Coop's network folder that no retention rule removes, with their count and size. Coop still removes none of them.
- **Editor sessions' network records expire.** The run records of a filtered `coop acp` session are removed together 90 days after its last box ended. A session with a box still running keeps every record.
- **Task-ID completion offers the tasks a command can act on.** `coop tasks unblock` completes blocked tasks, `release` todo and in-progress ones, and so on. Any part of an ID completes when no ID starts with it, and zsh lists each task's title beside its ID. If you saved the zsh script, run `coop completion zsh > ~/.config/coop/completion.zsh` again.
- **Find tasks and ideas by label, project or text.** `coop tasks ls` takes `--label`, `--project` and a word to match in a title or ID; `coop backlog ls` takes the word and `--project`.
- **Long todo lists no longer push work off screen.** `coop tasks` and `coop tasks ls` show the next ten todo tasks in the order the loop takes them, then the command to see the rest; `--todo` or `--all` lists every one.
- **`coop tasks ls` shows what just finished.** The five completed tasks it lists are the ones finished most recently, not the newest created.
- **Faster shell prompt and task listings.** `coop prompt`, `coop tasks ls` and task-ID completion no longer read every finished task's file, so they stay fast as the archive grows.
- **Long task files open smoothly.** The task panel parses a file's text once, not on every frame, and again when the file changes.
- **New task handles many projects.** With more than five projects, the New task form picks the project from a list you can filter.
- **The label filter fits on one line.** The Tasks page shows the most used labels, and "+N labels" opens every label with a filter.
- **Task cards keep labels tidy.** A card shows three labels, a long one is shortened with its full name on hover, and "+N" lists the rest.
- **The Tasks board stays fast with many projects.** It sorts and filters its lists only when something changes, and builds cards only for the columns on screen.
- **Jump to any file in a diff.** In the desktop app's review, click the viewed count to list every changed file with its viewed mark and size, filter it by typing, and choose one to scroll the diff to it. The next-unviewed jump moved to the arrow beside the count.
- **Read long lines in a diff.** The wrap button above a diff in the desktop app wraps long lines so every character can be read, and the app remembers the choice.
- **Agent notes stay fast on big diffs.** A conversation's notes find their code in the open fork's diff with one lookup, only for that fork's own conversation, and code read from a file is read again after you open different work.
- **Faster review of large diffs.** The desktop app no longer rebuilds a diff's rows and copies its comments on every frame; it does that work only when the diff, its comments or its folds change.
- **Following a log starts at the current run.** `coop fork logs -f` and `coop loop logs -f` start where the latest run began instead of replaying every earlier run; add `--all` to follow from the first run.
- **`coop fork ls` ends with a summary.** The last line counts the forks and names the ones that failed, conflict with your branch, or are ready to merge, so a long listing doesn't hide them.
- **Fork listings stay fast with long run histories.** `coop fork ls` reads each fork's cost from a per-run cache instead of re-reading every run file, and says when a fork has more than 4,096 run files instead of leaving its cost out.
- **Agents can file a task that waits until a set time.** `tasks_propose` takes an optional `not_before` time, written to the task the way `coop tasks add --not-before` writes it, so the task waits in the queue until then. A time that has passed, an unreadable time, or a time on a backlog idea is refused.
- **`coop tasks watch` uses less CPU while many tasks are busy.** When task files change on every tick, the board re-reads the queues at most every 2 seconds instead of every 0.4 seconds, and still shows each change within about 2 seconds.
- **Every "+ N more" on `coop tasks watch` names the command that lists the rest.** Each line names the command for those tasks, forks or problems, and a board cut at the bottom of the terminal says how many lines it left out.
- **Needs you stays on the `coop tasks watch` board with many forks.** The forks and problems listed under the board show a few lines each, then how many more, so a long list no longer pushes the tasks waiting for you off the screen.
- **`coop stop` tells boxes apart.** Its list of running boxes now shows each box's age, fork and task in aligned columns, cut to the terminal width.
- **`coop eval runs` shows the 10 newest runs.** With more, it says how many and points to `coop eval runs --all`, which lists every run.
- **`coop secrets ls` fits the terminal.** A secret with many hosts shows the first two and how many more; the new `coop secrets ls --json` lists every host, never a value.
- **`coop net runs --all-projects` shows each project's 25 newest runs.** A project with more runs says how many and points to `coop net runs --all`; only the listed runs' evidence is read. `--json` still lists every run.
- **Long network reports stay readable.** `coop net inspect` and the stats after a filtered run list the first 10 peers, unattributed endpoints and blocked addresses in each group, then how many more there are and `coop net inspect <id> --json` to see them all.
- **The desktop app gives back memory as you browse tasks.** Conversations you have left and read are let go and reload from disk when you open the task again; one with an unsent reply or answer, a running agent or a save in progress stays.
- **Long agent conversations scroll smoothly.** The task panel, the Super agent drawer and a fork's review draw only the messages near what you see.
- **Sending to an agent no longer hitches, and saved conversations stay small.** The desktop app saves a conversation in the background, waits for those saves when it quits, and keeps every message, but only the newest 1 MB of what its commands ran and returned.
- **Long agent conversations no longer slow every frame.** The desktop app stopped copying a whole conversation each time it redraws.
- **The desktop Review page shows a fetch or a push while it runs.** Fetch and rebase and Push show a pulsing dot and say what they are doing until they finish. Fetch and rebase pulls every project in view at once and reports them in one message, with git's reason for each project it could not rebase, such as a branch the remote no longer has, instead of git's fetch output. The Shipped list ends with a row of changing characters while older commits are still to load.
- **A fork whose project tracks a hidden file can be rebased.** When a fork's reviewed commits need a rebase and its box hides a file Git tracks, such as a committed `.npmrc`, the fork's loop now rebases it on your machine, because Git in the box refuses to. No agent runs for it, the fork's hooks and Git drivers do not run, and the box still cannot read the hidden file. A clean rebase gets the check pass and the full review; on a conflict the rebase is aborted, the fork is left unchanged, and Coop prints the conflicting files and the `git rebase` command to resolve them yourself.
- **The desktop Network page no longer shows a project's approved rules as waiting.** A git worktree of a project needs its own network approval. While one waited, the project's rules read "Needs approval" even after you approved them. A rule's state now comes from the selected project's own approval, and only its own request marks rows "Needs approval". With all projects shown, no project's waiting rules are drawn as rows. The approval panel names the repository of a worktree, such as "infra · worktree of blitz-infra".
- **`coop init --check-tools` checks a restricted-network project in the image its agents run.** For a project with filtered networking, including one not set up yet on a host whose default is filtered, it starts that image through the filtered launcher with no network access: no rules, no agent account, no services, and none of the project's SSH hosts, secrets or `uses:`. If that box cannot start, every row says why and what to run (`coop net setup`, `coop build`); the check never falls back to the open image.
- **The Network page says how many connections a run made.** The connections list shows the true total and links to the run's record for older ones, and the record counts every connection and loads more, a page at a time, as you scroll.
- **The desktop app's network page stays small over long runs.** Ended network records, their box links and map animations are cleaned up while loops run, so its memory no longer grows for days.
- **The desktop app no longer hides projects past 40.** Projects you added and projects with a box running always appear, recently used ones come next, and the rest are listed under "N more projects" at the foot of the sidebar, where a click adds one.
- **The desktop app stays light while boxes run.** It rebuilds its project data only when a project changes, not on every network or container update, so many live boxes no longer slow the window.
- **A console line with no end no longer slows the desktop app.** Output with no newline is kept to its last 16 KB, marked where it was cut.
- **A `--task` run whose task waits for the host says so.** When the worker hands a requested task to a host session, `coop loop --task` now closes with "Waiting for a host session", the task file and its `coop tasks resume` command, instead of "None of the requested tasks could start". It exits 1, like any run that ends on a host wait.
- **Closed sessions' network records expire.** Coop kept every network run record and policy snapshot of a filtered agent session forever, so they piled up on a host that runs many sessions. A session closed or discarded more than 90 days ago now has its run records and its snapshot removed together by the session service's storage cleanup, under the same rule an ordinary run's record expires by: every run is sealed, owes no cleanup and ended more than 90 days ago. A quarantined session keeps them.
- **Approval messages say what changed.** `coop net`, `coop approve`, a refused launch and the desktop app say "Network rules changed since your last approval.", "Network rules are not approved yet.", "Unrestricted internet access is not approved yet.", "API secret use changed since your last approval." or "SSH servers changed since your last approval.", in place of ".agent/project.yaml requests changes to network access." and its variants.
- **The desktop Network page names each project that waits for your approval.** Below the counters, a panel lists every project in view whose new runs wait for approval, with what changed and a Review button that opens the request beside the page.
- **`coop fork rm` deletes an older fork that is a git worktree.** A fork from an older Coop build whose folder is a linked git worktree stopped rm with `coop-primary-snapshot.json: not a directory`. `rm --force` now deletes it in one command and removes the worktree entry git keeps for it in the project, so `git worktree list` no longer shows it.
- **Delete old task lock files by hand.** `coop tasks rm --old-locks` lists the empty task lock files that name no task, such as the ones Coop's tests left in September: how many, where, and when they were created. It deletes them once you confirm, skips any lock in use, and never runs on its own.
- **The desktop Review page lists every commit.** Shipped now lists every pushed commit of the checked-out branch, not only the commits of the last 15 days that closed a task, and reads older commits as you scroll to the end of the list. Commits waiting to be pushed stay under Not pushed. A commit that closed a task has a green check that names the task on hover. A commit older than a month shows its date.
- **`coop init --check-tools` says to rebuild when `.tool-versions` changed since the build.** A tool whose pinned version the box image lacks shows the reason and `coop build` as the next step.
- **Optional API secrets.** A `box.secrets` entry can be a mapping with `optional: true` and `requests:`. When an optional secret is not saved on the machine, the box starts without its variable: the launch prints a line with the `coop secrets add` command, and the agent's instructions name the missing secret. A filtered run does not allow its requests while it is missing. `coop approve` marks optional secrets, and turning `optional` on or off needs approval again: the name then reads `(now optional)` or `(now required)`. Secrets in the list form stay required.
- **Retrying `coop down` no longer extends the wait for a create Docker may still finish.** When Docker did not answer a filtered box's create, its cleanup waits 10 minutes before treating the missing container as never made. The wait counted from the last change to the box's record, which each retry of `coop down` or `coop up` moved, so it never ended while you retried. It now counts from the create, and the refusal says when it ends.
- **A filtered box keeps running while a busy computer slows its network gateway's replies.** The gateway's liveness check counted an answer later than 2 seconds as a stopped gateway, so a loaded computer could end a dev server with `the network gateway failed 5 liveness checks in a row`. A late answer now gets the same 3 minutes as a slow Docker. A gateway that refuses the check, or that Docker finds stopped, still ends the run after three checks in a row. The gateway image changed, so the next filtered run checks the network setup again.
- **API secrets no longer send a box's calls to its Compose services through the proxy.** With `box.secrets` set, `NO_PROXY` and `no_proxy` now list the services in the project's `compose.yaml`, so a plain-HTTP call such as `http://gcs:4443` reaches the service instead of a 403 from co:op's proxy. A project's own `NO_PROXY` workaround for this can go.
- **An editor session's dev server is reached from the project's other boxes.** The box the session's browser link reaches takes the host URL's address while it serves, and the others follow when the link moves. The session's other boxes still start in open and filtered mode when another box holds the address, and a session never takes it from a `coop up --serve` box.
- **A producer's boxes get the URLs of the projects that use it.** A project's dev server can allow the projects that use it, for example in its CORS list: its boxes and services get `COOP_CONSUMER_URLS`, the serve URLs of every consumer whose `uses:` you approved on this computer joined by commas (empty when none), and `COOP_CONSUMER_<NAME>_<PORT>_URL` for each consumer port. `coop uses` in the producer lists them. A consumer approved while the producer runs appears after the producer restarts.
- **A project's other boxes reach its running dev server.** While `coop up --serve` runs, the project's other boxes (coop claude, coop run, loops, editor sessions) reach its dev server at the same localhost URL your browser uses, with `COOP_SERVE_URL_<port>` set, and their instructions say whether it is running. A fork's boxes reach the fork's own dev server. A filtered box reaches it only when the dev server runs filtered too. The networks this uses go when their last box ends, or 30 days after their checkout is deleted. Needs Docker Engine 28 or later.
- **The project MCP Playwright example starts.** Its `command:` now names `playwright-mcp`, the program `@playwright/mcp` installs, and the example pins `@playwright/mcp@0.0.87`, the version it was checked with.
- **Coop removes the Docker volumes and images of projects gone for 30 days.** Coop now labels each project's cache volume and images with its folder. Once a project's folder has been gone for 30 days, the daily cleanup removes its cache and box.private volumes and its images, and removes leftover per-run services of any checkout whose Coop process is gone. Database volumes are never removed automatically: `coop doctor` lists them with the command that removes them. Cache volumes made by earlier versions carry no label and are not removed.
- **Coop reclaims more of its image and helper leftovers.** It reclaims old coop-filesystem images, removes the image an open-mode rebuild replaced, removes leftover network helpers of runs whose Coop process is gone, and drops its records of images that no longer exist.
- **The daily cleanup removes filesystem helpers of any workspace whose Coop process is gone.** That includes service containers, and stopped services that kept a helper waiting.
- **The desktop app removes unused message attachments.** Files attached to a project conversation are removed once they are a week old and no saved conversation or draft names them.
- **The desktop app cleans its own caches.** Once a day it removes cache files unused for 30 days, saved status of projects that are gone, and conversations of tasks that no longer exist.
- **The desktop timeline marks each release.** A line at each release tag runs through its project's rows, labelled in the project's header row; close releases share one label, and its tooltip gives each tag's date and time and its commits and tasks since the previous release.
- **Coop removes task-lease records of deleted repositories.** Once a day, the task-lease records of task queues whose repository has been deleted are removed.
- **Discarding a session removes its fork's lock file.** Coop also removes unused fork lock files and fork-record folders that hold nothing, once a day.
- **Coop keeps fewer hidden-files records.** A launch that hides no files keeps no hidden-files record, and Coop now removes, once a day, the hidden-files records and service approvals of checkouts that have been gone for 30 days.
- **Coop removes agent folders of repositories gone for 30 days.** An agent's per-repository folders (native and editor homes, with their conversation history) are removed once the repository's folder has been missing and the folders unused for 30 days. A repository on a disk that is not attached, or one a running box uses, keeps them.
- **A complete `coop usage` check removes everything in its cache it did not use.** That includes folders with names Coop never writes, such as a sync tool's conflicted copies, and empty folders.
- **`coop tasks done` removes a `tmp/` folder that came back in other done tasks.** It removes up to 20 per completion in the same queue, skips a task whose folder changed in the last day, and leaves `artifacts/` alone.
- **The desktop timeline shows commits that wait in a fork.** A task's commit that waits in a fork shows as a ring with a dashed line to now, and its tooltip says "In fork <name>, not landed" and what the fork waits for. Once the change is on main, it is drawn once and says "from fork <name>". A checkout branch's commit already on main says "on main as <sha>".
- **A new fork starts with your project's `uses:` and `mcp:` approvals.** A fork, including one recreated with `--fresh`, now gets your project's `uses:` and `mcp:` approvals and your `coop uses set` answers, copied once when you create it. Before, every fork ran without the project's dependencies and MCP servers until you ran `coop approve` in the fork. Approvals you give your project later don't reach an existing fork, and a fork whose `project.yaml` differs still asks.
- **The desktop timeline shows when each commit reached main.** A commit's filled dot now sits where its change reached the main branch, followed through re-signs, rebases and cherry-picks. A ring marks when it was written, joined to the dot by a line when it waited to land. A commit not on main shows the ring alone. The tooltip says "On main since …", "Committed on main" or "On <branch>, not on main".
- **`coop up` waits for a `start: auto` dependency by its progress.** The wait counts from when the dependency's dev server starts, not from when `coop up` launches it. It keeps waiting while the dependency writes output, gives up after a minute of quiet or 15 minutes past its ready timeout, and shows the dependency's latest output line at a terminal. A new `ready_timeout` on `serve.ports` entries and `uses:` entries sets the wait (default 2m); the consumer's value wins. After `coop approve` changes the ports a project uses, `coop up` offers to restart a dependency it started earlier, or prints `coop down --with-deps && coop up` when there is no terminal.
- **A project can declare MCP servers in `.agent/project.yaml`.** Under `mcp:` (command, args, env), only that project's boxes run them, next to your own servers, after `coop approve` shows them and you confirm; a change asks again. A server with the name of one you configured (in `mcp.json`, your Codex, Grok or Antigravity config, or a Claude editor session) never replaces yours. URL servers, `$` and values that look like credentials are refused.
- **The desktop timeline's commit tooltip shows the commit's facts.** Hovering a commit on the timeline shows when it was written, how many files and lines it changed with its three biggest files, who made it (co-authors and author), and whether it is in a tag, pushed, or not pushed yet.
- **A fork task stuck on its own commit from an older run can be released.** A fork task left in progress over its own commit by a run that stopped before its final review's verdict, under Coop 17.1 or earlier, can now be released: with the fork stopped, run `coop tasks unblock <id>` at a terminal to accept the commit at the fork's HEAD. The fork's next worker closes the task over it and goes to the final review.
- **`coop fork review` of an isolated fork lists the fork's own commits, and shows a conflict without `--gate`.** The review lists the fork's own commit ids, not those of its private rebased copy. A review without `--gate` of an isolated fork that conflicts with your branch now prints its commits, counts and the two ways on, and `--json` prints them with `checks.state` set to `conflict`, so the desktop app's Review page can show the fork.
- **`coop fork review` keeps the rebase rows after a later conflict.** "Round N is round M rebased onto …" and the "written for round N, before the rebase" note marks now stay after a later conflict is recorded for the fork, from a gated review or a merge. A round keeps its rebase in its own record; rounds reviewed before this release show no rebase rows.
- **`coop fork stop` and `coop fork rework` name both `task.md` files when both changed.** `coop fork stop`, `coop fork rework` and a fork run that finishes an interrupted blocked hand-back now print the paths of both `task.md` files when the project's file and the fork's copy both changed, as `coop fork` already did. For a blocked task the project path printed is now the file in its blocked folder; before, it was a path that no longer existed. Feedback sent with `coop fork rework` to a stopped fork no longer stops the fork's next run with "task.md changed in the project and in the fork" when you edited neither file, and an edit you made only in the project's file before sending the feedback is still copied into the fork's copy.
- **A task taken back because its archive changed during a review can close again.** When a task's archived folder changes while the final review runs, the loop puts the task back in progress. If Coop had already accepted the task's commit and that commit is still HEAD, the next loop run now closes the task again without a new commit. Before, only `coop tasks done` on the host could close it, and a fork's copy of a task has no such command, so its worker could only rewrite the accepted commit. The review's error names which tasks the loop finishes itself.
- **`coop init --plan --json` says when your `.tool-versions` was never committed and the box Dockerfile copies it.** A fork starts from your last commit, so its box could not be built without the file. The notice gives the command that commits that one file; `coop init --commit` still commits only the files setup wrote. `--pin-tools` no longer writes through a `.tool-versions` that is a symbolic link: it leaves the link and its target as they are, and the plan lists the lines to add to the target yourself.
- **`coop fork review` keeps the rebase lines in later review rounds.** A round 3 on top of a rebased round 2 shows `Round 2 is round 1 rebased onto main at <commit>` and the checks reported for round 2's commit, and notes keep the mark `written for round N, before the rebase`, with the earliest round the task's record is unchanged since. `--json` adds `reviewed.rebase.round`, `reviewed.rebase.commit` and `notes[].written_for_round`.
- **`coop fork review` of an isolated fork records a conflict with your branch.** `coop fork ls` then shows `conflicts with your branch` instead of ready to merge. With `--gate` the review prints its summary with the fork's own commits, files and line counts, then the two next steps that work for an isolated fork: change your branch and run `coop fork merge <name>`, or `coop fork rm <name> --force`. `--json` prints the same with `checks.state` set to `conflict`. Before, the review failed with no summary and no JSON. A review whose rebase has no conflict closes a conflict an earlier merge recorded, so `coop fork <name> --loop` stops refusing because of it.
- **A fork no longer undoes edits you make to a task's `task.md` in the project while the fork holds the task.** The `rank` line is always the project's, so the order you set stays when the fork hands the task back or merges. Text you change while the fork works, or while its finished task waits for review, is kept: `coop fork merge` keeps your text when the checklist in the project's file is the one the fork ticked. If the checklist differs, the merge lands nothing and prints both `task.md` paths; make the checklist lines in the project's file the same as in the fork's copy, then merge again. When a fork hands a task back and `task.md` changed in both places, `coop fork` prints both paths at once.
- **`coop init --commit` includes a `.tool-versions` that `coop init --pin-tools` changed.** A first fork then builds its box with the pinned tools. A `.tool-versions` you edited yourself is not included. When the commit is made and the Git index cannot be updated, the printed command now names only the committed files (`git reset -- <files>`), so your other staged changes stay staged.
- **`coop-delegate` can fall back in a project that tracks a hidden file.** In a box, a tracked file that co:op hides (such as `.npmrc`) reads as modified, so the wrapper took the project for changed and never tried the next agent. It now leaves out exactly the hidden paths, which the box gets in `COOP_HIDDEN_TRACKED`, and still stops on any other change and on a Git command that fails.
- **The task queue's README and the box's host-wait message name `coop tasks resume`.** They told a person to remove the `needs_host` line by hand. `coop init` writes the new README text in a new project.
- **The desktop app's Review page can start the rebase of a conflicting fork.** A fork whose reviewed commits conflict with the project branch has **Rebase the fork**, which starts the fork's own agent in the background (`coop fork <name> -d`). The text on the held **Merge** button names it. An isolated fork, which cannot rebase, gets no such button.
- **`coop init --add-instructions` offers the new text when its section in your `AGENTS.md` is from another version.** `coop init` says when an update is available. `coop init --add-instructions` shows the removed and added lines and asks before it writes. co:op offers this only for a section nobody edited, which it checks with a hash on the section's first line; an edited section stays as it is. `coop init --plan --json` gives the old section as `choices.instructions.replaces`.
- **Setup works in a project whose `AGENTS.md` is a symbolic link.** `coop init` and the desktop setup page stopped there with "Coop cannot set this project up as it is". co:op now keeps the link, sets up the rest of the project, and says that it did not add its instructions because `AGENTS.md` is a link. It does not replace the link and does not write to the file it points to.
- **A task that waits for the host shows its host steps in the desktop app.** The open task lists **Build the box** with **Show the Dockerfile** while the project's box has to be built, **Approve network access** while a network request waits, and **Continue the task**, which runs `coop tasks resume` once neither is left.
- **The desktop app commits the setup files and checks the box's tools.** After setup writes its files, the setup page lists the ones the last commit lacks, and **Commit the setup files** commits only them. **Run in a fork** in a project that still has such files asks first: **Commit them and start**, **Start without them** or **Cancel**. The setup page also has **Check the tools in the box**, which shows each detected language as found or missing with the commands that add it.
- **`coop init --commit` commits the setup files, and only them.** A fork starts from the last commit, so setup files that are not committed are missing in the project's first fork. `coop init --plan --json` now lists them as `git.uncommitted`, with `git.uncommitted_digest`, and `coop init --apply` prints both with the commit command. `coop init --commit` shows the list and asks before it makes one commit named "Set up Coop"; `coop init --commit <digest> --json` commits the files the plan listed and refuses when they changed since. Other staged, changed and untracked files stay as they are. The commit runs no commit hook and is not signed. It refuses outside a repository, below the repository's top folder, during a rebase, merge, cherry-pick or revert, and when Git has no `user.name` and `user.email`.
- **`coop init --check-tools` checks the project's tools inside its box.** It runs the version command of each language co:op detected in the project, in one box with no network access, and lists each tool as found, missing, failed or unchecked. It runs nothing from the repository, builds no image and installs nothing: when the image is not built, the rows are unchecked and the output gives the build command. A missing tool's row gives the `.tool-versions` lines and commands that add it, or the path of the box Dockerfile. It exits 0 when every tool is found and 1 otherwise; `--json` prints the same rows. `coop init --plan --json` shows the last result as `tool_check` while the image, `.tool-versions`, the box Dockerfile and the tool list are unchanged.
- **`coop tasks resume <id>` continues a task that waited for a host session.** It removes the `needs_host` line from the task's `task.md`, and from the fork's copy when a fork holds the task, and prints each file it changed. It changes nothing else in the file. It refuses while a box works on the task, while another running agent session holds its claim, and for a task with no `needs_host` line. The loop and `coop fork` now print this command when a task waits for the host. `coop status --json` has a new `box_build` field, set while the project's box Dockerfile has to be built before a box with restricted network access can start: it gives co:op's reason and the command to run.
- **The desktop app shows which commit and round of a fork passed review.** A fork's Review page has a **Reviewed commit** block: the commit and round that passed review, whether that round is a rebase and onto which commit of your branch, the checks the agent reported for the rebased commit, and a fork commit that is not reviewed yet. Notes written before the rebase are marked with their round.
- **A fork that waits for a host session names both task files and keeps your edits.** When a fork's task waits for a host session, `coop fork` now prints the path of both `task.md` files: the project's and the copy the fork's agent reads. A plain `coop loop` names its one task file. Text you change only in the project's `task.md` is copied into the fork's copy when the fork resumes, and is no longer replaced at the next hand-back. If the text changed in both files in different ways, the fork starts no box and names both files so you can make them the same. Before, the loop said `remove needs_host from task.md` without a path, and notes written only in the project's file were dropped.
- **A gated fork review that conflicts shows the fork's own changes.** `coop fork review <name> --gate` showed `0 files · +0 −0`, no file list and an empty diff whenever the fork conflicted with your branch. It now shows the fork's commits, files, line counts and diff, in words and in `--json`.
- **A clean gated review clears a conflict that no longer holds.** When `coop fork merge` refused a fork for a conflict and your branch then changed so the fork applies again, `coop fork ls` kept showing `conflicts with your branch` even after `coop fork review <name> --gate` rebased it cleanly. That review now closes the recorded conflict, only for the exact fork commit and branch commit it rebased, only for a plain conflict, and only while no box of the fork runs.
- **A fork review says which commit and round passed review.** After a merge conflict, `coop fork review` showed the worker's original notes next to the rebased commit with nothing to tell them apart. The review now has a **Reviewed commit** section: the commit and round that passed review, whether that round is a rebase and onto which commit of your branch, the checks the agent reported for the rebased commit (or `none`), and any fork commit that is not reviewed yet. Notes whose task record is unchanged since the round before the rebase are marked `written for round N, before the rebase`. `--json` carries the same as `reviewed` and `notes[].before_rebase`.
- **`coop init --add-instructions` adds co:op's instructions to your own `AGENTS.md`.** For a project that already had an `AGENTS.md`, co:op used to say to move the file aside and copy your text back by hand. The new option prints the section first and asks before writing; the default answer is no, and a no leaves the file as it is. On a yes the section goes after your own text, between two marker lines. Your text, `CLAUDE.md` and Compose files are not changed, and running it again adds nothing. The desktop app's setup page offers the same: **Show the change** puts `AGENTS.md` among the files to read, with your text and the added section, and nothing is written until **Write these files**; **Leave AGENTS.md as it is** takes it back. A file edited after the preview is not written. When `AGENTS.md` is a link, is hidden from the box, is too large, already has one of the section's headings, or has an edited co:op section, co:op changes nothing, says why, and prints the section for you to add yourself.
- **Two `--egress open` boxes started together both start.** In a project with `serve:` ports, two open boxes started at the same moment could both find the host port free, and Docker then refused to start the second with `port is already allocated`. Now one of them publishes the port and the other starts with the `Could not publish box port` warning, as it would have a minute later. Neither waits for the other.
- **A starting box says how many hidden paths Git tracks.** Under **Protecting secrets**, the row now reads `1 secret path hidden from the box, 1 tracked by Git` when a hidden path is in the repository. Git in the box shows such a path as modified. The row is unchanged when no hidden path is tracked.
- **A box tells its agents which tracked files it hides.** When a project tracks a file that secret protection hides, such as `.npmrc`, Git in the box shows it as modified, and `git diff --quiet HEAD` stops with `cannot hash` and exit status 128 although the project is clean on your Mac. Each agent's instructions now list those paths and give `git status` and `git diff` commands that leave exactly those paths out. They state that an exit status other than 0 or 1 is a failed check, and that the commands say nothing about the hidden paths. The loop's work and rebase prompts point to the list. The hidden files stay unreadable and unchanged.
- **The desktop app files a setup task for a new project.** When setup writes co:op's files into a project for the first time, **Open the project** now also files the task `Set this project up so its checks and its app run in the box`. The task tells the agent to work in rounds: write the tool versions, the box Dockerfile, the Compose file, the ports, the checks and the network rules; run the project's own install, build and checks in the box; start the app and save a screenshot; then write the commands that work into `AGENTS.md`. Nothing starts until you run the task. **Suggest a first task** is removed, and a project that already had co:op's files gets no default task.
- **A fork can close a task whose final review was interrupted.** When a fork's run ended after co:op accepted a task's commit but before the final review gave a verdict (the reviewer's provider failed, or the worker was killed), the next run took the task back and its worker could close it only by rewriting the accepted commit. The next run now lets the worker close the task again over that exact commit, and the final review runs as usual. This applies only while the fork's HEAD is the commit co:op accepted, with the same change, message and files. A task folder still cannot hold symbolic links: the refusal, the work prompt and `AGENTS.md` now say to create virtual environments, `node_modules` and similar trees under `/tmp`.
- **A gated fork review records the conflict it finds.** `coop fork review <name> --gate` rebases a temporary copy of the fork onto your branch. When that conflicted, it printed the conflict and recorded nothing, so `coop fork ls` and `coop fork <name> --loop` still said the fork was ready to merge. Now `coop fork ls` shows `conflicts with your branch` (state `conflict` in `--json`), and the review prints the next commands: `coop fork <name> --loop` to rebase and review, then `coop fork merge <name>`. The record counts only for the exact fork commit and branch commit the review rebased. The review still changes neither your checkout nor the fork.

- **Fewer false task warnings.** `coop status` and the desktop app no longer warn that a box's "task binding is missing or ambiguous" when a status read happened while a loop was moving that task between its folders. Such a read is taken once more. When the mismatch is real, the problem names the task: no task in the queue matches it, or how many do. The desktop app says that in a sentence with the task, what happened and the command that shows the queue, and keeps the execution ID.
- **Find missing service files in Needs you.** `coop net`, `coop status --json` and `coop approve --json` name the files a project's approved services need and the host does not have, before any run: one row for each file with the service and its path in the repository (`services_missing_files` in JSON). The desktop app lists each under Needs you with a button that shows the project's folder, and on the setup page's sandbox line. The check only looks whether each file exists.
- **See the Java version the project declares.** Setup shows the Java major version a project already declares. When Maven properties or Gradle's toolchain and `sourceCompatibility` name one plain version and agree, the notice names it and its files and says the distribution and patch release are still to choose. Declarations that differ or are computed are reported as not known. `coop init --plan --json` adds `major` and `major_files` to the toolchain.
- **Check the source of a Go version.** The setup plan says where a proposed Go version comes from. When it is the `go` directive in go.mod, the plan says this is the oldest release the module supports, that a newer release also builds the files and runs the tests that require it, and how to use another release before applying. `coop init --plan --json` reports the same as `detected.toolchains[].source`. The desktop app shows the text with the question.
- **Fetch missing history during setup.** The desktop app's project setup warns about a shallow clone whose history Coop cannot read. The Git line says that no task can run there yet and offers **Fetch the full history**, which runs `git fetch --unshallow` in a console, and **Check again**. The sandbox line no longer says the first task starts at once in such a checkout. Setup and writing tasks still work. `coop init --plan --json` reports it as `git.history_unreadable`.
- **Start filtered boxes together.** Two filtered boxes started at the same moment in one checkout no longer fail with "Docker container mutation failed; outcome unknown". One box gets the workspace's host ports and the other starts without the host link, as it does when started later. When Docker refuses to start one of Coop's network helpers, Coop says which helper, names the host port when a port is the cause, says that nothing started, and gives the next command. When Docker does not confirm the start, Coop points to `coop net runs` and `coop net recover`.
- **Jump to the setup files.** In the desktop app's project setup, **Look at the files** moves the page down to the file list it opens. Before, in a short window or above an open console, the list opened below the bottom edge and nothing on screen changed except the button. The project the files are written to is named beside **Write these files**.
- **See which tasks can start now.** On the desktop app's timeline, a queued task that waits on nothing starts at now, beside every other such task. Before, queued tasks were drawn one after another, each at least 46 pixels long, so in a wide range a task that could start at once looked days or weeks away. A task that waits on another still starts after that task's bar, and one with a start time at that time. Rows keep the order a loop takes them. **queue empties** is still the time one run needs to work the queue, and it no longer moves later when you zoom out.
- **Edit an answer before sending.** In the desktop app, a blocked task's decision card shows each option as a row to press and a **Use recommendation** button. A press puts the whole text in the answer field and sends nothing: you read or edit it, then press **Send answer**. The option the recommendation names is marked **Recommended**. Before, only options written as `- A.` got a control, and it filled in the letter alone.
- **Name the recommended option.** Coop letters the options of every decision it writes (A, B, C) and requires the recommendation to start with the letter of the option it picks. `coop tasks block` and the box's `tasks_block` tool refuse a recommendation that names no option, and the task stays where it was. The task snapshot gains `recommended` for each question. Decisions that are open already keep working: theirs is empty unless the recommendation names a lettered option.
- **Find missing service files before launch.** Coop names every file a project's services need and the host lacks before a filtered box starts: one line for each, with the service and the path in the repository. Before, the launch failed after the image and ports were set up, named one file per try and printed an absolute host path. `coop up` prints the same lines, and an editor session shows them in the thread and starts its box once the files exist. A command whose rules grant no service is not affected.
- **Check fork history before taking work.** A fork loop started in a shallow clone, with `coop fork <name> <agent> --loop` or `-d`, is refused before Coop makes the fork or takes a task, and the refusal names `git fetch --unshallow`. Before, Coop made the fork, assigned the task and reported the start, and only then refused the history. A fork that exists and is shallow is refused the same way and left unchanged, and its refusal says to fetch the full history into your checkout and start a new fork before `coop fork rm`. Coop still requires the full history. When a failed command has one next step, the desktop app's message now includes it.
- **Review a blocked connection.** In the desktop app, **See how to allow** on a blocked host shows the checkout the request came from, the host, how it was asked and on which port, the rule to add, and the steps after it: approve the change, then start the run again. It also says that changing nothing keeps the host blocked and that a fork that exists needs its own approval. A request from a fork's box opens that fork's record and its project file. Before, the panel could show only the host and a count.
- **Get a suggested rule for HTTPS.** `coop net blocked` proposes a rule for a host name refused on port 443 in a run that has no TLS rule, labeled as the likely fix. Before, a refused `npm install` in such a run got no rule to add.
- **Copy task details.** In the desktop app, the text of a task's detail can be selected with the mouse and copied with Cmd+C: the description, the subtasks, the decision and its answer, and **Where it stands**. Before, only an agent's messages could be.
- **Keep the setup build context small.** `coop init` writes `.agent/Dockerfile.dockerignore` beside the box Dockerfile it generates, and the setup preview shows it. The file limits the build to `.tool-versions`, the one file that Dockerfile copies, so an added or edited test no longer asks for another `coop build`. A changed pin or Dockerfile still does. A project set up earlier gets the file on its next `coop init` while its Dockerfile is the generated one. Coop leaves an ignore file that exists as it is, and writes none beside a Dockerfile a person wrote or changed.
- **Follow backlog investigations.** In the desktop app, the detail of a task an agent is investigating says that it is filed in the backlog and whether the investigation waits, runs or stopped, and that **Move to todo** sends it to the loop as it is. Before, its card stood in Todo while the detail said only `Backlog`. **Needs you** no longer says unsigned commits were `Made in a box`: Coop does not record where a commit was made.
- **Recheck sandbox changes.** The desktop app's setup page marks **Project sandbox** done only for the plan it last checked. When a language is pinned or the box's Dockerfile changes during setup, the line goes back to building, the build starts again, and it turns green once Coop confirms a run starts in the new image. Before, it kept `Built and checked` from the earlier plan and the first run refused to start. The warning that the box cannot build a language shows once.
- **Start with a signed-in agent.** The desktop app starts an agent that has an account signed in. With only Codex signed in, a new task's investigation, a fork's conversation and **Auto review** show and start Codex. Before, they showed Claude Code, asked for its sign-in and left the work waiting. When a saved choice names an agent that is signed out now, the app uses a signed-in one and says so.
## 17.1.0

- When the container runtime is slow to list a project's containers, as it can be for a moment after the Mac wakes, the desktop app says so in a sentence. Before, it showed `containers: context deadline exceeded`.
- The desktop app's Homebrew cask is `coop-app`: `brew install --cask protectoratehq/tap/coop-app`. The old name, `co-op`, still works. `brew install protectoratehq/tap/coop` installs only `coop`, on macOS or Linux, with its man page and Bash and Zsh completions. Install one of the two: both link `coop` into Homebrew's `bin`.
- `coop update` leaves a `coop` that Homebrew installed as it is, says to run `brew upgrade coop`, and still rebuilds the box image. The daily update notice skips it, as it skips the desktop app's `coop`. `coop update --check` says `Run brew upgrade coop to update Coop.` for it, and `Update the app to update Coop.` for the desktop app's `coop`. Before, it offered `coop update` for the desktop app's `coop`, which `coop update` does not replace.
- The Zsh completion that releases ship as `completions/_coop` completes on the first Tab when Zsh loads it from `fpath`, as Homebrew installs it. Before, the first Tab completed nothing. Sourcing it from `~/.zshrc` works as before.
- A session API job can give each Compose service its own memory cap: with a worker that advertises `project-service-memory:1`, set `runtime.service_memory_bytes`, from 6 MiB through the box limit. The job is then charged the box's memory once plus that cap for each service. Without the field, every container is charged the box limit as before.
- A new private checkout keeps read access to the service inputs Coop verified when the project's services were approved. Before, a service in such a checkout could fail to read them at startup.
- The desktop app offers **Suggest a first task** in the Todo column of a queue with no task. Before, the new task form opened by itself, filled in, as soon as a project's setup ended.
- The desktop app's sidebar marks **Network** with **Approve** while a project's network access waits for approval.
- The desktop app's setup page builds a project's sandbox by itself as soon as the project's files are there and Coop's own image is built, also for a project with its own Dockerfile. Before, such a project waited for **Prepare now** unless the page had written its files.
- The desktop app's setup page no longer shows the **Super agent** tab of another project beside its build and sign-in tabs.
- The desktop app opens a project's setup page again when it was closed with that page open. Finished steps show as done, and a build the quit stopped starts again. Before, the next start showed the welcome page or the project list, and a project whose files were written skipped the rest of its setup.
- The desktop app's setup page keeps every account's sign-in button on its line. Pressing the account whose sign-in is running shows its panel again, and pressing another stops that sign-in and starts the new one. Before, the buttons were gone once a sign-in started, so a wrong press had no way back.
- A project's setup page in the desktop app has the window to itself, also when other projects are listed. Before, the sidebar stayed beside it with pages that had nothing of the new project.
- **Leave the demo** in the desktop app is under the list of projects, in the color that marks simulated data.
- A project whose `.coop-network-approval` names state this computer no longer has, as after `~/.local/state/coop` was removed or the checkout came from another computer, is now treated as a project Coop has not seen: a launch asks for approval, and `coop approve` replaces the marker. Before, every launch stopped with `Coop's private authority store is missing` or `is not the file Coop made for it` until you removed the file by hand. A marker copied from another checkout on this computer, one in the place of an approved checkout, and one not in Coop's format are refused as before.
- The desktop app keeps a project's setup page open when the project of the last window is listed. Before, the app narrowed to that project a few seconds after the start and closed the setup page in the middle of a build.
- When a project's network approval can no longer be checked, as after Coop's state folder was removed, an agent's conversation in the desktop app says so with **Remove the old approval and review again**. Before, it showed coop's error with the commands to type.
- The desktop app's agent menu shows the agents each preset runs. One with no account signed in is marked in yellow, and its preset cannot be chosen until every agent it names is signed in: pressing it opens **Accounts**.
- When the desktop app's setup page opens the project, it closes the tabs of its builds that worked. A build that failed keeps its tab.
- The desktop app's setup page builds a new project's sandbox by itself once its files are written, and marks **Project sandbox** done when the images are already built. A project that brought its own Dockerfile still waits for **Prepare now**, because the build runs that file. A project Coop already set up shows **Project files** as done with nothing to look at.
- `coop init --check --json` reports `image.built` for a filtered project with a box Dockerfile: whether a run would start without `coop build`.
- The desktop app adds a project Coop already set up even when it cannot preview the setup's changes, as with a project whose Coop folders are large. Before, it showed `Could not preview the changes` and did not add the project.
- The desktop app's setup page marks **Project files** done for a project Coop already set up, and goes on to the sandbox. Files a newer Coop would add are offered there with **Look at the files** and written only on **Write these files**. Before, the page stopped at those files as if the project were new.
- The desktop app's setup page builds everything a sign-in needs before the sign-in: the sandbox image, then the images and checks of filtered networking (`coop net setup`). Before, the first sign-in built the second part itself while the person waited. The build has its own line above the sign-in, its panel has no line to type an answer in, and the last line is named **Project sandbox**.
- In the desktop app's setup page, closing the tab of a sign-in or a build ends that step, so the buttons come back. Before, the page stayed on `Signing in…` with no way to continue.
- The desktop app shows the welcome page whenever no project folder on this Mac would be listed. Before, a settings folder synced from another Mac, or a list left by an earlier start, kept the empty window with `Looking for projects…` in place of it.
- The desktop app's **Accounts** page lists every agent, signed in or not, with **Sign in** beside one that has no account and **Add an account** beside one that has. A sign-in that worked closes its tab and says `Signed in to Codex`.
- In the desktop app, a conversation shows `This project's box needs a build` once when a thread opens with its first message. Before, it showed the notice twice.
- The desktop app's empty pages and lists have a picture, a sentence that says what fills them and, where there is one, the button that does it: **Add a project** on the Tasks page and in the project list.
- Setup recognizes Python, Ruby, Java, PHP, .NET and JavaScript projects. `coop init`, `coop init --plan --json` and the desktop app name the language and say the box cannot build it yet. When the project names its version, in `.python-version`, `.ruby-version` or `global.json`, setup offers to add it to `.tool-versions` for the box; otherwise it names the lines to add, such as `java <version>`. `detected.languages` in the plan lists every language found. A project in any other language is set up as before, and its tools go into the box through a `.tool-versions` you write.
- When the container runtime is not running, the desktop app says so in one line, such as `OrbStack is not running`, with a **Start it** button. Before, it showed `Docker did not answer` and the failed `docker ps` command with its error for every project.
- With no AI account signed in, the desktop app's **Accounts** page offers a sign-in button for each agent, the rail's **Accounts** line reads `Sign in`, **Needs you** lists `No AI account is signed in`, and the agent menu of a run offers **Sign in to an account** in place of agents that cannot start. Before, the page said `coop login <agent> signs one in.` and the menu offered claude and codex.
- The desktop app's **Review** list has **Fetch and rebase**, which runs `git pull --rebase` in each project shown that follows a remote and skips a project whose loop is running.
- In the desktop app, the 30-day estimate reads `–` when there is none, and the Network tile reads `0 allowed · 0 blocked` when no box is behind the filter.
- The desktop app starts building the sandbox by itself when it sets up a project on a Mac that has no box image yet, as soon as the container runtime runs. The **Sandbox** line shows a progress bar and the step the build reached, and **Show the build** opens its output. A sign-in waits for the build, because it runs in the sandbox. Before, the first sign-in built the image and showed Docker's output in the sign-in panel.

## 17.0.0

- The desktop app's **New task** form can start an agent that describes the task. **Create and investigate** files the task in the backlog, where no loop takes it, and asks an agent in the task's conversation to read the code and write the task's context, acceptance criteria, approach and subtasks. The agent is told to change nothing outside the task's folder. When its reply offers the task for todo and asks nothing, the task moves there. When it asks a question, the task waits for your answer. When the agent could not start, your next message in the task's conversation starts the investigation. With Backlog chosen the button reads **Save and investigate**: the idea stays in the backlog, and the agent's reply has a button that moves it to todo. Investigating is the form's main button until Context, Acceptance criteria and Approach are all written, and the plain **Create task** or **Save idea** is in its menu; with all three written the two swap. A form with only part of them goes to the agent with what you wrote. Two investigations run at a time. Until the task moves, its card is in Todo and reads **Investigating**, **Waiting to investigate** or **Waiting for you**.
- An agent in the desktop app can offer to move a backlog task to todo: its reply then has a **Move … to todo** button, which runs `coop backlog promote`.
- The desktop app sets a project up from its window. A first launch shows a welcome page with **Open a project** and **Try a demo project**. A new project's page checks Git, the container runtime and an AI account, shows every file setup writes with its content, writes them only after you press **Write these files**, and prepares the sandbox. `make desktop`, `make desktop-dmg` and `make desktop-release` build the app with its own `coop` inside, as a disk image, and signed and notarized. **Install Command-Line Tool** in the app menu links that `coop` for a terminal and never replaces one installed another way. A release build carries the Sparkle updater: it checks a signed feed once a day and installs only after you press Install. The app needs macOS 13 on Apple silicon.
- `coop init --plan --json` prints every file setup would create or change, with its text, and writes nothing. `coop init --apply <digest> --json` makes exactly those changes, and prints the new plan instead when the project or the options changed since. `coop init --check --json` reports whether Git, the container runtime and the box image are ready. The desktop app and setup agents use these to show a project's setup before it happens.
- Each release now carries the Mac desktop app: `co-op-<version>-macos-arm64.dmg`, built and attested by the release workflow from the same commit as the archives. A release becomes public only after both are on it. The app is signed with a Developer ID and notarized, so it opens like any other downloaded app. It checks for a new version once a day and installs it only after you press **Install**.
- In the desktop app, a task's **Changes** list shows four rows and scrolls when the task has more commits, and its title says how many there are. Before, a task with many commits left no room for the sections under the list, and the commits at the bottom could not be clicked.
- In the desktop app, a task's conversation tells its agent the task's new folder with the next message after the task moves, once per move. Before, after **Create and investigate**, a claim or a close, the agent looked for the task in a folder that was gone. The conversation shows the message as written.
- Stopping Coop with Ctrl-C or a kill while a launch updates the Coop box now ends the image build too, and says `Stopped updating the box`. Before, Coop exited and left `docker build` running with no owner.
- The desktop app starts a loop in a panel whenever the start builds the project's box image first, where the build shows and can be stopped: the first start, and a later one after a changed `.tool-versions`, a Coop update or a removed image. `coop init --check --json` says which with a new `image.rebuild` field. Before, such a start sat behind a single "Running…" message for many minutes. Other starts run quietly, as before.
- Setup now offers to put the project's language into the agents' box. When the box cannot build a language the project uses and the project names its version, such as `go 1.27` in `go.mod`, `coop init --plan --json` carries a `tools` question and lists the missing languages under `detected.toolchains`. `--pin-tools` answers yes: the pin in `.tool-versions` and the box Dockerfile become planned changes. `coop init --check --json` now names `coop build --egress filtered` as the command to prepare a filtered project that has a box Dockerfile, so the app's **Prepare the sandbox** step builds it; before, it ran `coop net setup` and the first task stopped at the unbuilt Dockerfile. The desktop app's setup page shows the question with an **Add to the box** button. Before, a new Go project's first task stopped because the box had no Go. A project that names no version gets a notice with the lines to add.
- `coop update` leaves the `coop` inside the desktop app alone and says to update the app. Replacing that file would break the app's signature.
- The `/sweep` skill and `AGENTS.md` now say a sweep is finished when no todo task can start and nothing is in progress. A task that waits on another task or on a future `not_before:` time is skipped and named in the report. Before, the text said to continue until `00_todo/` was empty, which a waiting task never allows. The Stop hook already skipped such tasks.
- A final review or final verification that runs in parts keeps the number of parts its first part named. Before, a part planned right at the prompt limit no longer fit once an earlier part reopened a task, so the banners read `Part 1 of 2`, then `Part 2 of 3`. The first split now leaves 4 KB free in each part, and later parts keep the planned count while they fit. The total still grows when a later prompt outgrows its part.
- Closing, blocking or reopening a task now replaces a `Status` or `Next action` value in `state.md` that wraps over several lines as a whole. Before, only its first line changed, so a closed task read `Next action: none` followed by the rest of the old sentence. A paragraph, list or heading after the value stays.
- `coop usage` now prices requests of Codex's automatic approval reviewer (`codex-auto-review`) instead of counting them as unpriced, which made the whole 30-day estimate `partial`. OpenAI publishes no price for that name, so co:op uses the GPT-5.6 Luna rates: Codex runs that model for the same review on an API key.
- `coop tasks edit <id> --before <other>` and `--after <other>` move a todo task next to another todo task in the same queue. It takes that task's priority, and each todo task of that priority gets a `rank:` line, so the loop, a fork and Up next take them in the new order. A task without a rank comes after the ranked ones, `--priority` clears a task's rank, `coop tasks lint` names a rank that is not a positive number, and `coop tasks --json` and `coop status --json` report `rank`. Dragging a queued task on the desktop app's timeline now uses it.
- `coop codex:gpt-6.3-astra` now starts GPT-6.3 Astra in a terminal and in an editor session: boxes ship Codex 0.177.3, and editor sessions use Codex ACP 2.14.1. When `coop models` can't read an account's catalog, GPT-6.3 Astra leads Codex's examples. Codex 0.177 also makes GPT-6.3 Astra the default in its bundled model list, so a Codex run that names no model can now start it.
- Each time co:op moves a task into or out of `50_blocked/`, it adds a line with the time to the task's `log.md`, such as `Blocked at 2026-12-12T20:56:06Z on question 1` and `Unblocked at 2026-12-12T21:10:00Z`. `coop status --json` and `coop tasks watch --json` list these periods in each task's `blocked_periods`, with the `question` number and the `since` and `until` times, so a task's earlier periods outlast your answers. A blocked task's `standing.since` is now the time it was blocked, not the last change to its folder. Tasks blocked before this version have no periods until they are blocked again.
- `coop net check <ip> --run <run>` now says a connection to an approved Compose service's address, on a port its `service:` rule allows, would be allowed by that rule, as the run's firewall allows it. Before, it called that address protected or not allowed. Runs started before this version keep the old answer, because their records don't keep the service addresses.

- A filtered run whose agent connects to an approved Compose service, such as a database, no longer raises a critical "the agent opened a connection outside the gateway's capture" alert for that connection: the network monitor now counts it as the approved service traffic it is. The gateway image changed, so the next filtered run checks the network setup again.
- Boxes now run Node.js 26.15.0 on Debian 13 (trixie), up from Node.js 24.24.0 on Debian 12 (bookworm). The Debian tools in the box move with it, such as OpenSSH 10.0, Git 2.47, Python 3.13, GCC 14, OpenSSL 3.5 and the PostgreSQL 17 client. A project's `.agent/Dockerfile` now installs Debian 13 packages, and asdf builds the tools in `.tool-versions` with GCC 14. `coop update` on an open or offline project pulls the newest `node:26-trixie-slim`. The first launch after upgrading rebuilds the box image, and the next filtered run checks the network setup again.
- `box.private` in `.agent/project.yaml` lists checkout folders, such as `node_modules` or `.next`, that each box keeps in a Docker volume of the checkout's own. The box installs its Linux dependencies and writes build output there, never reads or writes the folder on your computer, and keeps the files between runs. Each fork has its own volumes, which `coop fork rm` deletes. No `coop approve` is needed. co:op refuses `.git`, `.agent`, links and hidden folders. See [private folders](docs/box.md#private-folders-boxprivate).
- In a box, `localhost:<port>` reaches a `uses:` dependency's dev server at the URL the browser uses, with open and filtered networking alike and on Docker for Linux too, over a private network Coop makes for the two projects. The consumer's boxes and the producer's box that holds its stable serve ports, such as `coop up --serve`'s, join it; it has no route to the internet or to the computer and no IPv6, and needs Docker Engine 28 or later. A filtered consumer reaches only the producer's ports its variables name, and a filtered producer accepts only those from it and opens no connection into it. A filtered box that can't join the network as planned doesn't start. When both boxes run with open networking, the network sets no limits between them, and a consumer reaches whatever the producer's dev server reaches. A producer running before the dependency was approved must be restarted once, and each box the consumer starts says so until then; withdrawing a dependency also takes effect when the producer restarts. `coop down` removes the networks that no box is on and no starting box is about to join. Before, only an open box on Docker Desktop or OrbStack reached the producer, through `host.docker.internal`, and a filtered box got no `uses:` variables at all. See [another project's dev server](docs/networking.md#another-projects-dev-server). The gateway image changed, so the next filtered run checks the network setup again.
- An `optional: true` dependency whose checkout doesn't offer a name one of its variables uses, such as a branch that doesn't name the port yet, leaves that variable unset, and `coop uses` warns with the names the checkout offers. Before, `coop uses`, `coop up` and `coop approve` stopped in the consumer.
- Boxes now ship Claude Code 2.1.346, Codex 0.177.3, Antigravity CLI 1.5.30, Grok 1.0.106, Node.js 24.24.0 and Playwright 1.66.0. Editor sessions use Claude ACP 0.117.1 and Codex ACP 2.14.1. The first launch after upgrading rebuilds the box image. The gateway image changed, so the next filtered run checks the network setup again.
- When `coop models` can't read an account's catalog, its examples now include Gemini 4 Carbon and Neon for Antigravity, and Grok 4.7 and 4.6 for Grok. `coop usage` prices Gemini 4 Carbon, Neon, Hydrogen and Argon, and GPT-6.3 Astra.
- `coop usage` prices Gemini 3.8, 3.7 and 3.6 Flash at Google's promotion rates through 2026-12-31 and at its standard rates from 2027-01-01 ($1.50 input, $0.15 cached input and $7.50 output per million tokens), each request at the rate of its own time, so a 30-day estimate across the change is right on both sides. Gemini 4 cache writes, which cost 1.25 times input from 2027-01-12, are still estimated as input: Antigravity's history doesn't count them apart, and the billing export has the exact cost.
- The filesystem and network helper images install glibc with the fix for CVE-2026-136270, and the network image installs OpenSSL 3.0.2-0ubuntu1.31. The gateway image changed, so the next filtered run checks the network setup again.
- Breaking: Coop no longer reads `COOP_REPO`. Coop works on the project of the folder you run it from, so `cd` to the project first. A shell that still sets `COOP_REPO` gets an error with the command to run instead, even when it names the current folder, and `coop.conf` refuses the line as a retired setting. Coop read the path again on every run, and a box that could replace a link on that path could make the next run mount another folder, such as `~/.config`. Commands Coop prints for another folder, such as approving a fork's network access or building its box from the project, now read `cd <folder> && coop …`, and the tasks board's restart of that fork's loop starts with `cd <project> &&`.
- `AGENTS.md` names `.agent/tmp/attachments/` as the folder for files a person hands to an agent with a message. An agent reads them where the message names them and never commits one. A fork has its own.
- [`coop fork rework <name> "<feedback>"`](docs/forks.md#request-changes) sends your feedback to a fork's agent and starts the fork's loop in the background with its saved agent and options. For a fork ready to merge, its newest task reopens with the feedback, or the task `--task` names; the reviewed version stays in history and can't be merged until the loop fixes the task and the fork's final review passes again. For a stopped fork with a task in progress, that task takes the feedback, and a fork working on no task gets a new project task made from it, assigned to the fork before any other loop can take it. Coop adds it to the task's `task.md` under `## Feedback`, as `coop tasks reopen` does. `coop fork ls` shows the request until the fork has a new reviewed version, and `coop fork ls --json` and `coop status --json` carry it as `requested_changes`. `coop tasks reopen` of a task a fork holds now names this command. A fork can no longer be named `rework`.
- Loops, reviews and editor sessions use the `uses:` dev servers you run and never start one. A dependency with `in_loops: private` gives such runs no variables, because Coop doesn't start a dev server per run yet, and the run's instructions say so. A fork uses the main checkout's dependencies, approval and `coop uses set` answers. `coop fork ls --json` lists each approved dependency's variables under `uses`, and names unapproved ones in `problems`.
- Boxes and Compose services get the `env:` variables of the project's approved `uses:` dependencies, each also as `COOP_USES_<NAME>_<VARIABLE>`. A service that sets the variable itself keeps its own value, with a warning. A box's instructions name a dependency that isn't running. Dependencies `coop approve` has not reviewed give a run no variables, with a warning.
- `coop up` starts the `uses:` dependencies marked `start: auto` that are not running. It runs `coop up --serve` in each producer's checkout and waits up to 2 minutes for the ports the variables name, checking an HTTP `ready:` path for a 2xx or 3xx answer. When a producer stops first or isn't ready in time, `coop up` prints the last lines of its output, the log file and the command to start it yourself. The producer keeps running after the consumer's `coop up` ends. `coop down --with-deps` stops the producers this project's `coop up` started and runs `coop down` in their checkouts. Coop refuses `start: auto` dependencies that form a cycle and names it. `coop up` refuses dependencies that `coop approve` has not reviewed.
- `coop uses` lists the projects this one uses, from `uses:` in `.agent/project.yaml`: the checkout or URL each resolved to, whether its ports answer, and the value of each variable. Coop looks in `path:` when that checkout's Git remote is `repo:`, then among the projects you ran Coop in. `coop uses set <name> <folder|URL>` picks one on this computer, `coop uses set <name>.<key> <value>` sets a value a remote URL can't give, and `coop uses unset <name>` removes both. A dependency that is not found stops with the `git clone` command, unless it is `optional: true`. `coop approve` lists each dependency, with its checkout or URL, start policy and ports, each as its host port and the producer's own port, and asks again after any change. Without a terminal, `coop approve` fails while they are not approved.
- `.agent/project.yaml` takes `serve.ports` entries with a name, such as `{port: 5173, name: api, ready: /health}`, a `provides:` list of values that are not secret, and `uses:`, the other projects whose dev servers this one uses with the variables it takes from them. See [using another project's dev server](docs/box.md#using-another-projects-dev-server). Coop refuses a repeated port or name, an unknown key in a port, a `ready:` that is not `tcp` or a path, a `scheme:` other than `http`, `https`, `ws` or `wss`, and any `provides:` or `uses:` value with `$`.
- A browser on your computer opening a filtered box's `serve:` port no longer counts as an unexpected agent connection. Each such connection marked the box's network enforcement as unknown in `coop net inspect`, and one dev-server session suppressed 1,897 of these alerts, which could hide a real one. An agent's own unexpected connection, and another container reaching the served port, still count. The gateway image changed, so the next filtered run checks the network setup again.

- When the loop stops with `Task completion was not confirmed`, the task's `log.md` now records it: the cause, any open checklist items, and the commands to inspect the task and continue. Before, the stop was only in the terminal.
- When an editor session's box exits by itself and Coop starts it again, the session's standby boxes for the other signed-in providers start again too, once the new box is up, and `coop status --json` lists them with the role `warm`. Before, a standby box that could not start at that moment, or one that had exited unseen, left its provider without a standby box until the next provider switch, so that switch started a box from scratch. `COOP_ACP_WARM=0` still turns standby boxes off.

- `coop fork rm <name>` ends a merge of the fork that stopped partway when the fork's folder is gone, and prints whether the fork's commits are already in the project. Their `review/<name>` branch is deleted when the project holds it. The fork's tasks return to the queue with `--force`, as for any fork whose folder is gone; for commits that landed, close them with `coop tasks done`. Before, `coop fork merge` named `coop fork rm`, and `rm` refused for the stopped merge.
- [`coop tasks reopen <id> "<feedback>"`](docs/loop.md#reopen-a-finished-task) returns a finished task to todo with your feedback. Coop adds it to the task's `task.md` under `## Feedback`, quoted, with one new subtask, and the next worker reads it before anything else. The task keeps its one commit with the `Coop-Task` trailer, and its fix is one more commit without the trailer, or none, as after a final review's reopen; the final review checks both. A fork does not take a reopened task; `coop loop` in the project works it, with the feedback in front of its prompt. `--json` prints the reopened task for a program.
- [Secrets](docs/secrets.md#filesystem-protection-contract) now says that with eBPF protection a box can create a secret-named file, such as `.env` or `id_ed25519`, before you save it on the host, or delete one and create it again. The box still can't read it, but a host tool that writes into the existing file keeps the box's permissions, so other accounts on the computer may read the secret. Run `chmod 600` after saving a secret into such a file.
- When a worker's close is refused and its corrections end without closing the task, `Task terminal correction stopped` now says why: the cause, such as the task staying in progress after both corrections, and the worker's last refused `tasks_complete` or `tasks_block` call with its reason. The same entry goes to the task's `log.md`, and the stop names `coop tasks path <id>`. Before, it named no cause and wrote nothing to `log.md`.
- A pending final review whose stored `signoff.prompt` or `verify.prompt` is too long for a box can run again: set a shorter prompt in `.agent/loop.yaml`, then run `coop loop --reread-prompts` in a terminal. For that run, the review uses the prompt in `loop.yaml` in place of the stored one. Before, the review kept its stored prompt, so every run failed the same way, and `The final review prompt is too long` named no command. It now names this one when a shorter prompt can fit. The stored prompts stay with the pending review. The option needs a terminal, can't be combined with `--detach`, and isn't available to a fork's loop.
- A fork's candidate review whose tasks don't fit one reviewer prompt runs in parts. Before, its box failed to start with `argument list too long`. The parts run one after another, each reviewer with its own share of the tasks, and the heading and the live bar name the part. The findings of every part are reworked together after the last part, and the candidate is approved only when every part passes. When the review instructions don't fit with even one task, no reviewer starts, and `The candidate review prompt is too long` gives their size and how much of it is `signoff.prompt` with its `{loop.*}` variables filled in.
- `coop up --serve` starts the project's dev server. Set `serve.command` in `.agent/project.yaml`, such as `command: npm run dev -- --host 0.0.0.0`. In an open project, the command starts the services as `coop up` does. It then runs `serve.command` in a box, as `coop run -- <command>` does, with the `serve.ports` at their host ports, the `COOP_SERVE_URL_<port>` variables and the URLs printed, and streams its output. Ctrl-C stops the box and leaves the services running. In a filtered project, the box starts the services its approved rules name, as `coop run` does. `serve.command` is split like `gate:`, never run by a shell, and must be one line of at most 4096 bytes. Coop refuses an empty or multi-line one when it reads the file.
- `coop up --serve --watch` keeps the dev server running. It starts the command again when the box's build files, the Compose file or a file the new `serve.watch` globs match changes, such as `watch: [config/*.json]`, and after a crash, 1 second later, then twice as long each time, up to 30 seconds. In an open project it rebuilds the box, as `coop build --egress open` does, or starts the services again first. A filtered project's restart uses only a build you approved. Under `--watch` the command reads no terminal input, and Ctrl-C stops it with exit status 130. `serve.watch` takes up to 32 globs relative to the repository, and Coop refuses one that is absolute, leaves the repository or lacks `serve.command`.
- A filtered box keeps running while a busy computer slows the network gateway's proxy. The gateway stopped itself when its proxy's readiness check timed out three times in a row, about three seconds, and a loaded host can take that long: a dev server and another project's loop box ended that way four minutes apart, the dev server with `the network gateway failed 5 liveness checks in a row`. The gateway now stops only after three minutes of such timeouts, and the box's network stays filtered meanwhile. When Coop ends a run because its gateway stopped, the message names `coop net inspect <run>`, which says why. The gateway image changed, so the next filtered run checks the network setup again.
- A final review whose tasks don't fit one reviewer prompt runs in parts instead of stopping with `The final review prompt is too long`. The parts run one after another in the same round, each reviewer with its own share of the tasks, and each reopens only its own. The banner and the live bar name the part. The tasks any part reopened are worked after the last part, and the round counts once toward `signoff.rounds`. A run stopped between parts resumes the remaining parts in the same round. Final verification runs in parts the same way. A review that stopped with the old error resumes in parts on the next `coop loop`. The error remains only when the review instructions don't fit with even one task, and then it gives their size and how much of it is `signoff.prompt` with its `{loop.*}` variables filled in.
- `coop fork <name>`, `coop fork <name> acp`, and `coop fork logs`, `merge`, `review`, `open` and `path` with a fork's name refuse a fork that `coop fork ls` shows as `partly removed`, before they run Git in its folder. They print `Fork <name> was only partly removed` with `Finish removing it: coop fork rm <name>` and exit 2, or 1 for `acp`. Before, they said there was no such fork when its folder was gone. When its folder held only empty folders, `path` printed it, `open` opened it, `logs` printed the fork's log, and the others failed later with an error from Git. A folder that holds only empty folders and is not partly removed gets `No fork named "<name>"`.
- `coop fork ls` shows a fork whose folder is gone, or holds only empty folders, while Coop still keeps its record of the fork as `partly removed`, with `Finish removing it: coop fork rm <name>`, and `coop fork ls --json` and `coop status --json` give it the state `partly-removed`. Shell completion offers its name after `coop fork rm`. Before, it was `status unavailable`, with two warnings. `coop fork logs` with no name, `coop fork merge --all`, `coop prompt` and shell completion for other commands now pass over a fork folder that holds only empty folders, as `coop fork ls` does. When a merge's rebase stops on a conflict, listing the conflicted files no longer rewrites the fork's Git index.
- `coop fork rm <name>` removes a fork's record of its last check run when nothing else of the fork is left. Before, it said there was no fork of that name and kept the record.
- An agent with mount protection also doesn't start when the project holds a hidden symlink that leads to a path that is not hidden, such as `.env` to `notes.txt`, with the same message and rules as with eBPF protection. This includes such a link inside a hidden folder. Before, mount protection never checked these links, and a file the host saves as `.env` is written to `notes.txt`. A service with mount protection still doesn't check them.
- `coop up` prints every line of a launch refusal drawn as a block, such as the list of hidden links that lead to paths that are not hidden, with its fixes. Before, it printed only the first line, which named one link and no fix. Joined with another failure, such as cleanup that could not finish, the whole text of both is printed. An editor's box already wrote the whole refusal to the agent log.
- With eBPF protection, an agent or service doesn't start when the project holds a hidden symlink that leads to a path that is not hidden, such as `.env` to `notes.txt` that an earlier box made, or `.env` to `/Users/you/keys/app.env` or `../main/.env` outside the project. This includes a link named in a spelling the disk treats as a name on the list, such as `x.tfvarſ`, which a Mac opens for `x.tfvars`, and a file or folder named that way is now hidden from the start as well. The message names each such link and where it leads. Before, such a link was never checked: a file the host later saved as `.env` was written to `notes.txt`, and the box read it. A relative link to a hidden file or folder in the project, to a missing name inside a hidden folder, or to another filename on the built-in list in the link's folder or a folder above it, such as `apps/web/.env` to `../../.env`, works as before.
- `coop fork merge` reads only the tasks it lands, as `coop tasks done` does: with 2,300 archived tasks, its check that nothing changed while it moved a task to done took 1.1 seconds per task and takes 0.01. `coop tasks done` also reads the Git history once instead of twice, and runs 5 Git commands instead of 9.

- `coop fork rm <name> --force` ends a fork's assignment of a task whose whole task queue folder was deleted and not added again. Before, it failed with `lstat <queue>: no such file or directory`.

- On a Mac, a commit whose `Coop-Task` trailer names a task in another letter case, such as `THEIRS`, no longer gets a note written to the `log.md` of the task `theirs`. `coop loop` writes that note only to a task folder with exactly the trailer's name.

- A fork whose assigned task folder was deleted, replaced or lost its `.coop-task.json` now stops its loop with `Fork <name> cannot take its next task`, names the task, and shows `coop fork rm <name> --force`, the one command that ends that assignment. Before, it stopped with `recover assignment <id>: canonical task is missing` or a file-read error and named no command.

- `coop tasks done`, and a box's `tasks_complete` of a task other than its own, read only the task they close, so they take as long with 2,300 archived tasks as with none: `coop tasks done` took 1.1 seconds there and takes 0.14. The close still checks its task in every state for a change while it closes it. Before, it also checked every other archived task for a change during the close; a running `coop loop` still checks them. While such a close runs, and after one failed or was stopped once it began to write until a loop of this version starts in that queue, an older Coop refuses to close a task or start a loop there with `completion window index ... has unsupported version 2`, and an older loop already running there stops with that error. A close refused before it wrote anything leaves nothing behind.
- A fork's assignment to a task whose folder was deleted and added again no longer stops the other forks' loops: they skip that task and take the next, as `coop loop` does. Before, every other fork's loop failed with `<id> was assigned to fork <name> on an earlier folder of this task`. `coop fork rm <name> --force` also ends a fork's assignment to a task whose folder was deleted and not added again; before, `coop fork rm` failed with `owned task is missing from its canonical queue`. `coop fork rm` names both as tasks whose folder was deleted.
- On a Mac, a box's task tools refuse a task ID in another letter case than the task's folder, such as `THEIRS` for `theirs`. Before, the Mac's disk opened the folder by that ID and the tool checked the task's lease and claims under the ID as typed, so a box could write to a task another process held, and its `tasks_block` renamed the task's folder to that case.
- With both `DOCKER_HOST` and `DOCKER_CONTEXT` set, Coop's direct use of the Docker socket, such as the container CPU and memory in `coop status` and the daemon a `--egress filtered` box is bound to, now goes to `DOCKER_HOST`'s daemon, as `docker` does. Before, it went to the daemon of the context `DOCKER_CONTEXT` names, while Coop's `docker` commands went to `DOCKER_HOST`'s.
- `coop fork ls`, `coop fork ls --json` and `coop status --json` no longer list a fork folder that holds only empty folders, such as a lone `.git`, as a fork in an older format. `coop fork rm` and `coop fork <name>` already counted such a folder as deleted. A fork whose records still name it is listed for those records, with `legacy_generation` false, and a folder that holds a file is listed as before.
- `coop status`, `coop fork ls` and `coop tasks watch` no longer rewrite the Git index of the project or a fork. When the index was out of date, their reads rewrote it and held `.git/index.lock` meanwhile, so a `git commit` in that checkout at the same moment could fail with `Unable to create '.../index.lock': File exists`, and a fork that `coop fork rm` was deleting could get a new `index.lock`.
- When `coop approve` offers to add a box's missing service rules, a yes saves only those rules. Before, it also saved any change to `box.secrets` or to an approved `box.ssh` host made in `.agent/project.yaml` while the question waited, and a new `.coop-network-approval` marker if the old one was deleted then. Now any such change, and every other part of the approval the question did not show, refuses the yes with exit 1, names what changed and saves no approval. The added rules stay in the file, and `coop approve` reviews them with the change.
- A program can review and answer `coop approve` without a terminal. `coop approve --json` prints the review as JSON, with a `digest` of everything a yes saves, and saves nothing. `coop approve --digest <digest> --yes` saves that review only if its digest is unchanged. Otherwise it saves nothing and exits 1. `--yes` adds no service rules and refuses a review with `box.ssh` questions after the yes, such as a new server's host keys, or with a path that is not valid UTF-8. Those stay with `coop approve` in a terminal. Any program that runs as you on the host can now approve a project's network access this way. A box still can't.
- A fork no longer takes a task that a final review reopened, whether the loop stopped before the fix or the task is back in todo; `coop loop` in the project works it, because the review checks the fix against the project's history. Before, a fork could take it and work it as a new task, and its fix, a second commit carrying the task's `Coop-Task` trailer, could not complete the task.
- `coop fork rm <name> --force` ends the fork's assignment to a task whose folder, or whole task queue, was deleted and added again after the fork took it: it removes the fork's claim on the task and leaves the folder there now as it is. A task folder whose `.coop-task.json` was deleted counts as one added again, because on Linux a new folder can reuse the deleted folder's inode. Without `--force`, `coop fork rm` names such a task apart from the tasks it would return to the queue and does not offer `coop fork <name> --loop` for it. Before, `coop fork rm` failed on that claim, and `coop tasks claim`, `release`, `block`, `unblock`, `done`, `rm`, `lease` and `park` of the task failed with `was assigned to fork <name> on an earlier folder of this task`, with no command to clear it. These commands now name `coop fork rm <name> --force`. A box's task tools still refuse the task.
- `coop tasks path`, `claim`, `release`, `block`, `unblock`, `park`, `lease` and `rm` read only the named task's folders when given its whole ID, so they take as long with 2,300 archived tasks as with none: `coop tasks path` took 0.15 seconds there and takes 0.01, `release` 0.18 and 0.02, `claim` 0.23 and 0.08. A slug, a part of an ID or the ID in another letter case still reads the whole queue to rank the matches, and an ID in two states is still refused. A broken or linked folder of another task no longer stops these commands; `coop tasks ls` and `coop tasks lint` still name it. `coop tasks done` finds its task the same way.
- `coop loop logs --task <id>` and `coop fork logs <name> --task <id>` print only the attempts of one task: each attempt's banner, the agent's output and its result, without other tasks' attempts or the reviews. With `--follow`, they keep printing each new attempt of that task while the loop runs. The ID must be a whole task ID that the log or the project's task queues know; any other ID is refused with its name. A background loop and a fork loop now record where each task's attempt begins in their log, in a file next to it, so output written before this version has no task attempts to show.

- With eBPF protection, a box can make a symlink named like a secret only to another filename on the built-in list, in the link's folder or a folder above it, such as `ln -s .env.production .env` or `ln -s ../../.env .env`. Before, a box could run `ln -s notes.txt .env` before the host wrote `.env`: the host's write followed the link into `notes.txt`, and the box read the secret there. Any other such link now fails with `Permission denied`, including a link to `.env.example`, a link through another folder such as `certs/server.pem`, an absolute link and a link to a non-ASCII filename. A `git clone` or `git checkout` in the box that would make a refused link fails at that file and makes the others.
- `coop status --json` answers in about 0.8 seconds in a project with 2,300 archived tasks, four forks and twenty running containers, where it took 2.4 seconds. It reads container CPU and memory from Docker's local socket, twice, 0.2 seconds apart, instead of running `docker stats`, which waits for two of Docker's one-second samples, so `cpu_percent` is the use over those 0.2 seconds. `docker stats` still reads it when Docker has no local socket, when the socket does not answer within two seconds, and when the daemon on the socket knows none of the listed containers. Forks, Git, network records and containers are read while the tasks are read, and `coop fork ls` reads its forks side by side. The document's fields and values are otherwise unchanged.
- A blocked task can wait on several independent questions. Each is its own `# Decision:` section with its own `**Resolution:**` line in the one `decision.md`, and the task returns to todo only once every question has an answer. `coop tasks block <id>` with a question, and a box's `tasks_block`, add it below the open ones without changing them; the same question again changes nothing, and when every question already has an answer the new one replaces them and `log.md` keeps them, as before. `coop tasks unblock <id> "<answer>"` answers the first open question, `--question <n>` answers question `n`, and a box's `tasks_unblock` takes an optional `question` number; while any question is open the task stays blocked and the command lists what is still open. An answer that another question already holds, given without a number while a question is open, is refused until the person names the question, since it may be a retry or the answer to the open one; with every question answered it is a retry. A question, its reasons, options or recommendation may not hold a Markdown heading line or an HTML comment marker (`<!--`, `-->`), which could hide or fake a question in the file. `coop tasks decisions` lists each open question, and `-i` asks them one at a time, saves an answer only to the question its page showed, and skips a question that was removed meanwhile. A resumed worker sees every question with its answer. `coop status --json`, now `"version": 2`, replaces each blocked task's `decision` with `decisions`: one entry per question with `question`, `why`, `options` (a list of strings), `recommendation`, `answered` and `answer`. A `decision.md` with one question reads as before; text above its first question that is not an HTML comment counts as an open question of its own. See MIGRATING.md for what a script must change.

- `gate:` in `.agent/project.yaml` can name several checks, each with its command. `coop fork review --gate` and `coop fork merge` run each check in its own box, in the file's order, keep going after a failed check, and print one line per check with its result and duration, and the exit code of a failed check; a merge needs every check to pass and names the ones that failed. `gate: make check` works as before. `coop fork review --json` has `"version": 2`: `checks.list` gives each check's `name`, `command`, `state` (`passed`, `failed` or `not_run`), `exit_code`, `duration_ms` and the last 256 KiB of its `output`, in place of `checks.command` and `checks.output`. `coop status --json` has `"version": 2` and lists the checks in `checks.list` in place of `checks.command`. Coop records each fork's last check run in its own state, outside the fork, and `coop fork ls --json` shows it as `last_checks`. The checks always come from the parent's `gate:`, never from the fork's. See MIGRATING.md for what a script must change.
- `coop fork rm` removes a fork completely. It moves the fork's folder away from its name before it deletes it, so a deletion that stops partway leaves nothing under the name, and `coop fork rm <name>` again finishes it with the fork's records. A fork folder that holds only empty folders, such as a lone `.git`, counts as deleted: `rm` removes it with the generation record, continue note, log and lock, without `--force`, and `coop fork <name> <target>` makes a new fork in its place. Files that appear at the fork's name after its folder moved away are kept, and `rm` names the command that deletes them. `rm` refuses before its question while a box of the fork other than its background loop is open or waits for cleanup, also with `--force`, and names `coop stop <id>` for each box. Before, a deletion that stopped partway left part of the folder and every record of the fork, `coop status --json` still listed the fork, and only `--force` removed what was left.
- When `coop loop` refuses a task a worker closed with no change (outcome `already_satisfied`, `could_not_reproduce` or `wont_fix`), its rejection or repair alert and the task's `log.md` say that outcome was not accepted and why. When the checkout changed during the attempt, the refusal names the changed path, or the first three and how many more, so an edit from another session can be told apart from the worker's own. Before, the loop said no commit bound the task, and `log.md` got the advice for a missing commit.

- A filtered box keeps running when the computer wakes from sleep. Coop waits 3 minutes for a Docker that does not answer its checks, and that time stops while the computer sleeps, so every moment around a sleep in which Docker did not answer counted toward one wait: after one night every filtered box of an editor session ended seconds after the wake with `the network gateway failed 21 liveness checks in a row`. Each wake now gives Docker the full 3 minutes again. Three checks in a row that the network gateway reports failed, or in which Docker finds the gateway stopped, still end the run, and so does a Docker that does not answer for 3 minutes while the computer is awake.

- An editor session replaces a warm box that exits before a Provider switch takes it, and a switch no longer takes a warm box that has exited. Before, the dead box kept its place and nothing replaced it, so `coop status` listed fewer warm boxes. In a filtered project the switch then said "Coop could not start this project's box" and held the next message for about 30 seconds. Now a switch whose warm box has exited, or exits before it answers, starts a new box at once, with no notice. A provider whose warm boxes exit within 5 minutes of starting three times in a row gets no new one until the session starts its next box.
- With eBPF protection, a box can no longer add permissions with `chmod` to a secret-named file that appeared after it started, or change that file's owner or group. Before, `chmod 644` in the box on a key the host saved with mode 600 during the run changed the host file to 644, so other accounts on the host could read it. Such a `chmod`, `chown` or `chgrp` now fails with `Permission denied`. Setting the permissions a file has or fewer still works, so `ssh-keygen`, `install -m 600`, a write followed by `chmod 600`, `tar -x`, `npm install` and `pip install` work as before. `install -m 644` and `rsync --inplace` create such a file with mode 600 and then add permissions, so they now fail on it, and so does `cp -p` on a Mac. On a Mac, `chown` on such a file also fails when it names the owner the box shows. ACLs are not checked, so on Linux `setfacl` and `cp -p` can still add permissions.
- `coop tasks claim <id>` takes a task added again after its claimed folder, or its whole task queue, was deleted. Before, the claim left on the deleted folder made every claim, release, done and `rm` of that ID fail with `statat .coop-task.json: no such file or directory`, and a fork's loop could assign no task while it was there. Coop now treats that claim as the task's claim. `--force` is still needed over a running process's claim, and for an agent over a person's, and the task's `log.md` names the claim the new one replaced. `coop tasks release`, `block`, `unblock`, `done`, `rm` and `coop loop --preflight` clear it as they clear any other claim, and until then the loops skip the task.
- No box starts in a project folder that is, or holds, Coop's settings folder (`~/.config/coop`, `$XDG_CONFIG_HOME/coop` or `$COOP_HOME`), a settings file or folder kept elsewhere with `COOP_CONF`, `COOP_CONFIG_DIR`, `COOP_PRESETS_DIR` or `COOP_MCP_FILE`, or Coop's state folder (`~/.local/state/coop` or `$XDG_STATE_HOME/coop`), such as a dotfiles repository at `~/.config`. A box mounts its project read-write, so it could rewrite `coop.conf` or Coop's records, and the next launch would use them. `coop run`, `shell`, `acp`, `loop`, an agent, `coop fork` and `coop up` refuse such a project before they call the container runtime, and `coop models --refresh` starts no model probe there. The message names the project and the folder or file it holds, says when a link leads there, and, for settings, names the setting that keeps them elsewhere. Links are followed one at a time, so a chain of links, a link to a folder that does not exist yet, or another letter case cannot hide the folder. Before, a box launch there stopped only when its mounts were checked, with a message about `COOP_RUN_ARGS`. Commands that start no box, such as `coop tasks`, still work there, and `coop status --all-projects` still lists such a project.

- `coop stop <id>` stops one running box of the project, named by its `id` in `coop status --json` `runs` or a prefix of four characters or more that only one box has. The Coop process that runs the box gets SIGTERM, then SIGKILL if it still runs after 15 seconds; `--kill` sends SIGKILL at once. Coop then removes the containers and the record a killed process left, and cleans a box whose process had already ended the same way. Each box of an editor session has its own process, so stopping one, a warm box included, keeps the session. `--json` prints `id`, `kind`, `role`, `pid`, `result` (`stopped`, `killed` or `already_gone`) and `containers_removed`. A box started on another operating system, a process Coop cannot identify and the process that runs the command are refused without a signal. Before, only a background loop and a fork's loop could be stopped.

- `coop tasks done <id>` closes a task nobody ever wrote, such as one made with only a title: every checklist item is still the template's `<…>` text, `state.md` is missing or still the template's, and no commit carries its `Coop-Task` trailer. Before, it was refused for its open checklist and its template `state.md`, and only `--force` at a terminal closed it. The task's `log.md` says it was closed without ever being written, and `coop tasks lint` accepts it. A task with a real checklist item, a filled `state.md` or a commit is refused as before, and so is every close from a box's task tools or the loop.

- `coop acp --label <text>` and `coop fork <name> acp --label <text>` name an editor session, with 1 to 40 printable characters. `coop status --json` gives every box of one editor session the same `session` and, when the session was named, its `label`, so a program can list the session once instead of one row for each box.
- An editor's box that a session takes in its first seconds is now reported as in use. `coop status` listed it as `warm` for its whole life, because the role change came before the box had written its record and was dropped.
- A loop worker can close a task whose one commit is already in history below `HEAD`, with `tasks_complete` and outcome `already_satisfied`, when it changed nothing. Before, such a task was blocked again after every answer and only a person could close it. A task a final review reopened still needs that review.
- `coop fork review --json` lists the fork's uncommitted work in `uncommitted_files`, each with its `git status` letters and path, up to 200.
- `coop status` reads the runtime's container list once for every project of a pass. A project with a running box that was read after one without no longer lists the containers again.
- `coop status --json` and `coop tasks watch --json` give each task that is not done a `standing`: the section `coop tasks` lists it in, a `reason` such as `working` or `claim_ended`, the agent on it, since when, and the commands that move a stopped task on.
- **Coop is built with Go 1.27.5 and golang.org/x/net 0.64.0.** They fix published advisories that
  coop could reach, among them excessive allocations when net/http parses a media type
  (GO-2026-7037) and GO-2026-7051 in x/net. The network and filesystem helper images build with them
  too, so filtered projects may ask for `coop net setup` once.

- **`coop status --json` lists each running box's containers.** Each run has `containers`: the
  box, its services, file helpers, task tools and network gateway, with their role, published
  ports, CPU and memory. `stray_containers` lists the ones whose box is gone. A program no longer
  runs `docker ps` and `docker stats` itself or guesses roles from names.

- **A box's task tools container names its box.** It carries `coop.serves=<execution id>`, the
  value the box carries as `coop.execution`, so `docker ps` pairs the two.

- **`coop status --json` shows a loop's tokens and cost so far.** Each box of a running loop has
  the run's `tokens_in`, `tokens_out` and `reported_cost_usd` over the stages it finished, as the
  providers reported them.

- **`coop loop -d` runs the loop in the background.** It returns at once and needs no terminal.
  Follow the output with `coop loop logs --follow` and stop it with `coop loop stop`. `coop status
  --json` shows it in a new `loop` field: running, or its exit status and error once it ended, such
  as network access it could not ask you to approve. A second loop in the same checkout is refused,
  as before. A worker that does not report its start within 10 seconds is stopped, and the command
  fails.

- **`coop tasks edit <id>` sets a task's priority and labels.** `--priority high|normal|low`,
  `--label <name>` and `--no-label <name>` rewrite only those lines and `updated:` in `task.md`;
  the rest of the file stays as it was. It works on an idea in the backlog too, refuses a completed
  task, and `--json` prints the result. `coop tasks add` and `coop backlog add` take
  `--priority high|low` and `--label <name>` as well.

- **`coop net watch --all-projects --json` follows every project's runs in one stream.** It
  includes runs that start after the watch began. Each line is one run's inspection with `run_id`,
  `project_name` and `project_path`, printed when the run's record changes, so an open
  connection's byte counts arrive about once a second. A program no longer needs one watch per run.
  It stops when no one reads it, and reads a run again after a failed read instead of dropping it.

- **`coop net`, `coop approve` and `coop status` answer quickly on a host with many runs.** Each
  project lookup checks every run record for one an older coop wrote. It now reads only the first
  fields of each record, several records at a time, and once per command instead of once per lookup.
  With 5,000 run records, `coop approve` went from about 2.4 s to about 0.3 s.

- **`coop status --json` names the commits that closed each task, and a worktree's state.** A done
  task lists its `closing_commits` from their `Coop-Task:` trailer, with the lines each added and
  removed. A project that is a linked Git worktree has `worktree`: the repository it belongs to,
  whether it is `dirty`, and its `unpushed` commits. `--watch` reads the Git log for them once per
  commit.

- **`coop status --watch` sees a network approval at once.** `coop approve` and `coop net forget`
  change no file the watch checked, so their effect showed only at the next timed reread, up to
  five minutes later.

- **`coop status --json` gives each task's header, subtasks and question, and the backlog.** Each
  task has `priority`, `labels`, `subtasks` (`done`, `text`), `updated_at` and, when blocked,
  `decision` (`question`, `why`, `answered`). The new `backlog` lists each idea with its `labels`
  and `updated_at`. A program no longer reads `task.md` or `decision.md` for them, and `--watch`
  also sees an idea edited.

- **`coop models --json` and `coop presets --json` print for programs.** The models list gives each
  agent's model ids, whether they are a current list, the default model and the reasoning efforts
  Coop knows. The presets list gives every preset a run here can use, project and global, with its
  `preset.yaml` path, lead targets and roles, or the reason it cannot run.

- **`coop status --json --all-projects` covers every project.** co:op now records each project a
  command works on, and this prints the status of all of them, the most recently used first. With
  `--watch`, one process follows them all and prints a project's line when that project changed.
  A watch also sees a ticked subtask or an answered decision at once, and rereads a project with
  no running box every five minutes instead of every 30 seconds.

- **`coop loop --task <id>` works the tasks you name.** The loop works only those tasks, in the
  order given, and then pauses as `--max-tasks` does. Repeat the option for more. It refuses a task
  that is done, blocked or unknown before any box starts, and can't be combined with `--max-tasks`
  or `--review-only`. While an earlier loop's final review covers a task you did not name, it is
  refused and names the command that finishes that review.

- **`coop net blocked --json` includes the rule to add** in `fix`, the same entry the command
  prints for a person.

- **`coop status --watch` and `coop net watch` stop when no one reads them.** A watch whose parent
  process exited, or whose output pipe was closed, kept running until it next had a line to write.
  It now stops within two seconds.

- **`coop fork review --json` lists each task's folder, screenshots and artifacts** in `tasks`.

- **A failing `--json` command prints its error as JSON.** It prints one object,
  `{"error": {"headline", "cause", "rows", "exit_code"}}`, on stdout, and still prints the message
  for a person on stderr. A command that already printed its JSON, such as `coop tasks watch --json`
  with a queue it could not read, adds no second object.

- **`coop fork <name> <target> -d --task <id>` takes only the tasks you name.** As with
  `coop loop --task`, a blocked or unknown ID is refused before the fork starts. A done ID is
  skipped, so the fork's continue command still works after one of its tasks merged.

- **`coop usage --json` gives the sign-in command in `login`.** `limits_error` no longer carries it,
  matching `coop credentials --json`.

- **`coop fork review` says why it cannot read an older-format fork.** A fork folder with no branch
  named after the fork failed with only "git fetch: exit status 128". It now names the cause and
  the commands to see its commits, keep them on a branch, or delete the fork. A fetch that fails
  for another reason shows Git's own message.

- **`coop status --watch` sees a push at once.** It printed a pushed branch as still ahead until
  the next timed reread.

- **Screenshots of a change have a fixed layout.** Agents are told to give each view a folder,
  `screenshots/<what>/`, with `before.png` and then `v1.png`, `v2.png` for each later result, all at
  the same window size, page and scroll position. `coop status --json` lists each task's
  `screenshots`.
- **Antigravity CLI replaces Gemini CLI.** The new `antigravity` agent runs Google's Antigravity
  CLI (`agy`) 1.5.24: `coop antigravity`, `antigravity@work`, `antigravity:gemini-4-hydrogen/high`
  and `--peer antigravity`. The `gemini` agent is removed with no alias, and co:op reads none of its
  accounts, presets or settings. Sign in again with `coop login antigravity`, which runs
  Antigravity's own Google sign-in in a box: open the link, approve, and paste the code back. As
  with the other providers, the refresh token stays on your computer, which renews it, and the box
  sees only a placeholder. Or put `GEMINI_API_KEY` in co:op's env file. `GOOGLE_API_KEY` is no
  longer a provider key, and co:op passes it to every box, so remove it from the env file. Vertex
  AI and Gemini Enterprise aren't supported. The first launch after upgrading rebuilds the box
  image. See MIGRATING.md.

- **How Antigravity runs in co:op.** A target's effort goes to `agy --effort`, and Antigravity
  refuses a level its model family lacks. co:op resumes the recorded conversation with
  `--conversation <id>`. It writes the shared MCP servers to `~/.gemini/config/mcp_config.json`,
  fills header variables at launch and refuses legacy SSE servers. Filtered networking works with a
  Google sign-in or a Gemini API key. Antigravity's telemetry has no off switch outside editor
  sessions, so co:op keeps it from `play.googleapis.com`: filtered networking blocks it, and in open
  networking the provider broker refuses it. `coop usage` shows the
  Google account's quota and prices the history in Antigravity's transcripts. Its `search_web` tool
  works in a box, and an evaluation trial turns it off. `coop init` links
  `.agents/skills` for Antigravity and no longer creates `GEMINI.md`.

- **Plain `coop acp` tries Antigravity before Codex.** Without a target, an editor session starts
  Claude when it is signed in, and otherwise the first signed-in provider in Antigravity, Codex,
  Grok order. `coop init` names an agent in its loop hint the same way. Name a target in the editor
  entry, like `["acp", "codex"]`, to choose another.

- **`coop net check` follows each account's sign-in method.** It answers for the hosts a run of the
  agent's default account reaches: a Gemini API key reaches `generativelanguage.googleapis.com`, and
  a sign-in's token hosts, such as `platform.claude.com`, now show as blocked because the host renews
  sign-ins and only `coop login`'s box reaches them.

- **The shared `INSTRUCTIONS.md` applies to every run.** A run mounts the composed instructions
  over the provider folder's instruction file, which leaves an empty file there, and from the second
  run in a repository on, that empty file hid `~/.config/coop/agents/INSTRUCTIONS.md` for every
  agent. An empty or blank file no longer counts as the repository's own.

- **Removing an API-key account removes its key line.** `coop credentials <agent> default rm` now
  deletes the provider's key lines from `agents/env` with the account, and the question names them.
  Before, the line stayed and the removed account ignored it, so every run failed. A key added
  later runs again. An account an earlier build removed this way names the line, and running `rm`
  once more finishes the removal.

- **Renamed `coop doctor` checks.** `credential.gemini_home` is now `credential.antigravity_home`,
  and `credential.peer_alias` is replaced by `credential.antigravity_env`, which checks that
  `GEMINI_API_KEY` stays hidden from Claude.

- **Hidden files now answer `Permission denied`.** With eBPF protection, the box used to get
  `Operation not permitted` (`EPERM`) for a hidden file or folder, and that error ends a command
  search. When a folder on `PATH` inside a hidden folder held a command with the same name,
  `pnpm exec`, Node's `child_process.spawn` and `env` failed instead of running the next match on
  `PATH`. The box now gets `EACCES`, which these searches skip. Hidden files stay exactly as
  protected as before.

## 16.2.2

- **Semantic repairs keep the caller's corrections across retries.** The model receives the full
  feedback list. If a rate limit moves the repair to another provider, Coop also sends the original
  task and the rejected answer when available. A restart before delivery keeps that context and the
  turn's original start time. The validation API accepts the full documented 4 KiB of feedback.

- **Escalated turns keep their attachments and can use every eligible fallback.** Coop delivers
  input files and images after target changes and retains previously generated files through
  failed or text-only repair attempts. A repair resumes the provider that produced its candidate,
  while a rate-limited turn can still try a healthy target at or above the requested minimum.

- **Review repairs receive the complete findings and gate results.** Reopened tasks and fork
  repairs carry the failing checks and actionable findings. Long valid PASS explanations are
  checked in full, so truncation no longer triggers a format correction.

## 16.2.1

- **Updated clients in every box.** Boxes now ship Claude Code 2.1.335, Codex 0.172.0,
  Gemini CLI 0.72.0 and Grok 1.0.100. Editor sessions use Claude ACP 0.114.0 and
  Codex ACP 2.13.0. The first launch after upgrading rebuilds the box image.

- **More reliable filtered network setup.** The gateway can fetch Ubuntu packages from official
  mirrors when the snapshot service cannot deliver them. The signed snapshot still determines
  each package's version and checksum.

- **Known issue with npm in the box.** npm 12.2.3 still bundles tar 7.5.22, which has 19 known
  high-severity advisories. Two additional advisories (CVE-2026-140230 and CVE-2026-140231)
  describe memory exhaustion while handling untrusted archives. The earlier archive-extraction
  risks also remain. No published npm release bundles the fixes.

## 16.2.0

- **The launch says how long setup took and how long the session ran.** An interactive run now
  prints `Starting Claude Code · setup took 5s`, counted from the moment you ran the command, so a
  rebuild of the box counts. When the agent exits it prints `Stopping Claude Code · ran for 1h 12m`.

- **Evaluation hints say "Dry run".** The hint lines of `coop eval`, `coop eval runs`,
  `coop eval inspect` and `coop eval init` start with `Dry run:`, where they said `Preview…:`.
  Update any script that matched them. The help pages now use the same words as the docs: a
  "dry run" of an evaluation, and a "fake value" in place of a saved secret.

- **Messages say "filtered networking".** Errors about the filtered mode said "restricted
  networking", and `coop net setup` printed `Setting up restricted networking using Docker …`. They
  now use the mode's name. Four Docker errors that also come from project services, builds and the
  credential broker no longer name a mode, as in `a local Docker runtime is required`.
  `coop secrets add` refuses a pasted fake value with `… holds the fake value Coop gives the box,
  not the secret`. Update any script that matched the old text.

- **Saving a new secret from inside the box: write it under its final name.** The 14.0.0 notes
  said a tool in the box that writes a temporary file and renames it onto a secret's name must
  write inside a hidden folder. With eBPF protection the box can't create anything inside a hidden
  folder, so that doesn't work either. The tool must write the file directly under its final
  name.

- **Known issue: npm in the box bundles an affected tar.** npm 12.2.3, which the box images
  install, bundles tar 7.5.22. Seventeen advisories from CVE-2026-140234 to CVE-2026-140252 affect
  it, among them crafted archives that create links outside the folder npm extracts to. Their
  fixes are in tar 7.5.24 and 8.x, and no npm release ships them yet.

## 16.1.0

- **Evaluation results in tables.** `coop eval run`, `coop eval inspect` and `coop eval compare`
  print aligned tables in place of sentence lines. `compare` puts the two runs side by side and
  gives each case a row with its change. Failures are red, trials without a verdict are yellow, and
  durations read `35m`, not `35m0s`. The figures are the same as before. The sentences that
  explained them are gone, so update any script that matched the old lines.

- **Faster repeat checkouts on workers.** Workers reuse verified, unchanged files when staging
  another revision of a repository. On filesystems that support copy-on-write, writable job
  workspaces can also start from a private clone of staged files.

## 16.0.0

- **Security updates in the box images.** Boxes and the filesystem helper install zlib's fixed
  build (CVE-2026-85091), and the bundled agent clients use cross-spawn 7.1.2
  (GHSA-ghv9-86vm-4v8m). The first run after upgrading rebuilds the box image.

- **SSH from the box, with your key kept in your agent.** List the servers a project may sign in
  to under `box.ssh` in `.agent/project.yaml` and run `coop approve`, or pass `--ssh <host>` to
  `coop run`, `coop shell` or `coop <agent>` for one run. The box never gets your agent: co:op gives
  it one that signs only sign-ins to approved servers, checked against the host keys you trusted
  and the `user:` you allow, and refuses everything else, such as signing commits, `ssh -A` or
  removing keys. Every sign-in and refusal shows in `coop net inspect`. Filtered runs reach approved
  servers by name through the gateway. We still recommend emisar for servers and HTTPS with an API
  secret for git. See [SSH keys](docs/secrets.md#ssh-keys-and-agent-forwarding).

- **A slow Docker no longer ends a working filtered box.** Coop checks the network gateway once a
  second and ended the run after three failed checks in a row, even when Docker was only too busy
  to answer. On a loaded host that killed agents in the middle of a turn. A check Docker leaves
  unanswered now ends the run only after three minutes of failed checks. A gateway that answers
  that it is down still ends the run after three checks. Network access stays closed while checks
  fail.

- **Credential brokers start on a loaded host.** A run with native credentials or brokered MCP
  secrets gave its broker 30 seconds to report ready, counted from before Docker started the
  broker's container. On a busy host Docker's start alone could take that long, so the turn failed
  with `native broker readiness timed out`. Docker's start now has its own 60 seconds, the same as
  creating any other container, and the broker's 30 seconds start once its container runs.

- **A tidier `coop doctor` report.** A check's reason or fix no longer runs into the next check,
  the filesystem protection line gives its cause on the line under it, and the note about Coop's
  settings syncing through Dropbox or another service now has its own section after the checks
  instead of sitting above them. Without a built image, Alpine is named once, in the warning.

- **Session cleanup on a worker run as a container's PID 1.** When `coop sessions` ran as the
  first process of a container started without `--init`, a process a session left behind stayed
  a zombie, because nothing reaped it. Coop counted it as still running, so the turn logged
  `ACP process group survived cleanup` and every later cleanup and close of that session failed.
  Coop now ignores zombies when it checks that a session's processes are gone, and so do the
  editor proxy's and a cancelled run's own checks. A close that still
  has cleanup pending now answers `503 session_cleanup_error`, which the controller can retry,
  instead of `500 internal_error`. Starting the worker container with `--init` still keeps zombies
  from piling up.

- **git push over HTTPS with an API secret.** When a secret's `box.secrets` lines name git
  requests on github.com, such as `GET https://github.com/acme/app.git/info/refs` and
  `POST https://github.com/acme/app.git/git-receive-pack`, the box's git gets a credential helper
  that hands it the decoy. Coop's broker swaps in the real token on those requests, so `git push`
  works and the token never enters the box. github.com only for now. See
  [Push over HTTPS](docs/secrets.md#push-over-https).

- **Each preset rung in an editor session runs as written.** When `coop acp` or a fork's editor
  session moves to a later rung of a preset, that rung now runs with its own model, effort and
  fast mode. Before, a rung that left them out took the first rung's, so a plain `claude` rung
  after `claude:opus/high+fast` still ran Opus in fast mode.

- **An editor thread keeps its first turn when its box stops mid-turn.** If a box stopped during a
  thread's first turn, Coop restarted the thread on a new, empty session, and reopening it in the
  editor showed a blank thread. Once that turn has shown any output, Coop now reloads the thread's
  own history instead. A first turn that failed before showing anything still starts fresh.

- **Slow model replies on remote workers.** A model request a worker forwards to the controller is
  no longer cut when its first response takes longer than the connector's request timeout (one
  minute by default), so a queued or slow provider call now finishes instead of failing with
  `502 controller model unavailable`. HTTP/2 pings still close a connection whose controller stops
  answering, and the session service now logs why a model request failed.

- **Doctor says why a leftover run folder stays.** The daily cleanup now records why it kept a run
  folder over a day old, and `coop doctor` shows it under the folder: the box that still uses it,
  with the command that removes that box, or the error that stopped the removal, or that its run may
  still be going. A folder the cleanup has not judged yet keeps the old note.

- **API secrets.** A box can use an API token, such as `GH_TOKEN`, without holding it. Save it with
  `coop secrets add GH_TOKEN api.github.com` and list the requests it may be used for under
  `box.secrets` in `.agent/project.yaml`. `coop approve` reviews them. The box gets a decoy, and
  Coop's broker swaps in the real value only on approved requests, in filtered and open runs. A
  decoy on any other request is refused with the line that would allow it. See
  [API secrets](docs/networking.md#api-secrets). Every client reaches the broker: each exact
  secret host is pinned to it in the box's `/etc/hosts`, and the run's certificate joins the box's
  system list. `coop secrets` shows each secret's uses, refusals and when they last happened. The box
  image changed, so the next run rebuilds it.

- **API secrets in remote sessions.** The job's `secrets` field lists each secret's request lines
  and the create request carries the values. Workers advertise `project-secrets:1`
  (`project_secrets_versions: [1]`), so a controller sends secrets only to a worker that accepts
  them. See
  [API secrets in remote sessions](docs/session-api.md#api-secrets-in-remote-sessions).

- **Tasks that need the host.** A task can set `needs_host` with a short reason. The loop and forks
  skip it until host work makes it ready to run in a box again, and `coop tasks ls` and
  `coop tasks watch` show the reason. A fresh fork also reports host work left in the queue and
  exits with status 1.

- **Tasks that start later.** A task can say when it may start: `not_before: <RFC 3339 time>` in
  its `task.md` frontmatter, or `coop tasks add --not-before <time>`. Until then the loop, forks and
  the sweep Stop hook skip it, a claim is refused, and `coop tasks` shows when it can start.
  `coop tasks watch --json` carries `not_before` and `waits_on` for each task. An older Coop
  ignores the line.

- **Breaking: `coop check-secrets` is now `coop secrets find`.** It takes the same
  `--include-ignored` option and exits the same way. The old name is an unknown command, so
  update scripts and CI jobs that run it.

- **Editor sessions run in fast mode when asked.** A session started with `+fast`, such as
  `coop acp codex+fast` or `coop fork <name> acp claude+fast`, now runs in fast mode, and the
  editor's toolbar shows it on. Before, the session accepted `+fast` and ran at normal speed.
  Turning fast mode off in the toolbar keeps it off when Coop restarts the agent.

- **A target with only fast mode runs.** `coop codex+fast`, `coop acp codex+fast` or a loop
  ladder's `codex+fast` rung now runs that agent instead of failing as an unknown command or
  preset.

- **An interactive agent session needs a terminal.** `coop claude`, a preset, or
  `coop fork <name> <agent>` started without a terminal, for example from a script or with input
  piped in, now stops at once with exit 2 and names what works instead: `coop claude -p "…"` for
  one prompt, or `coop fork <name> <agent> -d` for a fork. Before, Coop started the whole box, the
  agent failed with its own error, and a fork then printed review and merge steps for work that
  never happened. Agent commands that end on their own, such as `-p`, `--version` or a subcommand,
  still run without a terminal.

- **Services need Docker Engine 26 or later.** Boxes in one project no longer wait for each other
  to close before they start services, and neither does `coop up`. A start waits only for another
  start of the same services.

- **Filtered projects may ask for `coop net setup` once.** The network helper image changed.

- **`coop net blocked` shows how to allow a refused secret.** When a secret was refused because no
  line lists the request, it shows the `box.secrets` line to add, as the refusal inside the box
  already does. A secret refused for another reason, such as an unplain path or a WebSocket, now
  says that reason instead of "box.secrets does not list it". A request to a secret's host that
  carried no secret, and that neither `box.secrets` nor the network rules allow, now shows the
  network rule to add for that host.

- **`coop net` shows pending secret requests.** When a `box.secrets` change waits for approval, it
  lists the requests each secret asks for, marked approved, requested or removed like the network
  rules.

- **`coop secrets rm` asks first.** Coop cannot restore a deleted secret's value, so it now asks
  before deleting one. Pass `--yes` to skip the question in a script. A name with no saved secret
  is reported in Coop's usual error block.

- **`--yes` skips the delete question entirely.** `coop secrets rm --yes` and
  `coop credentials rm --yes` no longer print the question before the result.

- **`coop tasks` shows final reviews a stopped loop left unfinished.** It says how many tasks wait,
  when that loop started and the command that finishes the review. `coop tasks watch --json` lists
  them under `pending_reviews`, with `loop_running` on those a running loop will review itself.

- **`coop loop --review-only` finishes a pending final review.** It finishes a review an earlier
  run left pending and stops without starting other tasks. With no review pending it says so at
  once, without Docker or the box image. `coop tasks done` names it when a pending review holds
  back a close.

- **An editor keeps its task claims across a restart.** When your editor restarts and reopens a
  thread, the tasks its agent claimed are its own again with no new claim. They used to read
  `Owner process has stopped` until the agent claimed each one again. The new editor session takes
  every in-progress claim of the old one, including those of threads you did not reopen, and holds
  them for as long as it runs. Each task's `log.md` notes the move. While the editor is closed,
  another agent's `coop tasks claim` or `coop loop --preflight` can still take them.

- **The loop reviews its own work when the rest is reserved.** `coop loop` finishes final review of
  work it completed when the remaining tasks are reserved by another agent, reports those tasks,
  and exits with that review's status.

- **Several pending final reviews no longer stop the loop.** When multiple runs leave final reviews
  pending, `coop loop` and `coop loop --review-only` now finish the oldest review with tasks ready
  to review, instead of refusing because the review plans differ. Later reviews remain for
  separate runs.

- **A merge added after a run no longer blocks its review.** Pending final reviews now remember
  where their run ended. Merges inside the run still require a person. Older records keep their
  existing review range.

- **Reopened tasks say so.** `coop tasks claim`, a box's `tasks_claim` and `coop tasks unblock` say
  when a task was reopened, by a final review or by your answer to a task that had already
  committed. Its fix goes in as one commit without a `Coop-Task` trailer. If a final review's fix
  already carries the trailer, your `coop tasks unblock` can accept that one commit as the repair,
  and the next final review checks it beside the task's original commit. After your answer to a
  committed task, a commit with the trailer still holds the task until that commit is rewritten.

- **A reopened task no longer gets stuck behind a later task's commit.** `coop tasks unblock` moves
  on a task a final review reopened when a later task the review saw gained another commit with its
  `Coop-Task` trailer. It refused before, and so did `coop tasks done`, so only rewriting Git
  history freed the task. The task's rework is still a re-close without a commit or one repair on
  top.

- **`coop tasks done` closes a task with follow-up commits while an earlier review waits.** It no
  longer refuses a task with several commits carrying its `Coop-Task` trailer because a final
  review waits on an earlier task. It closes the task, names the earlier one and says where its
  review stands, and a box's `tasks_complete` says the same. A loop no longer lists such a closed
  task when it starts.

- **The startup warning for a task with several commits no longer suggests rewriting history.** For
  an unfinished task with several commits carrying its `Coop-Task` trailer, it now says to finish
  its work and close it from the host with `coop tasks done <id>` outside a running loop.

- **A task can close as already satisfied by its prerequisite.** A task that waited for another can
  close this way after the prerequisite's accepted commit supplies its work. It needs no empty
  commit. Its own edits and unaccepted commits still refuse.

- **A done task from a killed loop is marked.** `coop tasks` marks a done task whose loop was killed
  before Coop accepted it, with the command that finishes it, and that loop's box no longer stays
  listed in `coop tasks watch --json`.

- **A task moved to done by hand during a review goes back to in progress.** Its notes are kept,
  and the review keeps its result instead of failing and blaming its own agent. A review stage set
  to `writes: repo` keeps the old strict check, since its services can reach the queue.

- **The loop keeps its own task's completion when it restores another.** When it restores another
  task moved to done without a lease, its assigned task proceeds to review without another commit
  or a person's intervention, even when accepted commits have landed after its own.

- **A loop keeps working when another host session closes its own task.** This holds even when a
  task asks to wait, if the other session commits and runs `coop tasks done` during the attempt.

- **A changed archive is named during a review.** When a closed task's folder changes during a
  review, the loop now names the archive change instead of blaming an unleased move. It still stops
  and explains how to close the task again with `coop tasks done` before rerunning `coop loop`.

- **A long-delayed final review starts.** A final review resumed after a lot of other work no
  longer fails to start with `argument list too long`. Its prompt always lists the tasks under
  review and bounds the rest of the range, saying what it left out and the `git` command that shows
  it.

- **Pending final reviews stay visible on btrfs.** They no longer disappear from a scan while their
  records are updated, so a loop finds the review work and signing can keep its reopen authority
  current.

- **A rewritten `state.md` keeps the agent's notes.** When Coop has to rewrite a task's `state.md`
  because it lacks one of its four fields, repeats one or has them out of order, Done so far and
  Traps keep all their lines, and the rest of the old text is quoted in the task's `log.md`.

- **`coop tasks decisions -i` counts the answers it saved.** It no longer ends with "No answers
  saved" after it saved a new answer for a task that was already back in todo. It says how many
  answers were changed.

- **Notes for a fork's task are kept.** A note Coop writes to the `log.md` of a task that a fork is
  working on, such as an answer changed in `coop tasks decisions -i`, is no longer dropped when the
  fork hands the task back.

- **An editor's real box starts as soon as its wait clears.** For example after `coop approve`, the
  box now starts right away instead of after the waiting box has stopped. The held message goes
  out sooner.

- **A waiting thread says the box is starting.** When an editor session stops waiting for its
  project's box, for example after `coop approve`, a thread with a message waiting now says so
  instead of showing the old reason until the box answers.

- **A new editor thread works during a provider switch.** It waits for the replacement box, so it
  works without opening another thread or retrying the request.

- **A new editor thread no longer restarts a box for the same account.** When its saved Account
  choice matches the account Auto already picked, the box keeps running. The choice still pins that
  account for later spawns and recovery.

- **Reopening an empty Codex or Gemini thread in Zed starts a fresh session** under the same thread
  ID.

- **Editor sessions share serve ports with your host.** An editor session takes a serve port only
  while a server in its box listens on it, so a server on your host can use the same port while the
  box serves nothing.

- **A second SIGHUP no longer ends an editor session.** Sent while the session reloads, it used to
  end the session and its threads.

- **Editor sessions no longer stall while Docker does not answer.** They used to stall for ten
  seconds at each readiness check. They now ask Docker again every ten seconds instead.

- **The Codex broker accepts Codex 0.171.0's plugin discovery.** It accepts the two plugin discovery
  reads with their exact queries, instead of repeatedly refusing them during startup.

- **ACP traces hide MCP secrets.** They replace MCP environment and HTTP header values with
  `[REDACTED]`, keeping their names and the rest of each session request intact.

- **A filtered run warns when it turns off a service URL.** A filtered `coop run` or agent run moves
  a service that `coop up` started to its private network, which has no host port, so the URL it
  printed stops working until you run `coop up` again. Before, the URL stopped working without a
  word.

- **`coop up` lists services in Compose order.** `Services ready` now follows the order your
  Compose file declares them. Before, the order could change from one run to the next.

- **A service bind mount must be written as a path inside the project.** `coop up` refuses one that
  reaches the project through a link to it before it asks anything, and names the spelling to use,
  such as `../data`. `coop down` still stops services from such a file.

- **`coop fork rm` removes a fork whose Compose file fails Coop's checks.** It stops the fork's
  services by their Compose project label, as `coop down` does, and runs nothing from the file.
  `coop fork merge` stops them the same way before it deletes a merged fork.

- **A bind mount through a broken link names the service and path.** A Compose file that binds a
  path through a link whose target does not exist is refused with both named. The refusal used to
  say only `mount source cannot be resolved unambiguously`.

- **Killing `coop` removes its box.** Stopping a box by signalling `coop` itself, with `kill` or by
  closing its terminal, now removes the box as a normal exit does. Its filesystem helper container
  used to keep running until the next launch in that project.

- **More room for gate temp files.** A box with no memory limit now gets 4 GB for gate temp files in
  `/tmp/coop-gate`, up from 2 GB. A box already running keeps 2 GB until it restarts.

- **`coop doctor` names each leftover run folder** instead of the folder that holds them. A long
  list shows the first three and how many more there are.

- **The blocked traffic list names each address once.** After a filtered run and in
  `coop net inspect`, each remote address appears once, with each reason it was refused for beneath
  it. The count in "Traffic to N remote addresses was blocked" now matches the addresses listed.

- **The recovery note points at every project's runs.** When a launch, loop or `coop fork stop`
  recovers interrupted filtered network runs, its note now points at
  `coop net runs --all-projects`. The recovery covers every project on this computer, so the old
  pointer at `coop net runs` often showed none of the runs it named.

- **`coop net forget` names the project.** Its confirmation prompt and success message name the
  project folder, making clear which project's network approval it removes.

- **`coop net forget` without a terminal says when nothing is saved.** It asks for a terminal only
  when there is an approval to remove.

- **Clearer `coop net` and `--peer` errors.** `coop net --bogus` now reports an unknown option
  instead of an unknown command. An unknown agent after `--peer` is now named as the peer's, and its
  suggestion keeps `--peer`, for example `coop claude --peer claude` instead of
  `coop claude claude`.

- **A fork's start line shows its whole target.** The start line of
  `coop fork <name> claude:haiku --loop -d` now shows `Agent: claude:haiku`, the target the fork
  saved, as `coop fork ls` does. Before, it dropped the model and showed `Agent: claude`.

- **`coop fork rm` names what a fork still holds.** On a fork that still holds task work it says,
  for example, `Fork "f2" still has 1 assigned task: fix-login`, and offers only the ways out that
  apply. Before, it listed every kind of task work a fork can hold and said to merge a fork that had
  nothing to merge.

- **A fork being created is not a problem.** `coop fork ls` and `coop tasks watch` no longer report
  it as `has another name (a hard link)`.

- **Isolated forks are steadier while their box commits.** A host command such as `coop fork ls`
  that inspects an isolated fork at that moment is far less likely to refuse with
  `isolated Git metadata is not independently owned`, and a second box that starts there with
  `contains a shared file inode`.

- **Fork commands survive files saved at the same moment.** `coop fork rm`, `coop fork merge` and a
  fork's own run no longer stop with `not a single-link regular file` when a task proposal or a task
  file is saved at the same moment, and `coop fork rm` no longer fails with
  `no such file or directory` on a proposal that was imported meanwhile. A note for a task's
  `log.md` is also no longer refused when another command replaces that file just then.

- **Task and fork lists survive concurrent rewrites.** `coop tasks`, `coop tasks watch`,
  `coop fork ls` and a running loop no longer fail on a task file or a fork's record that another
  Coop command rewrites or removes at the same moment. They used to report it as
  `not a single-link regular file`, or as an empty record (`EOF`).

- **Listing boxes no longer fails while a box changes.** A box that starts, ends or begins a turn
  while another Coop command lists the project's boxes no longer makes that command fail with
  `sandbox activity registry is unreadable`.

- **Box lists are reliable on btrfs.** On btrfs (the default on Fedora and openSUSE, and in
  OrbStack's Linux VM), a list of a project's running boxes could miss a box whose record was being
  updated, or call the list unreadable while a box ended. Listing and updating the list no longer
  overlap, and a record that is being removed no longer makes fork and session commands fail with
  "kept changing while Coop was reading it".

- **Remote session workers confirm the model and effort.** They confirm the selected model and
  effort before starting work, including when they resume an existing thread.

- **Remote sessions report a missing box image.** They reliably give `coop build` guidance instead
  of an intermittent closed-pipe error.

- **Creating a remote session no longer fails on a reserved workspace.** While another session
  reserves its workspace, the create used to fail with that reservation reported as a hard link.

- **`coop sessions quiescence` frees idle workers.** It no longer holds an idle worker busy for an
  uncertain acceptance of a cancelled candidate in a discarded session when the saved evidence
  matches. The receipt stays intact.

- **`coop sessions doctor` suggests a command that works.** When no session service is running, it
  now suggests `coop sessions connect --controller <url>`, adding `--state` for a named socket. The
  old suggestion left out `--controller` and failed when run.

- **`coop credentials <agent> <account>` lists what you can do.** It lists every command that works
  on that account, on aligned rows: use it, make it the default, sign in again, copy or move it with
  `export`, remove it, and manage all accounts.

- **`coop credentials <agent> <account> export` says what comes next.** It now says to run the
  matching `import` on the other computer, which prints the receive code it asks for.

- **`coop context --task <id>` says when the task lists no paths.** Before, its answer looked the
  same as plain `coop context`, as if the task were ignored.

- **`coop tasks watch --json` writes empty lists as `[]`.** An empty `tasks`, `executions` or
  `forks` list used to come out as `null`.

- **`coop help credentials <word>` and `coop help help <word>` refuse an unknown word** with exit
  status 2, like `coop help tasks <word>`. They used to print the page and exit 0.

- **`coop-delegate` allows commits from other worktrees.** It no longer refuses a delegate for
  changing Git history when another worktree of the same repository commits while it works. A
  delegate's commits, resets and ref changes in its own worktree still fail. A change to a branch
  another worktree has checked out is no longer caught.

## 15.5.0

- **Unblock a task from an interactive session.** Give the agent your answer and it can use
  `tasks_unblock` to save the decision and return the task to Todo. Fork assignments, tasks
  reopened by review, and tasks committed before blocking still use `coop tasks unblock` on the host.
- **Codex editor sessions register each shared MCP server once.** Zed no longer shows a startup
  failure for a server Coop has already configured. It still reports servers that fail to start.

## 15.4.1

- **Updated the Claude and Codex editor adapters.** Claude editor sessions can start when
  managed policy blocks the supplied MCP servers. The adapter reports which servers it skipped.
  The Codex adapter update includes protocol and terminal fixes.

## 15.4.0

- **Claude Code installs its official marketplace in filtered boxes.** A new Claude home can
  register the marketplace on its first interactive launch through two bounded public requests.
  The project's ordinary network policy still governs other CDN paths and GitHub.

- **Filtered boxes recover from brief gateway stalls.** A temporary proxy readiness timeout gives
  the gateway time to recover while the box continues running under its network rules. A sustained
  failure stops the attempt and records the observed reason in the network receipt.

- **Interactive boxes retain true color.** Coop passes the terminal's true-color setting through
  to the agent so supported terminals can render the client's full color palette.

- **Refreshed bundled clients and runtime components.** Claude Code 2.1.331 and its editor adapter
  0.110.1, Codex 0.171.0 and its editor adapter 2.10.0, Gemini CLI 0.71.1, and Grok 1.0.92.
  Coop refreshes its shared image on the next launch. If a custom project image is stale, run
  `coop build`. Filtered runs redo network setup once.

- **All four interactive agents show a Coop resume command.** When one saved conversation changes,
  the final line gives the command to reopen it in the same project and account. Codex uses
  `coop codex resume <id>` and Claude, Gemini, and Grok use `--resume <id>` after the target.

## 15.3.1

- **A killed loop's box no longer keeps working.** When a loop or `coop run` was killed outright
  (`kill -9`, a crash), its box ran on with nobody watching and could still commit to your
  repository until the next coop command cleaned it up. Each launch now starts a small helper
  that removes the box and the run's services within seconds once the process that started them
  is gone. It never touches a box whose owner is still alive. An editor session's box goes the
  same way, but its services wait for the next `coop acp`, loop or `coop down`.

- **`coop help <command>` accepts that command's options again.** 15.3.0 refused
  `coop help tasks ls --all` with exit 2. Options after the topic are ignored as before; an
  unknown option before it, as in `coop help --bogus`, still exits 2.

- **A launch that needs `coop build` says so.** When the project's `.agent/Dockerfile` is not
  built or has changed, the refusal now names the agent, the reason and the build command on
  their own lines, and the loop's status shows "project box needs a build" with that command
  instead of "loop failed".

## 15.3.0

- **Fast mode.** A target ending in `+fast` (`coop codex:gpt-6.2-sol+fast`,
  `claude:opus/high+fast@work`) runs in its provider's fast mode: Codex's Fast service tier, set at
  the top of the box's generated `config.toml`, and Claude Code's fast mode, passed as a setting
  on the CLI and through the adapter's `fast` option in an editor or job. Only Codex and Claude
  have one. Workers advertise `fast-target:1` (`fast_target_versions: [1]`), so a controller sends
  a `+fast` job target only to a worker that accepts it.

- **Claude Fable 5.2 and the newest clients.** Claude Code 2.1.330, its editor adapter 0.109.0
  (whose own Claude is 2.1.328), Codex 0.170.0 and Codex's editor adapter 2.8.0. The adapter
  accepts `claude-fable-5-2`, which the previous one refused, and no longer lists
  `claude-fable-5-1`; the frontier preset recipe moves to Fable 5.2. `haiku` now names Haiku 5.5,
  which takes an effort, so `claude:haiku/low` is no longer refused (Haiku 4.5's full IDs still
  are). Usage prices cover Fable 5.2, Mythos 5.2 and Haiku 5.5 (five times its rates past
  100,000 prompt tokens), and Sonnet 5.5's cache reads at $0.10. Filtered sign-ins need no new
  route: Codex's model list now names 0.170.0, and Claude's MCP directory read, refused as before,
  moved to a new path. Codex stays at 0.170.0 because its adapter requires it. The next launch
  rebuilds the box image, and filtered runs redo their network setup once.

- **GPT-6.2 Sol and Astra, and GPT-6.1 Terra.** `coop models codex` lists them first, as Codex
  does, and usage prices cover them. Codex's own model list offers GPT-6.2 from client 0.166.0
  and GPT-6.1 Terra from 0.153.0, so the locked 0.170.0 can choose them.

- **A task with follow-up commits closes without your override.** `coop tasks done` used to
  refuse a task that more than one commit carried the `Coop-Task` trailer of, and an agent whose
  commits were already pushed could only ask you for `--force`. The close now goes through for
  anyone when no loop review can lose by it, and the task's log names the commits. It is still
  refused while a loop runs over the checkout or a final review is waiting on an earlier task,
  and the refusal says which and what to do. A loop still takes one commit per task.

- **`coop tasks done --force` is no longer stopped by another task's edited archive.** When an
  earlier command was interrupted and someone later edited an archived task, the forced close of
  a different task was refused with a message about that archived task. The close now goes on
  and reports the edited task as a note.

- **A worker reports each account's allowance to its controller.** The hello now carries an
  optional `account_usage` object with the windows `coop usage` shows for every account the worker
  holds: how much is used, when it resets, credits and reset credits, and when the provider last
  answered. The daemon serves the same report at `GET /v1/usage` and reads the providers with the
  worker's own sign-ins at most every five minutes. Controllers decode the hello strictly, so
  upgrade the controller to one that accepts `account_usage` before the worker.

- **A final review left unfinished no longer blocks closing other tasks.** `coop tasks done`
  refused every task with follow-up commits while an old loop review waited on an earlier task,
  even weeks later. It now goes through when a merge commit sits between that task and your
  commits, because the review can no longer replay them.

- **A final review that can no longer run hands its tasks to you.** A review whose range gained
  a merge commit used to make every later `coop loop` exit 1 at the final review. The loop now
  moves those tasks to blocked with the reason, reviews the rest and goes on. Close such a task
  with `coop tasks done <id> --force` once you have checked it, or unblock it to send it back
  to work.

- **A blocked task with no answer is not closed by a plain `coop tasks done`.** The refusal names
  `coop tasks decisions` and `coop tasks unblock`. A person's `--force` and `--from-fork` still
  close it.

- **A Claude effort that Claude Code does not have is refused before the box starts.** Claude
  Code 2.1.330 only warns about a level such as `claude:opus/hgih` and runs at its default
  effort. Coop now refuses anything but low, medium, high, xhigh and max. Codex and Grok levels
  still pass through, and Codex refuses a bad one itself.

- **A bad `COOP_<AGENT>_MODEL` is refused where it is used.** A run of that agent that reads the
  setting refuses a value a target would refuse, and says whether it came from the environment or
  from `coop.conf`. Other commands and other agents are not affected.

- **`coop models` refreshes with another signed-in account.** When the default account needs a
  new sign-in, the list is read with the next signed-in account, and the note says which.

- **Session service fixes.** A store call cut short by a timeout no longer leaves later writes
  failing at once with "database is locked" or running without foreign-key checks. A cancel waits
  about 15 seconds for its turn's cleanup, up from 5, before it answers `operation_uncertain`. A
  malformed checkpoint bundle answers restore with 400 instead of 500, a stale close names both
  revisions, and the connector's untrusted-certificate refusal on macOS points to `--ca-file`.

- **Security: a link in `.git` can no longer make Coop quote or use a host file.** An agent in a
  box could replace `.git/commondir`, a worktree's `gitdir` backlink or `.git/config` with a link
  to a file outside the repository. Coop then put that file's first line into an error, which
  reached the task's log in the box's checkout, or took remote URLs from it. Coop now refuses such
  a link before reading it. 15.2.1 and earlier are affected. If you keep `.git/config` as a
  link on purpose, replace it with a copy.

- **Shallow clones are refused with the reason and the way out.** A loop in a shallow clone now
  refuses at start, before any agent runs, and names `git fetch --unshallow`; it used to fail
  each attempt with "resolve raw audit commit". A fork made from a shallow clone warns at
  creation. No message advises deleting `.git/shallow` any more: doing that broke the fork.

- **Fork housekeeping.** Deleting a fork removes its lock file, and `coop fork rm --gone` also
  removes record folders that hold only old fork lock files. `coop fork ls` shows the fork's
  account and counts its last session as activity. The command suggested for starting a new
  isolated fork keeps the saved account or preset.

- **Clearer refusals.** `coop help` refuses an unknown option with exit 2. Messages now name the
  real problem and the next step for: a target with two `/`, `--export-job` on a project preset,
  `coop init` with nobody signed in, `coop fork ls` outside Git, a mistyped `coop tasks` verb
  outside a project, a duplicate task title, `--force` without a terminal, a one-line
  `work.command`, an unset `HOME`, and `coop net check --run`. `coop net watch` shows local time,
  and the approval review for a `box.egress` change says why approval is needed.

## 15.2.1

- **A restored checkpoint has its empty task queue folders again.** Restore dropped the empty
  state folders, which `coop tasks lint` flags. The refusal for a fork commit your branch already
  has now fits a terminal. A checkpoint's credential refusal still names no file path, on purpose:
  an agent chooses file names, so a path could carry the value.

## 15.2.0

- **Security: an isolated fork's merge lands exactly the reviewed change.** When your branch
  already had one of an isolated fork's commits, git skipped that commit and the merge could land
  a line nobody reviewed. `coop fork merge` now compares what would land with what was reviewed
  and refuses a difference, before it asks you to confirm. 15.1.0 and earlier are affected.
- **A new isolated fork has no Git remote pointing at your checkout.** A `git fetch` inside it
  cannot reach your repository. An existing isolated fork keeps its remote; `docs/forks.md` names
  the command that removes it.
- **`coop fork rm --gone` removes the records of deleted repositories.** It lists what it would
  remove and asks first. It needs a person at a terminal, and it keeps every record it cannot
  prove is orphaned, such as one for a repository on a disk that is not connected.
- **Fork messages agree with each other.** Every "go back" advice starts with
  `git rebase --abort` when a rebase is in progress. A loop on a conflicted isolated fork now
  exits 1 and names the two ways out. A shallow fork's merge refuses before printing a header,
  merge after a stopped review names a plain rerun, and `coop fork ls` no longer counts your
  branch's newer lines as the fork's removals after a failed merge gate.
- **A first Ctrl-C in a fork loop does what its notice says.** The running rebase, check or
  review pass finishes and keeps its result, then the loop stops before the next pass. Before, it
  went on to the review or the rework.
- **`coop fork ls` shows an isolated fork whose merge was refused.** A fork whose merge would not
  land the reviewed change shows as changed, with the two ways out. An isolated fork of a shallow
  clone no longer shows as changed, and a shallow file that cuts the fork's own commits is refused
  by name instead of with a bare Git exit status.
- **Fork runs no longer leave empty record folders behind**, and `coop fork rm` removes the
  fork's continue note. A task attempt told to make its follow-up commit unbound is now told how
  to finish, and is told to block the task for you when that would rewrite a published commit.
- **A worker prunes its publication journal.** A file goes once its publication has finished and
  it is more than 30 days old.
- **Restoring a checkpoint whose upstream commit left the default branch answers 409 at once.**
  It used to answer a 503 that no retry could fix. A new idempotency key retries after the branch
  holds the commit again.
- **A checkpoint works after a rebase onto the job's newer default branch.** Capture refused
  such work when the newer branch held anything the credential scanner matched. It now leaves
  that branch's objects out, still scans everything it carries, and restore fetches them from the
  job's source. A refusal says where the match was. Workers advertise `checkpoint-upstream:1`.
- **A first publish reports an unverified push, and replays a confirmed one.** A new-PR publish
  refused after an earlier try may have pushed now answers `publication_push_outcome_unverified`,
  and the same request after a confirmed publish replays `published`.
- **A branch with someone else's closed pull request gets its own refusal.** A new-PR publish
  answers `publication_branch_has_closed_pull_request` and names that pull request.
- **A worker backs off when the controller cannot answer a source grant.** It asks again after
  5 seconds, then 10, then every 15, instead of about once a second.

## 15.1.0

- **Controllers can assign named presets to reviews and coding jobs.** Export an approved global
  recipe with `coop presets NAME --export-job`. Each job keeps the selected prompts and accounts.
  Read-only reviews can consult peers. Turn history reports which peers answered or failed.
- **A fork rebased by hand reaches its review without a wasted round.** After you rebase a fork
  yourself, `coop fork <name> --loop` runs one check-only pass, which runs the checks and changes
  nothing, and then the review. Before, the first review failed as stale.
- **A fork whose task commit your branch already has stops at once.** `coop fork merge`,
  `coop fork ls` and the loop give the same plain answer with the ways out, and no agent runs.
  Removing that commit from your branch's history lets the fork merge; a revert is not enough. A
  merge also no longer completes a task whose commit a rebase skipped.
- **A reviewed fork that holds a merge commit gets the exact `git rebase` to run.** After it, the
  loop checks and reviews the result. `coop fork ls` no longer shows a changed land as a
  conflict or a shallow fork as ready. A request written for these cases is not readable by
  15.0.0, which matters only if you downgrade with one open.
- **A conflicted isolated fork says what you can do.** `coop fork merge` names the two ways out
  and `coop fork ls` shows the conflict. The docs now state what an isolated fork holds: your
  repository's branches as they were when you created it, and nothing committed later.
- **Updating a person's pull request reports `published`.** GitHub takes a few seconds to show a
  pushed commit on the pull request, and the worker used to answer `published_target_unverified`
  almost every time. It now waits up to 15 seconds for GitHub to show it.
- **A job whose commit or branch is missing on GitHub is refused after three tries.** Before, the
  worker asked the controller for a new token every few seconds and never answered.
- **The session API docs say which publish refusals can follow a push or an opened pull request.**
- **`coop tasks done --force` closes a task that two published commits are bound to.** A task
  binds one commit, and the refusal asked you to drop the second commit's trailer, which a
  published commit cannot do. A person's `--force` now closes it, the task's log names the
  commits, and the refusal names this way out. Agents are refused as before.

## 15.0.0

- **Fixes from a manual test round of every major feature (2026-11-19).** Three testers ran the
  real CLI against real Docker and real agents; these are the defects they found.
  - **Services.** A box's command now starts only after its `localhost` service ports accept
    connections, so an app that connects to its database at startup is no longer refused at
    random (it failed about one start in three). `coop down` stops a project's services even
    when `.agent/compose.yml` was deleted or no longer passes co:op's checks, without running
    anything from that file. When a service fails to start, `coop up` names it as your Compose
    file does and shows the last lines it printed. `coop up` says which service and container
    port each printed URL reaches.
  - **Forks.** When a reviewed fork's commits conflict with your branch, `coop fork merge` leaves
    the fork as it was instead of stuck in "merging", and says how to go on. Answering no at the
    merge prompt exits 1. When `coop fork rm --force` discards a fork's work, the tasks it returns
    to the queue have their subtasks unticked and a fresh `state.md`, with a log note, so they no
    longer look finished. A fork whose branch changed after its final review shows as "changed
    after review" in `coop fork ls`, and `coop fork merge` and the fork's loop say how to go on.
    An interrupted `coop fork merge` says its checks were interrupted.
  - **Session service.** Cancelling a running turn ends it `cancelled` and answers success; it
    used to answer `operation_uncertain` with "ACP child did not stop". A turn running when the
    service is stopped cleanly is recorded `interrupted` on the next start, as after a crash,
    instead of failed with `acp_cancelled`. Restoring a checkpoint into a session with another
    task answers `400` with the reason instead of `500`. `coop sessions quiescence` reads a
    cleanly stopped store. A missing turn artifact says "output artifact not found". Reading the
    changes of a discarded session says it was discarded. A discard refused for uncommitted or
    unmerged work says which accept flag the plan lacks. `coop sessions check` no longer shows
    SQLite's error number next to a damaged file, and `coop sessions doctor` names the command
    that starts the service.
  - **Network and secrets.** `coop check-secrets --include-ignored` also lists Git-ignored files
    that run commands on your machine, such as `.claude/settings.local.json`. `coop net blocked
    <host>` suggests a rule when a host was blocked on port 80 and another port, and
    `<host>:<port>` shows only that port. An IPv6 address with a port prints as `[address]:port`.
    The loop prints one lookup hint for each blocked-traffic block, not two. Closing an editor
    session no longer logs "network gateway did not become ready" for warm boxes it stopped.
  - **Command line.** A mistyped option is called an unknown option, not an unknown command or
    an invalid fork name. `coop claude`, `codex`, `gemini` and `grok` refuse `-p` with no prompt
    before a box starts, and an empty one too. When Docker can't be reached and `DOCKER_CONTEXT` or `DOCKER_HOST` is
    set, co:op names that variable as the likely cause. `coop init` sets up every agent that has
    a signed-in account, not only those whose default account is signed in, and says when it
    kept your own `AGENTS.md`.

- **A reviewed fork that conflicts with your branch can now be merged.** When `coop fork merge`
  hits a conflict it names the files and records the conflict; `coop fork <name> --loop` then has
  the fork's agent rebase onto your branch as it is now and resolve the conflict, and the result
  is reviewed again in full before `coop fork merge` lands it. `coop fork ls` shows the fork as
  conflicting and names the next command at each step. This path is for ordinary forks; an
  isolated fork still needs your branch changed or the fork discarded.
- **A fork merge lands only what the review saw.** Three ways a merge could differ from the
  reviewed work are closed. A fork whose commits include a merge commit is no longer reviewed or
  merged as it is, since a merge can carry changes the review never showed; co:op asks for a
  straight line of commits. A fork whose repository is shallow is refused. And when your branch
  already has one of the fork's commits, co:op checks that rebasing lands exactly the reviewed
  change; when it would not, the fork is rebased and reviewed again instead.
- **Filtered Codex runs no longer end with a blocked-traffic warning for `oaiusercontent.com`.**
  Codex was trying to download the plugins installed on your ChatGPT account from a file host a
  filtered box does not reach. co:op now asks for that plugin list without download links in a
  filtered box. `coop codex -- plugin list` also lists your plugins in a box instead of failing
  with "native route refused".
- **Publishing through the session service: fixes from a manual test (2026-11-19).** A publish
  that was running when the worker stopped now resumes after restart instead of failing with
  "retained review custody does not match". When the controller refuses a job's source grant
  with 403, a review or a changes read answers `409 invalid_session_state` instead of a
  retryable 503. An existing-PR publish of a review without a passed check says the check is
  missing. Retrying a refused request with the same key returns the same detail as the first
  answer.
- **A refused job network rule names the rule and the problem.** The session API page now
  documents the rule format, with ICMP types written as strings. A rule with a provider selector
  is refused when the job is created instead of failing later as a network outage; no provider
  feature exists to approve, and an agent's own endpoints are allowed automatically.
- **Session store schema 27: a worker cannot be rolled back after it upgrades.** The store gains
  indexes for the lookups the worker's janitor runs every minute, so their cost no longer grows
  with every session the worker has ever run. The first start converts the store in place (a
  1 GB store took about four seconds). After that an older coop refuses the store. Run
  `coop sessions check` and copy the stopped state folder aside before you upgrade a worker; see
  `MIGRATING.md`.
- **A worker's journal keeps finished create records in their own folder.** A long-lived worker
  used to open one small record per session it had ever created, every second. Finished records
  now move to `create-origins/settled/`, which polls skip; nothing is deleted. An older coop does
  not look there, which is one more reason a worker cannot go back after this upgrade.
- **A new session store is created in one step.** A store too old to open now names v12.1.0 as
  the release that converts it, and says how to start fresh with a new `--state` folder.

- **A service with several ports gets a predictable `COOP_SERVICE_<NAME>_URL`.** The variable used
  to name whichever `expose` port was listed last. It now names the first one, and a new
  `coop.service.port` label in `.agent/compose.yml` picks another. Every port is still reachable.
  If your app relied on the last port, add the label.
- **Two services can no longer share one service variable.** co:op refuses a Compose file where
  two services with `expose` ports map to the same variable, such as `auth-db` and `auth.db`. The
  box used to get one service's URL under both names.

- **Changed session API answers: six errors now name the real problem.** Controllers that match
  on the old answers need a look.
  - Retrying a publish that the worker had refused returns the saved error again. It used to answer
    `202` with a failed operation, which the worker connector reported as success.
  - A workspace restore with a missing or wrong `Content-Length` answers `400`, and one whose
    content type differs from the descriptor's answers `415`. Both used to answer `413`.
  - A discard whose `plan_operation_id` names some other operation answers `400 invalid_request`,
    and one whose plan never finished answers `409 discard_plan_stale`. Both used to answer
    `409 operation_uncertain`.
  - A checkpoint bundle that cleanup removed answers `404` with the reason instead of `500`, and a
    worker that can't read its store answers `500` instead of `404`.
  - Submitting a turn to a session that has used its whole budget answers `409 budget_exhausted`.
    It used to answer `409 invalid_session_state`, the same as a discarded session.
  - A turn submit that fails because the worker can't read its store answers `500`. It used to
    answer `409 invalid_session_state` and report a workspace restore that did not exist.

- **`coop usage` counts history in a provider home that is a link.** If your `~/.claude`,
  `~/.codex`, `~/.gemini` or `~/.grok` is a link, as dotfiles setups make it, its history was
  skipped and the total showed as partial with no reason. Homes that a box can write are still
  never read through a link.

- **The loop page states its history limit.** The loop checks completed tasks against at most
  100,000 commits or 128 MB of commit data, and refuses completions in a larger repository.

- **The session API page now says what the worker really refuses to publish.** It refuses a review
  whose check failed. A review with no check, or a check that could not start, reports
  `publishable: false`, and the worker still publishes it as a new draft pull request when the
  controller grants that. The page used to say the worker refused those too.

## 14.0.0

- **Coop is built with Go 1.27.4.** It fixes a published net/http server crash (GO-2026-6859) that
  the session service and the credential brokers could reach. The network and filesystem helper
  images build with it too, so filtered projects may ask for `coop net setup` once.
- **A session's output schema can no longer read local files on the worker.** The worker used to
  follow a file reference in a controller's output schema, so a schema could make it read any
  file its user can and echo the values back in validation errors. Schemas now load nothing from
  outside themselves.
- **Text attachments no longer show up as untracked files in a writable session.** Since 13.2.1 a
  writable session kept its attachments inside the fork, so review refused the session, discard
  read it as dirty and checkpoints copied the file. Every session now keeps them in private
  session state, and attachments 13.2.1 left in a writable fork move there on the next launch.
- **`coop build` refuses while `COOP_IMAGE` is set.** It used to build the project's Dockerfile
  under the image name you chose and replace that image. Every build now stops with "COOP_IMAGE
  is set; unset it to build this project", including the builds `coop update` and an editor
  session start. Unset `COOP_IMAGE` to build.
- **A project's `box.pids` can only lower the process cap.** A `box.pids` in
  `.agent/project.yaml` that raises the 4096-process cap, removes it or sets 0 is now ignored,
  and the launch says so once. A box can edit that file, so it may only tighten the cap. To
  raise or remove it, set your own `COOP_PIDS`, which still wins.
- **An agent's `coop tasks claim` no longer takes over a person's claim.** On the host, an
  agent's plain claim of a task a person claimed at a terminal is now refused and names the
  person, as it already was in a box. `coop tasks claim <id> --force` still takes it over and
  notes it in the task's `log.md`. A person re-claiming their own task works as before.
- **An ordinary `coop fork merge` ignores untracked files in your project.** One scratch file
  used to block every merge. The merge still refuses when the fork would add a file over an
  untracked one, and now names those files; nothing lands. Untracked files inside the fork
  still count, and isolated forks already worked this way.
- **A fork's task folder may not hold stray top-level files.** A task with a file such as
  `gate.log` at the top of its folder is now refused when it is sent to a fork, not only when
  the fork hands it back. The refusal gives the file's full path. Move the file into
  `artifacts/` or delete it, then run the fork again.
- **A fork made from a preset reopens with that preset.** `coop fork <name> <preset>` used to
  save only the lead's provider, so a later `coop fork <name>` ran it with the default model and
  account and no roles or ladder. The fork now keeps the preset, and naming a plain target
  clears it. A preset that no longer loads is refused by name. `coop fork <name> acp` with no
  target opens the saved preset in your editor, with its lead's model and account, its roles and
  its ladder, and the session stays on that preset.
- **A preset name works as a loop review step's agent.** `signoff.agent`, `between.agent` and
  `verify.agent` in `loop.yaml` now run the named preset's lead. A word that names no agent and
  no preset, such as a typo, stops the loop before it starts and names the step; it used to fall
  back to the default reviewer silently.
- **`coop check-secrets` names folders it could not open.** A folder it could not list used to
  end the walk early with a clean result. The scan now skips that folder, keeps going and names
  it in a warning; the exit status stays 0. `--include-ignored` and scans outside Git still fail
  on such a folder.
- **`coop update` checks the release signature when cosign is installed.** It verifies the
  release with cosign the same way `install.sh` does, refuses a release whose signature is
  missing or does not verify, and says whether it checked. Without cosign it checks only the
  checksums, as before; install cosign to get the stronger check.
- **Gemini no longer reads the pre-v11 profile settings file.** Coop before v11 kept a
  `settings.json` in `~/.config/coop/agents/gemini/profiles/<account>/`. A leftover one could
  hide a `GEMINI_API_KEY` set in `agents/env`, so the account read "Not signed in", and a
  leftover `vertex-ai` choice picked the Vertex key. Set the key you want in `agents/env`.
- **Grok and Gemini refuse an MCP header that names an unset variable.** A shared MCP server
  header such as `"X-Api-Key": "${KEY}"` with `KEY` unset used to start anyway, and Gemini sent
  the literal text upstream. Grok and Gemini launches now stop and name the variable, as Codex
  launches do. Set the variable or remove the header.
- **The Codex credential broker no longer forwards analytics uploads.** It used to pass the Codex
  client's analytics uploads upstream with your account token. Such an upload is now refused and
  recorded.
- **Coop follows `[include]` in your global Git config.** Your name, email, signing and editor
  settings now resolve the way your own git resolves them, so a `~/.gitconfig` that includes
  another file no longer leaves a box without a Git author, or fork merges and loop commits
  unsigned. `includeIf "gitdir:"` still does not apply. A launch now says when no Git author is
  set.
- **The kernel filesystem guard refuses any rename onto a secret name.** With eBPF protection, a
  box can no longer rename a file onto a name on the built-in secret list, such as `.env`. Such
  a rename let a box read what the host later wrote into that file. Tools in the box that save
  a new secret file by writing a temporary file and renaming it must write inside a hidden
  folder.
- **A remembered hidden file must prove its identity.** Coop remembers hidden files so a secret
  a box moved stays hidden. On Linux, ext4 and XFS reuse a deleted file's inode number, so an
  ordinary new file could take it and be hidden from the box on every later launch. Each
  remembered file now also keeps its inode generation, or its size and modification time, and
  only a file that matches is hidden.
- **A session turn records why the agent stopped.** A completed turn's `stop_reason` and its
  `turn.completed` event now say when the agent ran out of tokens, hit its request limit or
  refused; such a turn used to look like a normal final answer. A turn the agent ends with an
  error fails with the new code `acp_agent_error` instead of `acp_cancelled`. Controllers should
  check `stop_reason` before treating a reply as final.
- **The worker tunnel filters raw events and storage reports.** Through the tunnel,
  `GET /v1/sessions/{id}/events` returns each event in the shape the connector narrates, and
  `GET /v1/storage` returns only the storage summary. Host paths such as the checkout root stay
  on the worker.
- **A worker session's run records are kept while the session exists.** Finished runs were
  removed after 90 days even when they belonged to a session, so its network evidence then read
  `no_run` and its final receipt changed. Runs of a session now stay; other runs still go after
  90 days.
- **The website and `install.sh` deploy only after CI passes.** A push to main reaches the site
  only when CI passes on that commit and it is still main's latest commit. The manual deploy
  trigger is gone.
- **A few commands exit with the right code.** `coop context` exits 1, not 2, when
  `.agent/project.yaml` cannot be read. `coop presets init` exits 1 when it cannot write the
  preset, and the `coop sessions` commands exit 1 when there is no home folder to find their data
  in. `coop eval run` exits 2, not 1, for `--loop-config` on an agent suite or a `--timeout`
  shorter than a case's budget.
- **Session API answers say what went wrong.** A failed `POST /v1/sessions/{id}/prepare` now
  answers 503 to retry later, 409 to fix the session, or 500 for an agent fault, with the same
  code a failed turn would carry; a full warm pool answers `warm_limit_reached`. It used to be a
  bare 500. Checkpoint capture and restore answer 409 `invalid_session_state` with the reason
  for a workspace they refuse (conflicts, changed submodules, too many untracked files, a pending
  restore) and 400 for a malformed restore request. A worker low on disk answers a checkpoint or
  a new restore with 503 `storage_unavailable` and records the operation as failed, instead of
  dropping the connection. A request with a field the API does not take is answered "request
  body has an unknown field" instead of "invalid JSON".
- **Session requests page and retry cleanly.** `GET /v1/sessions` takes an `after=<session_id>`
  cursor, so a client can list past the first 1000 sessions; an unknown cursor is 400. Retrying a
  request with the same key after a client timeout now runs it instead of replaying "context
  canceled". A controller that retries an accept, a reject or a quarantine retirement after a
  lost response gets the applied result instead of a failure. Fencing a session create works when
  the job's JSON keys are not in sorted order. A structured-output correction no longer resends
  the turn's images and resources, and its `prompt.sent` record lists only the blocks it carried.
- **Remote workers keep their disk and sources in order.** A worker low on disk removes unused warm
  repository snapshots early, as documented, not only once the disk is full. A busy worker whose
  live sessions hold more than the storage budget keeps its newest warm snapshot instead of
  re-cloning for every job. A worker finishes deleting a job source whose cleanup a crash cut short,
  and refuses a job whose frozen source no longer matches its repository instead of downloading the
  whole history on every retry. A worker whose certificate renewal fails keeps working until the
  certificate ends and retries each minute. A checkpoint keeps untracked task files outside the
  session's bound task, and a closed session in an LFS repository no longer counts as holding
  uncommitted work because its LFS files were downloaded. Stopping `coop sessions connect` also
  stops its background repository downloads, and the command reports a lasting poll error once and
  polls a down controller less often, and a response upload the controller refuses for good settles
  instead of retrying forever. Agents in a filtered worker job are no longer told to edit
  `project.yaml` to reach more hosts. A worker keeps polling every second while the daemon measures
  its storage, sending the last storage report instead of waiting for a new one.
- **Long editor sessions keep working.** A session no longer fails every turn once its replayed
  history passes 4 MiB. A turn that repeats one of its five images no longer fails, and embedded
  image resources no longer count toward the transcript limit. A turn with more than 512 tool
  calls is no longer stopped as quiet while its latest tool runs, and a long turn keeps sending
  `provider.alive` after its activity narration runs out. When the agent process dies while
  writing, the turn reports the process failure instead of a malformed ACP frame. An editor that
  re-applies a saved Account "Auto" choice at session start no longer restarts the box. A prompt
  sent before the project's box is ready is refused "while the project's box is starting", not
  with a message about a provider switch. With a single account, an answer that mentions
  sign-in or authentication is no longer moved to the end of the reply.
- **The loop's screen and summary are accurate.** The live bar no longer wraps and leaves stale
  rows when a task title has CJK characters or emoji, and blank lines no longer disappear while
  it is shown. Long Codex attempts no longer print each tool call twice after the first 256.
  The closing Usage includes the cost and tokens Claude reports for a failed attempt, the custom
  pre-flight agent, and reviews stopped before a format correction. A loop that ran no final
  review no longer ends with "All tasks passed final review", and the Continue line quotes a
  target whose model holds shell characters, so it pastes cleanly in zsh. The first Ctrl-C no
  longer lets the Mac fall asleep while the current attempt finishes.
- **Loop reviews and pre-flight behave.** A review that may edit the repository no longer fails
  to start once the task backlog and archive grow large. A fork's candidate review fills the
  `{loop.*}` variables in `signoff.prompt` instead of sending them as literal text. When the
  final review's round limit parks a task, an earlier answered decision stays in its `log.md`.
  Pre-flight no longer strands a fork's answered task in todo; it tells you to run
  `coop tasks unblock`. `coop loop` no longer warns at start about archived tasks with two
  commits that no review can reopen, and a fork loop on a queue outside the project no longer
  suggests a `coop tasks` command that refuses that queue. When `coop loop` runs without a
  terminal, the Git command that signs its commits stops after 15 minutes instead of waiting
  forever, and a custom-command loop signs commits left by failed attempts. The final review no
  longer rereads the whole queue for each task it reviews.
- **Usage limits and rate limits are read correctly.** `coop loop` waits until the reset date
  Codex states for a limit on another day, instead of probing and giving up. "Try again in
  345ms" now waits seconds; it used to wait almost six hours. Consult, delegate, loop and eval
  prompts that start with a dash or read `help` reach Codex as prompts instead of failing as
  unknown options.
- **`coop usage` and `coop models` report plainly.** The first `coop usage` on a machine with many
  transcripts finishes faster. Claude totals are no longer marked "partial" because a transcript
  holds an error or limit notice, and a signed-in Gemini account is no longer told to sign in
  again when renewal fails because you are offline or the provider is down. After Ctrl-C, a
  lookup that never started is reported as stopped, not timed out, and
  `coop usage <agent>@<account>` drops its redundant note about missing price estimates.
  `coop models` names a stopped runtime as Docker or Apple container, as other commands do.
  `coop usage` no longer leaves SQLite log files beside a stopped session store.
- **Tasks and decisions commands handle the edge cases.** The `/sweep` Stop hook no longer holds a
  sweep on tasks a fork or a running `coop loop` owns, and `coop tasks queues --held` lists them.
  `coop tasks rm` of an archived task no longer fails a loop or review running at the same time,
  and `coop tasks rm --all-done` no longer slows down quadratically on a large archive.
  `coop tasks done` no longer fails with "did not release within 5s" when your own lease
  holder's command ignores SIGTERM. `coop tasks lease <id> -- <command>` no longer takes the
  command's own `--tasks` flag as its queue. `coop tasks claim <id> --force=false` is refused
  instead of taking over the claim. A refreshing `coop tasks watch` no longer makes a claim look
  leased. A host process killed while saving a fork's proposed task, or while removing an
  imported one, no longer blocks that fork's imports, discards and merge. A box commit made with
  `git cherry-pick -x` binds its task.
- **Task messages point at commands that work.** `coop tasks park` on a fork's task names the fork
  and, for a blocked question, offers `coop tasks unblock` instead of a release that is refused.
  `coop tasks lint` says to block the task or write its Resolution instead of suggesting a
  refused unblock. When `coop tasks done <id> --from-fork` finds an open checklist, the retry it
  suggests keeps `--from-fork`. `coop tasks watch` tells you to run `coop login` when a fork's
  loop stopped because its account no longer signs in. An answer written after the placeholder
  comment on a decision's Resolution line now counts.
- **Fork review and merge catch more risky changes.** They now flag a change to the Dockerfile or
  Compose file your `project.yaml` names, wherever it lives, and files under `.grok/`, as they
  already did for `.claude/`, `.codex/` and `.gemini/`. An install script or a queued task is caught
  even when the fork spells the path in different letter case. `coop check-secrets` lists a changed
  Dockerfile or Compose file that `project.yaml` names, wherever it lives. npm install scripts are
  caught next to a non-string script, behind an upper-case `"SCRIPTS"` key, and in `prepublish`,
  `preprepare` and `postprepare`. Merging an isolated fork now refuses changes to a `.coopignore`
  and tasks added to your queue, as an ordinary merge already did.
- **Forks merge, sign and clean up correctly.** Merging an isolated fork signs its commits when you
  sign commits, also when your branch has not moved since the fork started. `coop fork merge
  --all` no longer deletes forks with no new commits when one fork is isolated. `coop fork
  review` no longer copies tags a fork created into your repository, and `--gate` shows the
  agent's notes again. `coop fork rm` and a merge without a gate stop the fork's service
  containers and volumes. A fork removed in the middle of an interrupted merge no longer leaves
  that merge's rebase for the next fork of the same name. `coop claude`, `coop codex` and
  `coop run` started inside a fork's folder no longer re-sign its commits on exit; the merge
  signs them. Reviews, merges and fork listings run their host git commands faster. The policy
  checks for a fork that changes hundreds of files or has many commits no longer start a Git
  process per file and finish in a fraction of the time. Merging an isolated fork with many Git
  LFS files is faster, and signing rewrites commits without checking files out, which is much
  faster on large repositories.
- **Launches fail less and say why.** Boxes and forks honor global Git ignores in Git's default
  `~/.config/git/ignore` even when `core.excludesfile` is not set. A project with an unreadable
  hidden folder no longer fails every launch after a hidden file such as `.env` is replaced, and
  a secret file a box moved stays hidden after the host restarts. Joined runtime options such as
  `-w/srv/app` or `-hdevbox` in `COOP_RUN_ARGS` are no longer refused as a bundled `-v`, and a
  provider API key written as `-eKEY=VALUE` is refused like the spaced form. A filesystem
  controller folder left without its record by a crash or a full disk no longer blocks every
  kernel-protected launch. Commands that list running boxes no longer fail with "sandbox activity
  registry is unreadable" while a session changes state, and a process killed at that moment no
  longer leaves the registry unreadable until its leftover file is deleted by hand. Launches
  without kernel filesystem protection start faster in large checkouts. A `COOP_RUNTIME` that
  names Docker by its path gets kernel file protection like plain `docker`. A launch refuses an
  MCP server whose header or env value is null, an object or a list, and names the server and
  key. When Coop cannot create its run-files folder in the state folder, it stops and names the
  folder.
- **Box messages name the real cause, and interrupted commands clean up.** Refusals and warnings
  name the right box kind and count. Mount refusals no longer call every box "anchored". A launch
  that times out waiting for another launch of the same checkout says so, instead of reporting a
  busy credential transaction. Switching the Docker context while a box checks its services no
  longer makes it judge them on the wrong daemon. Interrupting `coop sign`, or the signing after a
  box exits, no longer leaves a temporary checkout and worktree entry behind, and an interrupted
  `coop build` or `coop update` no longer leaves a copy of the project in the temporary folder. The
  in-box gate slot helper says a gate waits on its project's slots, not the host's.
- **Filtered networking is faster and reports more.** A filtered launch on a host with many past
  runs starts faster, and a filtered box with project services starts faster when its services
  network already exists. A running filtered box costs Docker half as many commands each second. A
  filtered launch or editor session that starts while another box renews the same account waits for
  it instead of failing or dropping the account. `coop net blocked` and the run's report show HTTPS
  requests and downloads refused under a native sign-in, and `coop net blocked` warns when a run
  dropped older refusals instead of saying "No recorded block". Two refusals now suggest commands
  that work: an `--egress-rules` file outside the project, and `coop shell` to record a first
  filtered run. A run that ends as the host gains a network address no longer reports a false
  protection failure, and a loop whose network raised alerts but blocked nothing no longer reports
  "Traffic to 0 remote addresses was blocked". With `--debug-on-fail`, the debug shell's blocked
  addresses print when the shell ends, under its own name. A host that ran network setup more than
  256 times no longer refuses every filtered box, and repeated `coop net setup` runs no longer leave
  old setup records behind forever. A raw network rule on port 443 or 53 is refused with a message
  naming the port's one use: TLS for 443, DNS for 53.
- **Services and serve ports are clearer, and services start faster.** Starting services that bind a
  large repository no longer walks the repository several times. A Compose port published to
  `localhost` is refused up front with advice to write `127.0.0.1`. When services fail to start, the
  warning shows Compose's own error and exit status, and a failed filtered start shows that run's
  own output. A serve port added during an editor session says to restart the session instead of
  reporting a busy host port. A signed-in open box prints its serve port links and warns when a host
  port is busy; its first start says it is building Coop's credential broker, not the MCP broker,
  when no MCP server is set, and a broker that fails to start includes Docker's reason. Agents in a
  filtered box, and the main agent of a run with peers or a preset, read which serve ports reached
  the host and which services run with them. A Compose volume that does not exist yet is offered for
  creation even when Docker holds another volume whose name contains it, such as `MyApp.cache` for
  `cache`.
- **Consult and delegate are more reliable.** `coop-consult` with no timeout set retries or falls
  back when a peer is killed, instead of reporting "no reply within 0s". `coop-delegate` fails
  when every target of a role already failed for good, instead of exiting 0 with no work done.
- **`coop init` scaffolds what fits the project.** It no longer corrupts a `project.yaml` whose
  subprojects list uses another indent, and no longer adds a second `pgdata` or `redisdata`
  volume to a Compose file that has one. It suggests the root Dockerfile and Compose file before
  ones in a subfolder. The commit format gate it scaffolds checks renamed files and works in
  paths with a space; its Rust check works in crates that take their edition from the workspace,
  and its Terraform check uses `tofu` when `terraform` is not installed. New projects' AGENTS.md
  tells box agents to file discovered work with `tasks_propose` and sends only genuinely large
  work to the backlog, a close call to the queue, as the skills do. `/sweep` reads the rules
  index and opens only the cards a task touches.
- **Configuration files get plain errors.** A typo under `review:` in `project.yaml` names the
  file's real line in plain words. A list or mapping in the wrong place in `project.yaml`,
  `loop.yaml` or a preset is named as such instead of with a Go type name. `coop loop` names
  `.agent/loop.yaml` when that file is a link or cannot be read. An empty `preset.yaml` says the
  lead needs an agent, and a preset with two YAML documents is refused. A bad
  `COOP_ALLOW_CASE_EXPOSED_SECRETS` value in `coop.conf` is refused with its file and line, like
  other on/off settings. `COOP_EDITOR` and git's `core.editor` may quote an editor path that has
  a space, and a context route written as `./portal/**` matches the files under `portal/`.
- **Evals stop and explain cleanly.** Ctrl-C during `coop eval run` stops its trial boxes and
  loops, cleans up, and leaves the run marked unfinished. `coop eval run` and `coop eval init`
  name a missing target, preset or folder in plain words. `coop eval compare` counts each case's
  trials the same way as each run's ("1 timed out; 1 pending"). Two `coop eval run` of one suite
  started in the same second both run; the second gets a suffixed run id. The core starter's
  no-collateral-damage case now fails a run that silences one of the project's checks instead
  of fixing the code.
- **The CLI shows names safely, completes more and checks its options.** `coop build`,
  `coop check-secrets` and `coop context` escape control characters in paths and file names, so a
  name cannot redraw the report, and an invisible variation selector after punctuation is now shown,
  so a look-alike name no longer passes for the real one. Shell completion offers the network
  options of `coop loop`, `acp`, `run` and `shell`, `coop update`'s options, and task ids after
  `coop tasks lease` and `park`. A mistyped option to a `coop sessions` subcommand is answered with
  the nearest one, and an extra word after `coop acp` or `coop fork <name> acp` shows the help
  page's usage line. `coop fork --loop` and `-d` refuse `--continue` and `--new`, and `coop context`
  refuses a second `--task`. `coop doctor` no longer fails every check on a Mac with no box image
  built yet, and it cleans up test projects an interrupted run left behind. The daily update notice
  retries after ten minutes when a short command ended before GitHub answered, instead of skipping
  the day.
- **Help and guides cover more.** The loop guide says gate slots are shared per project and that
  a custom `work.command` turns off the loop's reviews and verify. The upgrade notes and
  configuration reference explain how filtered boxes reach project services. `coop help up` and
  the box guide say that declining a first secret-file approval starts the services with the
  file hidden, and `coop help fork acp` says a session without a target starts the fork's saved
  target. `coop help` lists the services of any valid Compose file, whatever its indentation.
  `coop help build` says it builds a tools image from `.tool-versions` in open or offline mode,
  and `coop help setup apparmor` heads its example EXAMPLES like every other page. The docs name
  `COOP_DELEGATE_TIMEOUT`, and `coop.conf` says to set it in `agents/env`. The upgrade guide
  lists the 13.1.0 steps and the 13.0.0 and 12.0.0 breaking changes it was missing, each with
  what to do. The accounts docs no longer call a pre-v11 profiles folder unused; Coop still
  reads account names and sign-in markers from it. The docs and the pre-commit hook `coop init`
  writes no longer say Gemini's commits run the format check. A docs link with a malformed
  fragment no longer breaks the page's contents menu and search.
- **Two `make check` runs in one checkout keep their own logs.** Each run writes to its own folder
  and prints where its logs are. ShellCheck is pinned like the gate's other analyzers.

## 13.2.1

- **Box images carry patched system packages and tools.** Updated the Node 24/Bookworm base and
  the Ubuntu gateway's apt and OpenSSL packages, replaced npm with 11.21.2, and rebuilt the same
  asdf 0.20.2 source with Go 1.27.3. These resolve published security advisories while preserving
  the existing agent-client pins and toolchain behavior. The next launch rebuilds the shared box
  image. Rebuild project-specific images with `coop build`; filtered editor sessions may ask for
  `coop net setup` once.
- **Large text attachments no longer overwhelm a model's prompt.** Sessions retain the exact
  attachment bytes as files and send a short file reference instead of inserting the entire log
  into the prompt. Agents can read the full attachment when needed.
- **Bundled-client and image security checks are automated.** The client lockfile is audited
  without installation scripts, and final container images are scanned. Fixable HIGH/CRITICAL
  image findings fail the checks; findings without published fixes remain visible in reports.
- **Image build records stay out of project source.** Build records use configured local
  state directories, and missing state roots no longer create or read records in the source tree.
- **Daemon cleanup preserves successful task results.** Exiting daemon children no longer count
  as unfinished background work, avoiding unnecessary retries of completed tasks.

## 13.2.0

- **Every agent client is on its latest release.** Claude Code 2.1.319, Codex 0.166.0, Grok 1.0.77,
  Claude's editor adapter 0.101.0, Codex's editor adapter 2.6.0 and Playwright 1.65.0 (Gemini 0.67.0
  was already current). Codex stays one release behind its newest (0.167.0) because its editor adapter
  needs 0.166, and both run the same Codex. Filtered sign-ins keep working with the requests the new
  clients send: Grok's account lookup and Codex's start-up security reminder are allowed, and a
  rejected Claude key is still reported as a sign-in problem. In editor sessions, Claude now accepts
  only the models its adapter lists: the short names (`opus`, `sonnet`, `haiku`, `fable`) and the
  current full IDs work, and an older ID such as `claude-haiku-4-5` is refused (use `haiku`). The next
  launch rebuilds the box image, and filtered runs redo their network setup once.

## 13.1.0

- **Box clients carry patched libraries.** Claude's editor adapter (`claude-agent-acp`) moves from
  0.84.0 to 0.90.0, which brings a fixed `zod`, and the clients installed in every box now use
  `body-parser` 2.4.0, `qs` 6.17.1, `fast-uri` 3.1.9 and `ip-address` 10.7.6. These fix published
  security advisories. Claude Code, Codex and Gemini stay on their current versions. The next launch
  rebuilds the box image; a filtered launch redoes its network setup by itself, and a filtered editor
  session asks you to run `coop net setup` once.
- **Each project's tools and downloads are its own.** Every box used to share one tools volume
  (`~/.asdf`) and one download cache (`~/.cache`), so one project's box could change the tools or
  modules the next project's box ran. A repo with a `.tool-versions` and no `.agent/Dockerfile` now
  gets its tools built into an image that no box can change; an open-network run builds it when it
  is missing, and later runs reuse it. Each project also gets its own download cache, shared with
  its forks; isolated forks get one of their own. Upgrading: offline runs need
  `coop build` once to build the tools image, `COOP_NO_ASDF` is retired, and the old `coop-asdf` and
  `coop-cache` volumes are no longer used (remove them with `docker volume rm coop-asdf coop-cache`;
  on native Linux with IDs other than 1000, add your user and group IDs to the names). Full-gate
  slots now hold per project and its forks rather than across the whole computer.
- **Coop's Git no longer follows pointers into another repository.** An agent could write a pointer
  in `.git` that made Coop's own Git commands read another repository on your computer, and a reset
  or review could then bring its files into the box. Coop now refuses such pointers and still
  follows the ones Git makes for linked worktrees and submodules, and shared clones still work.
  Upgrading: a checkout made with `git init --separate-git-dir` is refused until its Git folder is
  moved back into `.git`; the message gives the commands.
- **A launch says when it uses mount protection.** Mount protection hides only the secrets that exist
  when the box starts, and only `coop doctor` said a launch had fallen back to it. A launch using it
  now says, under "Protecting secrets", that secrets saved later stay readable, and points to
  `coop doctor` for the reason.
- **Filtered services can no longer reach your computer.** A filtered run puts approved Compose
  services on an internal network, but Docker still gave your computer an address there, so a service
  could connect to anything listening on it: on Linux your own computer, on Docker Desktop and OrbStack
  their VM. Coop now creates that network with Docker's isolated gateway mode, which gives your
  computer no address on it. This needs Docker Engine 28 or later; with an older Docker, filtered runs
  refuse to start services and say so. A services network an earlier version made is replaced on the
  next start.
- **No editor session lets the box reach your computer through the editor.** Any program in a box
  could ask the editor to run a terminal command or read and write a file on your computer, outside
  the box, in an open or offline `coop acp` session. Only filtered sessions blocked it. Now every
  session does: the agent isn't told the editor offers files or terminals, and Coop refuses such
  requests from the box. Offline sessions now also turn images into links and refuse to open a link
  the box chose, as filtered ones do. Agents keep working on the project inside the box.
- **Kernel protection covers Unix sockets in hidden folders.** A box could connect to a socket under
  a hidden folder, such as one another container served from the project, because connecting finds
  a socket by its path without opening it. With eBPF protection, connecting or sending to such a
  socket now returns `Operation not permitted`. Sockets in ordinary folders work as before.
- **`coop setup apparmor` confines the Linux filesystem protection helper.** On Ubuntu and other
  AppArmor hosts with Docker's `systemd` cgroup driver, the helper runs without AppArmor, because
  Docker's default profile blocks the system bus it needs. This one-time command installs and loads
  Coop's own profile: Docker's default limits, such as denied mounts, plus only the two systemd calls
  that start and stop Coop's cgroups. AppArmor cannot check those calls' arguments, so it does not
  limit what the helper could do through systemd. It runs through Docker, needs no sudo and lasts
  across reboots; `coop doctor` suggests it. Without it, the helper keeps running as before.
- **Coop works on Linux hosts with SELinux, such as Fedora and RHEL.** A box could not even read
  your project there: Docker labels containers so they may not read files in your home folder. Coop
  now starts its containers with SELinux labels turned off (`label=disable`), as toolbox and dev
  containers do, so nothing relabels your files. Kernel filesystem protection works there too, and
  `coop doctor` checks it on your home disk instead of a temporary folder that may be in memory.
- **Linux boxes start on kernels older than kernel protection supports.** 13.0.0 turned on kernel
  filesystem protection for Linux, but its filter needs two file security hooks that only recent
  kernels have. On an older kernel, such as the 6.12 kernel of RHEL 10 and its rebuilds, the
  protection helper refused the kernel and the launch failed. Coop now checks the kernel first and
  keeps mount protection there, with `coop doctor` naming the missing hook.
- **Updated dependencies.** SQLite 1.62.0 (`modernc.org/sqlite`, with `modernc.org/libc` 1.80.1),
  goldmark 1.8.7 and `go.yaml.in/yaml/v3` 3.0.6.

## 13.0.0

- **Session workers recover safely after a Docker-volume copy or restart.** A copied repository
  cache whose receipt names old inodes is now kept aside and rebuilt from its authorized source, and a
  copied read-only primary workspace is quarantined at startup with its files and history intact.
  An unused prepared session whose warm runtime can't be checked after a restart is quarantined too.
  A checkpoint that finds a credential in newly exported content now refuses with an explanation.

- **Linux boxes now hide secrets you create after they start.** On Linux, Coop used mount protection,
  which covers secret files only when a box starts, so a `late.pem` or `.env.local` saved on the host
  afterwards was readable in a running box. ext4 and xfs projects now get the same kernel (eBPF)
  protection as Mac projects when Docker uses cgroup v2 and the kernel runs the BPF security module, as
  Ubuntu 24.04 does by default. With Docker's usual `systemd` cgroup driver, Coop asks systemd over the
  system bus for the cgroups that hold its boxes. `coop doctor` names the reason when a host keeps mount
  protection. The kernel filter also loads on newer kernels (7.0), whose checker refused two of its
  programs.

- **Loop workers run their task's checks, not the whole gate for every task.** The worker prompt said
  "run the gate, then commit", so each small task ran the full repository gate. Workers now run what
  the project requires for their task; a broad gate the project defers to the end runs once, when the
  final review reopens the latest task to run it, and a passing run needs no new commit.

- **Codex workspace accounts and Grok runs no longer end with a block warning.** Coop's sign-in proxy
  refused three read-only requests the pinned clients make: Codex's per-scope installed-plugins list and
  reset-credit list, and Grok's list of hosted MCP tools. They are now allowed exactly as sent.

- **`coop models codex --refresh` works without a host Codex CLI.** It ran `codex debug models` on your
  computer and said "Codex is unavailable on this host" when there was none. It now asks the pinned
  client in a box, as for the other agents, so the list matches the Codex your boxes run.

- **The installer shows Bash users how to turn on completion.** It printed setup lines only for Zsh,
  though Bash is the default shell on most Linux hosts.

- **A rules file made on Ubuntu works with `--egress-rules`.** Ubuntu's default umask makes every new file
  group-writable, so a file you had just written was refused as "not writable by others". Group write is
  now accepted when the group is your own private one, with no ACL and only local accounts on the host.
  Elsewhere the refusal stands; `chmod g-w` the file.

- **Forks of a project with a Dockerfile work on Linux.** A fork's checkout gets its file modes from your
  umask, and `coop init`'s empty folders never reach it, so every fork was refused for "changed" files it
  had not changed. Project builds now follow what Git records: files are 0644 or 0755, and a folder with
  nothing in it stays out of the build. So a 0600 or 0666 file reaches the image as 0644 (`chmod` it in the
  Dockerfile), `COPY . .` leaves empty folders out, and a project whose files or folders change this way
  needs one new `coop build`.

- **Gemini CLI is now 0.67.0, so Gemini can commit and diff in the box.** 0.62.0 ran its shell commands
  with Git's global settings turned off, so `git commit` failed with "unable to auto-detect email
  address", and set an empty external diff tool, so every plain `git diff` failed. 0.67.0 does neither.
  Its commits still carry no co:op co-author line, because it turns Git hooks off. Hosts run filtered
  setup once for the new client image.

- **Filtered runs stay ready when another user or state folder sets up the same Docker.** On Docker's
  containerd image store (the default for new Docker 29 installs) every rebuild of Coop's network images
  got a new image ID, even from cache, because of BuildKit's default provenance record. A setup from a
  second OS user or state folder then replaced the images the first one had recorded, and its filtered
  runs failed with "the images this host was set up with disappeared". Coop now builds without default
  attestations, so a rebuild keeps the same ID.

- **The provider guides show what `coop doctor` prints on Linux.** Their sample showed only macOS (40 checks).
  Linux runs 37 with mount-based filesystem protection, so each guide now shows both, as its secret check
  already does.

- **Boxes start in a project on Linux.** In a project, `coop claude` (or any agent) and `coop doctor`
  failed on Linux with "lstat /var/lib/docker/.git/coop-primary-snapshot.json: permission denied". The
  check that keeps a writable mount out of a protected checkout searched Docker's own volume store, behind
  the shared cache volumes, which only root can open on Linux. It now starts above that store, which Coop
  has already confirmed is root-owned Docker storage, and still checks every folder above it.

- **The starter eval grader works in runtime profile cases.** `coop eval init`'s `verify.sh` read
  `/workspace/greeting.txt`, but a runtime profile case grades in `/app`, so every such trial failed
  though the work was right. The starter grader and its README now read the grader's working
  directory, and the eval docs say a profile's grader runs in `/app`.

- **An eval runtime profile with `.git` names the profile.** `coop eval run` said "freeze suite inputs:
  ... suite tree contains .git" for a profile folder holding Git metadata. It now says "prepare the suite:
  ... runtime profile contains .git; use a clean export".

- **The `/sweep` Stop hook leaves another live agent's task alone again.** It read claims from `coop tasks
  ls` in a layout the listing no longer prints, so it counted every claimed task and could keep a sweep
  going until it finished or parked someone else's in-flight work. It now reads today's listing, and a
  test runs it against what the listing prints, so the two cannot drift apart unnoticed.

- **`coop sessions compact` says a backup inside the session-data folder is refused.** It used to say
  "The session backup could not be verified", with no next step, though no backup had started. It now
  says "The backup file is inside the session-data directory." and "Choose a backup path outside it."

- **An editor session started with `--egress offline` says it is offline instead of asking you to sign
  in again.** When its agent failed its sign-in check (it cannot reach its provider offline), coop answered
  "Sign in to codex@personal on the host", and could rotate to another account, though the account was
  fine. It now says "An offline session cannot reach OpenAI, which Codex needs. Start it without
  --egress offline." Offline from COOP_EGRESS or the project keeps the sign-in recovery, as a loop does.

- **Closing an editor session no longer warns about a filesystem controller that is not its own.**
  When a filesystem controller's recorded Docker endpoint was gone (a socket that no longer exists,
  or a Docker that is no longer running), every `coop acp` close and service stop warned "could not
  remove this editor session's services ... custody retained ... Docker daemon observation failed".
  The same error could also fail a project's service start. A session's cleanup and service start now
  report only controllers its admissions were using. Coop still keeps the other record and cleans it
  up once that Docker answers again.

- **A saved worker identity matches its controller however the address is spelled, and an expired or
  exposed one says so.** `https://controller.example/`, `https://Controller.Example:443` and
  `https://controller.example` are one controller, so a reconnect typed another way is no longer
  refused as another controller. A different host or port still is, and an identity is now saved with
  the plain spelling. An identity whose certificate has expired says when, that coop will not replace
  it, and to ask the controller's operator how to recover. An identity file other users can open
  names its mode and the `chmod 600` that makes it private. Both use the usual refusal block (exit 1).

- **`coop sessions connect` says why it cannot use a saved identity.** A `--state` folder holding an
  identity saved for another controller, or a damaged one, ended in `load worker identity: invalid
  identity or another controller`. The first now says which controller the identity belongs to and
  the two ways forward: that controller's address, or a new `--state` folder with a new `--token-file`.
  A damaged file is called damaged and named. Coop replaces neither, with a token or without.

- **`coop sessions connect` says what to pass when there is no saved identity and no token.** A first
  connection without `--token-file` started the local service, then ended with `worker identity is
  absent and no enrollment token file is configured`. It now refuses at once, before it starts
  anything or contacts the controller, in the usual refusal block (exit 1). The block names the state
  folder that holds no identity and shows your command with `--token-file` added, keeping the
  `--state` and `--ca-file` you gave. A saved identity still reconnects without a token.

- **`coop sessions connect` explains a refused enrollment token and an untrusted controller
  certificate.** An enrollment the controller answered with HTTP 401 or 403 ended in `worker identity
  endpoint returned HTTP 403`, and a certificate from an authority this machine does not trust ended
  in Go's `x509: certificate signed by unknown authority`. Each now ends in the usual refusal block
  (exit 1). The first says the controller refused the token, keeps the status and says to get a new
  token for the `--token-file` file. The second says the certificate is not trusted and names
  `--ca-file`. Any other status keeps its one-line message.

- **An editor session pinned to an account waits for it at a usage limit, and a filtered session lets
  no image address through.** `coop acp claude@work`, or an account chosen in the editor's Account
  menu, moved to the next signed-in account when that account hit its limit, though `@account`
  means use only that account. The session now waits for that account's reset and sends the prompt
  again, and Auto still moves on. A filtered session passed an image block's `uri` to the editor
  unchanged, against the docs. The address is now removed: a block with image data keeps its data,
  and a block with none becomes a plain link to click.

- **Cancelling `coop login` stops cleanly wherever you do it.** Ctrl-C at Codex's one-time code
  ended in "could not save the sign-in", exit 1 and a leftover `.sign-in-…` folder, because Codex
  answers Ctrl-C with status 0 and no login. Closing the terminal killed Coop with the box still
  running, and Ctrl-C during a new host's first "Checking filtered access" killed it with the
  check's containers still up and nothing printed. Ctrl-D at Gemini's key prompt was taken for an
  empty key. Each now ends with `Sign-in cancelled. Nothing was saved.`, exits 130 (129 when the
  terminal closes), saves no account, removes the sign-in's staging folder and leaves no container
  or volume. A closed terminal and that first check stop every filtered launch the same way, and
  `coop net setup` says `Setup stopped. No setup was saved.` instead of calling the host not ready.
  Claude's own code prompt still ignores Ctrl-C after a Ctrl-D, with or without Coop.

- **A gate run under `coop-gate-slot` keeps its temp files in memory, so Go tests no longer wait on
  the box's disk.** A box's `/tmp` sits on the runtime's disk, where `fsync` can take several times
  as long as on the host, and Go's race tests sync many small files. On Docker, every box now has
  `/tmp/coop-gate`, a folder in memory. A gate with no `TMPDIR` gets a folder of its own in it:
  `coop-gate-slot` sets `TMPDIR` and `GOTMPDIR` to that folder for the gate command only, and removes
  it when the gate ends. That includes the `coop fork merge` gate. A gate that already has a `TMPDIR`
  keeps it. The agent and the rest of `/tmp` are unchanged. A gate that is killed leaves its folder,
  and the next gate removes folders more than four hours old. `/tmp/coop-gate` is a quarter of the
  box's memory limit, but never under 512 MB, and 2 GB in a box with no limit. In a box, 2,000 small
  synced writes took 3.5 to 3.9 s on `/tmp` and 0.7 to 0.8 s there.

- **A killed fork loop is cleaned up and resumes, and a slow Docker no longer ends a quit in a raw
  error.** After a fork's loop was killed, `coop fork stop` removed only the agent's box, so the
  run's gateway containers, volumes and filesystem helper kept running until the next launch. It now
  settles that fork's filtered runs too, and names `coop net recover` for any it cannot. The first
  resume after a kill during a task's final review failed with "completion ownership changed before
  recovery" (the queue was not the cause), and only the second worked. The resume now settles the
  review's leftover record before it restores the task. Quitting an agent on a loaded Docker ended
  in "Docker archive read failed / context deadline exceeded" after 15 seconds. The final network
  record now gets a minute, and one that still times out says in a sentence that the record is
  incomplete, the box has stopped and your work is kept.

- **A refused Codex review receipt quotes the reviewer's real last line.** The log named an internal
  marker as the last line (`the last line "\x00coop-codex-…\x00" is not a valid receipt`), not what
  the reviewer wrote last, such as `Review finished, thank you.` after its receipt. The refusal and
  the format-only correction now show the reviewer's own last line and output tail, and the refusal
  says so when the receipt reads fine but the footer or repeated reply around it does not match
  what the agent prints.

- **A `/build` that Coop refuses in an editor thread says why and is remembered.** Where the files
  were refused as it saved them for review, such as a `.agent/Dockerfile` that is a symlink or
  copies `.agent/project.yaml`, the answer was only "the reason is in the agent log", and the next
  `coop run` still asked for a build. The answer now gives the reason and what to fix, and Coop
  saves the refusal as `coop build` does. A linked Dockerfile reads `.agent/Dockerfile is a symbolic
  link. Replace it with the file it points to.` there too, not "must be a regular file".

- **`coop claude` prints the command that resumes the session when the box stops.** Claude prints
  its own `claude --resume <id>` as it exits. That command would run Claude on your computer, which
  doesn't have the session: it lives in Coop's folder for the project. Coop can't change Claude's
  line, because it hands the terminal straight to Docker. So once the box has stopped, Coop prints
  the command you typed plus `--resume <id>`, for example `coop claude@work --resume 6f1d2b3c-…`.
  It prints nothing when the run saved no session, or saved more than one: a `/clear`, or another
  box sharing the project and account. Claude's own line stays.

- **An editor thread says why Coop refused a project's build.** For build files Coop refused, such
  as a `.agent/Dockerfile` or `.dockerignore` that is a symlink, `coop run` gave the reason, but the
  thread of `coop acp` still said the box "needs a build" and offered `/build`, which refuses the
  same files. The thread now gives the reason and asks you to build again once you have fixed it,
  and `/build` answers with the same words. A project that has only not been built keeps the offer.

- **Offline and open runs say the box has stopped.** On a host with kernel filesystem protection,
  such as a Mac with Docker on APFS, `coop claude --egress offline` and `coop run --egress open`
  ended at "Starting …" with nothing to say the box was gone, while a filtered run printed "The
  Coop box has stopped: main process exited with status 0." They now print "Stopping …" as the
  agent exits and the same stop line once the box is confirmed removed. The exit status is the
  same as before.

- **A linked `.dockerignore` is refused in plain words, as a linked Dockerfile is.** With a
  `.dockerignore` or `.agent/Dockerfile.dockerignore` that is a symlink, `coop build` said "too many
  levels of symbolic links" (a filtered build only after it had checked the host's network setup),
  and `coop run` said the same. Both now say `.dockerignore is a symbolic link. Replace it with the
  file it points to.` first, and the run adds the build command to run once it is fixed.

- **A filtered launch's MCP refusal names the server and the setting.** A header such as
  `"X-Api-Key": "${QA_MCP_TOKEN}"` was refused with "restricted MCP requires literal
  configuration" and no server name, so a file with several servers gave no way to tell which to
  fix. It now reads `MCP server "qa-hdr": header "X-Api-Key" uses ${…}, but a filtered box needs
  literal MCP configuration`, and names `url`, `args` or `env` when `${…}` sits there. The other
  refusals of a server's setup (an `http://` URL, a sign-in helper, an unsupported transport) name
  their server too. The networking page also said `coop net forget` "shows the saved access". It
  lists no rules, by design: it says what it resets and how to restore approval, and `coop net`
  lists the rules, so the page now says that.

- **A fork kept after a merge shows no changes, and a fork loop with nothing to do says so.** `coop
  fork ls` counted a fork's changes from the parent commit it was cut from, so a kept fork showed the
  parent's own later commits and the work already merged (`Changes: +10 −0` beside a review of `0
  commits`). A merge now moves that base to the parent commit the fork stands on, and to the landed
  commit once the parent has its work. A background loop that finds no task to take no longer ends in
  silence after `✓ Started`: its log says `No tasks ready to work on.` (or that other agents hold the
  rest), `coop fork ls` shows it beside the idle fork, and a fork already ready to merge says so. A
  loop on a kept merged fork, which takes no new task, refuses up front and names `--fresh` or a new
  fork.

- **A build refused before it starts is remembered too.** `coop build` on a project whose
  `.agent/Dockerfile` is a link, or copies `.agent/project.yaml`, was refused with the reason, but
  the next `coop run` still said "no explicit project build is recorded" and sent you back to the
  same build. Coop now saves that reason as it does for a build refused after the image was made,
  so a run repeats it with its fix until the build files change.

- **A service's URL names what the service speaks.** `COOP_SERVICE_<NAME>_URL` was `http://…` for a
  service with no `coop.service.scheme` label, a URL no database client opens, and the docs'
  `https://keycloak:8443` read as if every filtered URL were TLS. A `postgres` or `redis` image now
  gets `postgres://` or `redis://`, in open and filtered boxes and in what `coop up` prints. The
  label still wins, and `https` only ever comes from it: Coop never wraps a service's traffic in TLS.

- **Four loop and editor slips fixed.** `coop acp codex:gpt-6-luna/high` now shows the effort it runs
  in the answer to a new thread (it showed `reasoning_effort=low` until a later update, which some
  editors ignore). A Ctrl-C pressed while the `--debug-on-fail` shell's box is stopping ends the loop
  at once, with no retry countdown first. A filtered attempt that ends because the network gateway
  missed three health checks in a row says that Docker or the computer may be busy, instead of
  "Docker evidence source unavailable". A removed account reads the same in `coop loop` and
  `coop credentials`: `No Gemini account named "personal"` with the `coop login` command, not
  "requires re-login".

- **Fork review and merge messages name the real cause and a command that works.** `coop fork review
  --gate` says `Into: main` instead of `HEAD`, lists the fork's own commits instead of ids of a
  temporary copy that exist nowhere afterwards, and names the files checks that exited 0 still changed;
  the `Running:` line quotes each argument, so pasting it runs the same command. `coop fork merge` says
  `Fork qa1 is still running` and how to go on instead of printing a sandbox id, refuses uncommitted
  changes to tracked files before it rebases (commit or stash them in the fork), and reports checks
  whose box could not start with the box's own reason instead of "gate failed". A fork's services
  refusal names `COOP_REPO=<fork path> coop approve`, and every fork command on a missing fork prints
  one block and exits 2.

- **Claude's bypass warning and trust prompt no longer come back after the first launch.** In a
  project set up with `coop init`, every Claude launch after the first stopped on "WARNING: Claude
  Code running in Bypass Permissions mode", and each new fork on "Is this a project you trust?";
  both exit by default, and answering did not stick. Claude drops its bypass acceptance from
  `.claude.json` on its first start, the project's `.agent/claude/settings.json` hid the one coop
  put in the home's settings, and a new fork's folder was never trusted. Coop now fills what is
  missing in the home's `.claude.json` before every launch, and adds the bypass answer to the copy
  of the project's settings the box reads. Your values and your files are left as they are.

- **A fork keeps its model and account when you reopen it or restart its loop.** After
  `coop fork perf claude:haiku@work`, `coop fork perf` and a resumed `coop fork perf --loop -d` ran
  Claude's default model on the default account, and the loop quietly cost more on every restart.
  A fork now runs the whole target it was made with, or last switched to by naming another, and its
  header names it. A saved account that was removed is refused by name, never swapped for another.
  The Continue line of a stopped background loop resumes the same run (with `-d`), and a restarted
  loop adds to its log after a "started again" line instead of emptying it.

- **A refused loop review receipt says which rule it broke, and Claude's repeated message no longer
  voids a valid one.** Reviews were refused as `missing or malformed terminal receipt` while the
  quoted tail ended with a correct receipt: Claude repeats its last message as the result, and a
  reply with a blank line before the receipt reached the check twice, the first copy voiding the
  second. Haiku hit this in every final review and paid for a correction each time. The repeat is
  dropped now. A refusal that remains names its rule in the log and in the format-only correction:
  an earlier line also containing `REVIEW COMPLETE — ` (quoted), a last line that is not a receipt
  and why, or no `AUDIT EVIDENCE` line, with the task IDs it left out. `coop fork review` also shows
  the notes of every task in the fork under its title, without the template comment. It showed only
  the newest task's.

- **Ctrl-C while a box starts stops it cleanly.** It printed Docker's own error lines and "Could not
  start" with "the container never started", and it exited 1. Coop now removes what it set up for the
  run, prints `Stopped before the box started.` and exits 130. That holds when Ctrl-C reaches Coop as
  a signal, and when Docker's client holds the terminal and passes it to the box, which ends the box's
  first process before it runs. Docker's words about a start you stopped are no longer shown. A box
  with its input redirected that Ctrl-C or SIGTERM stops also exits 130 or 143, not 1.

- **Ctrl-C a moment after "Starting …" stops a filtered run cleanly too.** Pressed while Docker was
  creating one of the run's containers or volumes, it could end in `✗ context canceled` and `network
  container creation outcome is unknown`, exit 1, and leave the run "cleanup pending" with its
  volumes for ten minutes, until `coop net recover` could remove them. Coop had killed Docker's
  create half way, so it could not tell whether the container existed. A create that is already
  under way now finishes, Coop removes what it made by name, prints `Stopped before the box
  started.` and exits 130.

- **Four task-command slips are fixed.** `coop tasks claim --force` over a person's claim now says
  whose claim it took, as it does over a process's. `coop tasks ls` no longer shows "Waits for" once
  the task it names is done, as the board and the loop already read it. Every answer typed in
  `coop tasks decisions -i` reaches `log.md`, not only the first. `coop tasks park` on a task that
  cannot be parked, `coop tasks lease` on one that is not in progress and `coop sign --from` with a
  name Git does not know now refuse with the usual headline, cause and next step.

- **`coop codex -p "- fix this bug"` runs the prompt.** A prompt that starts with a dash and a space,
  such as a markdown bullet list, was read as an option, so it reached `codex exec` without the `--`
  that keeps it a prompt. It is now the prompt, behind `--`; a lone `-` still means standard input.

- **A service can bind a Unix socket again.** The start check added for required real files refused
  every bind source that was neither a file nor a folder, so a socket Compose validation accepts no
  longer started. Sockets bind again; a path listed in `services.require_real_files` must still be a
  real file, and devices and named pipes are still refused.

- **Claiming a waiting task while a loop settles waits no longer stops the loop.** The loop's wait
  settlement now holds the task's owner lock from its checks to its write, the lock a claim takes
  before it moves the task, so the claim waits a moment instead of moving the folder out from under it.

- **An editor reopening a thread with no transcript no longer waits forever when the agent restarts.**
  Coop answers such a `session/load` with a fresh session. If the agent died before it answered, the
  editor's load was dropped. The replacement agent now gets the fresh session request and its answer
  is the load's answer; a session that gives up or hands off answers the load with a retry message.

- **A changed `box.egress` needs approval again even with `COOP_EGRESS` set.** A project approved
  for filtered access whose `.agent/project.yaml` later set `box.egress: offline` was refused until
  `coop approve`, but with `COOP_EGRESS=open` or `filtered` in the environment it kept running with
  the approved filtered access and never mentioned the offline setting. The approval outranks
  `COOP_EGRESS`, so the launch now waits for `coop approve` either way, and the refusal and
  `coop net` name both: `box.egress: offline in .agent/project.yaml has not been approved, and
  COOP_EGRESS=open does not override an approval`. A one-off `--egress` still decides its own run.

- **A busy host's Docker no longer fails runs it has nothing to do with.** A run's check of
  running Compose services failed with "container mount inventory is incomplete" whenever some
  other project's container was removed while Coop inspected it. A container the listing no longer
  shows is now treated as gone. A run whose command succeeded no longer ends with exit 1 when its
  teardown runs out of time checking the host's containers. It prints one line, keeps the box's
  filesystem protection, and the next run in the project removes it.

- **`coop net check` and `coop net blocked` give the right answer for raw traffic.** With TCP to
  1.1.1.1 on port 80 approved, `coop net check 1.1.1.2 --run <run> --protocol tcp --port 80` said
  the connection type was unapproved; it now says the address is, and a port miss says the port,
  in text and in the JSON `reason`. A run that sent only raw traffic reads `Allowed   raw traffic
  only` instead of "no external connections" above its raw rows. ICMP rules read
  `1.1.1.1 · ICMP echo-request`, not `1.1.1.1/32 · icmp 8`, and a rule for one address drops the
  `/32`. `coop net blocked` exits 1 when no recorded block matches, as `grep` does, and its help
  and the exit-code table say so. The gateway image changed, so the next filtered run checks the
  network setup again.

- **A word starting with `-` is an option everywhere a name goes.** `coop eval init --bogus` made a
  folder named `--bogus`, `coop presets --bogus` looked for a preset by that name, and `coop fork
  stop --bogus` for a fork. `coop credentials`, `coop sessions` and `coop eval compare` did the
  same, and `coop fork <name> acp --credential` was an "unexpected argument". They now refuse it as
  an unknown option with exit 2 and make nothing. The fork commands use the same refusals as the
  rest of Coop: a mistyped option gets a correction, and the usage line is the one their help
  shows.

- **Answering no to any Coop deletion question exits 1.** `coop tasks rm`, `coop credentials rm`,
  `coop down --delete-volumes`, `coop fork rm`, `coop fork merge --all` and `coop fork --fresh`
  exited 2, the code for a usage error, when you answered no; like `coop backlog rm`, they now exit
  1 and say what was kept. `coop down --delete-volumes` now says "Cancelled. Nothing was stopped or
  deleted.", and declining the removal of a fork's leftover state no longer prints a bare
  "cancelled" error. A run with no terminal and no `--yes` still exits 2.

- **A final review can reopen a task again after other work landed, and unblock works across a
  merge.** A review could not reopen a task whose later history held commits its exact record
  refuses, such as one task bound by several commits, one commit closing two tasks, or a merge, so
  a task an unblock had moved past such commits could never be reviewed again. The review now sets
  those commits aside as other work, as `coop tasks unblock` does, and the rework is held to a
  re-close or one repair. `coop tasks unblock` accepts a merge after the review the same way, and
  a reopened task's checks now refuse a shallow history, where Git can miss a commit. Rework on a
  reopened task also gets the binding check every loop attempt gets, so a commit that forges
  another task's trailer stops the run and is named.
- **`coop approve` and `coop net forget` answer in plainer words.** With no terminal and nothing
  to approve, `coop approve` prints "No approval needed: this project's requested access has not
  changed." and exits 0, as it does at a terminal, and `--case-exposure` now also says whether any
  hidden file needs file access approval. Declining `coop net forget` exits 1, as declining
  `coop approve` does. `coop net forget --project` with nothing saved names that path instead of
  saying it was a symlink. A launch and `coop net` say when the approval marker is gone, as after
  `git clean -x`, or was written over, instead of calling the folder replaced. The moved, copied
  and unreadable marker messages drop "two-link anchor" and "pending network identity" and name
  `coop approve` once.

- **The commit check `coop init` writes says when rustfmt or mix format could not check a file.**
  When either tool failed for a reason other than formatting, such as a syntax error, a broken
  `rustfmt.toml`, missing dependencies or an asdf shim with no version set, the commit went through
  without a word. It still goes through, with one line naming the tool, the files and its error,
  such as "pre-commit: rustfmt failed on src/main.rs, so formatting was not checked: error: this
  file contains an unclosed delimiter". A formatting diff still stops the commit.

- **A sign-in request's query reaches the provider as Coop checked it.** In filtered mode, a `#`
  in a Codex plugin-page or Grok session-search query passed Coop's check, but a provider stops
  reading at the `#`, so it could apply its own default scope or limit. Coop now refuses a query
  with a `#` or any other byte a URL query may not carry. The clients' encoded queries still pass.

- **MCP tokens stay out of filtered and offline boxes with MCP turned off, too.** With `--no-mcp`,
  loop.yaml `mcp: false`, an eval trial or a fork merge's review, the token variables of the file
  `COOP_MCP_FILE` names still reached these boxes from `agents/env`. They are now kept out as they
  are with MCP on. An MCP file that is there but can't be read, such as one without read
  permission, over 4 MiB or not a regular file, now stops the launch and names the file, where its
  tokens used to get through. A byte-order mark at the start of `agents/env` no longer hides the
  key on its first line.


- **A box can't read a late secret by moving its folder into `.git`, and it can create a symlink
  named like a secret.** The kernel guard skipped the name check for every file under any folder
  named `.git`, so `mv sub .git/sub` let a box read a `late.pem` the host had saved into `sub/`
  after launch. No folder name exempts what it holds now; Git writes no file name on the list.
  `ln -s .env.production .env` was refused with `Operation not permitted` although the docs say the
  box can create such a name; it works now, and following or reading the link stays denied.
- **A project can be approved again after its approval marker is written over.** Writing
  `.coop-network-approval` in place, as `printf junk > .coop-network-approval` does, also changes
  Coop's private copy through the hard link. Every run was then refused, and `coop approve` and
  `coop net forget` failed with "private filesystem identity anchor changed before retirement" on
  every try, even after the printed steps. Coop now removes that pair by its file identity:
  `coop approve` replaces it once you review the access again, and `coop net forget` removes it. A
  written-over marker still grants nothing, and no approval moves to another folder.

- **A review repair commit cannot bind another task where only Git sees it.** A reopened task's
  repair was checked with Coop's own trailer parse alone, so a trailer above a comment or scissors
  line bound another task for Git. Every commit after the review is now read both ways, and review
  rework attempts get the same binding check as every other loop attempt.
- **Only your own answer lets the next worker close a committed, blocked task without a commit.**
  A plain `coop tasks unblock <id>`, which may rest on an answer the box wrote in `decision.md`, now
  leaves such a task under the usual rule, and a commit another session made with the task's
  trailer after its worker blocked no longer counts as the worker's.
  `coop tasks unblock <id> "<answer>"` names the commit it lets the next worker close the task over.

- **A box Docker refuses to create fails cleanly.** Coop called that outcome unknown and left the
  run's filesystem helper running for ten minutes, past `coop net recover`. It now says Docker
  refused to create the container for this run, names the settings to check, and removes the helper
  and its state at once. A create Docker never answered still counts as unknown.

- **A filtered run names the provider it can reach.** A run on a signed-in or API-key account
  printed "Everything blocked" and then used its provider. It now lists the provider, such as
  "Anthropic endpoints allowed", before "Everything else blocked". Rules from `--allow-domain` and
  `--egress-rules` read "for this run only" instead of "approved". Those flags beside
  `--egress open` or `--egress offline` are refused as the command is parsed (exit 2). When
  `COOP_EGRESS`, the project or its approval makes the run open or offline, the refusal names it. A
  wildcard or a URL given to `--allow-domain` is told to give one exact hostname. A `.coopignore`
  Coop cannot read is reported once, and a waiting gate says "2 already running".
- **`coop sessions connect` says what is wrong with a token file it refuses.** A token file other
  users could open was refused as "must be a private bounded regular file", with no fix. The
  refusal now names the failed check: a file open to other users (with the `chmod 600` that fixes
  it), a folder or other non-regular file, an empty file, one larger than a token, or one that
  holds no token. The usage line in its errors shows `--token-file` as optional, as the help does:
  only the first connection needs it.

- **`coop context` inside a subproject lists that subproject's own `AGENTS.md`.** It comes right
  after the root's, with the subproject's rules index after the root's when a route includes that.
  Paths stay relative to the repository root; in a folder below it, a path that only exists from
  that folder now gets a warning with the command for that file. The refusal of a path outside the
  repository shows `coop context src/app.ts` as its example, not a file from Coop's own source.
- **`coop loop --egress offline` stops before it starts an agent that cannot work offline.** An
  offline box cannot reach the agent's provider, so every attempt failed, and the loop ended with
  "No configured agent could sign in" and told you to sign in again, though your account was fine.
  A loop whose work or review uses a built-in agent now refuses the flag up front with "An offline
  run cannot reach Anthropic, which Claude Code needs" and exit 2. A loop that only runs a custom
  `work.command` still runs offline, and a loop made offline by `COOP_EGRESS` is unchanged.

- **`.agent/loop.yaml` mistakes read plainly, and `signoff.rounds` must be 1 or more.** An unknown
  key printed `.agent/loop.yaml: yaml: unmarshal errors:` above its line; it now prints
  `.agent/loop.yaml line 2: unknown setting "bogus"`. A `signoff.rounds` of 0 or less used to mean
  the default of 5 without a word; the loop now refuses it before any box starts. A task the review
  blocks at a one-round limit reads "after 1 round" and "1 time" in its `decision.md` and the
  closing banner.

- **A process a forced claim displaced can no longer block or release the task.** After a person
  took a task over with `coop tasks claim <id> --force`, the agent it was taken from could still
  run `coop tasks block` or `coop tasks release` on it and undo the takeover. Both now refuse that
  agent, on the host and through a box's `tasks_block` and `tasks_release`, with the message
  `coop tasks done` gives it: who took the task over, and that it is theirs now. Only `--force`
  takes it back. A box's task tools say the same, where they said the task was claimed by another
  live process.

- **`coop tasks done` and `coop tasks lint` catch the same unfinished task files.** `coop tasks done`
  completed a task whose state.md still held the template's `<…>` text in Traps, and
  `coop tasks lint` then failed on that done task. It now refuses it, with the check and words an
  agent's `tasks_complete` already used, and says to write what the next reader needs there, or a
  dash (—) when there is nothing. Lint now also names a blocked task whose decision.md is empty or
  still the template, and a `waits_on` line that names no task in any queue or the backlog. Its
  state.md hint, "or — when there is nothing", now says to write a dash.

- **`coop tasks claim` and `coop tasks unblock` say when a task's commit is already in history.**
  Someone taking a task up again, often after a partial commit made before a decision, could
  commit more work with the same `Coop-Task` trailer, and nothing said so until a final review
  failed on the second binding. Both commands now name the commit and say to commit further work
  without the trailer, naming the task in the message body instead. For a task that already has
  two, they say what `coop tasks done` will refuse it for.

- **A fork loop takes the queues in `COOP_TASKS`, as `coop loop` does.** `coop fork <name> --loop`
  without `--tasks` ignored `COOP_TASKS` and worked every project queue. It now takes the queues
  `COOP_TASKS` names, in order, and `coop fork stop` repeats them as `--tasks` in its Continue line.
  `--tasks` still replaces `COOP_TASKS` for one run.
- **A custom `work.command` that leaves its task unfinished is retried.** An attempt that exited 0
  with the task still in progress stopped the loop at once with "Task terminal correction
  stopped", a step that resumes an agent's session, which a custom command does not have. It now
  counts toward the stall limit like any attempt without progress, and after five the loop stops
  with "The loop stopped making progress" and a `Continue:` line. A first SIGINT during such an
  attempt now ends with "Stopped before final review" and exit 130, as it does at a terminal.

- **`coop net` works in the folders `coop run` works in.** Outside Git, `coop net`, `coop net runs`,
  `coop net check`, `coop net inspect` and `coop net watch` said "Not inside a project" while
  `coop run` used the folder, and an inspect or watch with no run ID claimed some records could not
  be read. They now use the same project as `coop run`, and a folder Coop can't use is refused for
  that reason. `coop net runs` marks a run that is still going as `live` instead of "final record
  missing · cleanup pending". Its `--json` now has the `total`, whether there are `more`, each
  run's `live`, and with `--all-projects` each run's `project_name` and `project_path`.
- **`coop net blocked` finds a direct connection or an unlisted port again.** A refused connection
  fails in milliseconds, too fast for the socket sample that used to record it. With only TLS on 443
  approved, `curl http://example.com/` or `curl https://example.com:8443/` left just "2 packets were
  blocked, and Coop did not record where they were going". The network filter now records each
  refused TCP connection itself, so the report lists it under the name the run looked up, and
  `coop net blocked example.com` explains it. For a port other than 80 it shows a TLS rule for that
  port as the likely fix. The gateway image changed, so the next filtered run checks the network
  setup again.

- **`coop context` inside a subproject lists that subproject's own `AGENTS.md`.** It comes right
  after the root's, with the subproject's rules index after the root's when a route includes that.
  Paths stay relative to the repository root; in a folder below it, a path that only exists from
  that folder now gets a warning with the command for that file. The refusal of a path outside the
  repository shows `coop context src/app.ts` as its example, not a file from Coop's own source.
- **Answering no to `coop backlog rm` exits 1, and a park says who parked the task.** A declined
  deletion exited 2, the code for a usage error; it now exits 1, and the exit-code table says that
  answering no to a confirmation exits 1. `coop tasks park` logged "Parked in the backlog by the
  owner" even when an agent ran it; it now names who did, as a claim does: an agent with its PID,
  or you as user@host.
- **`coop loop` closes with what really happened.** A queue with nothing to work on now ends
  "No tasks ready to work on." without a review checkmark, with or without `--max-tasks`. The stop
  after 5 failed attempts prints the `Continue:` command. The `--debug-on-fail` shell is announced as
  your shell, not the agent, and Ctrl-C after you exit it stops the loop during a 10-second
  countdown. The "waiting for Docker" notice no longer appears after the command already ran, a
  `--review-task` for a task Coop never recorded as done says to record it with `coop tasks done`,
  a second loop in one checkout names the real fork command, and with `NO_COLOR` the progress bar
  marks tasks in progress with ▒ and blocked ones with !, so it no longer looks complete.

- **`coop approve` and a launch agree on which network rules can run.** Approve accepted a raw TCP
  rule on a port a TLS rule also names, and a `serve` port the gateway takes; every launch then
  refused, and the clash set the host up again on each try before failing with "does not cover this
  run". Approve now refuses both before saving anything, and a launch that meets such a set says why
  once. When approve would refuse a request, such as a `provider:` rule or an IPv6 address, a
  launch and `coop net` give that reason and ask you to change `.agent/project.yaml`, instead of
  sending you to `coop approve`. `coop net` also shows the services blocker a launch would hit. An
  `--egress-rules` file inside the project is refused at start with its path, since nothing could
  approve it. `cidr: 0.0.0.0/0` and an unknown ICMP type get the documented wording.
- **The installer accepts a version without the v.** `COOP_VERSION=12.1.0`, the form
  `coop version` prints, installs release v12.1.0 as `COOP_VERSION=v12.1.0` does, instead of
  failing with curl's 404. A version with no release now gets one plain line, such as
  `No Coop release v0.0.0-qa. Release tags look like v12.1.0.`, and installs nothing. Other download
  failures still show curl's error and the URL.

- **A fork loop can stop once a task passes review, so you can merge it.** A fork loop made its
  reviewed work ready to merge only when it had no other task to take, so with more tasks in the
  queue `coop fork merge` always refused it, even right after a review passed. Add
  `--stop-after-review` to `coop fork <name> <agent> --loop`: the fork stops after a task passes
  review, before it takes another, and `coop fork ls` shows it as ready to merge. The merge refusal
  now names the task that is not reviewed yet and points to the flag.
- **`coop run` leaves your command's options alone.** Coop reads its own options only before the
  command, as `docker run` does before its image. `coop run echo a --egress offline` used to take
  `--egress offline` out of the command and turn the box's network off; now `echo` prints
  `a --egress offline`. The same holds for `--help` and every other option after the command.
  Options before the command or before `--` work as before.

- **A refused project build leaves no image, and the next run says why.** When the image a filtered
  `coop build` made failed Coop's checks, for not starting from Coop's client image or for replacing
  a client, it stayed tagged as the project's image, hundreds of MB each time. A following
  `coop run` only said "no explicit project build is recorded", which sent you back to the same
  build. The build now tags its image only after the checks pass and removes one that fails them,
  unless another tag or a container still uses it. Until the build files change, a run repeats the
  reason and its fix instead, and no longer offers to build the same files again.
- **Project box build messages name the right fix.** An open or offline run on an out-of-date
  project image said to run `coop build`, which in a project with filtered networking builds only
  the filtered image, so the warning never went away. It now says `coop build --egress open`. A
  filtered build refused for not starting from Coop's image now asks for
  `ARG COOP_BASE_IMAGE=coop-box`, as `coop init` writes it, which keeps Docker from warning about
  an empty base image name. Docker's build warnings no longer carry color codes when `NO_COLOR` is
  set or the output is not a terminal. A linked `.agent/Dockerfile` is refused in plain words
  rather than "too many levels of symbolic links", and the refusal for a project build that is not
  ready ends on a whole sentence.

- **A mistyped command gets the refusal that fits it.** In `coop shell`, `up`, `build`,
  `check-secrets`, `down`, `approve`, `net runs`, `completion`, `sign`, `init`, `update`,
  `eval inspect` and the commands that take no arguments, a stray word that starts with `-` is now
  an unknown option and any other stray word an unexpected argument, shown with the usage line
  `coop help <command>` prints. `coop completion bash zsh` no longer says the shell is missing.
  `coop fork merg api` and `coop help fork merg` suggest `coop fork merge` instead of reading
  `merg` as a fork name, `coop fork <name> acp` for a missing fork names the command that creates
  it, and the account-name rule shows one backslash, not two.

- **Every new task queue keeps its tasks out of Git, and task IDs are easier to type.** A queue set
  up with `coop tasks add --tasks q2` got its README.md but no `.gitignore` lines, so `git add -A`
  would commit its task folders; it now gets lines of its own, and its README.md stays committable.
  A task's exact slug now wins over longer IDs (`coop backlog promote idea` beside `idea2`), lookups
  ignore case (`coop tasks claim W`), and an ID that names a parked task says it is in the backlog
  and how to promote it. Outside a Git repository, `coop tasks` and `coop backlog` now refuse an
  existing queue named with `--tasks` too; only a fork loop takes a queue outside the project.
- **The tasks board shows Up next in the loop's order and fits short terminals.** A task that
  waits for another now comes last in Up next, marked "Waits for <id>", since the loop skips it;
  before, the board could list it first. On a short terminal a section shrinks to its header and
  "+ N more" before it is left out, so no header shows alone and Up next stays while it fits. The
  board left on the screen after every task is done no longer says to press Ctrl-C.

- **`coop tasks unblock` works in a fork's own checkout.** Run there, it said "No task matching",
  or acted on a queue in the checkout that the fork's box can write. It now answers the task in the
  fork's project, as it does when run in the project, and the command it names to restart a stopped
  fork includes `COOP_REPO`, so it works from where you are.
- **A fork can no longer answer its own decision.** A fork's box could write an answer into its
  copy of a task's `decision.md`, and when the fork parked the task, that answer reached the
  project's `decision.md` as if you had given it: `coop tasks unblock <id>` sent the task back
  without asking, and `coop loop` in the project unblocked it by itself. The project's copy now
  takes the fork's question but never its answer, so the task waits for yours. The answer you give
  stays there while the fork asks the same question, even if the fork adds to the file.

- **Every check of a reopened task reads Git's own trailers.** Git skips trailing `#` comment
  lines and everything after a scissors line, while Coop's own check reads a message's last
  paragraph, so a repair after the review could bind the task, or a task committed after it, for
  Git alone. Only a record an unblock had moved past other work was checked for this. Starting the
  rework, completing it, `coop tasks done` and the signing pass now refuse such a commit for every
  reopened task, and name the commits Git reads.

- **`signoff.writes: repo` reviews now run and keep the reviewer's fixes.** In the default filtered
  mode the review box never started ("coop's network records must live outside every directory an
  agent can reach"), and with `--egress open` any commit the reviewer made failed the review with
  "review source changed after the reviewer returned". The reviewer's commits are now accepted when
  they go on top of the commit it reviewed, with no merge and no `Coop-Task` trailer, and the loop
  lists them after the verdict. Uncommitted changes and rewritten history still fail the review,
  and `writes: tasks` still refuses any commit.

- **`coop loop --peer` counts each consultation and keeps the peer when you continue.** A loop with
  `--peer` recorded no peer usage, so the closing cost summary missed every consultation; only
  preset loops recorded it. Each consultation now adds its row, and one the box cannot record says
  why once. The printed `Continue:` command, for `coop loop` and fork loops, also keeps `--peer`,
  `--no-mcp`, `--debug-on-fail` and a `--preflight` choice that differs from `.agent/loop.yaml`.

- **A `COOP_EGRESS` that opens a project wider than its `box.egress` now says so.** With
  `COOP_EGRESS=open` in your environment or `coop.conf`, a project whose `.agent/project.yaml` keeps
  it offline ran with unrestricted access and no word about the project's setting. `COOP_EGRESS`
  still overrides `box.egress`, as documented, but the run and `coop net` now warn, for example
  "COOP_EGRESS=open overrides box.egress: offline in .agent/project.yaml. For one run, use
  --egress offline." A one-off `--egress` and a saved approval behave as before.

- **Answering a task its worker committed and then blocked lets the next worker close it.** A
  worker that committed its task and then blocked it, say for a check the box could not run, left a
  task the loop could not finish once other commits landed on top: the next worker was told to
  amend the old commit, which is unsafe below HEAD, so it blocked again. The loop now notes such an
  attempt, and `coop tasks unblock <id> "<answer>"` lets the next worker run the checks and close
  the task with no new commit, or with one repair commit. `--preflight` leaves such a task blocked
  for that command, because a box can write the answer it would read.

- **The editor shows the model, effort and mode the agent runs.** Coop sets a session's model and
  effort, and Claude's permission mode, only after the agent has answered the editor, so the editor
  kept the agent's defaults: `coop acp codex:gpt-6-luna/high` showed Reasoning effort Low, and a
  fork's Mode said Default. Once those settings apply, and before your first message reaches the
  agent, Coop now sends the editor the agent's own options, and the older model list in the
  session answer names the target model and effort too.

- **`coop tasks done` and `coop tasks lint` catch the same unfinished task files.** `coop tasks done`
  completed a task whose state.md still held the template's `<…>` text in Traps, and
  `coop tasks lint` then failed on that done task. It now refuses it, with the check and words an
  agent's `tasks_complete` already used, and says to write what the next reader needs there, or a
  dash (—) when there is nothing. Lint now also names a blocked task whose decision.md is empty or
  still the template, and a `waits_on` line that names no task in any queue or the backlog. Its
  state.md hint, "or — when there is nothing", now says to write a dash.
- **`coop tasks decisions -i` shows each question as text and confirms each answer.** The page
  printed a decision's markdown as written, such as `**Why it is blocked:**` and `**Options:**`,
  even with color on. It now prints those labels as plain text, in bold when color is on, as
  `coop tasks decisions` does. After you answer, one line such as "✓ Saved. Fix login retries is
  back in todo." comes before the next question, where before the page just moved on. Your answer
  is shown as you typed it. `coop tasks unblock` without an answer now names the Resolution line
  without asterisks.
- **`coop tasks claim --force` ends the old holder's lease.** Taking over a claim that another
  running process held left that process's `coop tasks lease` running, so `coop tasks ls` showed
  two holders and the old process could still complete the task. The forced claim now ends that
  lease, says whose claim it took ("Took over from qa (PID 4242) and ended its lease.") and
  records it in `log.md`. The process it took the task from can no longer complete or lease the
  task, or claim it back without `--force`. A claim or release refused for another live claim now
  offers `coop tasks claim <id> --force`, instead of a release that was refused too. A lease ends
  with "Lease on <id> ended" and who still holds the claim, instead of "Released", and a lease
  taken at a terminal shows the person, not "agent".

- **`coop tasks unblock` works on a reopened task after other work landed.** A task a final review
  reopened could not be unblocked once main gained commits the review's record could not replay,
  such as one task bound by several commits or one commit that closes two tasks. Every try failed
  with "changed its subject or complete descendant history", and the answer typed in
  `coop tasks decisions -i` was lost. When HEAD still contains the reviewed commit and no later
  commit names the task, the unblock now accepts those commits and the rework starts from HEAD. A
  refusal names the commit that stopped it, and your answer is saved first, so the retry is just
  `coop tasks unblock <id>`. When a loop parks such a task because its record no longer matches
  HEAD, it now says to unblock it first, instead of only telling you to restore an old commit.

- **A fork stopped for your decision says what each task still needs.** It names each task and
  whether it has an answer. An answer typed into the project's `decision.md` still needs
  `coop tasks unblock <id>` to send the task back, and one typed into the fork's own copy is not
  read, so the fork says to send it from the project. `coop tasks unblock <id>` now also finds a
  task in a queue the fork was given with `--tasks`; before, it said "No task matching" unless you
  passed the same `--tasks`.

- **The commit check `coop init` writes stops a commit that gofmt or terraform fmt could not
  check.** When the formatter was installed but failed, such as an asdf shim with no version set
  or a file it could not parse, the commit went through without a word, so unformatted or
  unparsable Go could land. The check now stops the commit with one line naming the tool and its
  error, such as "pre-commit blocked — gofmt failed: No version is set for command gofmt". A
  formatter that is not installed still skips its check with a notice. `coop init` keeps the
  hooks a project already has, so this applies to the hooks it writes from now on.
- **`coop init` reads the same from start to end, and an unknown `--stack` is a usage error.**
  `coop init --stack nix` exited 1; it now exits 2 and says "Choose asdf.", as a bad `--agents`
  value does. The approval warning at the end of init and the `--services` refusal without a
  terminal now start after a blank line. The service chooser names an unknown answer the way the
  language chooser does, and the question it asks again keeps its "(space-separated, or press Enter
  for none)" hint. The step that adds Go or another language to the box now says agents' commits
  skip its format check until then, and a monorepo's first run names its subprojects, each with its
  own task queue, instead of saying "one task queue".
- **Saying no to Git in `coop init` stops it before it writes anything.** At a terminal in a
  folder outside Git, any answer but yes to "Initialize Git here?" went on to the language and
  service questions, wrote the project files into the plain folder, and a later `coop init` there
  never asked about Git again. Init now stops with the message a run without a terminal gets and
  changes nothing, and it asks again on every run until the folder is in Git, even where an
  earlier run left files.

- **Coop checks box settings before any Docker work and names what is wrong.** `COOP_MEMORY=lots`,
  `COOP_CPUS=many` and a relative `COOP_WORKDIR` reached "Starting" and failed there with "Docker
  operation failed; outcome unknown". They are now refused while the settings load, like
  `COOP_PIDS`: "Use a size such as 512m or 4g", "Use a number of CPUs such as 0.5 or 2", and
  "COOP_WORKDIR must be an absolute path", as is a relative `COOP_HOME_IN_BOX`. A filtered run names
  a `COOP_RUN_ARGS` mount source that doesn't exist, and refuses `/proc`, `/run` and `/sys` as
  control paths even on a Mac, which lacks them, before Docker does anything; it used to say "network
  workload source cannot be frozen unambiguously". A mistyped `COOP_RUNTIME` is told to choose
  docker or container instead of to install the typo. A filtered run says once that it keeps
  no-new-privileges on when `COOP_NO_NEW_PRIVILEGES=0` asks otherwise. `box.memory` and `box.cpus`
  in `.agent/project.yaml` take the same forms, and a bad one is named when the file is read.
- **A box never starts on your home folder.** `COOP_REPO=$HOME coop run -- pwd` got as far as
  "Protecting secrets" and then failed with "private folder … must resolve outside agent-exposed
  directories", which never said what was wrong. `coop run`, `shell`, `acp`, `loop` and an agent now
  refuse the home folder, or a folder above it, before any Docker work, and say to set `COOP_REPO` to
  your project folder. Commands that only read the project, such as `coop tasks`, still work there.
- **A broken `coop.conf` reads like every other Coop error, and `coop version` still works.** The
  error was one line that glued the problem to the fix with ".:", as in "This line is not a
  setting.: Write settings as KEY=value". It now shows the headline, then the file and line, the
  problem and the fix on their own lines. A setting that only works from the environment, such as
  `COOP_HOME`, is named as one instead of as an unknown setting, and `COOP_NO_ASDF` points at
  `agents/env`. `coop version`, `-v` and `--version` print the version even when the file is broken.
- **Coop refuses a relative path for its own folders before it writes or asks anything.** A
  relative `COOP_CONFIG_DIR` put sign-ins and `mcp.json` in the current folder, usually a
  repository: `coop init` wrote `rel2/mcp.json` into the project, and `coop login` asked for an API
  key before it failed. Every command now stops with "COOP_CONFIG_DIR must be an absolute path", as
  it already did for `COOP_HOME`. `COOP_MCP_FILE`, `COOP_PRESETS_DIR`, `COOP_CONF`,
  `XDG_CONFIG_HOME` and `XDG_STATE_HOME` get the same check, `coop.conf` names the line of a
  relative one, and an unset `HOME` no longer puts Coop's settings in `.config` under the current
  folder. An empty `COOP_MCP_FILE` or `COOP_PRESETS_DIR` still means none.

- **With `COOP_HOMES=0`, an agent run that needs a sign-in stops before its box starts.** Coop
  connects an agent's account through its home, which `COOP_HOMES=0` keeps out, so `coop claude`
  started a box that printed "Not logged in", and a filtered one blocked the provider too. It now
  says so up front and offers `COOP_HOMES=1`; an offline run still starts. The refusals of presets,
  peers and fork sessions use the same layout, and the configuration docs say that with `0` an
  agent runs only offline.
- **`coop models` says why it could not refresh when Coop itself stopped the refresh.** With
  `COOP_MCP_FILE` inside the current folder, or in the home folder, a refresh printed only "The model
  request failed." and saved that failure for every folder. It now prints Coop's own message, as
  `coop run` does there, and saves nothing. The account view of `coop usage` now writes credit
  balances as the summary does (`56,411.56 remaining`, with no "reset unknown") and names each
  reported reset once.
- **The first account you sign in to becomes the default, even when you name it.** After
  `coop login gemini@work` on a new setup, `coop gemini` said Gemini needed a sign-in and offered
  another `coop login`, because only an account named "default" counted as the default. Now an
  agent's first account becomes its default, and later named sign-ins leave the default alone.
  When a run still finds no default account, for example after its account was deleted by hand, it
  lists the signed-in accounts and offers `coop credentials <agent> <account> default` or
  `coop <agent>@<account>` instead of a sign-in.

- **A filtered box says which services it starts, gets their URLs, and honors `COOP_AUTO_UP=0`.**
  A filtered box started the services its approved rules name without a word, even with
  `COOP_AUTO_UP=0`, and got no `COOP_SERVICE_<NAME>_URL`, while the docs said filtered services
  start only with `coop up`. It now lists them under "Starting project services" before the box
  starts, and gets `COOP_SERVICE_<NAME>_URL` with the service's name and port, such as
  `https://web:8443`, for each `expose` port its rule allows. A filtered box can reach a service
  only when Coop starts it, so with `COOP_AUTO_UP=0` or `box.auto_up: false` a box whose approved
  rules name services now refuses to start and names the setting, instead of starting them anyway.
- **A run with its own `XDG_STATE_HOME` keeps its Git views there.** Coop wrote the private Git
  view of every repository it touched to `~/.local/state/coop/gitviews`, so a run with a
  throwaway state folder still wrote into the real one. Git views now live beside the network
  records in `$XDG_STATE_HOME/coop`, or `~/.local/state/coop` when it isn't set, and no box may
  mount them wherever they are. The configuration page now lists the records that stay in
  `~/.local/state/coop` on purpose (service approvals and hidden files, fork records and service
  locks, task leases, and the worker's session store) and why.
- **Four pages now say what Coop does.** The exit-code table lists `coop net check`'s `3` (the
  rules block the connection, or new runs need approval first). The loop page says a review with
  the wrong output format gets one correction turn in the same reviewer session, not a second
  review. The editor page says no agent runs until you approve the project's network access, or
  until you fix a broken `.agent/project.yaml`. The task README's state.md block now matches what
  `coop tasks add` writes, and a test keeps the two in step.
- **`coop up` names every Compose setting it refuses.** A file with `privileged: true` was refused
  with only "yaml: unmarshal errors:". Each refused setting now gets its own line with its service
  and line, such as `Service "app": privileged is not allowed (line 4).` For a custom-named volume,
  Compose's advice to add `external: true` is no longer shown, a declined review no longer calls
  the volume external, and without a terminal `coop up` says what the rule is: these services
  start only from a terminal, even after approval.

- **MCP tokens in `agents/env` stay out of filtered and offline boxes, whichever MCP file is
  active.** These boxes dropped only the token variables the active MCP file names. With
  `COOP_MCP_FILE` pointing at another file, or with MCP turned off, the tokens the default
  `agents/mcp.json` uses still reached them from `agents/env`. They now keep out the token
  variables of both files, and a launch that passes one with `-e` stops. Open runs are unchanged.
  A `COOP_MCP_FILE` that names no file now stops the launch and names the path, where the run used
  to start without any MCP servers. When an MCP token has no value, the error now says to set it in
  `agents/env`, because Coop doesn't read MCP tokens from your shell.

- **A secret the host saves into the project after a box starts is protected at once.** A file
  whose name is on the built-in list, such as `*.pem`, `*.key` or `.env`, was readable in a running
  eBPF-guarded box until a restart, although `docs/box.md` promised otherwise. The kernel guard now
  checks every file name against the list in the forms the volume compares, so such a file is
  unreadable in the box the moment it exists; the box can still create, write or delete one, so
  installs and key generators keep working. A new hidden folder and a file only `.coopignore` hides
  still need a restart, and the docs now say so.

- **Codex and Grok runs on a sign-in no longer end with a refused provider request.** In filtered
  mode, Coop refused the second page of Codex's plugin catalog, which lost the whole catalog, and
  Grok's bare `GET /` check of its API host. Both now get through: the page token is bounded, and
  the check carries no credential. When Coop still refuses a request to the agent's provider, the
  record names the check and the request's method, path and query names, never their values, and
  `coop net blocked` shows that request instead of suggesting a rule.
- **A changed-files check in a loop worker box still covers the task after it is committed.**
  Worker boxes now get `COOP_REVIEW_BASE`, the commit the task started from, as the checks of
  `coop fork merge` and controller reviews already do. A check that compared the working tree with
  HEAD found nothing once the worker had committed, passed without checking anything, and the final
  review sent the task back. The base stays the same when an attempt is retried, an interrupted task
  is resumed or a review reopens the task, so the worker's checks cover the task's whole change.

- **A loop worker can finish review rework without stripping a trailer by hand.** After a final
  review reopened a task, the worker's repair commit had to carry no `Coop-Task` trailer, but the
  box's commit hook added one to every commit, even with `--amend` or `--no-verify`, so
  `tasks_complete` refused the repair and the loop stopped for a person. During rework the hook now
  adds no trailer, and the worker is told the exact shape: one new commit on top of the current
  HEAD, no amend or rebase of the reviewed commits, or no commit at all when only evidence was
  missing.

- **A refused project build names the files that changed.** When a filtered box's project image no
  longer matched its approval, the refusal said only that "project build inputs or settings
  changed", even when the files that changed were ones the Dockerfile never copies. It now names
  them (the first five, and how many more), or says that only a build setting or Coop's own client
  image changed. `coop build` also warns when the build context holds many files the Dockerfile
  never copies, and suggests listing only what it copies in `<Dockerfile>.dockerignore`.
- **`coop fork ls` shows a fork whose box is waiting to start its services.** Such a fork read as
  "background loop running" for as long as its box waited for other boxes, and only the fork's log
  said why nothing happened. It now reads "waiting to start services", with the boxes it waits for
  beneath it, and goes back to running when the wait ends. `coop fork ls --json` reports the state
  `launch-wait` and the boxes in `launch_wait`.

- **Any project can keep its full gates from overloading the host.** Every box now has
  `coop-gate-slot`. Tell your agents to run the full gate as `coop-gate-slot make check`, and at
  most two gates run at once across the host's boxes, coop's own included. Another gate prints
  "Waiting for another gate to finish" and starts when a slot is free. The `coop fork merge` gate
  takes a slot too, and a gate inside another gate runs in the outer gate's slot, so a `gate:`
  that starts with `coop-gate-slot` doesn't wait for a second one. This works on Docker and
  OrbStack. It hasn't been tested on Apple container, which runs each box in its own VM.
- **A task can wait for another task instead of waiting for you.** When a task must not land
  before another one in the queue, the loop's agent now hands it back with `tasks_wait` instead of
  blocking it for your decision, or you can add `waits_on: <task-id>` to its `task.md`. The loop
  skips it until the other task is done, then works it in the same run or a later one. A wait on a
  task that is missing or blocked, or that waits for it in turn, becomes your decision, and
  `coop tasks ls` shows what each task waits for. If a commit lands after the agent hands a task
  back, unless it carries another task's `Coop-Task` trailer, the loop refuses the wait and stops
  with "Task wait rejected", and the task goes back to in progress with the commit kept.

- **A fork merge flags only the secrets the fork adds.** `coop fork merge` scanned the whole of
  every file a fork changed, so a fake credential your branch already had, such as a password in a
  redaction test, refused the merge, and `--force` lifted every other merge check along with it.
  The scan now reports only lines the fork adds, for an isolated fork's publication too, where
  `--force` cannot bypass the check. A string's `\n` no longer runs into the next name either:
  `"EMISAR_URL=%s\nEMISAR_API_KEY=%s\n"` read as a secret assigned to `nEMISAR_API_KEY`, and a
  template like it is no longer flagged.
- **Complete a fork's task whose commit you already landed.** When a fork can't reach a mergeable
  candidate, for example because its box keeps failing a check, and you cherry-pick its commit
  yourself, `coop tasks done <id>` refused the task while the fork held it, and the only ways out
  were a merge the fork couldn't produce or deleting the fork with `coop fork rm --force`. From
  your terminal, `coop tasks done <id> --from-fork` now completes it once exactly one commit on
  your branch carries its `Coop-Task` trailer: it adds the tasks the fork found, notes in the log
  where the work landed, and releases the fork's assignment without deleting the fork. The fork
  must be stopped and have no candidate waiting to merge. A commit your branch already had when the
  fork took the task, such as a loop's commit whose completion was refused, completes it too once
  your branch has every commit the fork made since. A
  later `coop fork merge` of that fork, isolated or not, skips each commit you brought over
  unchanged instead of conflicting with later changes to it; an isolated fork still publishes a
  commit that redoes a change you reverted. The plain `coop tasks done` refusal now points at
  `--from-fork`, and at the merge once the fork's work is ready.
- **Give a task a priority.** Add `priority: high` or `priority: low` to a task.md's frontmatter
  and the loop takes high tasks first and low tasks last, in folder order within each. Before, the
  loop always went by folder name, so among tasks filed on the same day it went alphabetically.
  `coop tasks ls` lists todo tasks in that order and marks high and low ones, and
  `coop tasks lint` names any other value. A task without the field is normal and keeps its place.

- **Up next in `coop tasks watch` follows the loop's order.** It sorted todo tasks by folder name
  across all queues, so with several queues, or a task with a priority, its first row was not
  always the task the loop took next. It now lists them in the loop's own order, priority first and
  then queue by queue as configured, and marks high and low tasks as `coop tasks ls` does.

- **Gate results recorded before Coop re-signs a commit still count in review.** Re-signing gives
  each commit a new ID, so a "tested at <commit>" note named a commit that was no longer in history,
  and reviewers read the evidence as stale even though the files were identical. The review now
  lists each commit Coop re-signed next to its signed copy, only when both hold the same tree, and
  reviewers are told that evidence recorded at an older ID covers any commit with the same tree.

- **A loop worker can finish review rework without stripping a trailer by hand.** After a final
  review reopened a task, the worker's repair commit had to carry no `Coop-Task` trailer, but the
  box's commit hook added one to every commit, even with `--amend` or `--no-verify`, so
  `tasks_complete` refused the repair and the loop stopped for a person. During rework the hook now
  adds no trailer, and the worker is told the exact shape: one new commit on top of the current
  HEAD, no amend or rebase of the reviewed commits, or no commit at all when only evidence was
  missing.

- **`coop tasks done` refuses a task with two commits carrying its `Coop-Task` trailer.** A
  follow-up commit with the same trailer used to be accepted, and the problem only surfaced when a
  later final review tried to reopen that task or an older one: the host refused the verdict and the
  review was lost. Closing such a task now names both commits and says to drop the trailer from the
  follow-up or file a new task for that work. `coop loop` also lists every queued task that already
  has more than one such commit when it starts, before any review runs.
- **A rejected loop completion says which commit broke it.** "Task completion rejected" used to say
  only that the commit range did not verify one task binding. It now names each commit and task id
  that broke it and why that task counts (for example, it moved to done during this attempt, or one
  commit carries two `Coop-Task` trailers), and its last line says to run `coop loop` again to
  retry the task. The task's log and the worker's `tasks_complete` refusal carry the same reasons.
  A commit for a task you close on the host while a loop works in the same checkout still rejects
  that attempt.
- **`coop tasks decisions` lists forks ready to merge.** The board's Needs you section shows a
  fork's finished work beside the open questions and points at `coop tasks decisions -i`, which
  until now listed only the questions. After them it now lists each fork ready to merge with its
  tasks and `coop fork review <name>, then coop fork merge <name>`. In `-i`, `:r` reviews the fork
  and `:m` merges it, running those same commands.

- **`coop tasks lint` names folders that hold no task.** A folder in a state folder or the backlog
  without a task.md never shows in `coop tasks`, so files saved into it went unseen: two loop
  workers saved their gate logs into folders named `*separate` and `*ignore-local-editor*`, and lint
  still reported a clean queue. Lint now names each such folder by its path and exits with an
  error.

- **Set a todo task aside without making up a question.** `coop tasks park <id> ["<reason>"]` now
  takes a todo task too: it moves to the backlog with your reason in its log, and no decision is
  written. `coop backlog promote` returns it to todo. Before, only a blocked task could be parked,
  so setting work aside meant blocking it on an invented question first. A task in progress is
  refused with the command that releases it.

- **A finished task keeps a real log and no template text.** One night's final review reopened 7 of
  12 finished tasks only because their log.md held nothing but the empty template, and finished
  tasks' state.md still read the template's "<anything the next session needs to watch for, or —>".
  Each reopen cost another review round and a fresh worker. A loop worker now cannot finish a task
  while its log.md has no entry of its own saying what changed and why (Coop's own notes, such as
  claims and review results, do not count), or while state.md's Done so far or Traps still holds the
  template text. `coop tasks lint` names finished tasks whose state.md still holds the template
  text.
- **A reopened task no longer bounces between two refusals.** When a review reopened a task whose
  commit already met the finding, workers tried to close it as "already satisfied" first and were
  refused. When the fix needed code, workers in two forks put it in a new commit, and then neither
  way to finish worked, so both forks stopped for a person. The task tools now say that a reopened
  task closes the normal way, and when new commits follow the task's own commit, the refusal says
  how to combine them into that commit.
- **A loop worker can no longer finish a task with a required check it did not run.** Workers that
  could not run a check in the box ticked it anyway, with the excuse added to its text, such as "host
  run not possible from the box". Only the final review caught that, after the loop had moved on.
  Finishing a task now means listing every required check that did not run after the last edit, or
  an empty list when all of them ran. Any listed check stops the task from finishing, and the worker
  is told to run it or to stop for a person's decision.
- **Loop workers no longer stash in your checkout.** A worker ran `git stash` and `git stash pop` to
  test without its edits. While a stash is held, everyone's unsaved edits are gone from disk, and a
  pop after a stash that saved nothing applies an older, unrelated entry. The instructions for loop
  and fork workers now forbid stash and say how to check a baseline instead: save the committed
  version of a file with `git show HEAD:<path>` and test against that copy.

- **A loop started right after another one stops now waits for it.** When the terminal running
  `coop loop` closed, or a supervisor stopped it, that loop kept the checkout for the few seconds
  it took to remove its box, and a `coop loop` started meanwhile was refused with "another coop
  loop is already working". The new loop now says it is waiting for the stopping one and starts
  when it is gone, waiting up to a minute. A loop that is still working is refused at once, as
  before.
- **A task that left the archive no longer stops every later loop.** When a task waiting for its
  final review was moved out of `99_done/`, or its archived folder changed while the review ran
  (a note appended to its `log.md` is enough), every later `coop loop` stopped with "left the
  archive without host review authority" until someone deleted a file under
  `~/.local/state/coop` by hand. The loop now drops that review, puts the task back in todo with a
  note in its log, says so once, and goes on to review the other tasks. A review that finds a
  task's archived folder changed now names the folder and no longer says the agent moved a task it
  did not lease.
- **A background `coop loop` can stop after its current attempt.** Without a terminal, the first
  SIGINT threw away the attempt in progress. It now works like Ctrl-C: the attempt and its required
  review finish, no new task starts, and the summary prints the command that continues. A second
  SIGINT, SIGTERM or SIGHUP still stops at once.
- **The loop's Continue line keeps your network flags.** A run started with `--egress`,
  `--allow-domain` or `--egress-rules` printed a Continue command without them, so pasting it
  resumed with boxes that could not reach those hosts. `coop loop` and `coop fork <name> --loop`
  now repeat them, quoted for the shell.

- **A review whose services did not start is retried, not failed.** On a busy host a sidecar can
  miss its health check, and the review box then could not start. A fork's candidate review
  stopped at once with "Candidate review did not pass", though nothing had been reviewed. Services
  that do not start are now retried like any failed attempt, in work and review alike, and a
  candidate review that runs out of attempts this way says it could not start, and why.

- **A fork refused for network access says where to approve it.** A fork's approvals are its own
  once it is created, but its refusal said only "Review it: coop approve", and running that in the
  project reviewed the project, found nothing new and left the fork refused. A launch in another
  checkout now names it, as in `COOP_REPO=~/src/app-forks/api coop approve`, and so does the fix
  line `coop tasks watch` shows for that fork's task.

- **A fork loop's Continue line keeps its queue.** `coop fork <name> --loop --tasks <path>` printed
  a Continue command without `--tasks`, so pasting it resumed the fork on every project queue. It
  now repeats the queue as a full path, so the command works from any folder.
- **Removing a fork removes the approvals it holds.** `coop fork rm`, `--fresh` and the cleanup
  after `coop fork merge` left the fork's service, network and build approvals behind in Coop's
  private records, where nothing used or removed them. They now go with the fork. The parent's
  approvals and any network withdrawal at the fork's path stay. If they cannot be removed, the
  fork is kept so you can run the command again; `coop fork rm --force` removes it anyway.
- **A fork loop keeps working when one of its tasks needs your decision.** It ended with "Stopped
  for your decision · 0/1 tasks done" as soon as one task blocked, and sat idle with other tasks
  ready. The blocked task now waits in `coop tasks decisions` while the fork goes on with its other
  work, and the fork stops for the decision, with exit status 3 as `coop loop` uses, only when
  nothing else is left. A task answered and then blocked again in the same fork now shows its new
  question there too; the fork used to put it back in progress.

- **An answer given with `coop tasks unblock` reaches the fork working the task.** The fork resumed
  from its own copy of the task, whose decision.md still had no answer, so its agent never saw it.
  The answer now goes into the fork's copy as well. If Coop cannot write it there, the task stays
  blocked and the error names that copy. A loop agent that picks up an answered task also gets the
  answer at the start of its prompt.

- **`coop tasks decisions` names the fork that is waiting.** A decision a fork's task waits on now
  shows `in fork <name>` after its id there and in `-i`, and the board's Needs you names the fork
  too. After you answer, `coop tasks unblock` says the fork picks the task up on its next pass, and
  how to resume the fork if its loop has stopped.

- **A fork's new question survives `coop fork stop`.** When the fork's agent parked a task on a
  question just before you stopped the fork, the question stayed in the fork: `coop tasks decisions`
  never showed it, and the next run went on without an answer. The stop now brings the question to
  the project. A task's log also keeps its `Unblocked:` line after the fork works the task again.

- **Every refusal of a fork's build files names the fork's build command.** A fork loop, an
  interactive fork and a fork's editor session said to run `coop build --egress filtered`, which in
  the project builds the project, not the fork. They now say `COOP_REPO=<fork> coop build --egress
  filtered`. A fork loop also checks its build files before each task, so build files a task changed
  stop the loop before it takes the next task, not in that task's box.

- **A fork loop takes its queues as `coop loop` does.** It took several queues in folder-name
  order, not in the order you gave them or `project.yaml` lists them, and of two `--tasks` it kept
  only the last. `coop fork <name> --loop` now takes every `--tasks` queue, in order. `coop fork
  stop` also ends with the whole command to continue a background loop, its `--tasks` and network
  flags included; it used to name only the fork's agent.

- **`coop tasks watch` names the agent of an editor session's claim.** A task an agent claims
  through its session's task tools records the full target the session runs, such as
  `claude:opus/high@work`, and the board names the claim by it, as it names a loop's worker. A
  claim you make at a terminal still shows your name, and `--as` still shows its label.
- **`coop tasks watch --json` says why a stopped fork's loop ended.** A fork whose loop is not
  running carries `loop_error`, the failure its loop recorded, on one line as `coop fork ls` shows
  it. A fork whose loop runs again has none, so an old failure never reads as the current one.
- **`coop tasks watch` tells a stop you made, and a wait, from a crash.** A task whose loop you
  stopped with Ctrl-C or `coop fork stop` reads `stopped by you` with the command that resumes it,
  where it read `worker gone` or `loop ended unexpectedly`. A loop waiting out a usage limit keeps
  its task under Now as `usage limit, back in 12m`, and a task whose box waits for other boxes
  before it starts the project's services reads `waiting to start its services`. Each shows only
  while it is true: the next run forgets the stop, and a wait ends with the wait or its process.
  `--json` carries them as the task's `loop` and its execution's `WaitingForServices`.

- **A fork whose final review finds a gap goes back to work instead of getting stuck.** When the
  review of a fork's whole batch flagged one task, the batch could never land: restarting the fork
  only ran the same review again, and fixing the task's notes by hand made the next run refuse the
  batch. The fork loop now names the flagged tasks ("candidate is waiting on rework"), reopens only
  those in the same fork with the finding in their log, and reviews the whole batch again once they
  are done. Missing notes can be fixed without another commit. A task Coop cannot safely reopen, or
  one whose finding comes back unchanged after a fix that added no commit, waits for your decision
  with the finding recorded. A fork run that fails after parking a task for a decision now leaves
  it parked instead of reopening it.

- **A loop no longer sits 15 minutes on a daemon a test left behind.** When the agent's test
  started a daemon such as `epmd -daemon`, the box waited the whole 15-minute window for it after the
  provider exited, then re-ran a task that was already finished. A daemon left behind now gets 10
  seconds once nothing else is running, is then stopped, and the log names it. Real background work,
  such as a test run still going, keeps its full wait.

- **`coop fork ls` shows a fork whose box is waiting to start its services.** Such a fork read as
  "background loop running" for as long as its box waited for other boxes, and only the fork's log
  said why nothing happened. It now reads "waiting to start services", with the boxes it waits for
  beneath it, and goes back to running when the wait ends. `coop fork ls --json` reports the state
  `launch-wait` and the boxes in `launch_wait`.

- **Forks started at the same moment no longer break each other's services.** Every start removes
  the Coop networks no container uses, and it missed containers that were created but not started
  yet. So one fork's start could remove the services network another fork had just prepared, and
  that fork failed with "filtered service network is not internal" or "Docker container mutation
  failed; outcome unknown". Containers that have not started yet now count, and a services network
  that is gone is now reported as missing.


- **A busy host no longer cuts a filtered agent off from its own provider.** When the gateway took
  just over a second to read the agent's sign-in, it stopped passing that sign-in for the rest of
  the run, and Codex then got "HTTP CONNECT failed with status 403" from chatgpt.com until the
  attempt failed. A slow read now refuses only the requests it overlaps, and access comes back at
  the next good read. If reads keep failing until the sign-in's current lease runs out (at most a
  minute), or the sign-in is withdrawn, the gateway still refuses for the rest of the run. These
  refusals now appear in `coop net inspect` and `coop net blocked`. After an attempt, `coop loop`
  says Coop briefly refused those provider requests while the host was slow to read the sign-in,
  and does not count the provider among the remote addresses the attempt could not reach. A single
  slow check of the packet filter no longer raises a critical alert; one that stays unanswered for
  3 seconds still does. When the gateway stops answering, the failed attempt now says so instead of
  only "context canceled".

- **A task parked for your decision no longer stops the rest of the queue.** When a resumed final
  review parked a task at its round limit, that run and every later `coop loop` ended with "Final
  review left N tasks to finish" without working any of them, until someone answered the decision.
  The parked task keeps its review debt and decision, and the loop now goes on with the other
  tasks. The decision says how many tasks were still in the queue instead of saying it drained, and
  the closing report says "back in todo" only for tasks a review actually reopened.

- **New forks copy required service files.** Generated keys and their bound sibling certificates
  carry over from the parent. Service startup names missing bind sources and refuses them before
  Compose can create empty directories in their place.

- **New forks carry the parent's existing approvals.** Matching network rules, service permissions,
  file access approved with `coop approve --case-exposure` and project build files need no repeat
  approval in each fork, including one recreated with `--fresh`. Changed inputs still need approval
  in the fork, and later parent approvals do not carry over. `coop fork ls` shows a refused loop as
  stopped with its reason.

- **A detached fork loop checks its project build before it starts.** `coop fork <name> --loop -d`
  checked only the fork's network approval, so build files that needed `coop build --egress
  filtered` stopped its worker in the background, after it had taken a task. The start now refuses
  them in your terminal, with the command that builds the fork's checkout, and builds the files you
  already approved first.

- **Forks and the main checkout no longer wait for each other to start their services.** A service
  start waited for every running box in the whole project, so parallel fork loops starved each other
  for hours, and `coop up` in the main checkout waited for a fork's whole loop. Each checkout starts
  its own Compose project from its own folder, so its start now waits only for boxes in that
  checkout. Changes to the project's approvals, including the main checkout's first saved service
  approval, still wait for every box.

- **`coop tasks watch` shows what is moving, what stopped and what needs you.** The board has four
  sections: Now, Stopped, Needs you and Up next, each with its count. Each task above Up next has a
  second line with its queue, its subtasks, its agent's full target such as `codex:gpt-6-astra/xhigh@personal`,
  the fork it runs in and what it is doing and for how long, so a worker that is gone, a heartbeat
  that went quiet, a claim left by a closed session or a fork loop that ended reads in plain words.
  Under a stopped task is the full command that moves it on, such as `coop approve, then coop fork
  sweep-b --loop -d`, found from the fork's recorded failure or its log; an error the loop reported
  reads `loop failed`, with the error itself on up to two lines below. Every task of a fork names
  the same target, and a task a loop let go still names who worked it. A command is never cut: one
  that does not fit gets a line of its own. A fork's finished work is one row with its task count,
  its changes and `coop fork merge <name>`, under Now while the merge runs. A task a fork finished
  before its loop stopped for a decision on the fork's other task waits under Needs you instead of
  reading as a failed loop. Stopped tasks one command moves on share that command, printed once.
  With several queues every row names its queue, and the project's own queue goes by the project's
  folder name. The board fills the terminal's height and never runs past it, task titles are links
  to the task's folder or decision, and a narrow terminal gets a shorter header instead of a cut
  one. The header counts working and stopped tasks and what finished today.

- **An editor thread can build the project's box.** When a filtered session waits on build files
  nobody approved, send `/build` in the thread. Coop saves the files, shows where they are on this
  computer, and gives a code. `/build <code>` builds exactly the saved files, and the session moves
  onto the box. The code is random, works once and expires after ten minutes. `coop build --egress
  filtered` on the host still works.

- **Session data older than schema 26 is no longer converted.** A worker whose `session.sqlite` is at
  schema 25 or lower now stops at start with a message naming the converting build, and
  `coop sessions check` exits 4. The file is left untouched. The schema 26 conversion of pending turn
  costs went with it. Open the data once with a Coop build at or before commit 29133b0e, then
  upgrade (see MIGRATING.md).

- **Stored sessions with no saved job or an old mode are quarantined.** A session that
  has no job, a blank execution or network mode, or was created in the removed
  `readonly` or `bare` mode no longer runs and is no longer read as a historical row. It is
  quarantined at start with its session ID in the log, keeps its record and files, and is retired
  with a `retire_quarantined` discard. A read-only fork that has no primary snapshot receipt is
  refused by name instead of kept. Network evidence for a session with no job is no longer read
  from its project snapshot.

- **Network and file-protection errors say what went wrong.** Help and refusals no longer say a client,
  image or Docker setup is "qualified". They name what `coop net setup` checked or what Docker lacks.

- **Host state older than Coop v12.1.0 is no longer converted or judged.** A box supervisor label
  of version 1 (`coop.host`) reads as unknown: it is reported and never removed. A Linux start token
  `linux-proc-v1:` is unverifiable, never a match and never proof that a process is gone; a record
  holding one stays until you remove it by hand. A filesystem custody record written between
  2026-11-01 and 2026-11-02 (a helper image and no controller) is refused by name, its protection
  keeps holding, and a Coop v12.1.0 build retires it. A credential renewal kept by Coop v11.3.0 or
  earlier (no `received_at`) is refused by name: open the account once with v12.1.0, or run
  `coop login`. A version 4 service approval no longer labels files "added since your last
  approval"; it never granted access.

- **Network records an older Coop wrote are refused by name.** An approval or withdrawal filed under
  the keyed project id (Coop v11.3.0 and earlier, approval versions 1 to 3, withdrawal version 1)
  or a run record at version 1 is no longer read. A project that could own one is refused, the
  file is named, and a withdrawal keeps its project closed as before. Open the project once with
  Coop v12.1.0 to convert them, or run `coop net forget --project <path>`. Setup-check snapshots
  from before admitted markers are no longer marked for removal and stay on disk.

- **Logins and history saved by Coop before v11 are no longer converted or imported.** An account
  whose only login sits in `profiles/<account>` or `host-credentials/<account>` is refused by name:
  run `coop login <agent>@<account>`, or open it once with Coop v12.1.0 or earlier to convert it.
  History and editor thread bindings that were never imported stay in the old folders, unread, and a
  history import an older build started and never finished stops the launch with a message saying
  so. Coop never deletes the old folders. `coop usage` no longer reads a Gemini login through a
  container.

- **Fork records older than Coop v12.1.0 are no longer converted.** Fork generation records of
  version 1 and 2, version 1 workspace reservations, bare version 1 review candidates, interrupted
  lands that lost their candidate record, `owner-v1` worker records, and a discard interrupted by a
  build that let the fork take new work are now refused by name and left as they are. A fork with
  an old generation record is neither unbound nor free, and `coop fork stop` reports it. Open
  such a fork once with Coop v12.1.0 (see MIGRATING.md), then upgrade. Records still in
  `<project>-forks/.coop` are refused the same way instead of moved.

- **Task records older than Coop v12.1.0 are no longer converted.** A version 1 task owner record
  (a claim made by v8.1.0 or earlier), a version 1 pending final review, a completion window or
  review holding a fingerprint without `tree_format`, and a window's singular
  `allowed_done_departure` are refused by name and left as they are. Finish the claim, run or
  review with Coop v12.1.0 first.

- **The execution fallback registry is no longer read.** Records Coop v12.1.0 or earlier left in
  `~/.local/state/coop/executions/v1/<key>/` are reported by path and block fork changes until you
  remove them. The service-launch locks beside them are unchanged.

- **A fork that holds its own copy of the task queue is no longer refused.** `coop fork <name> --loop`
  and `coop fork merge` stopped on a fork with tasks under its own `.agent/tasks`, which also
  refused a project that commits its queue. Fork loops take their tasks from the project's queue
  as before, and a fork's own copy is never read.

- **Workers refuse session companions and workdirs only old builds made.** A companion that is a
  linked worktree of its source, or has no `full` history marker, is refused at verify and discard,
  and every session runs at `/workspace`. Builds since September write none of these.

- **The daily sweep removes filesystem controllers left by a killed process.** A controller whose own state
  folder is gone can no longer be stopped by Coop, and it blocked launches that use a saved sign-in. One
  is removed only when no other container binds anything under that state folder.

- **`coop doctor` respects a chosen Dropbox setup.** When `rules.dropboxignore` already has rules for Coop's
  folder, it says the folder syncs by those rules. Otherwise it also says which account file should sync.

- **An offline one-prompt run stops at once.** `coop claude -p`, `coop codex exec` and the like in an offline
  box used to wait for ever, since the agent cannot reach its provider. Coop now refuses them before
  starting and points to `--egress filtered`. Interactive offline sessions still start.

- **`COOP_NO_ASDF=0` installs your pinned tools again.** The box treated any value as "skip". It now
  takes the same on and off words as Coop's other settings. The base image changes with it, so it
  rebuilds once on its own.

- **A launch blocked by a leftover container names it.** When a container mounts a folder that no longer
  exists, Coop refuses to touch a saved sign-in it might hold. It now names the container and the
  `docker rm -f` command that removes it.

- **Editor sessions start after Coop's folder is restored from Dropbox.** A sync service restores files
  group- and world-readable, and `coop acp` stopped with "unsafe thread binding lock". Coop now makes such
  a lock or saved API key owner-only again. A file another user could write is still refused.

- **`coop net approve` is gone.** It has only pointed at `coop approve` since 10.1.2, and now gets
  the usual unknown-command error.

- **Controller jobs can use their project's tools and test services.** An explicit frozen runtime
  grant selects the project Dockerfile and Compose stack. Each job gets its own database network
  and named data; required setup failures stop execution, and final cleanup removes owned services
  even after project files change. Controllers use the worker's `project-runtime:1` capability.

- **A filtered `coop fork <name> <agent>` checks your sign-in first**, instead of creating a fork that
  cannot start.

- **`-p "…"` runs one prompt on every agent.** `coop codex -p "fix the failing test"` now works as it does
  with Claude, Gemini and Grok, and `coop codex exec "…"` still works. Breaking if you pick a Codex
  profile with `coop codex -p <name>`: use `--profile <name>`.

- **`coop up` stops showing hashed container names**, and a slow first `coop usage` says it is reading
  your history.

- **Coop's settings folder works better with sync and Git.** `coop doctor` says when your settings and
  sign-ins sync through Dropbox, iCloud Drive, Google Drive or OneDrive, following links. The new
  `COOP_HOME` moves the folder on its own. A new `.gitignore` there keeps a dotfiles repository to shared
  settings, so accounts and `agents/env` never reach Git.

- **`~/.config/coop` holds settings and accounts, and per-machine records moved out.** Run files, image
  records, usage caches and ACP traces now live in `~/.local/state/coop`, so they no longer sync or cause
  conflict copies. Coop moves earlier records by itself. Accounts and history stay where they were.

- **Terraform works beside hidden `terraform.tfvars` under eBPF.** Each hidden file already in the
  project gets an empty read-only file over it, up to 1,000, so a tool that opens one reads it as empty.
  In a repository that means files Git ignores, so `git add -A` can't commit an emptied secret.
  eBPF still denies everything else, including other spellings and hidden files created later. The box
  can't delete or rename a folder that holds a covered file.

- **`COOP_EGRESS=offline` is always offline.** In a project with approved network rules it ran filtered
  and could reach those sites. Now only an `--egress` flag outranks it. A saved approval still outranks
  `COOP_EGRESS=filtered` and `open`, and the run warns.

- **`coop loop --review-task` names the whole ID** when you give part of a completed task's ID, instead
  of saying no completed task matches.

- **You can remove your last account.** `coop credentials <agent> <account> rm` refused an agent's only
  account because it was the default, and told you to choose another default that did not exist.

- **A stopped sign-in cleans up after itself.** Pressing Ctrl-C during `coop login`, or a sign-in that
  fails, no longer leaves a `.sign-in-*` folder in Coop's settings. It may hold a provider's partial
  files. A failed save still keeps its folder and names it.

- **A mistake in `project.yaml` or `loop.yaml` reads plainly.** Coop names an unknown setting, and what
  a value should be (a number, a list), instead of the Go type behind it. The refusal in your home
  folder says what to do next.

- **A fork's agent works in the project again.** A fork loop told its agent the project folder was
  inside Coop's private `.coop/task-executions`, so files it created there were committed and merged
  into your project. It now names the fork's root, and `coop fork merge` blocks a fork that changes
  anything under `.coop/` unless you use `--force`. If you merged a fork loop before this, check your
  project for a `.coop/task-executions` folder in Git.

- **A worker can start before its controller.** The first `coop sessions connect` keeps trying while
  the controller cannot be reached, as the help always said, and stops at once for a refused token or
  an untrusted certificate. `coop sessions compact` says what to change when the backup file exists,
  its folder is missing or there is no session data. The worker API leaves `started_at` and
  `finished_at` out until they happen, instead of sending year 1.

- **Errors name the real problem first.** A filtered run with nobody signed in tells you to run
  `coop login`, instead of saying the account "is not ready for restricted networking". `coop tasks`
  refuses a mistyped command and answers `decisions` before a project's first task. `coop fork merge`
  on a fork that does not exist says so before asking to confirm. `coop eval run` names a missing
  suite first, `coop acp --nosuch` is an unknown option, and `coop sessions connect` checks its token
  file before starting the local service.

- **A closed local port in a filtered box refuses at once.** Connecting to it, or sending UDP to it, now
  fails right away instead of hanging until the client gives up. A blocked destination also fails at once now,
  and so does a closed `::1` port.

- **`coop approve` adds the service rules a filtered box is missing.** It lists the project's services and
  their ports and asks once. Yes writes the rules to `.agent/project.yaml`, keeping its comments, and approves
  them, so the box starts and an open editor session moves by itself. The thread now points there too, instead of
  asking you to paste rules.

- **`ls -l` and `find` work in a folder with a hidden file under eBPF protection.** `stat` on a hidden file now
  succeeds and shows its real size and times. Its contents stay denied, and hidden directories are unchanged.
  `ls -l` exits 0 beside a hidden file because its extended attributes and ACLs read as empty (no value is ever
  returned); a hidden symlink shows no target.

- **Small fixes for editor sessions.** A thread that fails to reopen because its box died or Coop reloaded now
  passes its start message and notices to the next thread. A session-service child keeps the default account its
  session started with. A short last line such as `a` no longer shows a stray backslash.

- **A reopened editor thread reads like a live one.** It now gets the same start message as a new thread, with
  current links, and its first message shows only what you typed instead of Coop's carried context.
- **A reopened thread's start message and box wait come first.** They sit above the old conversation now, and a
  message from Coop that follows an agent's reply starts with a rule, so it no longer reads as part of that reply.

- **Marking another default account no longer ends a running editor session.** A filtered session keeps
  using the account it started with, so changing the default in another terminal does not make new boxes refuse.
- **Files like `.shell-secrets` and `secrets.env` are now hidden in the box.** Dotfiles ending in `secrets` and
  config files named `secrets.env`, `secrets.toml` and the like are hidden by default; `secrets.go` and `secrets.md` stay readable.

- **A filtered editor thread names the MCP servers it can reach.** Its "Internet is filtered" note now lists the
  servers Coop keeps tokens for, as the launch line counts them, instead of only "the agent's provider".

- **A new box in an editor session no longer reports a stopped service as running.** A service that shut down
  cleanly now starts again. A step counts as finished only if another service waits for it with
  `service_completed_successfully` or it sets `restart: "no"`.

- **A broken project file reads whole in an editor.** Why `.agent/project.yaml` does not load is now wrapped text,
  not a code block that ran off the panel.

- **A Dockerfile whose heredoc mentions `.agent/project.yaml` now builds.** Coop still refuses a real `COPY` of it.

- **Two editor sessions in one project no longer wait on each other.** A switch whose new box can share
  the session's running services goes straight on, and a session only waits for boxes that really hold
  the project up. If who it waits for changes, its threads hear the new name.

- **An editor session in a project with services no longer hangs after a wait.** Once `coop approve` or
  `coop build` clears, the session's own box starts before its warm boxes, and the warm boxes share the
  services it started instead of restarting them under it. A switch to another provider stays instant.

- **Switching provider in an open editor session no longer waits behind the session's own boxes.** Warm
  boxes now share the services the session started, as they do in a filtered session, and never restart them
  under a running box. Coop can also see services that have no healthcheck, which it reported as unknown.

- **The installer finishes when it runs from your home folder.** `coop build --egress open` now builds
  the shared image from there, so the install, its retry command and the next step, `coop login`, all
  work in a new terminal. Agent runs still refuse the home folder.

- **`coop update` finishes from your home folder.** It prepares the shared image there, where it used
  to stop with "Coop updated, but the box image was not prepared".

- **Answering n to a project's first `coop approve` leaves no marker behind.** The next review reads
  the same as the first instead of blaming a checkout marker with no approval.
- **A busy Docker no longer stops a launch.** Coop waits longer and asks again when Docker is slow to
  list its containers, or when one disappears while it looks. If Docker still does not answer, Coop
  says so, says nothing was changed, and asks you to try again.

- **A pending note is no longer taken for your answer.** A blocked task whose `**Resolution:**` line
  only says the answer is still to come, such as `pending owner direction` or `TBD`, now shows
  `Needs your answer`, `coop tasks decisions -i` asks it, and `coop loop` leaves it blocked. A real
  answer can still use the word: `Publish it, the pending review is fine` counts. One that opens with
  it is asked again, so start with what to do.

- **Adding a network rule no longer asks for a project build.** `.agent/project.yaml` and the marker
  `coop approve` leaves stay out of every project build, with or without an ignore file, so a rule
  needs only `coop approve` and an open editor session moves to it by itself. `COPY . .` no longer
  puts them in an image, and a Dockerfile that copies that file by name is refused with the reason.
  A project whose build included the file asks for `coop build` once.

- **A filtered box cannot make Zed load a remote image.** An image pointing at an outside address now
  reaches the thread as a plain link you have to click, even when written one byte at a time.

- **A filtered box cannot make Zed load an image from a file either.** An image with a file path is now a plain
  link, because a box can make that path point anywhere on your computer. Image data still shows inline.

- **A box that hangs no longer leaves your editor waiting.** A filtered `coop acp` box that starts but
  does not answer now gets a minute. Then your editor connects to a box that holds your messages, the
  thread says what happened, and Coop keeps trying. Pulling images and starting services do not count
  toward that minute: they get 5 minutes.

- **A broken project file no longer disconnects your editor.** `coop acp` connects even when
  `.agent/project.yaml` does not load. The thread says what is wrong and where, your messages wait,
  nothing in the file applies, and the session moves on by itself once you fix it.

- **A killed session's services no longer break the next `coop <agent>` or `coop run`.** A direct
  launch now removes what the killed session left, and says so, before it starts its own services.
- **A killed editor session no longer leaves its services running.** The next `coop acp` in that
  project removes what the killed session left before it starts anything, and `coop down` removes it
  too. Services of a session that is still running are never touched.

- **A box that has to wait for another one says so.** A box starting your project's services waits until the
  other boxes in the project stop. A terminal, a loop and an editor thread now say what it waits for, what to
  do about it, and when the wait ends. An editor connects at once and sends your messages when the box is ready.

- **Editor messages are easier to read.** What Coop writes into an editor thread now has sections set
  apart by a line, a title on its own line and short paragraphs, and every command to run is a code block you can copy.

- **The fix for services with no network rules reads in full.** An editor thread no longer cuts it off
  at the panel's edge: the reason and the remedy are text that wraps, and only the rules and
  `coop approve` are code blocks. `coop approve` with nothing to approve also says when those rules
  are what the box is waiting for, and shows them.

- **Grok works on a project's first run.** A project with no Grok history no longer says "Not signed
  in" when your account is fine.

- **A filtered editor session stays in its box.** An agent in a filtered `coop acp` session can no
  longer reach your computer through your editor. Coop does not tell it the editor can read files or
  run terminals, refuses those requests if anything in the box sends one, and hides login buttons
  that could run a command on your computer. The agent works on the project inside the box as usual,
  so it sees what is saved on disk, not your unsaved edits. Open and offline sessions are unchanged.

- **Editor sessions stay connected.** `coop acp` now connects while a project's network rules wait
  for `coop approve`, says so in the thread and moves on by itself once you approve. It also stays
  connected when a box exits as it starts: it says why in the thread and the agent log, and retries
  every 30 seconds.

- **A linked worktree builds cleanly.** A project built from a linked worktree no longer bakes the
  worktree's `.git` pointer into its image. It asks for `coop build` once.

- **Editor links stay on the box you are using.** In an editor session, each dev server link keeps
  reaching the box the thread is on, after a provider or account switch and after `coop approve`,
  at the same address. If another program holds the port, the thread says so instead of posting a
  link that opens that program. The thread also tells you when a server starts, or warns you when it
  only listens on 127.0.0.1 inside the box. A filtered box's agent is now told its links too.

- **Forced closes and typos.** `coop tasks done --force` refuses while a loop's final review is
  running, because the review could undo it. The in-box task tool now says a force-closed task is
  already done. A mistyped option's suggestion keeps the rest of your command.

- **Helper failures name their cause.** A filesystem helper that fails to build shows the compiler's
  own error, and `coop doctor` shows what a failed image step said instead of only its exit code.

- **Editors connect even when the project box is not ready.** `coop acp` used to exit before
  answering, so an editor showed a dead server. It now connects, says why in the thread and holds
  your messages, and no agent runs until the box is ready. The session then moves onto the box and
  sends what was waiting, with no reconnect.

- **Network reports use plain words.** `coop net inspect` and `coop net blocked` explain every
  reason the network gateway records in a sentence, instead of showing codes such as
  `upstream_reset`. A loop now says "4 packets were blocked, and Coop did not record where they were
  going" instead of "raw network packets". `--json` keeps the codes.

- **Filtered projects rebuild approved files by themselves.** After you run `coop build`, a Coop
  update that changes the client image, or a project image that went missing, no longer stops the
  next launch: it rebuilds the same files with no prompt. New or changed build files still wait for
  you, because an agent can edit them and a project build has ordinary networking. Run `coop build`
  once in each filtered project to start this.

- **`coop update` no longer builds changed files in a filtered project.** It rebuilds what you
  approved with `coop build`. An update is not a review, so new or changed build files now wait for
  that command, and the update says so.

- **Rejected input exits 2 everywhere.** A task or idea ID that matches nothing, `coop fork merge`
  without a terminal or `--yes`, a missing `coop fork --tasks` folder, and an unknown eval suite or
  a preset given to an agent-only suite now exit 2 like other bad input (they exited 1). Their
  messages use the same refusal block as the rest of Coop: what went wrong, why, and the command to
  run next. That block now also covers the `coop fork` and `coop tasks` option parsers, `coop net`
  outside a project and `coop context`, and it escapes control characters in anything it prints.

- **Launches leave your project alone.** With eBPF file protection, every launch used to create a
  `.coop-fs-probe-…` folder in the project root and run a test container before the agent
  started. Editors showed the folder as changes, and the test added time to every start. Launches
  no longer test the protection. Run `coop doctor` after updating Docker or OrbStack: with eBPF it
  now also checks that a hardlink, another letter case or an equivalent Unicode spelling cannot
  reveal a hidden secret.

- **Editor and terminal agents manage their own tasks.** Agents in `coop acp` and `coop <agent>`
  boxes now get Coop's task tools, as loop agents do. They claim a task, keep its notes current,
  complete it, block it on your decision or hand it back, all without the coop command. A claim
  belongs to the session, so `coop loop` leaves that task alone until the session finishes with it
  or ends.

- **Help pages share one layout.** Every `coop help` page now fits an 80-column terminal, keeps
  its columns aligned and lists options before examples. `coop help <name>` for a name that is
  not a command, agent or preset now also points at `coop presets`.

- **Shorter help for usage, up, build, eval run and sessions quiescence.** Each page now fits on
  one screen with what to run and its main options, and ends with a link to the guide that holds
  the details it used to list.

- **Help names each value one way.** A target is an agent with an optional model, effort and
  account; pages say `<target|preset>` where a preset also works, and `--peer <target>` takes no
  `@account`. Every launch page describes `--egress`, `--allow-domain` and `--egress-rules` with
  the same rows, and `coop usage` takes `<agent>[@<account>]`. `coop help acp` now says Gemini
  works with filtered networking through a Google sign-in or a Gemini API key, not Vertex AI,
  and the menu points at `coop help --all` for the full reference.

- **Only approve file exposure deliberately.** Ordinary `coop approve` no longer asks to
  expose hidden files that eBPF protects. Mount fallback still refuses unapproved exposure;
  use `coop approve --case-exposure` to review and remember those exact paths.

- **A useful first message in editor threads.** When a thread starts, Coop now lists each
  `serve.ports` entry and each project service it starts as a clickable localhost link. A
  filtered session also says what the agent can reach and how to allow more. Problems found
  while starting, such as a saved sign-in that no longer works or a preset that does not load,
  appear in the thread instead of only in the editor's log. Gemini and Grok threads get the
  message too.

- **One sign-in status for every account.** When a provider refuses an account's saved sign-in,
  Coop remembers it. `coop credentials` marks that account `Sign in again` with its exact
  `coop login <agent>@<account>` command, and `coop models`, `coop usage`, launches and editor
  sessions say the same thing instead of trying the dead login again. A new sign-in clears it.
  The listing marks the default account once, and `coop models` lists Claude's Fable family as
  `fable`, like its other aliases.

- **See why a loop attempt failed.** Each failed task or review attempt now shows its cause, and
  the final stop names the last one and records it in the task's log.md. When Coop refuses to
  start the agent at all, for example over a credential, mount, network approval or image
  problem, the loop now stops at the first attempt and shows why instead of retrying five times.

- **Catch loop option mistakes before the loop starts.** `coop loop` now refuses `--preflight`
  together with `--no-preflight` instead of using the last one. An unknown `--review-task` ID is
  reported before any preparation, with the command that lists completed tasks.

- **Breaking for scripts: `coop tasks watch --json` names task states like its counts.** Each
  task's `state` is now `todo`, `in_progress`, `blocked` or `done` instead of its folder name,
  such as `10_in_progress`. Update scripts that matched the folder names.

- **See what still blocks `coop tasks done`.** When a checklist is unfinished, the refusal lists
  the open items and the `task.md` to tick them in, then the command to run again. Agents get the
  same list.

- **Close a task you checked yourself.** Run from your terminal, `coop tasks done --force`
  closes a task whose checklist is unfinished, without editing it. The task's log notes what was
  open. It refuses to run without a terminal, which keeps agents from using it.

- **Boxes use filtered networking by default.** A box started outside a co:op project, or in a
  project whose `.agent/project.yaml` sets no `box.egress`, now reaches only its agent's provider
  and the destinations you approved. Its network section starts with
  `Filtered by default. Use --egress open for unrestricted access.` Add `--egress open` to get
  the old behavior for one run, or set `COOP_EGRESS=open`. Filtered networking needs Docker. On
  Apple's `container`, such a run is refused until you choose `--egress open` or
  `--egress offline`. See MIGRATING.md.

- **The no-network mode is called offline everywhere.** `--egress offline` and
  `COOP_EGRESS=offline` now match `box.egress: offline` in `.agent/project.yaml`, and help,
  messages and completion use the same word. The old `none` is refused with a message that names
  `offline`, so update scripts, editor settings and `coop.conf` that used it.

- **A refused isolated fork merge no longer leaves the fork stuck as merging.** When the fork added
  a file that sits untracked in your project, the merge was refused only after the checks ran and
  after Coop wrote its journal, so `coop fork ls` showed the fork as merging and the next
  `coop fork merge` published it without asking. Coop now looks for such files before it asks and
  before the checks, and writes the journal only when it is about to change your project, so a
  refusal leaves nothing behind and the next merge asks again. Deleting a fork now also removes its
  log, its publication record and the private copies `coop fork review --open` kept, and
  `review --open` prints the command that removes its copy sooner.

- **Isolated fork refusals say what to do, and `coop fork ls` shows isolation.** Each refusal of an
  isolated merge, such as a changed `.gitmodules`, a Git hook, an install script, a possible
  credential, a file over 5 MiB, a detached HEAD, a leftover `index.lock` or an untracked file in
  the way, is now one block with the reason and the next step. Every refusal of the fork's own
  commits says `--force` cannot bypass it, the detached HEAD no longer prints a raw `exit status 1`,
  and the `index.lock` block says how to tell whether Git is running and when the lock is safe to
  remove. Passing `--force` to an isolated merge, and an ordinary fork's policy refusal, use the same
  block. `coop fork review --open` names the fork, not the folder of its private copy, and a review
  prints where its copy is. `coop fork ls` shows `Isolated: yes` for an isolated fork, and
  `coop fork ls --json` has an `isolated` field.

- **An isolated merge over uncommitted changes says which files and how to clear them.** Staged
  changes, edited or deleted tracked files, unresolved merge conflicts, files marked
  `assume-unchanged` or `skip-worktree`, and the same in a submodule were each refused with one line
  in Coop's own words. Each is now one block that names the files and gives the exact command:
  `git commit -a`, `git stash push`, or the `git update-index` that clears the mark. Finishing an
  interrupted merge keeps its recovery text, which never tells you to commit or stash.

## 12.1.0

- **Faster warm starts on a Mac.** Large checkouts spend less time scanning files and setting up
  protection before the agent opens. Filesystem and network checks still finish before it starts.
  Supported APFS Docker runtimes now keep kernel protection ready between runs, with fresh
  access rules for every new run.

- **Protect Mac secrets without thousands of mounts.** On supported APFS Docker runtimes,
  Coop now uses packaged kernel enforcement for agent and service access, including case and
  Unicode aliases. No extra host packages are needed. Unsupported runtimes retain mount
  protection and remembered case-exposure approvals. Restart running boxes after changing
  `.coopignore` or creating new host aliases to secrets.

- **Remember case-exposure approvals on a Mac.** `coop approve` now reviews and remembers
  exact hidden-file paths that remain readable under another letter case. New paths still need
  approval, so ordinary launches no longer require repeating an environment override.
- **Start boxes with many protected files.** Docker inspection now accommodates the thousands
  of mounts Coop creates for case protection, fixing launches that failed after container
  creation with "Docker observation exceeded its bound".

- **Retain completed work after a session closes.** An idle closed session can now save its
  workspace checkpoint, including task notes and uncommitted changes, without reopening the
  session or allowing another model turn. Discarded sessions remain unavailable.

- **Generate and edit images in Codex.** Filtered Codex sessions allow the client's native
  image-generation and editing requests through the selected account's credential routes.

- **See when an agent is stopping.** Coop announces shutdown as soon as the agent exits, before
  waiting for cleanup and printing the final result and network statistics.

- **Follow a walkthrough for your agent.** New Claude Code, Codex, Gemini CLI and Grok CLI guides
  group initial setup separately from hands-on secret, credential and network protection checks.

## 12.0.1

- **Go certificate verification security fix.** Builds and network helpers now use Go 1.27.3,
  which rejects known compromised intermediate certificates (GO-2026-6809).

## 12.0.0

- **A busy session database no longer cuts startup short.** A turn could fail after two seconds
  before its agent started, even though time remained. Startup now waits within the turn's own
  time limit, and cancellation still stops it before the agent starts.

- **A filtered run's record keeps every address it refuses.** When a new host address appears
  during a filtered run, Coop starts refusing it and adds it to the run's record, which
  `coop net check` answers from. A run stopped at that exact moment refused the address but left it
  out of the record. The record is now written either way.

- **A session turn that runs out of time says which step never finished.** A turn that hit its
  deadline failed with "turn deadline exceeded" whether the agent never answered or never read its
  prompt. The error detail now adds "while waiting for the agent to answer session/prompt" (or
  `initialize`, `session/new`, `session/load`), or "while sending session/prompt to the agent".

- **Approve each filtered project's network access once after upgrading.** Coop named each
  project's network records with a secret key kept beside them, so losing that key would have
  lost every approval for good. The records are now named by the project's folder alone. Coop does
  not move old approvals: the first filtered run in each approved project stops, says Coop renamed
  its network records, and asks you to run `coop approve`, which shows what changed since you last
  approved. `coop net forget` takes an old approval back too. A project whose access you took back
  before upgrading stays that way until you approve it again. Worker sessions created before the
  upgrade can no longer find their network rules, so start them again. The record `coop net setup`
  writes changed too; this release's new images already need a new setup.

- **`COOP_REPO` typed in another letter case names the same project.** On a Mac's disk, which
  ignores letter case, `COOP_REPO=~/projects/APP` and `~/Projects/app` are one folder, but Coop
  kept the typed spelling, so task claims, fork records and network approvals split between the
  two spellings and two loops could claim the same task. Coop now uses the folder's own spelling.
  If you set `COOP_REPO` in a case other than the folder's, task claims and network approvals
  made under that spelling are not found once: approve the project's network rules again with
  `coop approve`.

- **One unreadable network run record no longer stops cleanup of the others.** `coop net recover`
  and the pass before each filtered launch cleaned up nothing when one recorded run could not be
  read. They now clean up every run they can read and never remove anything because of a record
  they could not read, and `coop net recover` names each record it could not read.

- **A box can no longer fake another project's fork records.** Coop kept each project's fork
  records (which forks exist, their workers, locks and logs, reviews, and lands and discards in
  progress) in `<project>-forks/.coop`, next to the project. A box whose folder held another
  project's forks folder (a project nested in yours, or a box started in a folder of several
  projects) could write them, and one fake record made `coop fork stop` stop another running Coop
  session. The records now live in Coop's private folder, `~/.local/state/coop/forks/`, which no
  box can mount. The first time this version opens a project, it copies the project's records
  there, following no link, and never reads the old place for that project again. Forks now need
  each fork's folder and your home folder on one disk: Coop refuses a fork on another disk and
  names both folders. An older Coop that opens the project afterwards does not see its forks; see
  MIGRATING.md.

- **A box or service on a Mac can no longer read a hidden file under another letter case.** Coop
  hides a secret file such as `.env` by covering it with an empty file. A Mac's disk ignores letter
  case, so a box or a project service could `cat .ENV` and read the real file, or edit a
  `.coopignore` by writing `.COOPIGNORE`. Coop now covers every spelling of each hidden file's name
  and of each `.coopignore`, in the box and in each service that binds the repository. A name too
  long to cover that way (more than 11 letters, such as `.env.production`) stops the launch or
  `coop up`: move the file into a hidden folder (a folder is hidden under every spelling), give it
  a shorter name, or set `COOP_ALLOW_CASE_EXPOSED_SECRETS=1` to start anyway. Linux disks, which
  keep letter case, are not affected.

- **Fork merges and reviews check every spelling of a file.** A Mac's disk ignores letter case, so
  a commit that adds `.GITHOOKS/pre-commit`, `.AGENT/compose.yml` or `.GITATTRIBUTES` puts a file
  where Git, your editor or Docker runs it as the lower-case one. `coop fork merge`, session reviews
  and the loop's check for changed gate files looked only at the exact spelling, so such a change
  went through without the usual warning. They now treat every spelling of a host-run file, a gate
  file, or a name a `.coopignore` hides as that file, on every disk.

- **A box can no longer point its task tools at another project's tasks mid-call.** The task tools a
  box calls run on your machine. Each one checked that the queue's folders were real, then found
  them by name again, so a box that swapped `.agent` or a state folder for a link at the right
  moment could have a call list or change another project's tasks. Each call now holds the folders
  it checked and does all its reads and writes through them. A folder a box swaps for a FIFO no
  longer makes a call hang.

- **Task commands no longer follow links a box planted in the task queue.** `coop tasks block`
  wrote its `decision.md` template through a link a box could leave there, which could create a file
  anywhere you can write. Task moves, cleanups and deletions found state folders by name, so a box
  that swapped one for a link could send them to another folder. They now refuse such links and work
  through the queue's own folders.

- **A `.COOPIGNORE` on a Mac is read-only in boxes too.** On a case-insensitive Mac disk, Coop reads
  a folder's `.COOPIGNORE`, or the name in any other mix of cases, as its `.coopignore`, but it
  mounted only the exact lower-case name read-only. A box could edit such a file and change what
  the next launch hides. Every file Coop reads as a folder's rules is now read-only in boxes and
  service containers, and `coop fork merge` and session reviews flag a change to one as they do for
  `.coopignore`.

- **A loop attempt that fails is checked for forged task commits too.** `coop loop` refuses a
  completion whose commits carry another task's `Coop-Task` trailer or rewrite another task's
  commit, but it checked only the attempt that completed its task. A box could make such a commit
  in an attempt that then failed, and the retry started above it and completed cleanly. Every
  attempt's commits are now checked when it ends; such a commit stops the run with "Task completion
  rejected" and puts the task back in progress.

- **An agent's "Internal error" now says what failed.** When an agent's adapter hit an exception it
  did not expect, it answered with the bare words "Internal error" and put the exception's own
  message beside them. Coop kept the two words and dropped the message, so a turn that failed that
  way was recorded as `ACP request was rejected: Internal error` and nothing else. A worker failed
  ten turns that way in 40 minutes, and nothing on record said why. The turn's error now carries
  the adapter's message after those words, as one bounded line.

- **`coop doctor` no longer uses your git config for its test project.** `coop doctor` builds a
  throwaway project, commits it and clones it with git. With commit signing turned on in your git
  config, that commit was signed with your key, or failed where gpg was missing so doctor reported
  a problem that was not there. Your global git hooks ran in it too, and a failing one failed the
  check. Its git commands now run without your git config or git environment variables, as
  Coop's other throwaway repositories already do.

- **A preset folder whose name holds a control character is no longer a preset.** An agent in a
  box can create folders under `.agent/presets`, and `coop presets` printed a preset's folder name
  as it was, so an escape sequence in it reached your terminal. Such a name is now refused like
  any other unusable preset name, listed as a preset that could not load, with the name shown
  escaped, and every name `coop presets` lists is escaped.

- **Coop shows invisible characters in names an agent chose.** Where Coop escapes a name an agent
  in a box could have chosen, such as a file, folder or service name, it shows the control
  characters in it as codes, such as `\u001B`. Invisible characters, such as a zero-width space, a
  byte-order mark, a soft hyphen or a variation selector after a plain letter, and the Unicode line
  and paragraph separators, were printed as they were, so a folder named `w\u200Beb` looked exactly
  like `web`. Now Coop shows them as codes too. An emoji joined from several, such as a family,
  shows its parts with `\u200D` between them.

- **Task titles an agent wrote can no longer hide characters or turn a row around.** An agent in a
  box can write a task's title and its decision. Coop dropped control characters such as an escape
  from them before showing them, but kept the others that act on a terminal or show as nothing:
  the controls above the ASCII range, a right-to-left override that reverses the text after it,
  the Unicode line and paragraph separators, and invisible characters such as a zero-width space.
  Now it drops those too. When Coop lists several commits that claim one task, their authors show
  the same characters as `?`, and a filtered run refuses a remote MCP server whose name holds one,
  as it already refused one holding an escape.

- **Coop no longer writes fork records through a link an agent put in their place.** Coop previously kept
  each fork's records in `<project>-forks/.coop`. An agent that could write the forks folder could
  replace `.coop` with a link while Coop was writing, and the record went where the link pointed.
  Every record there is now written through the real folder, and a link in its place is refused.

- **`coop fork rm` and `--fresh` keep work a fork's services wrote while stopping.** Coop checked a
  fork for uncommitted work, then stopped its services and deleted it. A service that could write
  to the fork kept writing until it stopped, and a service that failed to stop was ignored, so that
  work was deleted. Coop now checks the fork again once its services have stopped, and keeps it
  when they did not stop cleanly or when new work appeared; `--force` still deletes it.

- **A stuck git command no longer hangs Coop forever.** Coop runs git on repositories an agent can
  write, and a FIFO put in a repository's `.git` makes git wait forever. Coop now stops any git
  command that runs longer than 15 minutes and says which repository it stalled in. Commands you
  interact with, such as a pager or a signing prompt, are not stopped.

- **Leftover containers of finished remote sessions are cleaned up.** A session run's credential
  helper (`coop-native-*`) could outlive the run, and since the run's workspace was gone, no cleanup
  ever reached it. Coop's sweep now removes a session run's leftover containers from any project,
  when the Coop that started the run on this computer is provably gone.

- **A FIFO put in the forks folder no longer freezes `coop fork` commands.** An agent can write the
  folder that holds a project's forks, and a FIFO or link put where `.coop` or the forks folder
  belongs made `coop fork ls`, `stop` and `merge` wait forever, or read another folder. Coop now
  opens those folders without waiting and refuses a link, so the command stops with an error.

- **A fork worker started in a container is no longer judged dead by the host.** On Linux, Coop
  identified a process by its pid and start time, and a pid means something only in the PID
  namespace it was read in. So a Coop on the host reading a record that a Coop in a container wrote
  (they share the project's fork folder), or the reverse, saw a live worker as gone and could stop
  treating it as running. Coop now records the namespace with each process, and a record from
  another one is refused with "started on another container or host", as a record from another
  operating system already was. Records written by earlier versions are read as before.

- **A network run started on another computer is left to that computer.** A filtered run's record
  named its supervising Coop process by pid only, so a Coop on another computer or in a container
  that shares the same state folder read that pid as gone and could seal the run as lost while it
  was still finishing. Each run now records which host started it, and cleanup skips a run from
  another host and says so.

- **A fork loop whose agent is not signed in stops before it makes the fork.** `coop fork <name>
  --loop` checked its own agent's sign-in only after cloning the fork, and with `-d` the error
  showed only in the fork's log. It now stops with the sign-in message before anything is made,
  and with `-d` prints it in your terminal.

- **A fork that changes a `.coopignore` needs `--force` to merge.** A `.coopignore` decides what
  every later box is shown, and a fork could edit one to drop a rule and merge without a word,
  after which the next boxes saw the files that rule hid. `coop fork merge` now names any
  `.coopignore` a fork adds, edits, removes or renames and waits for `--force`, and the session
  review lists the same.

- **`coop fork merge` no longer merges a fork it could not check.** Before merging, Coop checks
  the fork's changes for secrets, hooks and other risky files, and a git error while reading the
  fork read as "nothing found", so the merge went ahead. A fork's agent can cause that error, for
  example with a history unrelated to the project's. The merge now stops and says the fork could
  not be checked, unless you pass `--force`, and `coop fork review` shows the same finding.

- **A subproject folder with an odd name no longer breaks project.yaml.** `coop init` wrote each
  subproject's folder name into `.agent/project.yaml` as it was, so a name holding a colon and a
  space, a `#`, a quote or a control character made the file read a different value, or not load
  at all, for every later command. Such a name is now written in quotes and reads back exactly;
  one that cannot, such as a name that is not UTF-8, is refused with the name shown.

- **`coop tasks block` no longer asks for a decision that is already written.** Blocking a task
  whose decision.md an agent had already filled in still said to write the question, options and
  recommendation, and blocking a task that was already blocked said "Blocked task" as if it had
  moved. The first now only names the file, and the second says the task is already blocked and
  changes nothing.

- **Lock files of deleted projects are cleaned up.** Every box launch keeps a small lock file for
  its project's folder in `~/.local/state/coop/executions/v1/service-locks`, and none was ever
  removed, so every temporary project, such as the one each `coop doctor` run makes, left one
  behind: one Mac held 62,230. Each lock now records its project, and Coop's daily cleanup removes
  up to 10,000 a day whose project is gone, never one in use.

- **Coop no longer makes your home folder a project.** Outside a Git repository Coop used the
  current folder as the project, so `coop init` or `coop shell` run from your home folder set it
  up or mounted it read-write into a box, and so did a folder reached through a link that leads
  there. Such a folder is now refused, as a repository at your home folder already was. `coop login`
  and `coop doctor` need no project, so they now run from any folder, including a home folder that
  is a Git repository: sign-in mounts no folder of yours, and doctor checks the shared image and
  says it looked for no project's abandoned boxes.

- **A blocked task's decision now says why it is blocked.** `coop tasks block` takes `--why`,
  what happened and why the task cannot go on, and the agent's block tool asks for the same. It is
  written under the task it blocks, and the question becomes the decision's heading, so
  `coop tasks decisions` lists the question itself instead of the task's title. A decision request
  now needs a question on one line, why, at least one option and a recommendation. The empty
  decision.md that `coop tasks block` writes has a place for why, too.

- **A task a fork proposes can no longer be written outside the queue.** When `coop fork merge`
  imported a task a fork's agent proposed, it wrote the task's files and moved its folder into the
  queue by path. A box working in the same project can write the queue, and a folder it swapped
  for a link made the import write where the link pointed. The import now writes and moves
  through the queue's folders themselves and fails on a link, as `coop tasks add` already did.

- **An error Coop prints no longer passes terminal codes through.** When a command failed with an
  error Coop does not draw as its own block, the error was printed as it was, and it can quote
  text a box wrote: a project.yaml key or value, a file name, git's output. An escape sequence in
  that text reached your terminal, and a line break in a key or file name started a line of its
  own. Such characters now show as their codes, while the line breaks an error puts there itself
  stay.

- **`coop loop` exits 1 when the work it leaves is not finished.** A loop that stopped because
  another agent holds the rest of the queue exited 0, the code for a queue that passed review,
  though that work was not done. When the final review hit its round limit and Coop could not
  move the reopened tasks to blocked, the loop exited 3, the code for a run that stopped for your
  decision, though nothing was blocked. Both now exit 1, as `coop help loop` says for work that
  remains.

- **`coop loop` exits 1, not 190 or 191, when an agent keeps leaving background work running.**
  After an agent ended three times while work it had started in the background was still running,
  `coop loop` stopped and exited 190 or 191, a status from inside the box that `coop help loop`
  does not list. It now exits 1, like its other stops that leave a task in progress, and
  `coop eval` no longer reports such a loop trial as a loop that could not start.

- **`coop loop` stops when it cannot read which files a task changed.** The loop lists the files
  each completed task changed to see whether it edited the project's checks: the Makefile, CI,
  hooks, Coop's own config or a `gate_sources:` path. When Git could not list them, for example
  because the agent deleted an object or damaged a ref in the repository, Coop took that as "no
  checks changed", skipped the protected audit and went on to the next task. Now it stops with
  "Could not list the files this task changed" and the Git error. Continuing with the command it
  prints reviews that task before any other work, and the final review stops instead of running
  without the changes.

- **Coop's home-folder checks also see your home folder through a second mount.** macOS reaches
  your home folder as `/System/Volumes/Data/Users/<you>` as well as `/Users/<you>`, also when it
  is on another disk, and a Linux bind mount, such as `/data/home` mounted at `/home`, reaches it
  under a second folder too. Coop refuses a `COOP_REPO` link to your home folder or above, and a
  Git search that climbs there, but did not count the folders above that second path, such as
  `/System/Volumes/Data`, `/System` or `/data`; now it does.

- **`coop init` now escapes control characters in the names a box chose.** An agent in a box can
  name the task queue folders `coop init` registers and your project's own Dockerfile and Compose
  file, and can set the `box.dockerfile`, `box.compose` and `core.hooksPath` values it quotes. Any
  of them can hold terminal control characters that repaint the output with a fake line, hide text
  or, on some terminals, write to the clipboard. `coop init` and `coop init --services` now show
  those characters escaped, as `\u001B` for example, and so does the warning about network access
  Coop could not check, which can quote `.agent/project.yaml` or the Compose file.

- **A fork's submodule filters no longer run on the host during cleanup.** After landing a fork,
  Git could read a populated submodule's box-written configuration while checking for leftover
  work. Coop now checks each child through its own trusted Git view and prevents recursive
  submodule commands across host workspace operations. Dirty or untracked child work still
  keeps the workspace, including during `fork rm` and `fork --fresh`; changed submodule commits
  still appear in reviews. Release tag verification also ignores checkout transport settings and
  takes its remote URL from the release workflow.

- **A `.agent/loop.yaml` or preset that does not load now exits 1 instead of 2.** `coop loop`,
  `coop acp`, `coop fork`, `coop <preset>`, `coop presets <name>` and `coop help <name>` exited 2,
  the code for a mistyped command, when the loop's settings file or a preset's `preset.yaml` did
  not load. They now exit 1, the code for a command that could not do its job, as a `coop.conf` or
  `.agent/project.yaml` that does not parse already does. Naming a preset that does not exist still
  exits 2. `coop eval` now refuses a loop recipe that does not parse before it starts any trial,
  instead of scoring each trial's failed start. `coop help loop` lists the exit codes as they are.

- **`coop eval` no longer grades a loop trial whose loop never started.** A loop that stops before
  its first box, for example because the image is missing or the account is not signed in, exits 1
  just like a loop that ran and left work. `coop eval` could grade such a trial against the
  configuration, and otherwise said the agent had changed nothing. The loop now records when its
  first box starts, somewhere the agent under test cannot reach, and a trial without that record is
  an error that says the loop exited without launching a box, followed by the loop's own message. A
  loop that ran and left work is still graded.

- **A large companion repository is ready in half a minute, not five.** Coop copied each companion
  repository a session reads into a new Git repository the way a clone over the network does: Git
  searched its large files for deltas again and checked every object once more. A 6 GB repository
  took five of the six minutes a Work session waited before its agent started. Coop now writes the
  pinned commit's history straight from the worker's copy, as it is stored: the same repository
  takes about half a minute. Only that commit's history is copied; other branches and objects no
  commit reaches stay behind. Submodules of a session's repositories are copied the same way.

- **Coop records what each prompt it sends carried.** A controller showing its own prompt showed
  only part of what the model got: Coop's output contract, its correction messages and the
  output-folder note were not recorded anywhere. Each send now leaves a `prompt.sent` session event
  with Coop's text as sent, the caller's prompt and output schema by digest, and the digest of the
  whole text, so a controller can rebuild the text and check it. Workers forward the event to their
  controller; a part that looks like it holds a secret goes as its digest and size only.

- **A session with many companion repositories starts sooner.** Coop prepared a session's
  companion repositories one after another, so a Work session with sixteen of them waited about six
  minutes before its agent started. Now it prepares up to four at once. A failure still stops the
  others and names the repository that failed.

- **A fork loop whose `--peer` agent is not signed in no longer clones the fork first.**
  `coop fork <name> --loop --peer <agent>` checked the peer's login only after it had cloned the
  fork, so a missing login cost a full clone and left the new fork behind. With `--fresh` it asked
  to recreate the fork and, once you agreed, recreated it before refusing. Coop now checks each
  peer's login first, so a refused peer leaves your forks as they were.

- **Coop no longer follows a link in `COOP_REPO` to your home folder.** When `COOP_REPO` is a
  folder inside a project, such as a worktree kept in it, an agent in a box working in that
  project could replace the `COOP_REPO` folder with a link to your home folder. The next box then
  got your whole home folder, apart from the files Coop hides. Coop now refuses a `COOP_REPO` that
  a link takes to your home folder or a folder above it, and names the folder the link reached.
  Setting `COOP_REPO` to your home folder itself still works. A box that can write the folder
  holding `COOP_REPO` can still replace it with a link to another folder, such as `~/.config`,
  which the next box gets read-write, or swap it just after Coop checks it. Keep `COOP_REPO` out
  of folders a box can write.

- **`coop init` no longer freezes on a named pipe a box leaves in the project.** `coop init` reads
  `.tool-versions`, Coop's `prepare-commit-msg` hook and every project folder while it looks for
  subprojects, and `coop help` reads the Compose file for its service list. An agent in a box could
  leave a named pipe at any of them, and the command waited forever. Now none of them waits:
  `coop init` refuses a `.tool-versions` that is not a regular file of at most 1 MiB and names it,
  `coop help` leaves the service list out, and the subproject search skips the folder. A
  `.tool-versions` or Compose file that links to another file in the project still works. The
  files `coop init` edits in place, `.agent/project.yaml`, the Compose file and `.gitignore`, are
  refused over 1 MiB too, so a box cannot make it read a huge file into memory.

  `.tool-versions` and Coop's `prepare-commit-msg` hook, and `coop help` reads the Compose file for
  its service list. An agent in a box could leave a named pipe at any of them, and the command
  waited forever. Now none of them waits: `coop init` refuses a `.tool-versions` that is not a
  regular file of at most 1 MiB and names it, and `coop help` leaves the service list out. A
  `.tool-versions` or Compose file that links to another file in the project still works. `coop
  init`'s search for subprojects, and for the project's own Dockerfile and Compose file, also no
  longer follows a link a box swaps in for a folder: the subproject search stops and names that
  folder, a subproject's `.agent` must be a real folder, and the Docker search skips it.

- **Coop's own search for a project's `.git` no longer ends in your home folder.** Before running
  Git in a project or fork, Coop looks for the nearest `.git`, starting in that folder and moving
  up. If an agent in a box deleted the project's own `.git` while your home folder, or a folder
  above it, is a Git repository, the search ended there, and a loop's commits, signing and reviews,
  `coop fork merge` and session clones could read and write that repository. Coop now stops with an
  error that names it. Before updating a branch or `HEAD`, where Git searches for the `.git`
  itself, Coop also stops when the folder's `.git` is one Git cannot use, such as one the agent
  emptied, because Git would pass over it and climb on. Choosing the project already refused such
  a repository, and `COOP_REPO` can still name your home folder.

- **Coop no longer treats a process recorded on another operating system as stopped.** A Linux
  container that shares a project, or Coop's state folder, with macOS leaves records that name its
  own processes: a fork's background loop, a task claim, a filtered run. Coop checked such a pid on
  its own system, found it missing or taken by another process, and treated that process as
  stopped: `coop fork stop` removed the fork's boxes and its record while the loop could still be
  running, `coop loop --preflight` released the claim, and network cleanup removed the run's
  containers and volumes. The same happened the other way round. Coop now keeps these records:
  `coop fork stop` says which system started the loop and to stop it there, or which file to
  remove once that system is gone. `coop fork ls` and `coop tasks watch` show the fork as
  "background loop started on Linux", not as needing cleanup: in their `--json`, `cleanup_pending`
  is false and `detached_system` names the system, present only then, and `coop fork ls --json`
  gives the state `elsewhere`. `coop tasks ls` shows a claim's pid as "PID 4242 on Linux".

- **Breaking: read-only and bare runs are removed.** `--readonly` and `--bare` no longer run
  anything. `coop <agent>`, `coop <preset>`, `coop run`, `coop shell`, `coop acp` and
  `coop fork <name> acp` refuse them as unknown options and say what to do instead: every box is
  writable, a read-only second opinion is `--peer <target>`, isolation is a fork
  (`coop fork <name> <target>`), and `--bare` has no replacement. Claude Code's own `--bare` still
  works after `--`, in a normal writable box. A session job asking for `mode: "readonly"` or
  `"bare"` is refused with `invalid_request`, which says what to send instead: `mode: "normal"`,
  with `repository_read_only: true` for a job that must not change its repository. Those jobs work
  as before. A session created in a removed mode stays readable but can't run again; close and
  discard it.

- **A `.coopignore` Coop cannot read now stops the box instead of hiding nothing.** When a
  `.coopignore` in your project was a link, a folder, a named pipe, a file over 1 MiB or one Coop
  had no permission to read, Coop dropped its rules, so the files it named were visible in the box.
  Now starting or building a box refuses and names that `.coopignore` and why, and so do
  `coop up`, `coop check-secrets`, `coop init` and a preset stored under it; `coop loop` stops at
  the first launch that meets one instead of retrying it. `coop fork merge` asks for `--force` and
  session reviews report it. Both still name every file under it that your other `.coopignore`
  rules hide, or that its name or a folder above it marks as a secret, such as `.env` or anything
  in `secrets/` or `.aws/`.

- **`coop init` no longer freezes when a box swaps the folder of a file it edits.**
  `coop init --services` and the registration of new task queues in `.agent/project.yaml` edit a
  file in place. An agent in a box could swap that file's folder for a named pipe just as
  `coop init` opened it, and `coop init` waited forever. Now it stops at once and names the folder.

- **A missing sign-in, or a preset a loop cannot run, now exits 1 instead of 2.** `coop acp --peer`
  and a fork loop with `--peer` exited 2 when their own agent had no account to run, though
  `coop loop` exits 1 for the same problem. Any run exited 2 when a `--peer` agent was not signed
  in, and `coop loop` and fork loops exited 2 when an agent in `.agent/loop.yaml` could not host a
  native role of the loop's preset. Exit 2 is for a mistyped command, and these were typed
  correctly, so they now exit 1 with the same messages. A `--peer` value Coop cannot take, such as
  one that names an account, still exits 2. Coop now names it before checking any account, wherever
  it sits among the peers, so a fork loop no longer creates the fork first.

- **A box can no longer make Coop change files outside a fork's state folder through its lock, log or
  loop record.** Coop previously kept each
  fork's lock, log and loop record in `<project>-forks/.coop`. A box started in a folder that
  contains it, such as a parent folder of the project, could put a link at a fork's lock, and Coop
  created the file the link pointed to or made it readable only by you. The box could also swap
  `.coop`, or the forks folder, for a link just after Coop checked it, and Coop then emptied,
  replaced, deleted or changed the permissions of files in the folder the link pointed to. Coop now
  opens the forks folder and `.coop` without following a link, and creates, renames and removes
  these files only inside the folder it opened. It refuses a link, a named pipe or anything else
  that is not an ordinary file at a lock or a log, and a background start and `coop fork stop` say
  what they found and how to remove it.

- **A session whose box image is missing says so even when it fails fast.** When the model process
  of a session exited before Coop sent it anything, the turn failed with "ACP frame could not be
  written" instead of the advice to run `coop build`. Coop now reports such a failure the same way
  as one it notices while reading, with the same safe diagnostic.

- **A filtered box can no longer send names out through Docker's own name server.** When a
  filtered run has Compose services, Docker answers names inside the box's network at 127.0.0.11.
  Coop sent the box's lookups on the usual port to its own guard, but Docker also listens there on
  other ports and passed a name it did not know on to your Docker engine's resolver. On OrbStack,
  and on Linux hosts whose resolver runs on the machine itself, it did so from outside the box's
  network: the box never saw an answer, but the name left your computer, so an agent could carry
  data out in the names it looked up. A filtered box can no longer reach 127.0.0.11, so its only
  name server is Coop's guard. With Docker Engine 26 or later, the Compose services were not
  affected: on their network Docker answers only their own names.

- **A box can no longer freeze fork commands through a fork's state files.** Coop previously kept each
  fork's loop record and log in `<project>-forks/.coop`. A box started in a folder that contains
  it, such as a parent folder of the project, could put a named pipe there, which froze
  `coop fork ls`, `coop fork stop`, `coop fork logs`, `coop tasks watch` and `coop prompt`, or a
  link to an endless device, which they read until memory ran out. Now Coop opens these files
  without following a link or waiting on a pipe, reads only ordinary files, refuses a loop record
  far larger than any it writes, and prints a very long log line in pieces. Anything else is
  refused at once, and Coop says what it found: `coop fork ls` warns about that fork,
  `coop fork stop` says how to clear it, `coop fork logs` says how to remove it, and the other
  forks keep working.

- **A `.coopignore` now covers repositories inside its folder.** An agent in a box could make any
  folder of your project a repository of its own by creating a `.git` in it. A Coop command run
  from inside that folder then took it for the project and read only the `.coopignore` files in
  it, so a file your project's `.coopignore` hides there, `sub/secret.yml` say, was visible in the
  next box. Coop now also applies the `.coopignore` of every folder above the project, up to but
  not including your home folder (for a project outside your home folder, up to the folder just
  below `/`). Starting Coop inside a submodule or a worktree kept in your project now also applies
  your project's rules. A `.coopignore` in a folder above your projects, such as
  `~/Projects/.coopignore`, now applies to each of them: boxes no longer see what it hides, `coop
  fork merge` refuses a fork that changes such a file unless you pass `--force`, and an isolated
  fork cannot publish one at all. One of these Coop cannot read stops the box, as one inside the
  project does. `~/.coopignore` does not apply to the projects below it, and a `.coopignore` in a
  folder another user owns, such as `/tmp`, is ignored.

- **The task tools in a box refuse a task queue reached through a link.** In `coop loop` and
  `coop fork`, the agent manages its tasks through task tools that Coop runs outside the box. Coop
  found each task queue by its path, so an agent could replace a folder on that path with a link to
  another project: `.agent`, a subproject folder, a fork's task folder, or a queue's `00_todo` or
  `xx_backlog` folder. The tools then listed and read that project's tasks, changed them, and added
  tasks or proposals to it. The tools now refuse a queue, or a state folder, reached through a link.
  This also refuses a setup that used to work: if a subproject folder or a task queue folder is a
  link, `coop loop` now names the queue and stops at startup. Replace the link with the real folder,
  or point `project.yaml` (or `--tasks`) at the real folder. `coop tasks add` and `coop backlog add`
  refuse a state folder that is a link. They, and a fork loop adding a task its agent discovered,
  also refuse a queue `README.md` that is a symbolic link: replace the link with a copy of the file,
  or delete it to use the built-in template.

- **A filtered run killed as it finished no longer shows `final record missing` forever.** If the
  `coop` running a filtered box was killed after it removed the run's containers, volumes and files
  but before it wrote the run's final record, nothing wrote that record later: Coop finished only
  runs still waiting for cleanup. `coop net runs` kept the run marked `final record missing`, and
  Coop never removed its record. The next filtered launch, or loop, fork or build start, now writes
  the record as it does for other interrupted runs. `coop net recover`, or `coop net inspect` of that
  run, writes it at once, even when Docker is not running.

- **Coop no longer removes boxes that another computer is running.** Coop removes a box once the
  Coop process that started it is gone. When two computers, or a computer and a dev container, used
  one Docker with the project at the same path, neither could see the other's Coop processes and
  took them for gone, so the next `coop loop`, `coop fork` or `coop build` on one removed the boxes
  the other was running. Each box, and each loop's or editor session's services, now records which
  computer or container started it, and Coop removes only its own. Coop keeps a random id for the
  computer in `~/.local/state/coop/host-id.json`. Update Coop on every computer and dev container
  that uses the same Docker: a box that an older Coop starts does not record where it runs, so
  another computer's Coop can still remove it. A Coop running inside a container leaves such boxes
  alone, since it cannot tell whose they are. When a container that runs Coop restarts, what its
  crashed runs left before the restart now counts as another container's, so Coop no longer removes
  it on its own. `coop doctor` now lists the boxes and services that another computer or container
  started for the project, with the commands to remove them once that Coop is gone, and says how to
  fix the id file when Coop cannot read it.

- **A paused final review finds each task's commit by its `Coop-Task` line.** A loop stopped before
  its final review remembered the commit IDs of the tasks still waiting for it, so any rewrite Coop
  had not recorded itself, such as signing the commits yourself or amending one, stopped the next
  loop with a history-changed error. Now the review looks for each task's commit after the commit
  its run started from, and stops, naming the task, when that commit is missing or appears twice.
  A task another session committed before the loop started and completes during it is still
  reviewed, at its one commit in the branch. A task whose commits change after its review passed
  is reviewed again. Review prompts now tell agents to find a task's commits by that line rather
  than by a commit ID from its notes, which signing makes stale. `coop loop --review-task <id>` on
  a task that already passed final review now reviews it again instead of refusing.

- **Coop no longer lets a box's Git settings choose the project folder.** Coop asked Git where your
  repository starts, and Git follows a setting in `.git/config` that an agent in a box can change. A
  box could point it at another folder, such as your home folder, and the next Coop command used that
  folder: `coop init` set it up, a launch mounted it into a box, and `coop net` approved or forgot
  rules for it. Coop now takes the nearest folder that holds `.git`, never one another user owns, and
  no longer climbs to a repository at your home folder or above it. If your home folder is a Git
  repository, run Coop in a project folder with its own repository (`git init` there), or set
  `COOP_REPO`.

- **Coop's own reads of a repository's Git files no longer freeze on a named pipe.** Before each Git
  command in your repository, Coop reads a few of its Git files itself, such as `HEAD`,
  `.git/config`, `commondir` and a linked worktree's `.git` file, and its integrity checks copy the
  refs. An agent in a box can replace any of them. A named pipe there could freeze every Git command
  Coop ran, in any repository, and so could one at `.git/HEAD` in the folder you run Coop from; a
  link to an endless device made Coop read without end. Now Coop stops with an error, and a stall in
  one repository never holds up another. Coop also refuses these files when they are far larger than
  Git writes them: over 64 KiB for `HEAD`, refs and the Git folder pointers, and over 4 MiB for
  `.git/config`. The private copies Coop takes for its integrity checks and isolated forks refuse a
  `packed-refs`, `shallow` or index file over 1 GiB; `git update-index --index-version 4` writes a
  smaller index. Coop now follows a linked worktree's `.git` file only when the repository it names
  records that worktree in return. If you moved a worktree by hand, run `git worktree repair` in it.

- **Secrets stay hidden when `COOP_REPO` names a link.** When `COOP_REPO` named a link to your
  project instead of the project folder, Coop mounted the project into the box without hiding
  anything: the agent could read `.env` files, keys and every file `.coopignore` lists. Coop now
  follows the link and uses the folder it points to, as it does when you run Coop inside that
  folder, unless the link leads to your home folder or a folder above it. It refuses to launch a box
  for a project folder that is still a link it could not follow. If your `COOP_REPO` is a link or
  passes through one, Coop now keeps your project's state under the folder's real path: agents work
  in that path, so conversations started under the old path are not offered to resume, and
  `serve.ports` publish on new localhost ports. If `COOP_REPO` itself is the link, merge or remove
  your forks with `coop fork merge` or `coop fork rm` before you update: they live in
  `<link>-forks`, where the new version no longer looks, so afterwards Coop cannot find them or
  return the tasks they took to the queue. If your project has a box Dockerfile, run `coop build`
  after updating: Coop now names its image after the folder, not the link.

- **`coop init` removes a partial file only where it wrote it.** When `coop init` could not finish
  writing a file, for example because the disk was full, it looked the file's path up again to
  remove what it had written. An agent in a box could swap a folder on that path for a link just
  then, so the removal could take a file with the same name in another folder of your repository,
  such as one `.coopignore` hides from agents. Now the removal goes through the folder the file was
  written in. Swapping that folder for a named pipe while `coop init` creates a file now stops it
  with an error instead of freezing it.

- **`coop init` replaces an agent's skills link only in that agent's folder.** `coop init` points
  `.claude/skills`, `.codex/skills` and `.gemini/skills` at the project's shared skills and replaces
  a broken link it finds there. It looked the link's path up again to remove the old link, so an
  agent in a box could swap `.claude` for a link to another folder just then, and `coop init` could
  delete a file, link or empty folder named `skills` in that folder, such as `~/.claude/skills` or
  one `.coopignore` hides from agents. Now the check, the removal and the new link all go through the
  folder `coop init` checked. A link it cannot create is now reported like a file it cannot create:
  "Could not create .claude/skills: permission denied."

- **`coop models` no longer leaves your project's services running.** Coop lists an editor agent's
  models from a short-lived box, and that box also started the project's Compose services, which kept
  running after it until a later `coop loop`, `coop fork` or `coop build`. A model refresh now starts
  no services, and one under filtered networking, whose approved rules start the services they name,
  removes them when it ends.

- **An editor session removes its own services when it ends.** A `coop acp` editor session runs its
  own copy of the project's Compose services, and it left them running after it ended, along with
  the copy from before each reload, until a later `coop loop`, `coop fork` or `coop build` removed
  them. Now the session removes its services, their data volumes and network when it ends, and a
  reload removes the copy it is done with, once none of the session's boxes is left running.

- **Codex no longer copies itself into every project's home.** Unless you set an effort level or
  an API key, interactive Codex started a background server in the box. The first time, it copied
  the whole Codex install, 382 MB, into the project's Codex home, and it ran an updater that, five
  minutes in, could download and run Codex's installer and restart the server on the newest Codex,
  a version Coop has not tested. A box stops with its session, so the server never helped. Codex
  now runs without it, as it already did in `coop loop`: new homes stay small, Codex no longer
  downloads or runs its installer on its own, and sessions with an effort level or an API key no
  longer open with "Running without the shared background server". To get the space back, delete
  `~/.config/coop/agents/codex/native-homes/<name>/<repository-key>/home/packages` while no Codex
  box runs.

- **An accounts folder Coop cannot read no longer looks like a missing account.** When Coop could
  not list an agent's accounts, such as a folder without read permission, a command that named one
  (`coop claude@work`, `coop acp`, `coop fork`, `coop eval` or `coop credentials`) said the account
  did not exist and suggested `coop login`, which cannot fix that. `coop loop`, fork loops and
  `coop acp --peer` suggested it too when they found no account to run, including for the loop's
  review agents. `coop credentials` showed fewer accounts, offered a sign-in to an agent that had
  some, or called its default account missing. Now each of these says Coop could not list every
  account and names the folder and the reason. Launches, `coop acp`, `coop fork` and
  `coop credentials` then exit 1 instead of 2, and `coop eval` and `coop loop` already exited 1.
  When a review agent has no account it can run, a loop now exits 1 too, instead of 2, as it does
  for its own agent. A loop with an account it can run still runs on it, and an account that does
  not exist keeps its sign-in advice when Coop can read the folder. `coop acp`, `coop fork` and
  `coop eval` also refuse an account that does not exist with the same message as other commands.

- **Coop cleans up the helper containers and old images it left behind.** When a run was killed,
  its credential broker container stayed on the host, stopped, and Coop removed it only together
  with a box from the same run, which was usually gone already. An interrupted check of a filtered
  box image left its container behind too. Both kept old images in use, so Docker could not reclaim
  them (3.9 GB on one Mac). Now the next `coop loop`, `coop fork` or `coop build` in that repository
  removes a broker once the Coop process that started it is gone, and each image check first removes
  checks left over for more than an hour. When `coop update` rebuilds Coop's base image, or `coop
  build` rebuilds a project's filtered image, under the same name, Coop removes the image it replaced
  if no container, running or stopped, still uses it. Images left behind this way before this
  release stay until you run `docker image prune`.

- **`coop init` no longer edits a file hidden from the box.** An agent in a box can set
  `box.compose`, so it could point `coop init --services` at a file hidden from it, such as
  `config/database.yml`, and read the copy Coop writes beside a file before renaming it into place.
  Now `coop init` stops and names the file when the box cannot see the Compose file,
  `.agent/project.yaml` or `.gitignore`, including through a link or another spelling of its name,
  and leaves that file untouched. A `.gitignore` it cannot edit now stops `coop init` before it
  writes anything. Point `box.compose` at a file the box can see, or stop hiding the file in
  `.coopignore`. `coop init` also stops, and names the `.coopignore`, when a `.coopignore` on the
  way to one of these files is a link, a folder, unreadable or over 1 MiB.

- **A running box keeps working when a sign-in renewal fails for a few minutes.** Coop renewed an
  agent's sign-in during a run only two minutes before its access expired. When the provider did not
  answer, answered with a server error or a rate limit, or another Coop command was using the
  account, the box lost access to the provider until it restarted. Now Coop starts renewing ten
  minutes before the access expires, so a box rides out a provider outage of up to about nine
  minutes. When a renewal fails that way, the box keeps the access it has, and Coop tries again, at
  most a minute apart, while that access lasts. Boxes that share an account take turns, so the
  provider is asked once per try rather than once per box. The box still loses access when the
  provider refuses the saved sign-in, when you sign in again or remove the account, when its access
  expires before a renewal gets through, or when another command keeps the account busy for more
  than about two minutes.

- **The daily cleanup no longer removes files that boxes on another Docker daemon use.** It asks
  Docker which files boxes use, but only the current daemon answers. After `docker context use`, or
  with `DOCKER_HOST` pointing elsewhere, boxes still running on the first daemon looked unused, and
  the cleanup removed their run files once they were an hour old. Each run now notes which daemon
  its box started on, and the cleanup removes a run's files only when that daemon says no box uses
  them. Some run folders are therefore never cleaned up, and they can hold credentials. With Docker
  reached over TCP or SSH, the cleanup now keeps every run's folder; earlier versions cleaned them
  up. It also keeps folders from earlier versions, which name no daemon; the folder of a run killed
  before Coop checked that Docker was running, or whose Docker did not answer just before its box
  started; and folders of a Docker engine you reset or stopped using (resetting Docker Desktop or
  OrbStack gives the engine a new identity). The cleanup runs once a day and checks only the engine
  that is current when the day's first box starts, so a second engine that is never current then
  keeps its folders too. While no Coop is running, you can delete the `coop-run-*` folders in
  `~/.config/coop/runfiles` yourself. Box files that versions before 10.1.2 left in the temp folder
  stay too.

- **An interrupted credential renewal no longer locks the account.** When a renewal of an agent's
  sign-in was cut short by Ctrl-C, a lost connection or a provider error, Coop refused that account
  until `coop login`. Now it finishes the renewal from the provider's answer when it got one, and
  otherwise tries the renewal again. Only an answer that refuses the saved sign-in, or one Coop kept
  but cannot use, asks for `coop login`. An account or agent home whose first setup was interrupted
  is set up again instead of asking you to restore a backup.

- **`coop init` no longer edits a `.gitignore` link.** An agent in a box can change files in your
  repository, so it could replace `.gitignore` with a link to a file such as `~/.zshrc`, and the
  next `coop init` added Coop's ignore lines to that file. Now `coop init` stops and says so when
  `.gitignore` is a link or anything else that is not a regular file, and leaves both the link and
  the file it points to unchanged. Replace the link with a regular file, then run `coop init` again.

- **An interrupted first launch no longer leaves an agent home refusing every launch.** Coop wrote
  an account's sign-in markers into its agent home before noting that it had, so a launch cut short
  in between made every later launch refuse the home as holding unmanaged credentials. Coop now notes
  the setup first and finishes it at the next launch, and puts back a marker missing from the home.

- **`coop usage` says partial when it cannot list some history.** An account or history folder
  Coop could not list, such as one without read permission, dropped out of the totals without a
  word. Now that provider's usage says it is partial and names the folder it could not list, and
  when that hid accounts, `coop usage <provider>@<account>` says so instead of saying the account
  does not exist.

- **Coop removes the services killed loops and editor sessions leave behind.** A loop or editor
  session runs its own copy of the project's Compose services, and only a loop that ended cleanly
  removed them, so every killed loop and every editor session left its containers, data volumes and
  network behind (13 such projects on one Mac). Coop now records which of its processes owns them.
  Once that process is gone, the next `coop loop`, `coop fork` or `coop build` in that repository
  removes them, and `coop fork rm` does the same for the fork's own runs. Services started by older
  versions carry no owner; remove those with `docker compose -p <project> down -v`.

- **Docker-excluded source edits no longer block filtered editor sessions.** Project image builds
  and startup checks now honor the configured Dockerfile's `.dockerignore`, or the root file when
  there is no specific one. Excluded files are omitted from both the build and its fingerprint;
  Dockerfile, ignore rules and included build inputs still require an explicit rebuild when they
  change. Coop's own toolchain image excludes runtime source, so other tasks can keep editing while
  Zed connects. Run `coop build --egress filtered` once to prepare that narrower context.

- **Coop cleans up its git views of deleted repositories.** Coop keeps a small trusted view of each
  repository it runs git in, and never removed one, so every evaluation, session and temporary
  repository left its view behind (about 14,000 on one Mac, almost all for repositories long gone).
  The daily cleanup now removes the views of repositories that no longer exist, and keeps one that
  holds an unfinished rebase or merge; a view that is needed again is rebuilt.

- **Check a worker's session data before you upgrade it.** A new build can convert a worker's
  session data when it first opens it, and the build before it can't open converted data. Stop
  the worker and run `coop sessions check` with the new build: it says whether that build uses
  the data as it is (exit 0), will convert it (exit 3), or can't use it (exit 4), and it changes
  nothing. A build that can't open session data now names the data's schema and the schemas it
  supports. Old data stays convertible for one upgrade step; when a later release stops
  converting some, its notes say which build converts it first.

- **Agent starts no longer reread history from before v11.** Each start read and checksummed the
  transcripts left in the old account and editor folders to find any not yet imported, and
  `coop acp` did so for every provider. Coop now remembers when an import finished and skips that
  work while the old folders are unchanged, which it checks from file names, sizes and change times
  alone. New history in an old folder is still imported. On one install the check before a Codex
  start fell from about 0.46 s to 0.11 s, and before a Claude start from 0.34 s to 0.02 s.

- **Coop keeps finished network runs for 90 days.** Every filtered run left a record in Coop's state
  folder forever, and every filtered launch and loop start re-read all of them, so launches slowed
  down over time and, past 10,000 files, interrupted runs would have stopped being cleaned up. Coop
  now removes a finished run's record 90 days after the run ended, and keeps a run still waiting for
  cleanup until that cleanup is done. `coop net runs --all` shows the runs from the last 90 days.
  The copy of a launch's network rules goes too, once no kept run uses it and no launch has used it
  for 90 days, so an editor session that starts no box for that long may have to be started again.
  `coop net setup`, and a filtered launch that sets the host up first, test filtered networking with
  a short run, and each such check left a copy of its test rules for good (92 on one Mac). That copy
  now goes once the check's record does, including copies earlier versions made, because Coop wrote
  in each one that setup made it. Other copies made by earlier versions are kept.

- **Run `coop net setup` once after upgrading.** This release changes both images that filtered runs
  use, the gateway and the client image, so a network setup made by an earlier version no longer
  applies. Until you run it, a worker refuses filtered sessions, and the next filtered run in a
  terminal or an editor sets networking up on its own first, which can take several minutes. Worker
  sessions created before the upgrade keep their old setup, so start them again. A filtered project
  with its own `.agent/Dockerfile` also needs `coop build --egress filtered` once.

- **Box images are about 41 MB smaller.** They no longer include Staticcheck and govulncheck, which
  Coop built in for its own checks, or the `jv` JSON Schema validator, so a build also no longer
  pulls a Go image to compile them. If your project or its agents use one of these in the box,
  install it in your project's `.agent/Dockerfile`.

- **Network setup keeps working after Ubuntu updates.** Coop builds its network gateway image with
  nine Ubuntu packages at exact versions. Three of them (nftables and the libraries it uses) come
  from Ubuntu's updates archive, which keeps only the newest version, so the next nftables or
  iptables update would have broken the build, and `coop net setup` with it. The build now installs
  the same versions from a dated snapshot of the archive on `snapshot.ubuntu.com`, which never
  changes.

- **Fewer upgrades ask you to run `coop net setup` again.** The network gateway image changed
  whenever Coop updated any library it uses, and a changed gateway image needs a new network setup.
  The gateway now builds from only the libraries it needs itself, so a release that leaves those
  libraries alone keeps your network setup.

- **`coop tasks watch --json` no longer reports `starting` for forks.** A background fork loop
  counts as running from the moment `coop fork <name> -d` returns, so the field, which was true
  only while a start was in progress, is gone, and so is the board's `starting` state. An
  interrupted start no longer leaves a record behind for `coop fork stop` to clean up. If an
  interrupted start or a failed stop from Coop 11.3.0 or earlier left one, `coop fork` refuses it
  and prints how to clear it: stop any loop of that fork still running in this repository, remove
  the file, then run `coop fork stop <name>`.

- **`coop usage` removes cached records of deleted transcripts.** The usage cache kept a record for
  every transcript it ever read, so it grew as Claude deleted month-old transcripts and as accounts
  and history folders were removed. Now `coop usage` without a provider, once it has read all
  history, deletes the records it no longer needs. A one-provider check, an interrupted check or a
  check that could not list every history folder deletes nothing, and neither does a history folder
  Coop could only partly read. Coop removes only its own record files.

- **Signing keeps the IDs of signed and pushed commits.** Coop signs the commits agents make in a
  box after ordinary agent runs, after each loop cycle, at the end of a loop run, and with
  `coop sign`. Each pass used to rewrite every commit in its range, signed ones too, so a commit
  another agent made in the same checkout, or one you had already pushed, got a new ID, and a
  pushed branch then needed a force push. Signing now starts at the first unsigned commit, and the
  signed commits before it keep their IDs. It never rewrites a commit the branch's upstream already
  has: when the first unsigned commit is already pushed, Coop stops and says so, and `coop sign`
  then signs only the commits you have not pushed. When every commit is already signed, `coop sign`
  leaves them alone and says so. A signed merge below the commits to sign, such as one a mid-run
  `git pull` made, no longer stops signing.

- **The daily cleanup of what killed runs leave behind now finishes.** Coop marked the day's
  cleanup done before starting it, so a quick first command such as `coop tasks ls` cut it short
  and everything waited another day. A box that went away while the cleanup checked it also
  cancelled the whole pass. The cleanup now starts alongside commands that run boxes, such as
  `coop claude`, `coop acp` and `coop loop`, counts only once it has finished, and skips a box
  that is already gone. A pass that could not ask Docker which files boxes use does not count, so
  the next box tries again. It also removes the Docker and Compose client folders killed runs
  leave behind. Coop now keeps each run's Docker client folder in its own private folder, as it
  already did the Compose one, because removing one from a shared /tmp is not safe. The cleanup
  leaves the ones earlier versions put in the temp folder, possibly thousands. While no Coop is
  running, you can delete the `coop-docker-client-*` folders in `$TMPDIR` (or `/tmp`) yourself.
  The cleanup still removes only Coop's own entries that are over an hour old and that no box uses.

- **`coop tasks` points out bulk left in the task queue.** Agents sometimes kept compiled
  programs, release tarballs and toolchains in task folders, and left release files next to the
  state folders, where they stayed until someone deleted them. `coop tasks done`, `coop loop` and
  `coop fork merge` now warn when a task they complete keeps a compiled program or more than 25 MB
  in its folder, and an agent that completes its task in the loop is told the same. `coop tasks`
  warns about any file or folder in `.agent/tasks` besides its README, state folders and backlog.
  Hidden files are left alone, and neither warning deletes anything or stops the command. A new
  project's tasks README and the loop's instructions to agents say what to keep instead: the
  commit, sha256 and build command.

- **Box images check asdf before installing it.** Coop's box images download asdf, the tool that
  installs the versions in a project's `.tool-versions`. A build now compares that download with the
  checksum Coop pins for its architecture and stops if they differ, so a changed or tampered
  download never reaches a box.

- **Coop no longer runs your `sqlite3` on Codex's log database.** Before launching Codex, Coop used
  whatever `sqlite3` was on your PATH to add a trigger that stopped Codex writing its feedback log.
  Since 5.0 that database lives inside each box and is removed with it, and the Codex that Coop
  ships trims the log itself, so the trigger only touched an old copy in your credential home.

- **Preset roles move on when a provider reports a rate limit with single quotes.** Inside the box,
  `coop-consult` and `coop-delegate` missed a limit written as `{'status': 429}` or `{'code': 429}`,
  so a role could retry or stop on the limited target instead of moving to its next one. The in-box
  check now uses the same patterns as Coop's own rate-limit detection.

- **`coop approve` no longer labels each rule.** The rule diff no longer repeats "already approved",
  "new request" or "no longer requested" after every rule. The `+` and `-` markers say it, and the
  `NETWORK RULES` heading explains the ones it uses, so the meaning survives without color.
  `coop net` keeps its labels: there they tell a requested rule from an approved one.

- **A running editor session picks up the network rules you approve.** Before, `coop approve`
  changed only new runs, so a filtered `coop acp` session kept the old rules until the editor
  reconnected. Now the session picks up the change once no prompt is running: it starts a new box
  under the newly approved rules and only then stops the old one, so the conversation continues,
  and the editor shows one line saying so. A running box's own rules never change. If the approval
  can't be applied, for example because the project file changed again, or the new box stops before
  the switch, the session keeps the rules it had and says why. After `coop net forget`, a running
  session keeps its rules until you reconnect the editor. `coop approve` now asks to approve access
  "for new runs and running editor sessions".

## 11.3.0

- **Usage includes recent requests in large histories.** Old transcripts no longer fill a scan
  budget that excludes newer usage. Coop caches parsed token records from unchanged files,
  rereads changed files and recovers later requests after an oversized JSONL record. The cache
  contains no conversation text; estimates still use the rolling 30-day window and current rates.
  GPT-6 Sol, GPT-5.6 Terra and GPT-5.6 Luna now have their documented API tariffs.

- **A worker removes the repository copies no session can still use.** A worker staged a copy of
  every repository a job named and never removed one, so a controller that started sessions
  often filled the worker's disk: on one install, about 3 GB an hour. Each maintenance pass now
  removes copies no open or closed session uses. It keeps each repository's newest copy and its
  first download, a task session's own copy for 30 days, and any copy used in the last hour.

- **A slow repository fetch no longer holds up the worker.** A worker runs one command at a time,
  and a session create waited for every repository it had to fetch: on one install a create took
  18 minutes, and every other session's work waited behind it. Every new copy a create needs now
  starts fetching in the background at once, its grant included, and the create waits for them
  three seconds in all. It is then tried again until its repositories are ready, every 15 seconds
  at most, while the worker runs every other command. A repository with submodules does too. Only a
  repository's first copy asks for its grant first, and its download then runs in the background.
  Finished downloads release their bookkeeping before the worker reuses the copy.

- **A branch that moved on no longer refuses its job.** A worker staged a job's repository only
  if the branch still pointed at the job's commit, so a create failed whenever the branch moved
  while it was being set up, and a task's next session failed for good once its main branch had
  moved. The commit now only has to be on the branch: its head or in its history. A branch
  rewritten past it, by a force push, is still refused.

## 11.2.0

- **Task tools shut down cleanly.** A helper's normal exit no longer loses its final output
  or reports a false shutdown error.

- **Invalid native account access stays stopped.** Another request cannot slip through
  while the first account refusal is being cleaned up.

- **Filtered runs start with separately isolated helper clocks.** Coop now verifies the
  helpers' actual clock offsets instead of requiring matching namespace labels. Network
  restrictions, credential protection and expiry checks stay in place.

- **Usage includes native CLI history outside Coop.** Supported Claude, Codex, Gemini and Grok
  histories on this computer now contribute to recorded estimates, with copied requests counted
  once and unmatched accounts kept unassigned. Optional host-only provider reports show API
  organization/team spend, or selected Google billing SKUs, separately from local estimates.
  Reporting dates, scope, partial coverage and failures remain visible; these are not personal
  subscription bills.

- **Usage makes capacity and estimates easier to read.** Claude and Codex show reset counts and
  reported expiry without redeeming them. Credit balances use readable digit grouping, reset
  times are quieter and dot-free, and account estimates show their `/30d` period. Provider
  subtotals and a highlighted total sum recorded API-value estimates, with incomplete coverage
  marked partial; these are not credit balances or bills.

- **A turn that goes quiet after its tools stops.** A model that sends nothing for 15 minutes
  after its tools answered used to hold its turn until the turn deadline, while its provider kept
  pulsing. The turn now fails with `acp_quiet`, which a caller can retry.

- **An early exit says what kind of exit it was.** When a model process closed before its
  response, the turn only said "ACP child closed before its response". It now also says how the
  process ended and what its stderr looked like: line and byte counts, a digest that groups
  identical exits, and word classes such as rate limit or authentication. It never includes the
  stderr text.

- **Filtered networking works where 1.1.1.1 is intercepted.** The network gateway's resolver
  now dials both of Cloudflare's addresses, 1.1.1.1 and 1.0.0.1, at once and uses the first that
  proves its certificate, so an address that is blocked, hangs, or answers with another
  certificate no longer stops name resolution. Both must present cloudflare-dns.com; nothing falls
  back to an unverified resolver.

- **A quiet turn's pulse says what the provider is still sending.** `provider.alive` now carries
  `last_kind`, the latest frame's method or session update type. It never carries frame content.

- **A reservation released mid-scan no longer fails a session create.** When another session
  released its workspace reservation while Coop was reading the registry, the missing file was
  reported as a registry problem and the unrelated create failed with "no such file or
  directory". A released reservation now counts as absent; an entry that is still there but
  unreadable is still refused.

- **Two project reviews starting together no longer fail on their shared lock.** Creating the
  review lock could fail with "no such file or directory" when another review created it at the
  same moment. Coop now tries that open again.

- **Known issue in filtered Claude sessions.** An intermittent proxy disconnect remains
  under investigation. The networking fixes above do not claim to repair that earlier failure.

## 11.1.0

- **Updates prepare the image your project actually uses.** After installing a new release,
  Coop uses that version's image definitions and the project's effective network mode.
  Filtered projects no longer finish updating with only an unused ordinary image built.
  When upgrading from v11.0.2 or earlier, run `coop update --box-only` once using the newly
  installed binary; the older updater cannot use the new preparation flow.

- **Build and continue from an interactive launch.** When a filtered project needs a build,
  Coop offers the next step before slow launch setup. Review the saved build snapshot and
  approve it once; unattended runs still require an explicit host build. Later edits are not
  approved, and project builds remain on the selected Docker daemon.

- **Image checks distinguish missing builds from Docker failures.** Missing or changed project
  builds are explained early. Docker observation failures retain their real cause, and
  `update --check` no longer reports ordinary-image records for filtered projects.

- **Warm sessions keep their full idle interval.** Slow startup or a long model turn no longer
  consumes the session's next idle interval. Broker credentials still renew continuously and
  expire closed if renewal stops.

- **Native proxy disconnections are easier to diagnose.** Helpers record a safe failure
  category when protected traffic stops, without logging account details or credentials.

- **Reviewed commits say what they change.** A review request may name the commit message
  (`commit_message`, up to 4,096 bytes); the published commit carries it instead of "Reviewed
  changes", still followed by the `Coop-Review` trailer. Workers advertise
  `review-commit-message:1` once their daemon accepts the field.

- **MCP credential brokers start under strict file permissions.** The broker's configuration
  and secret files are written with their modes set, so a private umask no longer leaves them
  unreadable to the broker's own user.

- **A parked session is not refused while Coop checks it.** Restore, checkpoint, task binding
  and review wait up to ten seconds for a session runtime that Coop's own cleanup briefly holds,
  instead of refusing as if a turn were running. A session with a turn running or queued is
  still refused at once.

## 11.0.2

- **Providers start under strict file permissions.** Native provider helpers now receive
  readable public configuration when the host uses a private umask. Secret custody remains
  owner-only and outside the provider box.

- **Provider sessions recover from brief credential-file read failures.** Transient
  host-to-VM reads can recover within the existing load deadline, instead of stopping after
  three reads. Invalid accounts still fail closed.

- **Task bookkeeping stays out of code changes.** Verified controller-managed task files
  no longer appear as unfinished product changes, including after checkpoint recovery.
  Actual code changes and unrelated files remain visible.

- **Credential completion fills in accounts and actions.** Shell completion now fills in
  account names and actions for `coop credentials`.

## 11.0.1

- **Codex starts with the selected workspace.** Native account discovery now matches the
  public broker identity while preserving upstream workspace routing and sibling accounts.

- **Claude loads managed settings and organization policy normally.** The broker admits exact
  native policy requests for subscription and API-key accounts, eliminating false access-denied
  warnings without changing genuine upstream policy or authentication errors.

- **Provider sessions survive transient VM file reads.** Credential leases reopen briefly
  incomplete or missing atomic publications instead of permanently disconnecting a healthy
  session. Revoked, expired and invalid accounts still stop protected traffic.

- **Slow activity reads no longer make worker polls look stale.** Workers refresh the outgoing
  timestamp before sending, so delayed local reads do not cause clock-skew refusals.

- **Fleet reads stay responsive during slow commands.** Workers can inspect sessions and
  operations while another command is still running, with bounded concurrency and ordered writes.

- **Stopping services cleans up filtered networks.** `coop down` now removes unused
  project networks left by filtered runs, while keeping attached networks and stored data.

- **Same-provider peers work independently.** Naming the lead's provider with `--peer` now
  mounts and authorizes its consult wrapper while preserving the lead's model and effort,
  including in editor sessions. The peer shares the lead's selected account.

- **Status checks no longer interrupt fork startup.** Concurrent Git refreshes now keep their
  temporary files separate. Review setup also reports the real Git error instead of branch loss.

- **Background fork stop finishes cleanup.** Stopping a loop now retires its dead sandbox records
  as well as its containers, so stale cleanup state does not block later work. Paused tasks remain.

- **Editor switches give useful retry guidance.** A request during an agent switch now asks you
  to wait and retry instead of incorrectly suggesting that the thread is unavailable.

- **Editor sessions load shared MCP tools.** The editor connection now receives the same
  validated tool configuration as other Coop runs, including after a restart. Conflicting
  editor and shared tool names produce a setup error instead of silently replacing a server.
  Servers with no arguments, environment variables or headers are no longer silently dropped.

- **Unsupported Haiku effort is caught before startup.** Haiku 4.5 has no reasoning-effort
  control; use `claude:haiku` without a suffix. Coop now explains this instead of silently
  dropping the requested level in the CLI or failing the editor's first message.

- **Model discovery respects project networking.** Claude and Gemini catalog refreshes now use
  normal host admission for the selected account, including filtered projects. Failed refreshes
  retain the last good list and explain setup failures without exposing provider diagnostics.

- **Grok models use your Coop account.** Catalog discovery no longer requires a separate host
  Grok login or host CLI; it asks the boxed client using the same selected account as a Grok run.

- **Existing Grok sign-ins migrate safely.** Coop accepts normal native writer-lock permissions
  while preserving the lock, excluding active writers and keeping credential storage private.

- **Credential startup checks scale to busy Docker hosts.** Complete mount inventory uses
  bounded batches while preserving daemon identity, read-only mounts and stopped-container
  safety checks; unavailable or incomplete observations still refuse startup.

- **Retired test containers no longer block unrelated sign-ins.** Removed temporary bind paths
  on stopped containers are compared safely; credential overlaps, unresolved live mounts and
  ambiguous symlinks still prevent migration.

- **Native accounts start in filtered projects.** Generated native-home and public broker-helper
  mounts now pass the same custody checks as other binds, preserving quoted paths and refusing
  missing sources or unsafe overlaps.

- **Model discovery allows normal box startup.** Native account setup no longer consumes the
  catalog request deadline. Both startup and catalog requests remain bounded and cancellable.

- **Grok catalog refresh initializes its broker.** Discovery uses the native external helper
  before requesting models, without device sign-in or exposing account tokens to the box.

## 11.0.0

- **Repository-local native history and host-only provider credentials.** Each project keeps its
  own complete provider home, including native resume, settings and history indexes. Older
  transcripts import only when their repository ownership is known; originals remain intact and
  deleted sessions are not resurrected. Editor homes survive account switches. A run-local broker
  serves API-key and subscription accounts while the host owns renewal; real provider grants no
  longer enter coding boxes. Online provider runs require Docker. See `MIGRATING.md` before reusing
  existing accounts, and manage sign-in/removal through the host.

- **Patched Go networking.** Builds and box helpers use Go 1.27.2 and the updated networking
  library, addressing the October Go security advisories.

- **Optional isolated-write forks.** `coop fork <name> <target> --isolated` gives native Git its
  own metadata/objects and fences parent checkout/Git stores from box and service mounts.
  Review uses exact private committed custody; checks run on a separate clone. Publication
  rejects unsafe intermediate history without a force bypass and retains a durable candidate
  and forward-reconciliation journal after interruption. Shared-write defaults stay unchanged.

- **Filtered networking works with Docker 27 workers.** Setup could pass its network checks but
  fail to stop its helpers because Docker 27 calls the stop option `--time`, not `--timeout`.
  Cleanup now uses the portable `-t` flag and still checks that the exact workload stopped.
  Filtered repository-read-only worker jobs also keep their separate output mount writable without
  an unsupported mount spelling. Worker docs explain CLI, Buildx and shared-path requirements.

- **Filtered launches work after `coop up`.** A filtered box launched after `coop up` failed with
  "container … is not connected to the network …_filtered": Compose rebuilt the filtered services
  network and could not detach a service that `coop up` had moved off it. The launch now declares
  that network as it already is, so Compose only recreates the containers, and services keep their
  data, anonymous volumes included. A failed Compose step now ends with Compose's own reason.

- **A second landing page: put your agents to work while you sleep.** `coop.dryga.com/orchestrator.html`
  is for teams that want agents working through many tasks unattended; the homepage stays the
  sandbox story. A pinned `coop loop` board lives through one night, 22:00 to 07:00, beside seven
  steps: tasks queue up, each gets a fresh agent, is checked and committed, accounts rotate at
  their limits, a question waits while the work goes on, a final review sends one task back, and
  morning shows 120 done and one decision. Every page's menu links it as Orchestrator, and the
  homepage's Task queue leads to it. Its figures are its own, each checked in its source.

- **Final review counts only its own pending reviews.** `coop loop` refuses to load more than
  4,096 pending final-review records, and it counted every repository's records on the machine,
  not just the queues it was loading, so enough of them elsewhere would have stopped every final
  review. It now counts only the selected queues' records.

- **Boxes start faster in a cluttered checkout.** Before every start, co:op checks each path in
  the checkout, gitignored task folders included, against 64 secret-file patterns, so it can hide
  the matches. With 40,000 paths that took about half a second. Two string comparisons now rule out
  almost every name before the full pattern match, with the same answers, so the check takes about
  70 ms. In co:op's own checkout, a filtered start went from 3.18 s to 2.62 s, against 2.30 s for
  a clean clone.

- **Filtered boxes start faster.** A filtered launch checks about 74 times that Docker is still
  the daemon it bound to. Each check started a `docker info` process (about 40 ms on a busy Mac);
  co:op now sends that one request over the same socket itself (about 4 ms), and still checks
  every time. On a busy Mac (load 9 to 15), the median filtered start went from 3.75 s to 2.89 s.

- **`coop tasks watch` sits idle quietly.** The board re-read every task's records, done ones
  included, on each 400 ms tick: on a 650-task queue that kept a fifth of a CPU busy while nothing
  changed. It now reads again only when a task folder or a listed task's files change, and at
  least every 10 seconds; leases are still checked every tick. Measured on this repo: 21% CPU
  before, about 1% after.

- **Workers keep the checkout path to themselves.** What a worker tells its controller about a
  turn (tool titles, commands and their output, thoughts, plans) still named the session's checkout
  by its absolute path, though the docs said the worker removes it: the worker looked for the path
  in a field the session service never filled. The service now sends it with every narrated
  event, so the controller sees `lib/a.go` where it used to see `/Users/you/…/lib/a.go`.

- **Session workspace and checkpoint calls check their headers.** `POST /v1/sessions/{id}/workspace`
  and `/checkpoint` now answer `400` to a query string, a Content-Type other than
  `application/json` or a repeated `Idempotency-Key`, like every other session mutation. Before,
  such a request reached the service. Workers already send these headers.

- **Park a decision for later.** `coop tasks park <id> ["<reason>"]` answers a blocked task with
  "not now": it moves to the backlog with its decision still open, so `coop loop --preflight` never
  re-queues it. Press `:b` in `coop tasks decisions -i` to do the same. `coop backlog promote`
  brings a parked task back blocked, with its question.

- **Docs in plain words.** The README is now a short introduction with the install, a quickstart and
  a tour of each feature. The detail it used to carry moved to reference pages under `docs/`:
  the box, agents and accounts, forks, the loop, editors and MCP, evaluations and configuration.
  Contributor guidance moved to `CONTRIBUTING.md`, and the guide's troubleshooting table now has
  every row.

- **Current models in the starter preset.** `coop presets init` now writes Opus 5.5 at xhigh as
  the lead, falling back to GPT-6 Astra; Fable 5.1 at max effort as the thinker; GPT-6 Astra as the
  critic; and Gemini 3.8 Flash for fast edits. Help, docs and the `coop models` examples name
  current models too. Presets you already have keep their models.

- **Simpler usage output.** Keep progress bars and show limits before the 30-day API estimate,
  without default tags or repetitive footnotes. Bars align across accounts, shared editor usage
  has a clearer label, and each provider's columns fit its own labels. Percentages right-align so
  resets line up, balances and the dimmed 30-day `Σ≈$…` totals start where `100%` does, totals
  appear only when usage has API pricing, and API-key or Vertex sign-ins without limits fit on
  one line, such as `personal (API key)  Σ≈$2.62`. Resets show the time left and the moment in
  UTC, such as `resets in 2d 2h (Oct 4, 08:35 UTC)`. Select one account for history and pricing
  details.

- **Clearer installer output.** Installation, optional shell setup and sandbox checks use
  separate readable blocks, with final examples for starting an agent and finding help.

- **Clearer fork examples.** Fork help calls its example fork `myfork`, so
  `coop fork myfork claude` no longer reads like a sign-in command.

- **Fork editor sessions start without a target.** `coop fork myfork acp` starts the agent the
  fork was created with, so an editor entry needs only the fork's name; choose the model and
  effort in your editor. A target such as `claude:opus` still picks the agent.

- **Loop report grammar.** A task the final review reopened once reads "was reopened once by the
  review", not "was reopened 1 times".

- **Plainer claims.** The help header, README and docs describe the box as a sandbox that holds
  only your project, not one an agent "can't escape", and link what the agent can still reach.

- **A commented `.coopignore` entry is flagged.** A launch warns when an entry has a comment after
  its pattern (`prod.yml  # note`): only a line that starts with `#` is a comment, so such an entry
  is one pattern that hides nothing. The README example puts its comments on their own lines.

- **Claude's MCP logs stay with their run.** Every box shares one `~/.cache` volume across
  projects and accounts, and Claude Code kept per-project MCP logs (tool traffic included) in it,
  where any other box could read them. Each run now gets its own empty
  `~/.cache/claude-cli-nodejs`; the rest of the cache stays shared.

- **`coop init` warns on Apple container.** Filtered networking, which `coop init` turns on,
  needs Docker. On Apple `container`, init now says to start or install Docker; online agents
  require it even with open networking. The project file stays filtered, so
  teammates on Docker keep the filter.

- **Agent help lists the network options.** `coop help claude` (and codex, gemini, grok) now
  shows `--egress`, `--allow-domain` and `--egress-rules`, which every launch accepts, so you can
  find how to let one run reach a package registry.

- **Filtered boxes tell agents where toolchains come from.** The note an agent gets inside a
  filtered box no longer promises that `.tool-versions` is installed on start, which only open
  boxes do. It says a pinned toolchain comes from the project's `.agent/Dockerfile`, which
  `coop init --stack asdf` writes from `.tool-versions`.

## 10.1.2

Changes since v8.1.0 include provider-client updates, `coop usage`, and the new controller-worker
workflow. Follow the
[upgrade guide](https://github.com/AndrewDryga/coop/blob/v16.2.2/MIGRATING.md#v1012-upgrading-from-v810),
including the session-state backup, before upgrading.
[Compare the public upgrade](https://github.com/AndrewDryga/coop/compare/v8.1.0...v10.1.2).

- **Fix large worker result delivery.** Results containing Unicode separators stay within
  transmission limits on Go 1.27.

- **Refresh dependencies and client compatibility.** Update Go/tooling, CI actions, container
  bases, release tools and locked provider clients. Patched npm transitives remove the reported
  fast-uri and ip-address advisories. Codex ACP2 uses its current versioned phase metadata and
  terminal output stream. Gemini's effort and sign-in settings are image-owned system files,
  satisfying its ownership checks without shared settings mutation or host ownership changes.
  Codex workspace authentication refusals advance configured account fallback. Native Claude
  startup verifies the selected account/trust config across VM mounts before launching.

- **Retain typed terminal exit evidence for controllers.** Command output deltas and numeric
  exit codes/signals survive output truncation and pass through bounded controller activity.

- **Inspect limits and recorded token value with `coop usage`.** Read all configured providers
  or one `provider@credential`, preserving independent failures and local reset times. Native
  histories produce a deduplicated rolling 30-day estimate at current standard API token prices,
  including subscription activity. Missing prices, partial records and unknown shared-editor
  credential attribution stay explicit; lossy retained turn aggregates are never added to it.

- **Preserve multiline instructions when freezing eval suites.** Authored instructions retain
  exact leading newlines and indentation in reloadable frozen manifests.

- **Add trusted runtime profiles for agent evals.** Custom cases can bind clean external
  build inputs to an explicitly approved immutable image, `/app`, fixed CPU/memory/PID caps
  and separate candidate/verifier budgets. Original profile identity and content remain
  authoritative; retained copies cannot approve builds. Candidate networking stays provider-only
  filtered and grading stays offline. Reports disclose the declared but unenforced/unmeasured
  storage limit; these profiles do not reproduce official benchmark environments.

- **Deliver ACP cancellation before teardown.** A prompt interrupted just after delivery still
  receives a bounded cancellation attempt. Successful cancellation gets a short EOF-drain window
  before forced termination, retaining larger restricted/filtered cleanup allowances.

- **Stop admitting worker commands after shutdown.** Cancellation racing a successful controller
  poll no longer starts another source/body download or recreates an acknowledged command receipt.
  Successful response acknowledgements and in-flight cleanup retain their existing behavior.

- **Breaking: upgrade configuration and controller contracts together.** `coop.conf` rejects
  unknown, duplicate and retired keys; move retired loop settings into `.agent/loop.yaml`.
  Podman and `COOP_AGENT_PACKAGES` are no longer supported. `coop tasks clear`, `split`
  and `flags`, `coop fleet`, `coop fusion`, `coop worker`, `coop sessions serve` and `policies`
  are removed without aliases. Use presets/peers and direct detached fork loops for composition.
  Use `coop tasks rm --all-done`, the canonical shared queue and the connection command below.
  `coop approve` replaces `coop net approve`; `coop net blocked` replaces `net explain`.
  Back up session state before its schema-25 upgrade; older binaries cannot reopen the new root.
  See [MIGRATING.md](MIGRATING.md) for required actions and preserved data.

- **One outbound worker connection, generic controller-owned jobs.**
  `coop sessions connect --controller <https-url> --token-file <path>` owns enrollment and
  its private local service; optional `--state` and `--ca-file` select storage and trust.
  There is no worker JSON configuration, local execution-policy catalog or separate serve command.
  Protocol-v2 jobs freeze exact source, targets, execution/network settings, work/check environments,
  literal review argv and finite CPU, memory and PID caps. Controllers require live `job-setup:2`
  proof. Historical evidence remains readable; unsupported old execution authority is not invented.
  Provider accounts still need normal worker authentication: controller-supplied model credential
  exchange is not part of this release.

- **Structured completion and caller validation survive interruption.** Remote turns can bind
  a JSON Schema and its exact digest, repair invalid output in the same native session, and
  retain schema-valid candidates for explicit caller acceptance or rejection. Only accepted,
  digest-bound bytes publish; repair/review budgets are bounded. Pending candidates and durable
  decision receipts survive restart, while retryable runtime cleanup cannot silently decide them.

- **Complete source custody and controller publication.** Workers fetch pinned GitHub source
  with repository-scoped host grants, verified LFS objects and explicitly authorized recursive
  submodules; repository-controlled URLs cannot redirect those grants. Checkpoint transfer/restore,
  acknowledged activity and command receipts survive bounded retries and restarts. Controllers can
  request reviewed changes be published to a draft pull request; large bundles travel separately
  from control messages. Storage admission distinguishes protected, disposable and unknown usage;
  its watermarks are not per-workspace disk quotas.

- **Review uses the captured parent and frozen job setup.** Controller gates retain accepted
  command, environment, networking and resource limits, ignoring repository box policy and ambient
  worker launch settings. Prepared candidates now name their trusted parent for `COOP_REVIEW_BASE`,
  so gated reviews can start. Stale or mutated evidence cannot become publishable. Green and red
  gates retain stdout/stderr for paged controller reads and useful startup errors; the 64 MiB
  retention cap explicitly reports truncation.

- **Worker progress and usage are more accurate.** Completed commands report on the next poll
  immediately; restarted workers promptly prove surviving runtimes before advertising capacity.
  Controller-session discard does not run repository Compose teardown. Codex whole-turn accounting
  reads cumulative native evidence when available instead of counting only the last model call.
  Controller Codex disables dynamic plugin additions, and generated-file guidance follows the
  stable caller prompt to improve cache reuse without altering unrelated host features.

- **Network isolation and recovery remain run-scoped.** Admitted modes and captures survive loop,
  fork, editor and controller execution. Kernel-protected host ranges and gateway lifecycles preserve
  unrelated concurrent boxes; active streams are not limited by admission timeouts. Ownership-checked
  recovery never silently widens access. Inspection distinguishes blocked destinations, direct
  gateway refusals, unknown observations and incomplete cleanup.

- **Credential and MCP brokering cover supported paths.** Supported provider API keys remain
  host-held behind per-run stand-ins under filtered networking, including peers, roles and fallbacks.
  Supported remote MCP credentials are brokered in open and filtered runs, including read-only
  sessions; unsupported shapes are identified explicitly. Offline runs omit remote MCP servers.
  Access-only credentials renew on the trusted host, while native sign-in storage retains each
  provider's refresh semantics.

- **Locked clients, explicit builds and worker-managed images.** Coop-managed images use pinned provider
  CLIs/adapters with native updaters disabled. Restricted project images require explicit reviewed
  host builds and immutable input/client-base proof. Managed image identities avoid cross-version
  replacement and support scoped cleanup. Controller jobs run the worker's base, never a job
  repository's Dockerfile. Project tool-version pins also apply from temporary directories.

- **Host, service and filesystem authority are stronger.** Compose uses private validated
  configuration, approved scope and exact-owned cleanup. Secret-file and custom-volume approvals
  bind actual storage authority; read-only sources must exist and unsafe propagation is refused.
  Host Git excludes repository-controlled execution settings; integrity checks also work with
  modern Git reference verification without disabling object or reference validation. Fork
  generations and network grants use hardlink anchors, not reusable filesystem metadata. Older
  grants need the documented migration or fresh approval.

- **Parallel forks share one canonical task queue.** Durable assignments and generation-bound
  candidates keep ownership and reviewed completion on the project queue instead of copied queues.
  Claims, leases, release/block transitions and decision history preserve interrupted work.
  Completion rejects unfinished checklists and unsafe no-change claims. Finalization removes only
  contained scratch, retains artifacts and updates state consistently; watch shows task work.

- **Loop completion, review and fallback preserve unfinished work.** Missing or rejected terminal
  actions receive bounded same-session correction. Review debt survives pauses/crashes; protected
  gate sources include declared wrappers. Reviewers consume verification handoffs and request
  missing checks. Authentication, quota and exhausted-credit failures rotate through eligible
  model/provider/account targets with bounded recovery and visible waits.

- **ACP continuity and native capabilities remain intact.** Automatic startup and live selectors
  honor admitted scope. Reopened threads restore recorded native conversations; warm switches reuse
  only compatible boxes. Cancellation and cleanup preserve exact network/session authority.
  Native roles retain declared capabilities, Gemini supports documented thinking levels, and pinned
  Grok tools/login renewal retain their native lifecycle. Usage, delegate and cache accounting
  distinguish evidence from unavailable figures.

- **Independent agent and complete-loop evaluations.** Preview-first `coop eval` includes
  core/queue starters and source-tree shell/Python/Node maintenance examples. Candidate inputs
  and hidden graders are frozen separately; finished work is graded offline without credentials.
  Errors, timeouts and missing trials stay in the requested denominator. Comparisons reject damaged
  evidence and guess no correspondence between multiple configurations. Complete matching runs show
  per-case changes and conservative fixed-suite repeat uncertainty, with explicit assumptions,
  case/repeat counts and an inconclusive result instead of an unsupported winner.

- **Disable ordinary native web tools during evaluations.** Eval candidates cannot use the
  supported clients' normal web-search tools. This is a trusted-client configuration boundary,
  not an adversarial network firewall.

- **CLI, installation and release checks are clearer.** Help, completion, eval discovery, recovery
  guidance and task/network reports describe accepted commands and useful next actions.
  Install and update verify archive checksums; the installer additionally verifies the checksum
  signature when Cosign is installed. Downloads include signed checksums and build provenance.

- **Remote-session structured output is enforced at the completion boundary.** A turn may carry a
  bounded JSON Schema plus the SHA-256 digest of its exact bytes; Coop persists and compiles that
  contract, instructs the model with it, and refuses to complete on malformed or schema-invalid
  output. Schema repairs stay in the same native session and allow three provider responses per
  semantic round. A caller that enables semantic validation receives up to three schema-valid,
  unpublished, digest-bound candidates, then accepts or rejects those exact bytes through an
  idempotent validation endpoint; schema repair does not spend that caller-review budget. Pending
  candidates survive daemon restart, rejection re-prompts the same logical/native turn, acceptance
  publishes only the stored candidate with a durable receipt, and exhaustion publishes no
  assistant message. Once a candidate is staged, provider-runtime teardown is separate retryable
  cleanup: a teardown error cannot hide the candidate, and startup plus the bounded janitor reap
  any leftover process, box, projected credentials, and services without making a validation
  decision or changing the candidate. Accept, reject, and awaiting-turn cancellation likewise reap
  before changing state; a cleanup failure returns a retryable service error while preserving the
  candidate, and the caller retries the still-current decision with a fresh idempotency key after
  runtime recovery.

- **Detached forks have one repository-owned worker-state format.** Current detached workers use
  generation-bound `owner-v2` records; stopped `owner-v1` records remain readable for safe cleanup.
  Coop no longer decodes, signals, rewrites, or partially cleans up headerless pre-v8 records.
  Start/recreate, merge, remove, and stop reject unsupported state before runtime or
  workspace effects while retaining the exact file as lifecycle authority. Stop detached forks
  with v8 before upgrading, or follow the verified process/container procedure in the
  [migration guide](https://github.com/AndrewDryga/coop/blob/v16.2.2/MIGRATING.md#canonical-tasks-across-isolated-forks);
  never fabricate current
  ownership by prepending the header. Worker, cleanup-pending, reservation, stable-identity,
  exact-owner reap, and atomic-write behavior retain ownership checks. Detached startup hands the
  exact launched reservation from parent to child and publishes the child's PID/token before any child mutation,
  so a successful concurrent stop cannot be undone by a delayed child.

- **Task authority no longer carries an automatic pre-v8 cache migration.** Coop opens only the
  current durable registry at `~/.local/state/coop/task-leases/v1`; it removes the adoption flock,
  cross-volume record copier, staging tree, and rename path from every authority open. If that
  durable root is absent while the retired cache registry contains anything, Coop refuses before
  creating or changing either tree. Stop every older Coop process and migrate the whole directory
  using `MIGRATING.md`; a missing or empty retired root starts clean, while an existing durable root
  is authoritative without consulting the cache. Record formats, inode rechecks, completion trust,
  and current crash recovery are unchanged.

- **Audit reopen authority has one complete-history format.** Coop reads active v3 and
  non-authorizing pending v4 records only. It removes support for the unshipped v1/v2 descendant
  formats and the now-unused `tasks unblock --adopt-audit-head` adoption transaction; unsupported
  versions and unknown fields remain fail-closed instead of being ignored. Current blocked-rewrite
  rebasing, interrupted-unblock recovery, and single-use completion remain unchanged.

- **`coop init` targets the current scaffold only.** Re-init still fills missing current files and
  preserves every existing hook, symlink, and custom hooks path, but it no longer recognizes and
  rewrites pre-v8 hook bytes, root-anchored `.agent` ignore rules, or the retired `.agent/rules/`
  un-ignore. `MIGRATING.md` gives the one-time manual replacements for a direct upgrade from a
  version older than v8.

- **Fork session re-entry uses one exact hint.** Coop now reads only the current
  `.coop/session.<provider>.<account>` record. It no longer adopts provider-only fork records or
  guesses the latest Codex conversation by cwd; a missing or invalid hint starts fresh, and Codex
  records the uniquely new native ID after the run. Exact per-account resume and `--new` remain.

- **Task leases now have one host-only authority.** Coop no longer mirrors its flock and heartbeat
  into provider-visible `tmp/lease.lock` and `tmp/lease.json` files. Acquisition, contention,
  `busy`/`stalled` observation, crash recovery, completion receipts, and audit reopen all use the
  inode-verified registry under `~/.local/state/coop/task-leases/`; task `tmp/` is scratch only.

- **Fleet is removed in favor of direct detached fork loops.** Start each worker with `coop fork
  <name> <target|preset> --loop -d --tasks <path>`; use the canonical shared queue instead of copied
  queue slices, `coop tasks watch` for merged progress, `coop fork ls`/`logs -f` for fork state and output,
  `coop fork stop <name>` to stop one, `coop fork rm <name>` to remove one, and `coop fork merge
  --all` to land all forks. Coop no longer reads `.agent/fleet.yaml`. Removing its manifest parser,
  batch lifecycle, live board, adapter badges, duplicated credential/target resolution, and cast
  leaves fork/session lifecycle ownership and the useful direct primitives unchanged.

- **Fusion mode is removed; its useful pieces are the normal composition model.** Run a reusable
  orchestration recipe directly with `coop <preset>` or `coop acp <preset>`. For an ad-hoc second
  opinion, add repeatable `--peer <target>` flags to an agent, loop, fork, or ACP run. Preset
  native/consult/delegate roles, role personas and ladders, read-only `coop-consult` continuity,
  explicit peer credential scoping, and ACP preset/provider/account switching remain. Removing the
  separate `fusion` grammar, mandatory governor prompt, council state, and duplicate resolution
  paths leaves one lead-and-roles implementation.

- **The security baseline is enforced locally and in CI.** Coop now builds with Go 1.27.1, runs a
  pinned `govulncheck` as part of the one `make check` recipe, and asks Dependabot to watch Go
  modules weekly. MCP configuration also rejects duplicate case-insensitive header names and
  competing inline/environment Authorization sources instead of producing provider-dependent auth.
  Every scoped adapter, including Claude as a direct command or nested peer/preset role, consumes
  one validated immutable snapshot per run, so no consumer can bypass that policy or race a later
  edit to the shared source. Shared and native config reads reject symlinks and special files,
  operate nonblocking on one validated descriptor, and stop at 4 MiB. A malformed, ambiguous,
  unreadable, or oversized file, or a `COOP_MCP_FILE` placed inside a directory Coop mounts
  wholesale, now fails before provider launch. Codex and Grok native TOML is also checked
  semantically: Coop removes only
  byte-preservable canonical `[mcp_servers.*]` tables and refuses dotted, quoted, inline, or other
  alternate declarations before changing any scoped agent home, leaving the configured shared
  `COOP_MCP_FILE` as the sole MCP authority. Remote sessions now cross the same canonical snapshot
  boundary before changing private state and fail the turn before child launch when an active MCP
  authority or adapter projection is invalid, instead of warning and silently answering without
  tools.

- **Remote ACP uses the editor's existing SSH transport instead of a Coop TCP protocol.** Zed
  Remote Development can run `coop acp <target>` beside the remote repository, while a custom
  agent may invoke that same stdio command through `ssh -T`. Coop therefore adds no
  unauthenticated listener, socket bridge, client lifecycle, or second network trust boundary.
  Plain `coop acp` starts automatically with the first signed-in provider; explicit targets and
  presets take precedence. The live Provider and Account selectors remain available after
  connection.

- **An ACP session now starts when the editor spells the repo path differently than git does.** Coop
  mounts the repo at `git rev-parse --show-toplevel`'s spelling, and inside the box — Linux, and
  case-sensitive — that is the only path there is. A macOS editor or shell holding
  `/projects/andrewdryga` for a repo git calls `/projects/AndrewDryga` therefore got
  `cwd does not exist on the machine running the agent` and no session at all. Coop now forwards its
  own spelling when the editor's `cwd` names the same directory. The match is by file identity, so a
  symlinked worktree path works too and two genuinely distinct directories on a case-sensitive host
  are never confused for each other.

- **A container runtime that stopped is now reported as a stopped runtime, not a missing image.**
  `image inspect` fails identically whether the image is absent or the daemon is gone, so a runtime
  that died mid-session told every box command to run `coop build` — a rebuild that could not have
  helped, while the image was present the whole time. Box commands, `coop loop`, and the fork merge
  gate now probe the daemon on that branch and surface the actionable "daemon isn't responding"
  message instead. The probe runs only when the image already looks absent, so a normal launch pays
  nothing for it.

Maintenance scenarios are comparison examples, not official benchmark scores. Repeats do not
establish unseen-task performance.

Releases before 10.1.2 are in [the full changelog at v11.3.0](https://github.com/AndrewDryga/coop/blob/v11.3.0/CHANGELOG.md).
