package fsfilter

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func guardSource(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("assets", "filter.c"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// guardHooks maps each LSM hook to the body of its HOOK(...) guard.
func guardHooks(t *testing.T) map[string]string {
	t.Helper()
	hooks := map[string]string{}
	for _, part := range strings.Split(strings.ReplaceAll(guardSource(t), "\nGUARD_IF(", "\nHOOK("), "\nHOOK(")[1:] {
		// The split ate the newline after a one-line guard; a multi-line guard closes on its own line.
		name, body, _ := strings.Cut(part+"\n", ",")
		end := strings.Index(body, "}\n")
		if end < 0 {
			t.Fatalf("unterminated guard for %s", name)
		}
		hooks[name] = body[:end]
	}
	return hooks
}

// The guard is compiled into the helper image, so its contract is pinned at the source. Every attached
// hook has a guard. A guard that only gives a new object a name, or changes an object without showing
// its bytes, passes BLIND, so the box can create a file, folder or node named like a secret, and a
// symlink named like one that points at another such name. A guard that can reveal bytes, a symlink's
// target or a second name never does, and nor does a rename: a file the box mapped and then renamed
// onto a secret name would read the host's later in-place writes through the mapping.
func TestGuardsPassBlindOnlyWhereNothingIsRevealed(t *testing.T) {
	hooks := guardHooks(t)
	for _, name := range hookNames {
		if _, ok := hooks[name]; !ok {
			t.Errorf("no guard for the %s hook", name)
		}
	}
	for _, name := range []string{"inode_create", "inode_mkdir", "inode_symlink", "inode_mknod", "inode_setattr", "inode_unlink", "inode_rmdir", "file_truncate", "inode_setxattr", "inode_removexattr", "inode_set_acl", "inode_remove_acl", "inode_file_setattr"} {
		if !strings.Contains(hooks[name], "BLIND") {
			t.Errorf("the %s guard refuses a new file named like a secret:%s", name, hooks[name])
		}
	}
	for _, name := range []string{"inode_follow_link", "inode_readlink", "inode_link", "inode_rename", "mmap_file", "file_mprotect", "inode_getxattr", "inode_listxattr", "inode_get_acl", "inode_file_getattr", "unix_stream_connect", "unix_may_send", "inode_permission"} {
		if strings.Contains(hooks[name], "BLIND") {
			t.Errorf("the %s guard can reveal a file named like a secret:%s", name, hooks[name])
		}
	}
}

// A box may set or narrow the mode of a secret-named file the launch did not capture, but never add a
// permission bit or change its owner or group: chmod 644 on a key the host saved at 0600 would let the
// host's other accounts read it. The loader refuses a kernel whose hook passes no iattr to read.
func TestSetattrPassesBlindOnlyWhenItGrantsNothing(t *testing.T) {
	source := guardSource(t)
	if hook := guardHooks(t)["inode_setattr"]; !strings.Contains(hook, "WRITE | (grants_nothing(d, (void *)ctx[2]) ? BLIND : 0)") {
		t.Errorf("inode_setattr passes BLIND without asking what the change grants:%s", hook)
	}
	// The kernel's values, from include/linux/fs.h.
	for _, define := range []string{"#define ATTR_MODE 1\n", "#define ATTR_UID 2\n", "#define ATTR_GID 4\n"} {
		if !strings.Contains(source, define) {
			t.Errorf("filter.c lacks %q", define)
		}
	}
	start := strings.Index(source, "INLINE int grants_nothing(")
	if start < 0 {
		t.Fatal("grants_nothing not found in filter.c")
	}
	body, _, _ := strings.Cut(source[start:], "\n}\n")
	for _, check := range []string{
		"if (!inode || !attr) return 0;",
		"if ((valid & ATTR_MODE) && (attr->ia_mode & ~inode->i_mode & 07777)) return 0;",
		"if ((valid & ATTR_UID) && attr->ia_uid.val != inode->i_uid.val) return 0;",
		"return !((valid & ATTR_GID) && attr->ia_gid.val != inode->i_gid.val);",
	} {
		if !strings.Contains(body, check) {
			t.Errorf("grants_nothing lacks %q:\n%s", check, body)
		}
	}
	loader, err := os.ReadFile(filepath.Join("assets", "loader.c"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(loader), `if (!strcmp(hook->name, "inode_setattr") && !pointer_to(btf, btf_params(proto)[2].type, "iattr")) goto done;`) {
		t.Error("the loader does not check that inode_setattr's third argument is a struct iattr")
	}
}

// The host follows a symlink when it writes a secret by its name, so a box-made .env linked to
// notes.txt would send the host's later .env into a file the box reads. A link named like a secret
// passes BLIND only when its target is an ASCII name like a secret, after nothing but . and ..: the
// box could swap any other folder on the way for a link to a place it reads, and the check skips the
// disk's case folding, which reads U+0130 differently. The loader refuses a kernel whose hook passes
// no target string to read.
func TestSymlinkPassesBlindOnlyToASecretTarget(t *testing.T) {
	source := guardSource(t)
	if hook := guardHooks(t)["inode_symlink"]; !strings.Contains(hook, "return access((void *)ctx[1], WRITE | NOTDIR | (secret_target((void *)ctx[2]) ? BLIND : 0), policy);") {
		t.Errorf("inode_symlink passes BLIND without asking where the link points:%s", hook)
	}
	for function, checks := range map[string][]string{
		"static long target_step(": {
			"if (i >= c->length || i >= 256) return 1;",
			"if (byte >= 0x80) c->refused = 1;",
			"if (byte != '/') return 0;",
			"if (!n || n > 2 || c->s->name[c->start & 255] != '.' || c->s->name[(i - 1) & 255] != '.') c->refused = 1;",
			"c->start = i + 1;",
		},
		"static long target_shift(": {
			"if (from >= c->length) return 1;",
			"c->s->name[i & 255] = c->s->name[from & 255];",
		},
		"NOINLINE int secret_target(": {
			"if (n < 2 || n >= 256) return 0;",
			"if (loop(256, target_step, &c, 0) < 0 || c.refused) return 0;",
			"if (loop(256, target_shift, &c, 0) < 0) return 0;",
			"return name_key(c.length - c.start, 0, 0, 0) == 1;",
		},
	} {
		start := strings.Index(source, function)
		if start < 0 {
			t.Fatalf("%s not found in filter.c", function)
		}
		body, _, _ := strings.Cut(source[start:], "\n}\n")
		for _, check := range checks {
			if !strings.Contains(body, check) {
				t.Errorf("%s lacks %q:\n%s", function, check, body)
			}
		}
	}
	loader, err := os.ReadFile(filepath.Join("assets", "loader.c"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(loader), `if (!strcmp(hook->name, "inode_symlink") && !pointer_to(btf, btf_params(proto)[2].type, "char")) goto done;`) {
		t.Error("the loader does not check that inode_symlink's third argument is a string")
	}
}

// The live name check knows a file by its own name only. No folder name exempts what it holds, .git
// included: the box can rename any folder into one (mv sub .git/sub) and read a secret the host saved
// under it after launch.
func TestGuardWalkExemptsNoFolderName(t *testing.T) {
	source := guardSource(t)
	start, end := strings.Index(source, "static long walk_step("), strings.Index(source, "struct path_context")
	if start < 0 || end < start {
		t.Fatal("walk_step not found in filter.c")
	}
	walk := source[start:end]
	if sets := regexp.MustCompile(`c->named\s*=`).FindAllString(walk, -1); len(sets) != 1 || !strings.Contains(walk, "if (!i && !directory) c->named = named;") {
		t.Fatalf("walk_step sets named from something other than the leaf's own name:\n%s", walk)
	}
}

// A reserved folder such as .claude may be made with mkdir and nothing else: a link there, or a
// prepared folder renamed onto the name, would put the box's own files under the reserved names the
// host reads. So every hook that makes something other than a folder says so, and the folder rule
// refuses those and every move.
func TestReservedFolderIsMadeOnlyByMkdir(t *testing.T) {
	source := guardSource(t)
	if !strings.Contains(source, "if (leaf && (flags & FOLDER)) {\n        if (operation & EMPTY) flags &= ~CUSTODY;\n        else if (operation & (NOTDIR|MOVE)) return 1;\n    }") {
		t.Error("restricted lacks the reserved folder rule")
	}
	hooks := guardHooks(t)
	for _, name := range []string{"inode_create", "inode_symlink", "inode_mknod"} {
		if !strings.Contains(hooks[name], "NOTDIR") {
			t.Errorf("%s does not say it makes something other than a folder:%s", name, hooks[name])
		}
	}
	if strings.Contains(hooks["inode_mkdir"], "NOTDIR") {
		t.Errorf("inode_mkdir is refused under a reserved folder name:%s", hooks["inode_mkdir"])
	}
	for _, name := range []string{"inode_rename", "inode_link", "inode_rmdir", "inode_unlink"} {
		if !strings.Contains(hooks[name], "MOVE") {
			t.Errorf("%s does not ask to move:%s", name, hooks[name])
		}
	}
	// Only removing a folder, which the kernel does when it is empty, is let through.
	for name, hook := range hooks {
		if strings.Contains(hook, "EMPTY") != (name == "inode_rmdir") {
			t.Errorf("%s and the empty folder exception:%s", name, hook)
		}
	}
	loader, err := os.ReadFile(filepath.Join("assets", "loader.c"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(loader), "!key.reserved && (flags & ~(SECRET|READONLY|CUSTODY|FROZEN|FOLDER|LOCAL_FOLDER))") {
		t.Error("the loader refuses a path row with the folder rule")
	}
}

func TestIoctlGuardsCheckNativeAndCompatAttributes(t *testing.T) {
	hooks := guardHooks(t)
	for _, name := range IoctlHookNames() {
		if _, ok := hooks[name]; !ok {
			t.Errorf("missing guard for %s", name)
		}
	}
	for _, name := range []string{"file_ioctl", "file_ioctl_compat"} {
		if !strings.Contains(hooks[name], "3) { return attr_ioctl(ctx, policy);") {
			t.Fatalf("%s must check attributes before translation", name)
		}
	}
	_, body, ok := strings.Cut(guardSource(t), "INLINE int attr_ioctl(")
	if !ok {
		t.Fatal("missing attribute policy")
	}
	reads, writes, ok := strings.Cut(body, "return file_access((void *)ctx[0], 0, policy);")
	if !ok {
		t.Fatal("missing attribute read check")
	}
	writes, _, ok = strings.Cut(writes, "return file_access((void *)ctx[0], WRITE, policy);")
	if !ok {
		t.Fatal("an attribute setter must also be able to read")
	}
	for _, key := range []string{"FS_IOC_GETFLAGS", "FS_IOC32_GETFLAGS", "FS_IOC_FSGETXATTR"} {
		if !strings.Contains(reads, "case "+key+":") {
			t.Errorf("missing read check for %s", key)
		}
	}
	for _, key := range []string{"FS_IOC_SETFLAGS", "FS_IOC32_SETFLAGS", "FS_IOC_FSSETXATTR"} {
		if !strings.Contains(writes, "case "+key+":") {
			t.Errorf("missing write check for %s", key)
		}
	}
}
