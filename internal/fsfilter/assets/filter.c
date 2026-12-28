/* SPDX-License-Identifier: MIT
 * Shared enforcement with fresh admission-owned denial sets. Workloads never receive map/program descriptors.
 * Compile with clang -target bpfel; CO-RE relocates the minimal kernel views.
 */
#include <linux/bpf.h>
#ifdef COOP_IOCTL_ATTRS
#include <linux/fs.h>
#include <linux/ioctl.h>
#endif

typedef unsigned char u8;
typedef unsigned int u32;
typedef unsigned long long u64;
#define SEC(s) __attribute__((section(s), used))
#define CORE __attribute__((preserve_access_index))
#define INLINE static __attribute__((always_inline)) inline
#define NOINLINE static __attribute__((noinline))
#define UINT(name, val) int (*name)[val]
#define TYPE(name, val) val *name

typedef struct { u32 val; } kuid_t;
typedef struct { u32 val; } kgid_t;
struct super_block { unsigned int s_dev; } CORE;
struct inode { unsigned short i_mode; kuid_t i_uid; kgid_t i_gid; struct super_block *i_sb; unsigned long i_ino; unsigned int i_nlink; } CORE;
/* Newer kernels put ia_uid and ia_gid in anonymous unions; CO-RE finds them there by name. */
struct iattr { unsigned int ia_valid; unsigned short ia_mode; kuid_t ia_uid; kgid_t ia_gid; } CORE;
struct qstr { const unsigned char *name; } CORE;
struct dentry { struct inode *d_inode; struct dentry *d_parent; struct qstr d_name; } CORE;
struct path { struct dentry *dentry; } CORE;
struct file { struct path f_path; unsigned int f_flags; } CORE;
struct vm_area_struct { struct file *vm_file; unsigned long vm_flags; } CORE;
struct sock {} CORE;
struct socket { struct sock *sk; } CORE;
struct unix_sock { struct path path; } CORE;
struct task_struct { unsigned int flags; int exit_state; struct task_struct *group_leader; } CORE;

static void *(*lookup)(void *, const void *) = (void *)BPF_FUNC_map_lookup_elem;
static struct task_struct *(*current_task)(void) = (void *)BPF_FUNC_get_current_task_btf;
static void *(*task_storage)(void *, struct task_struct *, void *, u64) = (void *)BPF_FUNC_task_storage_get;
static long (*loop)(u32, void *, void *, u64) = (void *)BPF_FUNC_loop;
static long (*read_bytes)(void *, u32, const void *) = (void *)BPF_FUNC_probe_read_kernel;
static long (*read_str)(void *, u32, const void *) = (void *)BPF_FUNC_probe_read_kernel_str;
static void *(*kptr_xchg)(void *, void *) = (void *)BPF_FUNC_kptr_xchg;
static u64 (*ancestor_cgroup)(int) = (void *)BPF_FUNC_get_current_ancestor_cgroup_id;
static long (*under_cgroup)(void *, u32) = (void *)BPF_FUNC_current_task_under_cgroup;
static struct unix_sock *(*unix_sock_of)(void *) = (void *)BPF_FUNC_skc_to_unix_sock;
extern struct task_struct *bpf_task_acquire(struct task_struct *) __attribute__((section(".ksyms")));
extern void bpf_task_release(struct task_struct *) __attribute__((section(".ksyms")));

#define SECRET 1
#define READONLY 2
#define CUSTODY 4
#define ROOT 8
#define GRANTED 16
#define FROZEN 32
#define FOLDER 64
#define LOCAL_FOLDER 128
#define WRITE 1
#define MOVE 2
#define STAT 4
#define DIRSTAT 64
/* The operation can neither reveal the object's bytes nor give it another name: a write-only open, a
 * truncate, a metadata change that grants no access, a create or a remove. Only these reach a file
 * named like a secret that the launch did not capture (see access). */
#define BLIND 8
/* The operation makes something other than a folder under a new name: a file, a link or a device. */
#define NOTDIR 16
/* The operation removes a folder, which the kernel does only when the folder is empty. */
#define EMPTY 32
/* struct iattr's ia_valid bits, from include/linux/fs.h. */
#define ATTR_MODE 1
#define ATTR_UID 2
#define ATTR_GID 4
/* Hook verdicts beyond allow (1) and deny (0): deny with ENODATA or EOPNOTSUPP instead of EACCES. */
#define QUIET_NODATA 2
#define QUIET_NOTSUP 3
/* A deny is -EACCES, as AppArmor, SELinux and Landlock answer. A PATH search (execvp, Node's spawn)
 * moves past a folder that answers EACCES or "not found", but stops at EPERM, so EPERM from a hidden
 * folder on PATH would end the search there. */
#define DENIED -13
#define MAX_DEPTH 128
/* The Unicode compiler proves every stage expands at most two runes per input
 * byte. Components are at most 255 bytes, paths at most 4096 bytes. */
#define MAX_TEXT 7680
#define MAX_RUNES 512
#define SEED_A 14695981039346656037ULL
#define SEED_B 7809847782465536322ULL
#define PRIME_A 1099511628211ULL
#define PRIME_B 14029467366897019727ULL

struct label { u32 flags, root; };
struct object_key { u64 ino; u32 dev, reserved; };
struct key { u64 a, b; u32 root, reserved; };
struct name_key { u64 a, b; };
struct rune_mapping { u32 decomposition[4], fold[4], ndecomposition, nfold, ccc; };
struct settings { u32 normalize, fold, ignored; };
struct owner { struct task_struct __attribute__((btf_type_tag("kptr"))) *task; u64 token, published; };
struct scratch {
    struct name_key names[MAX_DEPTH];
    u32 input[MAX_RUNES];
    /* After normalization reuse its output for the ignore walk. Keeping
     * the counter off the callback stack bounds verifier paths on 6.12. */
    union { u32 output[MAX_RUNES]; u32 component; };
    u8 name[256];
    u32 used, hidden, capture;
};
_Static_assert(sizeof(struct scratch) == 6416, "work map size in shared.h");

