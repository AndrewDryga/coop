package hostsurface

// The project files Git on the host reads or runs because its settings lead to them: a settings
// file an include brings in, the attributes and excludes files, and what a linked .git/hooks,
// .git/info or .git/config leads to. Which files those are differs per project, so internal/box
// reads them from the host's settings at each launch; here are the kinds, and what a person is
// told about each.
const (
	// GitHooksFolder is the folder a linked .git/hooks leads to, whose every file Git may run as
	// a hook, and GitHookFile a file a link in that folder leads to.
	GitHooksFolder = "hooks"
	GitHookFile    = "hook"
	// GitSettingsFile is a file Git reads settings from, any of which can name a program.
	GitSettingsFile = "settings"
	// GitAttributesFile is an attributes or excludes file, and GitInfoFolder a folder that holds
	// them: what a linked .git/info leads to.
	GitAttributesFile = "attributes"
	GitInfoFolder     = "info"
)

const (
	gitHookTrigger       = "Git runs it on this computer at your next commit, checkout, merge or push: this project's .git/hooks is a link that leads to it."
	gitSettingsTrigger   = "Git reads it on this computer at your next command: this project's Git settings include it, and it can name programs that Git runs."
	gitAttributesTrigger = "Git reads it on this computer at your next command: this project's Git settings name it as an attributes or excludes file, which chooses the filters Git runs and the files it shows."
)

// GitTrigger says what runs or reads a file of the given kind on the host, and when.
func GitTrigger(kind string) string {
	switch kind {
	case GitHooksFolder, GitHookFile:
		return gitHookTrigger
	case GitSettingsFile:
		return gitSettingsTrigger
	case GitAttributesFile, GitInfoFolder:
		return gitAttributesTrigger
	}
	return ""
}
