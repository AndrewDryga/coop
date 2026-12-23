<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 19.0.0

**Give agents API keys they never hold.** List a secret in the project file, save its value on your computer, and co:op swaps it into the requests you approved. The sandbox only ever has a placeholder. The Mac app has a Secrets page with each value, its projects, its requests and a chart of its use, and an agent can offer a card in the conversation where you paste a value it cannot see. A secret can have several values, each for the projects you choose.

**Run on OpenRouter or your own server.** `coop login openrouter`, `coop login local` or `coop login <name> <url>` signs in, and `coop openrouter:<model>` runs it. In the Mac app such a server is a provider of its own, with a searchable model menu and its credit shown on Accounts.

**Talk to the Mac app.** Tap Option twice, or hold it, to dictate into any message, task, commit or review box. Words appear as you speak, and Settings lets you choose the microphone.

**Use the Mac app from the keyboard.** Control-Tab moves between the parts of the window, the arrows move through lists, boards and charts, and Command-P opens a palette of commands, tasks and projects. Hold Control to see the keys of the page you are on.

**Messages wait in a queue you can see.** A message sent while a box starts or an agent is busy waits above the message box, where you can change or remove it. A message that got no answer comes back to the queue, and co:op retries a passing server error once.

**Choose who works the queue.** Start on the Todo column names the agent it runs and opens the agent, model and effort pickers.

**Upgrading from an earlier version?** This version does not read records written by older versions, including the saved secrets file, and a worker's session store must already be at schema 27. Read [MIGRATING.md](https://github.com/AndrewDryga/coop/blob/v19.0.0/MIGRATING.md) before you upgrade. `coop tasks rm --old-locks` is removed.

**Known issue.** The bundled npm 12.2.3 still uses tar 7.5.22. Avoid extracting untrusted archives with it because of known archive-extraction and memory-exhaustion issues.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v18.2.0...v19.0.0)