struct { UINT(type, BPF_MAP_TYPE_HASH); UINT(max_entries, 20000);
    TYPE(key, u32); TYPE(value, struct rune_mapping); } runes SEC(".maps");
/* Cgroup LSM can be preempted: per-CPU scratch could mix two tasks' decisions.
 * Task-local storage follows the current thread and is freed on its exit. */
struct { UINT(type, BPF_MAP_TYPE_TASK_STORAGE); UINT(map_flags, BPF_F_NO_PREALLOC);
    TYPE(key, int); TYPE(value, struct scratch); } work SEC(".maps");
/* Keep each allocation below 8 KiB. Non-sleeping LSM hooks can fail
 * larger task-storage allocations even when the map loads successfully. */
struct path_text { u8 bytes[MAX_TEXT]; };
struct { UINT(type, BPF_MAP_TYPE_TASK_STORAGE); UINT(map_flags, BPF_F_NO_PREALLOC);
    TYPE(key, int); TYPE(value, struct path_text); } spelling SEC(".maps");
struct { UINT(type, BPF_MAP_TYPE_CGROUP_ARRAY); UINT(max_entries, 1);
    TYPE(key, u32); TYPE(value, u32); } scope SEC(".maps");
struct { UINT(type, BPF_MAP_TYPE_ARRAY); UINT(max_entries, 1);
    TYPE(key, u32); TYPE(value, u32); } dispatch SEC(".maps");
/* Sparse maps allow program loading before the host census supplies row counts. */
struct objects_map { UINT(type, BPF_MAP_TYPE_HASH); UINT(max_entries, 100000); UINT(map_flags, BPF_F_NO_PREALLOC);
    UINT(key_size, sizeof(struct object_key)); UINT(value_size, sizeof(struct label)); };
struct objects_map objects_template SEC(".maps");
struct { UINT(type, BPF_MAP_TYPE_HASH_OF_MAPS); UINT(max_entries, 1024); TYPE(key, u64); TYPE(value, u32); struct objects_map *values[]; } objects SEC(".maps");
struct { UINT(type, BPF_MAP_TYPE_HASH); UINT(max_entries, 1025); UINT(map_flags, BPF_F_NO_PREALLOC);
    TYPE(key, u64); TYPE(value, struct owner); } owners SEC(".maps");
struct paths_map { UINT(type, BPF_MAP_TYPE_HASH); UINT(max_entries, 100000); UINT(map_flags, BPF_F_NO_PREALLOC);
    UINT(key_size, sizeof(struct key)); UINT(value_size, sizeof(u32)); };
struct paths_map paths_template SEC(".maps");
struct { UINT(type, BPF_MAP_TYPE_HASH_OF_MAPS); UINT(max_entries, 1024); TYPE(key, u64); TYPE(value, u32); struct paths_map *values[]; } paths SEC(".maps");
struct devices_map { UINT(type, BPF_MAP_TYPE_HASH); UINT(max_entries, 32);
    TYPE(key, u32); TYPE(value, u32); };
struct devices_map devices_template SEC(".maps");
struct { UINT(type, BPF_MAP_TYPE_HASH_OF_MAPS); UINT(max_entries, 1024); TYPE(key, u64); TYPE(value, u32); struct devices_map *values[]; } devices SEC(".maps");
struct config_map { UINT(type, BPF_MAP_TYPE_HASH); UINT(max_entries, 32);
    UINT(key_size, sizeof(u32)); UINT(value_size, sizeof(struct settings)); };
struct config_map config_template SEC(".maps");
struct { UINT(type, BPF_MAP_TYPE_HASH_OF_MAPS); UINT(max_entries, 1024); TYPE(key, u64); TYPE(value, u32); struct config_map *values[]; } config SEC(".maps");
#ifdef FS_DIAGNOSTICS
struct diagnostic { u64 ino; u32 dev, reason, operation; char name[256]; };
struct { UINT(type, BPF_MAP_TYPE_ARRAY); UINT(max_entries, 1);
    TYPE(key, u32); TYPE(value, struct diagnostic); } fs_debug SEC(".maps");
#endif
INLINE int denied(struct dentry *d, int operation, int reason) {
#ifdef FS_DIAGNOSTICS
    u32 zero = 0;
    struct diagnostic *value = lookup(&fs_debug, &zero);
    if (value) {
        value->reason = reason; value->operation = operation;
        struct inode *inode = d->d_inode;
        value->ino = inode ? inode->i_ino : 0;
        value->dev = inode ? inode->i_sb->s_dev : 0;
        read_str(value->name, sizeof(value->name), d->d_name.name);
    }
#endif
    return 0;
}

/* Stat of a hidden leaf returns metadata, never bytes. Its ancestors still apply,
 * so a hidden directory keeps everything below it. A frozen folder is read like any other, but
 * nothing in it, at any depth, is written, created, removed or renamed: Git runs what it finds in
 * .git/hooks on the host, and the box could add a file there that no launch had seen. */
INLINE int restricted(u32 flags, int operation, int leaf) {
    if (leaf && operation == STAT) return 0;
    if (flags & LOCAL_FOLDER) {
        if (!leaf || operation != DIRSTAT) return 1;
    }
    if (operation == DIRSTAT) operation = 0;
    if ((flags & FROZEN) && (operation & (WRITE|MOVE))) return 1;
    /* A folder that did not exist at the launch and holds reserved paths, such as .claude. The box
     * may make it with mkdir. A link there, or a prepared folder renamed onto the name, would bring
     * its own files under the reserved names, which the host then reads. Removing it while it is
     * empty brings nothing: the name is absent again, as at the launch. The folder is also an
     * ancestor of the reserved paths, which alone would keep it from being removed. */
    if (leaf && (flags & FOLDER)) {
        if (operation & EMPTY) flags &= ~CUSTODY;
        else if (operation & (NOTDIR|MOVE)) return 1;
    }
    return (flags & SECRET) || (leaf && (((flags & READONLY) && operation) || ((flags & CUSTODY) && (operation & MOVE))));
}

