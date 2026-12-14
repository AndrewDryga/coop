<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 17.1.0

**Project setup in the desktop app does more by itself.** The setup page builds the sandbox image, the network filter's images and the project's own sandbox in the background, with a progress bar, as soon as each can start. A sign-in closes its tab once it worked. Every account keeps its sign-in button on the page, so a wrong press is undone with one more. Quit in the middle and the next start opens the same page again.

**Clearer first run.** A Mac with no project shows the welcome page. Setup has the window to itself. A stopped container runtime is one line with a **Start it** button. **Accounts** lists every agent with **Sign in** or **Add an account**. Empty pages say what fills them.

**More projects recognized.** Setup names Python, Ruby, Java, PHP, .NET and JavaScript projects and says what the box needs to build them.

**Presets show their agents.** The agent menu lists the agents each preset runs and marks one with no account signed in. Such a preset cannot be chosen until every agent it names is signed in.

**An old network approval file no longer blocks a project.** When `.coop-network-approval` names state this computer no longer has, as after Coop's state folder was removed, a launch asks for approval and `coop approve` replaces the file. Before, every launch stopped until you deleted it by hand.

**Homebrew.** `brew install --cask protectoratehq/tap/coop-app` installs the Mac app and links the `coop` it carries; the old cask name, `co-op`, still works. `brew install protectoratehq/tap/coop` installs only `coop`. `coop update` leaves a Homebrew-installed `coop` to `brew upgrade coop`.

**After sleep.** When the container runtime is slow to answer, the desktop app says so in a sentence instead of `containers: context deadline exceeded`.

**Session API.** A job can give each Compose service its own memory cap with `runtime.service_memory_bytes`, on a worker that advertises `project-service-memory:1`.

**Known issue.** The bundled npm 12.2.3 still uses tar 7.5.22. Its known archive-extraction and memory-exhaustion issues remain when handling untrusted archives.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v17.0.0...v17.1.0)
