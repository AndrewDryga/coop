//go:build fakeruntime

package runtime

// Set by the scripted suites, which build coop with this tag to run it against a scripted runtime.
const fakeRuntimeBuild = true