/* Inode pins belong to this exact tagged task, not a reusable PID number.
 * PF_EXITING precedes exit_files. Call again after classification and before allow.
 */
NOINLINE int owner_alive(u64 zero) {
    struct owner *owner = lookup(&owners, &zero);
    if (!owner || __sync_val_compare_and_swap(&owner->published, 1, 1) != 1) return 0;
    struct task_struct *task = owner->task;
    return task && !(task->flags & 0x4) && !task->exit_state;
}

/* Hash slots may retain kptr fields when recycled. The ordinary published
 * field is reset by the fresh BPF_NOEXIST insertion; a leftover reference is
 * never authority. Replace it only once, then publish after the exchange. */
NOINLINE int set_owner(u64 zero, u64 token) {
    struct owner *owner = lookup(&owners, &zero);
    if (!owner || owner->token != token || __sync_val_compare_and_swap(&owner->published, 0, 2)) return 1;
    struct task_struct *task = bpf_task_acquire(current_task());
    if (!task) return 1;
    struct task_struct *old = kptr_xchg(&owner->task, task);
    if (old) bpf_task_release(old);
    __sync_lock_test_and_set(&owner->published, 1);
    return 0;
}
/* The trusted owner supplies only its fresh cgroup ID. Its task reference is
 * the last publication step; existing admissions never replace their owner. */
SEC("syscall") int admit_owner(u64 *id) {
    if (*id && !owner_alive(0)) return 1;
    return set_owner(id[0], id[1]);
}
/* Consumer absence and owner removal precede this trusted call. Revoke before
 * deleting the row: recycled HASH slots can otherwise retain dead task refs. */
SEC("syscall") int release_owner(u64 *id) {
    /* Newer verifiers refuse a context pointer as a map key; copy it to the stack. */
    u64 key = id[0];
    if (!key) return 1;
    struct owner *owner = lookup(&owners, &key);
    if (!owner) return 0;
    if (owner->token != id[1] || owner_alive(key)) return 1;
    __sync_lock_test_and_set(&owner->published, 0);
    struct task_struct *old = kptr_xchg(&owner->task, 0);
    if (old) bpf_task_release(old);
    return 0;
}
SEC("syscall") int hierarchy_root(u64 *id) {
    /* Newer verifiers refuse a moved context pointer: unroll so each store has a fixed offset. */
#pragma clang loop unroll(full)
    for (int i = 0; i < 64; i++) id[i] = ancestor_cgroup(i);
    return id[0] ? 0 : 1;
}

/* Generated at image build from internal/secretname: NAME_STATES, name_next and name_hidden. */
#include "names.h"

INLINE u32 ccc(u32 rune) {
    struct rune_mapping *value = lookup(&runes, &rune);
    return value ? value->ccc : 0;
}

struct order_context { struct scratch *s; u32 at, klass; };
static long order_step(u32 unused, void *data) {
    struct order_context *c = data;
    u32 at = c->at;
    if (!at || at >= MAX_RUNES) return 1;
    u32 previous = c->s->output[at-1];
    u32 before = ccc(previous);
    if (!before || before <= c->klass) return 1;
    c->s->output[at] = previous;
    c->at = at-1;
    return 0;
}

/* Stable canonical ordering, bounded by a single filesystem component. */
NOINLINE int ordered_append(struct scratch *s, u32 count, u32 rune) {
    if (count >= MAX_RUNES) return -1;
    struct order_context c = {s, count, ccc(rune)};
    if (c.klass && loop(MAX_RUNES, order_step, &c, 0) < 0) return -1;
    if (c.at >= MAX_RUNES) return -1;
    s->output[c.at] = rune;
    return count + 1;
}

struct normalize_context { struct scratch *s; u32 length, count; int folding, error; };
static long normalize_step(u32 i, void *data) {
        struct normalize_context *c = data;
        if (i >= c->length || i >= MAX_RUNES) return 1;
        struct scratch *s = c->s;
        u32 count = c->count;
        int folding = c->folding;
        u32 rune = s->input[i];
        struct rune_mapping *value = lookup(&runes, &rune);
        u32 n = value ? (folding ? value->nfold : value->ndecomposition) : 0;
        if (n > 4) { c->error = 1; return 1; }
        for (u32 j = 0; j < 4; j++) {
            u32 r = rune;
            if (value && n) r = folding ? value->fold[j] : value->decomposition[j];
            if (count >= MAX_RUNES) { c->error = 1; return 1; }
            if (folding) s->output[count++] = r;
            else {
                int next = ordered_append(s, count, r);
                if (next < 0) { c->error = 1; return 1; }
                count = next;
            }
            if (j + 1 >= n) break;
        }
        c->count = count;
        return 0;
}
static long normalize_copy(u32 i, void *data) {
    struct normalize_context *c = data;
    if (i >= c->count || i >= MAX_RUNES) return 1;
    c->s->input[i] = c->s->output[i];
    return 0;
}
/* Keep this callback setup in the caller to fit the LSM call stack. */
INLINE int normalize(struct scratch *s, u32 length, int folding) {
    struct normalize_context c = {s, length, 0, folding, 0};
    if (loop(MAX_RUNES, normalize_step, &c, 0) < 0 || c.error) return -1;
    if (loop(MAX_RUNES, normalize_copy, &c, 0) < 0) return -1;
    return c.count;
}

struct decode_context { struct scratch *s; u32 length, at, count, error, nonascii; };
NOINLINE int byte_at(struct scratch *s, u32 at) {
    if (at >= 256) return -1;
    return s->name[at];
}
static long decode_step(u32 unused, void *data) {
        struct decode_context *c = data;
        struct scratch *s = c->s;
        u32 i = c->at, length = c->length, count = c->count;
        if (i >= length) return 1;
        if (i >= 256) { c->error = 1; return 1; }
        int first = byte_at(s, i++);
        if (first < 0) { c->error = 1; return 1; }
        u32 rune = first, continuation = 0, minimum = 0;
        if (rune >= 0x80) c->nonascii = 1;
        if (rune >= 0xc2 && rune <= 0xdf) { rune &= 31; continuation = 1; minimum = 0x80; }
        else if (rune >= 0xe0 && rune <= 0xef) { rune &= 15; continuation = 2; minimum = 0x800; }
        else if (rune >= 0xf0 && rune <= 0xf4) { rune &= 7; continuation = 3; minimum = 0x10000; }
        else if (rune >= 0x80) { c->error = 1; return 1; }
        for (u32 j = 0; j < 3; j++) {
            if (j >= continuation) break;
            if (i >= length || i >= 256) { c->error = 1; return 1; }
            int next = byte_at(s, i++);
            if (next < 0 || (next & 0xc0) != 0x80) { c->error = 1; return 1; }
            rune = rune * 64 + (next & 63);
        }
        if (rune < minimum || rune > 0x10ffff || (rune >= 0xd800 && rune <= 0xdfff) || count >= MAX_RUNES) { c->error = 1; return 1; }
        s->input[count++] = rune;
        c->at = i; c->count = count;
        return 0;
}
struct hash_context {
    struct scratch *s; u64 a, b; u32 length, fold;
    struct path_text *text; u32 used; int error;
};
static long hash_step(u32 i, void *data) {
    struct hash_context *c = data;
    if (i >= c->length || i >= MAX_RUNES) return 1;
    u32 rune = c->s->input[i];
    if (c->fold && rune >= 'A' && rune <= 'Z') rune += 32;
    /* The walk visits leaf first. Append normalized UTF-8 in reverse
     * so a single forward match sees exactly the bytes Git compares. */
    if (c->text) {
        u32 index = c->length - i - 1, at = c->used;
        if (index >= MAX_RUNES || at > MAX_TEXT - 4) { c->error = 1; return 1; }
        u32 r = c->s->input[index];
        if (c->fold && r >= 'A' && r <= 'Z') r += 32;
        if (!index && r == '.') c->s->hidden = 1;
        if (r < 128) c->text->bytes[at++] = r;
        else {
            c->text->bytes[at++] = 128 | (r & 63);
            if (r < 2048) c->text->bytes[at++] = 192 | (r >> 6);
            else {
                c->text->bytes[at++] = 128 | ((r >> 6) & 63);
                if (r < 65536) c->text->bytes[at++] = 224 | (r >> 12);
                else {
                    c->text->bytes[at++] = 128 | ((r >> 12) & 63);
                    c->text->bytes[at++] = 240 | (r >> 18);
                }
            }
        }
        c->used = at;
    }
    c->a = (c->a ^ rune) * PRIME_A;
    c->b = (c->b ^ rune) * PRIME_B;
    return 0;
}
/* The last name of a path also walks the secret-name table: A-Z are lowered, and the only two other
 * code points strings.ToLower turns into ASCII join their letters, as the table expects. */
struct name_context { struct scratch *s; u32 length, state; int error; };
static long name_step(u32 i, void *data) {
    struct name_context *c = data;
    if (i >= c->length || i >= MAX_RUNES) return 1;
    u32 rune = c->s->input[i], state = c->state;
    u32 column = rune >= 'A' && rune <= 'Z' ? rune + 32 : rune < 128 ? rune : rune == 0x130 ? 'i' : rune == 0x212a ? 'k' : NAME_OTHER;
    /* Clang can prove the mapping stays in range, but Linux 6.12
     * cannot infer that from the earlier subtraction and comparison. */
    asm volatile("" : "+r"(column));
    if (state >= NAME_STATES || column >= NAME_COLUMNS) { c->error = 1; return 1; }
    c->state = name_next[state][column];
    return 0;
}
/* Returns 1 when the last name (depth 0) looks like a secret, 0 for any other name, and -1 when the
 * name cannot be read, which denies. */
/* Newer kernels prohibit freplace on LSM programs. Link the same normalizer
 * into each guard so that successful verification covers the entire policy. */
__attribute__((noinline)) int name_key(
    u32 length, u32 normalize_names, u32 fold, u32 depth) {
    struct scratch *s = task_storage(&work, current_task(), 0, 0);
    if (!s || length > 255) return -1;
    struct decode_context c = {s, length, 0, 0, 0, 0};
    if (loop(256, decode_step, &c, 0) < 0 || c.error) return -1;
    int n = c.count;
    if (c.nonascii && normalize_names) n = normalize(s, n, 0);
    if (n < 0) return -1;
    if (c.nonascii && fold) n = normalize(s, n, 1);
    if (n < 0) return -1;
    struct hash_context h = {s, SEED_A, SEED_B, n, !c.nonascii && fold};
    if (s->capture) {
        h.text = task_storage(&spelling, current_task(), 0, BPF_LOCAL_STORAGE_GET_F_CREATE);
        u32 used = s->used;
        if (!h.text || used >= MAX_TEXT) return -1;
        if (depth) h.text->bytes[used++] = '/';
        h.used = used;
    }
    if (loop(MAX_RUNES, hash_step, &h, 0) < 0 || h.error) return -1;
    s->used = h.used;
    int named = 0;
    if (!depth) {
        struct name_context t = {s, n, 0, 0};
        if (loop(MAX_RUNES, name_step, &t, 0) < 0 || t.error || t.state >= NAME_STATES) return -1;
        named = name_hidden[t.state];
    }
    /* Check at the store: bpf_loop can discard bounds on scalar spills. */
    if (depth >= MAX_DEPTH) return -1;
    s->names[depth] = (struct name_key){h.a, h.b};
    return named;
}

struct policy { void *objects, *paths, *devices, *config; u64 id; };
struct walk_context { void *objects; struct dentry *d; struct scratch *s; struct settings *settings; u32 root, depth; int operation, result, identify, named; };
static long walk_step(u32 i, void *data) {
        struct walk_context *c = data;
        if (i >= MAX_DEPTH) { c->result = -1; return 1; }
        struct dentry *d = c->d;
        struct inode *inode = d->d_inode;
        struct object_key object = {};
        if (inode) { object.ino = inode->i_ino; object.dev = inode->i_sb->s_dev; }
        struct label *label = inode ? lookup(c->objects, &object) : 0;
        if (label) {
            if (i == 0 && (label->flags & GRANTED)) { c->result = (c->operation & (WRITE|MOVE)) ? -1 : 2; return 1; }
            if (restricted(label->flags, c->operation, i == 0)) { c->result = -1; return 1; }
            if (label->flags & ROOT) { c->root = label->root; c->depth = i; return 1; }
        }
        if (!c->identify) {
            long n = read_str(c->s->name, sizeof(c->s->name), d->d_name.name);
            int named = n > 0 && n <= 256 ? name_key(n-1, c->settings->normalize, c->settings->fold, i) : -1;
            if (named < 0) { c->result = -1; return 1; }
            int directory = inode && (inode->i_mode & 0170000) == 0040000;
            /* Only a file's own name counts. A box still lists, fills and removes a new folder it
             * made, such as a package's credentials/; a launch hides one by its name. No folder
             * name exempts what it holds, .git included: the box can rename any folder into one,
             * and Git itself writes no name on the list. */
            if (!i && !directory) c->named = named;
        }
        struct dentry *parent = d->d_parent;
        if (!parent || parent == d) { c->result = 1; return 1; }
        c->d = parent;
        if (i == MAX_DEPTH-1) { c->result = -1; return 1; }
        return 0;
}
/* Process the same normalized names as the path guard, in root-to-leaf order.
 * State 1 is the start. The reserved key space contains exact byte transitions
 * and one default (column zero) per state. No fingerprint grants an exception. */
#define IGNORE_STATE ((1U << 18) - 1)
#define IGNORE_MATCHES (3U << 18)
#define IGNORE_GROUPS (1U << 23)
#define MAX_IGNORE_GROUPS 192
#define IGNORE_FILE (1U << 20)
#define IGNORE_DIR (1U << 21)
#define IGNORE_EXCEPTION (1U << 22)
#define IGNORE_DISTANCE 24
struct ignore_context {
    void *paths; struct path_text *text; u32 used, root, state, parent, error, hidden, ordinary;
    struct scratch *scratch;
    u32 width, start;
};
static long ignore_step(u32 i, void *data) {
    struct ignore_context *c = data;
    u32 width = c->width;
    u32 pos = i / width;
    u32 at = c->used - pos - 1;
    if (at >= MAX_TEXT) { c->error = 1; return 1; }
    u32 ch = c->text->bytes[at];
    u64 group = (u64)i % width;
    asm volatile("" : "+r"(group));
    if (group >= MAX_IGNORE_GROUPS) { c->error = 1; return 1; }
    if (!group) {
        if (!c->scratch->component && ch == '.') c->hidden = 1;
        if (ch == '/' && (c->state & IGNORE_DIR)) {
            if (!c->hidden) { c->ordinary = 1; return 1; }
            c->parent = 1;
        }
    }
    /* Normalization has finished. Its per-task input array is free until
     * the next walk. Only the fallback needs more than one state. */
    u32 from = pos ? c->scratch->input[group] : group + c->start;
    struct key k = {from, ch, c->root, 1};
    u32 *next = lookup(c->paths, &k);
    if (!next) {
        k.b = 0;
        next = lookup(c->paths, &k);
    }
    if (!next) { c->error = 1; return 1; }
    u32 state = *next;
    /* The spelling buffer is reversed. Never look into a previous component. */
    u32 back = state >> IGNORE_DISTANCE;
    if (back && back <= c->scratch->component) {
        if (at + back >= MAX_TEXT) { c->error = 1; return 1; }
        k.b = ((u32)c->text->bytes[at + back] << 8) | ch;
        next = lookup(c->paths, &k);
        if (next) state = *next;
    }
    c->scratch->input[group] = state & IGNORE_STATE;
    u32 prior = group ? c->state : 0;
    c->state = (prior & ~((state & IGNORE_MATCHES) << 2)) | (state & (IGNORE_FILE | IGNORE_DIR | IGNORE_EXCEPTION));
    if (group + 1 < width) return 0;
    c->scratch->component = ch == '/' ? 0 : c->scratch->component + 1;
    return 0;
}

NOINLINE int ignored_path(void *paths, struct scratch *s, u32 root, struct inode *leaf, int operation) {
    if (!s->hidden) return 0;
    struct path_text *text = task_storage(&spelling, current_task(), 0, 0);
    if (!text) return 1;
    struct key first = {1, 0, root, 1};
    u32 *header = lookup(paths, &first);
    if (!header) return 1;
    u32 width = 1, start = 1;
    if (*header & IGNORE_GROUPS) {
        width = *header ^ IGNORE_GROUPS;
        if (!width || width > MAX_IGNORE_GROUPS) return 1;
        start = 2;
    }
    s->component = 0;
    struct ignore_context c = {.paths=paths, .text=text, .used=s->used, .root=root, .scratch=s, .width=width, .start=start};
    if (c.used > MAX_TEXT || loop(c.used * width, ignore_step, &c, 0) < 0 || c.error) return 1;
    /* Let the verifier check the name loop once, before the file type splits its paths. */
    int directory = leaf ? (leaf->i_mode & 0170000) == 0040000 : !(operation & NOTDIR);
    return !c.ordinary && !(c.state & IGNORE_EXCEPTION) && (c.parent || (c.state & (directory ? IGNORE_DIR : IGNORE_FILE)));
}
struct path_context { void *paths; struct scratch *s; struct key key; u32 depth; int operation, denied; };
static long path_step(u32 n, void *data) {
    struct path_context *c = data;
    if (n >= c->depth) return 1;
    u32 i = c->depth - n - 1;
    if (i >= MAX_DEPTH) { c->denied = 1; return 1; }
    c->key.a = c->key.a * PRIME_A ^ c->s->names[i].a;
    c->key.b = c->key.b * PRIME_B ^ c->s->names[i].b;
    u32 *flags = lookup(c->paths, &c->key);
    if (flags && restricted(*flags, c->operation, i == 0)) { c->denied = 1; return 1; }
    return 0;
}

/* Collapse the inode and parent alternatives before verifying both walks. */
NOINLINE int managed_device(struct dentry *d, struct policy *policy) {
    struct inode *inode = d->d_inode;
    struct dentry *parent = d->d_parent;
    if (!inode && parent) inode = parent->d_inode;
    if (!inode) return 0;
    u32 device = inode->i_sb->s_dev;
    return lookup(policy->devices, &device) != 0;
}

NOINLINE int access(struct dentry *d, int operation, struct policy *policy) {
    if (!d) return 1;
    /* BLIND only lets an operation reach a file named like a secret that the launch did not capture;
     * captured protection never relaxes for it. */
    int blind = operation & (BLIND|STAT);
    operation &= ~BLIND;
    if (!managed_device(d, policy)) return 1;
    if (!(owner_alive(policy->id) && owner_alive(0))) return denied(d, operation, 1);
    struct walk_context c = {policy->objects, d, 0, 0, 0, 0, operation, 0, 1};
    if (loop(MAX_DEPTH, walk_step, &c, 0) < 0 || c.result < 0) return denied(d, operation, 3);
    if (c.result == 1 || c.result == 2) return (owner_alive(policy->id) && owner_alive(0));
    if (!c.root) return denied(d, operation, 4);
    if (!c.depth) return (owner_alive(policy->id) && owner_alive(0));
    struct settings *settings = lookup(policy->config, &c.root);
    struct scratch *s = task_storage(&work, current_task(), 0, BPF_LOCAL_STORAGE_GET_F_CREATE);
    if (!settings) return denied(d, operation, 20);
    if (!s) return denied(d, operation, 21);
    s->capture = settings->ignored; s->used = 0; s->hidden = 0;
    /* Preserve the first result but reuse the walk frame for the second pass. */
    u32 root = c.root, depth = c.depth;
    c = (struct walk_context){policy->objects, d, s, settings, 0, 0, operation, 0, 0};
    if (loop(MAX_DEPTH, walk_step, &c, 0) < 0 || c.result < 0) return denied(d, operation, 3);
    if (c.root != root || c.depth != depth || c.result) return denied(d, operation, 4);
    if (settings->ignored && operation != STAT && operation != DIRSTAT) {
        struct inode *leaf = d->d_inode;
        if (ignored_path(policy->paths, s, c.root, leaf, operation)) return denied(d, operation, 5);
    }
    struct path_context p = {policy->paths, s, {SEED_A, SEED_B, c.root, 0}, c.depth, operation, 0};
    if (loop(MAX_DEPTH, path_step, &p, 0) < 0 || p.denied) return denied(d, operation, 5);
    /* A file named like a secret that the launch did not capture, such as a key the host saved after
     * the box started. The box may create, write, truncate or remove one, and set or narrow its mode,
     * so installs and generators keep working, but never read it, give it another name, add a
     * permission bit or change its owner or group. */
    if (c.named && !blind) return denied(d, operation, 6);
    return (owner_alive(policy->id) && owner_alive(0));
}

INLINE int file_access(struct file *file, int operation, struct policy *policy) {
    return !file || access(file->f_path.dentry, operation, policy);
}
/* Opened write-only, a file cannot show its bytes. */
INLINE int opened(unsigned int flags, int truncates) {
    return ((flags & (truncates ? 3|512 : 3)) ? WRITE : 0) | ((flags & 3) == 1 ? BLIND : 0);
}
/* Preserve prior LSM decisions; the cgroup map retains the exact parent object. */
#define HOOK(name, argc) GUARD_IF(name, argc, 1)
#define GUARD_IF(name, argc, applies) \
    static int check_##name(u64 *ctx, struct policy *policy); \
    SEC("lsm/" #name) int guard_##name(u64 *ctx) { \
        int prior = ctx[argc]; \
        if (prior) return prior; \
        if (!(applies)) return 0; \
        long governed = under_cgroup(&scope, 0); \
        if (!governed) return 0; \
        if (governed < 0) return DENIED; \
        u32 zero = 0; u32 *level = lookup(&dispatch, &zero); \
        if (!level || *level < 2 || *level >= 64) return DENIED; \
        u64 id = ancestor_cgroup(*level); \
        if (!id) return DENIED; \
        struct policy policy = {lookup(&objects, &id), lookup(&paths, &id), lookup(&devices, &id), lookup(&config, &id), id}; \
        if (!policy.objects || !policy.paths || !policy.devices || !policy.config) return DENIED; \
        int verdict = check_##name(ctx, &policy); \
        return verdict == QUIET_NODATA ? -61 : verdict == QUIET_NOTSUP ? -95 : verdict ? 0 : DENIED; \
    } \
    static int check_##name(u64 *ctx, struct policy *policy)
HOOK(file_open, 1) { struct file *f = (void *)ctx[0]; return file_access(f, opened(f->f_flags, 1), policy); }
HOOK(file_permission, 2) { return file_access((void *)ctx[0], ((ctx[1] & 2) ? WRITE : 0) | ((ctx[1] & 4) ? 0 : BLIND), policy); }
HOOK(file_truncate, 1) { return file_access((void *)ctx[0], WRITE|BLIND, policy); }
HOOK(file_receive, 1) { struct file *f = (void *)ctx[0]; return file_access(f, opened(f->f_flags, 0), policy); }
/* Private writable mappings are copy-on-write, not mutations of the file. */
HOOK(mmap_file, 4) { return file_access((void *)ctx[0], (ctx[2] & 2) && (ctx[3] & 1) ? WRITE : 0, policy); }
HOOK(file_mprotect, 3) { struct vm_area_struct *v = (void *)ctx[0]; return file_access(v->vm_file, (ctx[2] & 2) && (v->vm_flags & 8) ? WRITE : 0, policy); }
/* A late 0600 host key made 0644, or given to another owner or group, is readable by other host
 * accounts. A change that adds no permission bit and keeps the owner and group stays BLIND: chmod
 * 600, install -m 600, sizes, times and the kernel's suid clearing on write, which arrives as a
 * narrower mode. Docker binds are not idmapped, so ia_uid and i_uid count in the same ids. */
INLINE int grants_nothing(struct dentry *d, struct iattr *attr) {
    struct inode *inode = d ? d->d_inode : 0;
    if (!inode || !attr) return 0;
    u32 valid = attr->ia_valid;
    if ((valid & ATTR_MODE) && (attr->ia_mode & ~inode->i_mode & 07777)) return 0;
    if ((valid & ATTR_UID) && attr->ia_uid.val != inode->i_uid.val) return 0;
    return !((valid & ATTR_GID) && attr->ia_gid.val != inode->i_gid.val);
}
HOOK(inode_setattr, 3) { struct dentry *d = (void *)ctx[1]; return access(d, WRITE | (grants_nothing(d, (void *)ctx[2]) ? BLIND : 0), policy); }
HOOK(inode_unlink, 2) { return access((void *)ctx[1], MOVE|BLIND, policy); }
HOOK(inode_rmdir, 2) { return access((void *)ctx[1], MOVE|BLIND|EMPTY, policy); }
HOOK(inode_link, 3) { return access((void *)ctx[0], MOVE, policy) && access((void *)ctx[2], MOVE, policy); }
/* A rename never gives a file a name like a secret: a mapping the box made before the rename would
 * keep reading what the host writes in place under the new name, and no hook runs on a page fault.
 * A folder's own name is never checked, so folders keep their rules. */
HOOK(inode_rename, 4) { return access((void *)ctx[1], MOVE, policy) && access((void *)ctx[3], MOVE, policy); }
HOOK(inode_create, 3) { return access((void *)ctx[1], WRITE|BLIND|NOTDIR, policy); }
HOOK(inode_mkdir, 3) { return access((void *)ctx[1], WRITE|BLIND, policy); }
/* A symlink's target is read into s->name, and its last name, the one a write through the link
 * creates or opens, is moved to the front. */
struct target_context { struct scratch *s; u32 length, start; int refused; };
static long target_step(u32 i, void *data) {
    struct target_context *c = data;
    if (i >= c->length || i >= 256) return 1;
    u8 byte = c->s->name[i];
    if (byte >= 0x80) c->refused = 1;
    if (byte != '/') return 0;
    /* Only . and .. may come before the last name: the box could swap any other folder for a link to
     * a place it reads outside the project. An absolute target starts with an empty name. */
    u32 n = i - c->start;
    if (!n || n > 2 || c->s->name[c->start & 255] != '.' || c->s->name[(i - 1) & 255] != '.') c->refused = 1;
    c->start = i + 1;
    return 0;
}
static long target_shift(u32 i, void *data) {
    struct target_context *c = data;
    u32 from = c->start + i;
    if (from >= c->length) return 1;
    /* from < length < 256, so the masks change nothing; Clang merges two bound checks into one that
     * the verifier cannot use. */
    c->s->name[i & 255] = c->s->name[from & 255];
    return 0;
}
/* 1 when a symlink's target is an ASCII name that looks like a secret, in the link's own folder or a
 * folder above it, such as .env.production or ../../.env. The check skips the disk's case folding,
 * which turns U+0130 (a capital I with a dot) into i and a combining dot: the table reads U+0130 and
 * d_rsa as id_rsa, but a box on a Mac can read a file of that name. So a non-ASCII name never counts,
 * nor a target of 255 bytes or more. */
NOINLINE int secret_target(const char *target) {
    struct scratch *s = task_storage(&work, current_task(), 0, BPF_LOCAL_STORAGE_GET_F_CREATE);
    if (!s || !target) return 0;
    long n = read_str(s->name, sizeof(s->name), target);
    if (n < 2 || n >= 256) return 0;
    struct target_context c = {s, n - 1, 0, 0};
    if (loop(256, target_step, &c, 0) < 0 || c.refused) return 0;
    if (loop(256, target_shift, &c, 0) < 0) return 0;
    s->capture = 0;
    return name_key(c.length - c.start, 0, 0, 0) == 1;
}
/* The host follows a symlink when it writes a secret by its name: had the box made .env a link to
 * notes.txt, the host's later .env would land in notes.txt, which the box reads. So a link named like
 * a secret must point at a name like one in its folder or a folder above it. The link's folder moves
 * only inside the project, where such a name is never readable, and no folder above the project is
 * mounted in the box. Following the link and readlink keep the read rule. */
HOOK(inode_symlink, 3) { return access((void *)ctx[1], WRITE | NOTDIR | (secret_target((void *)ctx[2]) ? BLIND : 0), policy); }
HOOK(inode_mknod, 4) { return access((void *)ctx[1], WRITE|BLIND|NOTDIR, policy); }
HOOK(inode_follow_link, 3) { return access((void *)ctx[0], 0, policy); }
HOOK(inode_readlink, 1) { return access((void *)ctx[0], 0, policy); }
/* Tools stat every name readdir lists, and readdir already shows the name. A hidden file's size
 * and times are the price of not breaking them. A directory keeps the read rule. */
HOOK(inode_getattr, 1) {
    struct path *p = (void *)ctx[0]; struct inode *inode = p->dentry->d_inode;
    return access(p->dentry, inode && (inode->i_mode & 0170000) != 0040000 ? STAT : DIRSTAT, policy);
}
/* ls -l asks for the ACL and label xattrs of every name it lists, and a deny on one hidden file
 * fails the whole listing. A hidden non-directory therefore reads as having no xattrs. Nothing is
 * ever returned, and the file is no more readable than before. Everything else is still denied. */
INLINE int xattr_read(struct dentry *d, int quiet, struct policy *policy) {
    if (access(d, 0, policy)) return 1;
    struct inode *inode = d->d_inode;
    return inode && (inode->i_mode & 0170000) != 0040000 && access(d, STAT, policy) ? quiet : 0;
}
HOOK(inode_getxattr, 2) { return xattr_read((void *)ctx[0], QUIET_NODATA, policy); }
/* A list call cannot fail with "no such attribute", so the quiet answer is "not supported". */
HOOK(inode_listxattr, 1) { return xattr_read((void *)ctx[0], QUIET_NOTSUP, policy); }
/* Docker Desktop translates guest ownership into this host xattr instead
 * of an ATTR_UID/GID request. Its chmod path writes the same xattr with
 * both ids unset. Keep those writes (inode_setattr checks the mode), but
 * require full write access for an id or an unrecognized representation.
 * Xattr values are counted bytes, not NUL-terminated strings. */
NOINLINE int keeps_ownership(u64 *ctx) {
    static const char attr[] = "com.docker.grpcfuse.ownership";
    char name[sizeof(attr) + 1] = {};
    long n = read_str(name, sizeof(name), (void *)ctx[2]);
    if (n <= 0) return 0;
    if (n != sizeof(attr) || __builtin_memcmp(name, attr, sizeof(attr))) return 1;

    static const char prefix[] = "{\"UID\":-1,\"GID\":-1,\"mode\":";
    char value[sizeof(prefix) + 4] = {};
    /* Linux 6.12 requires a probe read for the untyped value pointer too. */
    void *bytes;
    u64 size = ctx[4];
    if (size <= sizeof(prefix) || size > sizeof(value) ||
        read_bytes(&bytes, sizeof(bytes), &ctx[3]) ||
        read_bytes(value, size, bytes) ||
        __builtin_memcmp(value, prefix, sizeof(prefix)-1)) return 0;
    #pragma unroll
    for (u32 i = sizeof(prefix)-1; i < sizeof(value); i++) {
        if (i+1 == size) return value[i] == '}';
        if (value[i] < '0' || value[i] > '7') return 0;
    }
    return 0;
}
HOOK(inode_setxattr, 6) { return access((void *)ctx[1], WRITE | (keeps_ownership(ctx) ? BLIND : 0), policy); }
HOOK(inode_removexattr, 3) { return access((void *)ctx[1], WRITE|BLIND, policy); }
HOOK(inode_get_acl, 3) { return xattr_read((void *)ctx[1], QUIET_NODATA, policy); }
HOOK(inode_set_acl, 4) { return access((void *)ctx[1], WRITE|BLIND, policy); }
HOOK(inode_remove_acl, 3) { return access((void *)ctx[1], WRITE|BLIND, policy); }
#ifdef COOP_IOCTL_ATTRS
/* Linux 6.12 fs/ioctl.c calls the LSM before translating compat commands.
 * A setter reads the old attributes first, so it needs read AND write
 * permission (WRITE without BLIND). Other commands keep the prior verdict. */
INLINE int attr_ioctl(u64 *ctx, struct policy *policy) {
    switch ((u32)ctx[1]) {
    case FS_IOC_GETFLAGS:
    case FS_IOC32_GETFLAGS:
    case FS_IOC_FSGETXATTR:
        return file_access((void *)ctx[0], 0, policy);
    case FS_IOC_SETFLAGS:
    case FS_IOC32_SETFLAGS:
    case FS_IOC_FSSETXATTR:
        return file_access((void *)ctx[0], WRITE, policy);
    default:
        return 1;
    }
}
HOOK(file_ioctl, 3) { return attr_ioctl(ctx, policy); }
HOOK(file_ioctl_compat, 3) { return attr_ioctl(ctx, policy); }
#else
HOOK(inode_file_setattr, 2) { return access((void *)ctx[0], WRITE|BLIND, policy); }
HOOK(inode_file_getattr, 2) { return access((void *)ctx[0], 0, policy); }
#endif
/* A shared filesystem can present a different peer path from the socket
 * that the client resolved. Apply the captured socket's policy at the local
 * VFS write check too. Avoid map lookups on all other permission checks. */
INLINE int socket_write(u64 *ctx) {
    struct inode *inode = (void *)ctx[0];
    return (ctx[1] & 2) && (inode->i_mode & 0170000) == 0140000;
}
GUARD_IF(inode_permission, 2, socket_write(ctx)) {
    struct inode *inode = (void *)ctx[0];
    struct object_key key = {.ino = inode->i_ino, .dev = inode->i_sb->s_dev};
    if (!lookup(policy->devices, &key.dev)) return 1;
    struct label *label = lookup(policy->objects, &key);
    if (label && ((label->flags & GRANTED) || restricted(label->flags, WRITE, 1))) return 0;
    return owner_alive(policy->id) && owner_alive(0);
}
/* connect(2) and sendto(2) find a Unix socket by its path without opening it, so no file hook runs.
 * The peer's bound path gets the file rules; the kernel itself asks for write permission to
 * connect. Abstract and unbound sockets have no path and stay allowed. */
INLINE int peer_access(struct sock *other, struct policy *policy) {
    struct unix_sock *peer = other ? unix_sock_of(other) : 0;
    return !peer || access(peer->path.dentry, WRITE, policy);
}
HOOK(unix_stream_connect, 3) { return peer_access((void *)ctx[1], policy); }
HOOK(unix_may_send, 2) { struct socket *other = (void *)ctx[1]; return !other || peer_access(other->sk, policy); }
char LICENSE[] SEC("license") = "GPL";
