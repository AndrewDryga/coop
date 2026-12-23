package fsfilter

import (
	"bytes"
	"encoding/binary"
	"io"
	"reflect"
	"sync"
	"testing"
)

var testUnicode = sync.OnceValues(UnicodeData)

func testUnicodeData(t *testing.T) []byte {
	t.Helper()
	data, err := testUnicode()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestKernelPolicySeparatesRootsAndIdentityGrants(t *testing.T) {
	policies := []Policy{
		{Profile: Profile{Fold: true}, Entries: []Entry{{"private", Secret}, {"private/allowed", Secret}}, Grants: []string{"private/allowed"}},
		{Profile: Profile{Normalize: true}, Entries: []Entry{{".coopignore", ReadOnly}}},
	}
	var out bytes.Buffer
	if err := WriteKernelPolicies(&out, policies, testUnicodeData(t)); err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(out.Bytes()[8:])
	read := func(v any) {
		t.Helper()
		if err := binary.Read(r, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	var counts [5]uint32
	read(&counts)
	if counts[0] != 2 || counts[3] != 3 || counts[4] != 1 {
		t.Fatal(counts)
	}
	for i, want := range []uint32{2, 1} {
		var profile [2]uint32
		read(&profile)
		if profile != [2]uint32{uint32(i + 1), want} {
			t.Fatal(profile)
		}
	}
	got := map[PathKey]uint32{}
	for range counts[1] {
		var key PathKey
		var flags uint32
		read(&key)
		read(&flags)
		got[key] = flags
		if flags&16 != 0 {
			t.Fatal("hashed path acquired allow authority")
		}
	}
	want := map[PathKey]uint32{}
	for i, p := range policies {
		compiled, err := p.Compile(uint32(i + 1))
		if err != nil {
			t.Fatal(err)
		}
		for k, f := range compiled {
			want[k] = f
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("denials crossed roots or lost flags")
	}
	if _, err := r.Seek(int64(counts[2])*48, io.SeekCurrent); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		root  uint32
		entry Entry
	}{{1, Entry{"private", Secret | Custody}}, {1, Entry{"private/allowed", Secret}}, {2, Entry{".coopignore", ReadOnly}}, {1, Entry{"private/allowed", ReadOnly | 16}}} {
		var header [3]uint32
		read(&header)
		name := make([]byte, header[1])
		if _, err := io.ReadFull(r, name); err != nil {
			t.Fatal(err)
		}
		if header[0] != want.root || header[2] != want.entry.Flags || string(name) != want.entry.Path {
			t.Fatalf("unexpected inventory entry %v %q", header, name)
		}
	}
	if r.Len() != 0 {
		t.Fatal("unexpected trailing wire data")
	}
}

func TestKernelPolicyRejectsInvalidRootsAndGrants(t *testing.T) {
	for _, policies := range [][]Policy{nil, make([]Policy, 33), {{Grants: []string{"../outside"}}}, {{Grants: []string{"/absolute"}}}, {{Entries: []Entry{{"key", 16}}}}} {
		if err := WriteKernelPolicies(io.Discard, policies, testUnicodeData(t)); err == nil {
			t.Fatal("accepted invalid policy", policies)
		}
	}
}

func TestKernelPinPlanDeduplicatesAncestorsAndKeepsEveryGrantLast(t *testing.T) {
	policies := []Policy{
		{Entries: []Entry{{"a/b/key", Secret}, {"a/b/policy", ReadOnly}}, Grants: []string{"a/c/grant"}},
		{Entries: []Entry{{"a", Secret}}, Grants: []string{"a/grant"}},
	}
	var out bytes.Buffer
	if err := WriteKernelPolicies(&out, policies, testUnicodeData(t)); err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(out.Bytes()[8:])
	var counts [5]uint32
	if err := binary.Read(r, binary.LittleEndian, &counts); err != nil {
		t.Fatal(err)
	}
	if counts[3] != 6 || counts[4] != 2 {
		t.Fatal(counts)
	}
	if _, err := r.Seek(int64(counts[0])*8+int64(counts[1])*28+int64(counts[2])*48, io.SeekCurrent); err != nil {
		t.Fatal(err)
	}
	want := []struct {
		root  uint32
		path  string
		flags uint32
	}{
		{1, "a", Custody}, {1, "a/b", Custody}, {1, "a/b/key", Secret}, {1, "a/b/policy", ReadOnly}, {1, "a/c", Custody},
		{2, "a", Secret | Custody}, {1, "a/c/grant", ReadOnly | 16}, {2, "a/grant", ReadOnly | 16},
	}
	for _, expected := range want {
		var row [3]uint32
		if err := binary.Read(r, binary.LittleEndian, &row); err != nil {
			t.Fatal(err)
		}
		name := make([]byte, row[1])
		if _, err := io.ReadFull(r, name); err != nil {
			t.Fatal(err)
		}
		if row[0] != expected.root || string(name) != expected.path || row[2] != expected.flags {
			t.Fatalf("pin row %v %q, want %+v", row, name, expected)
		}
	}
	if r.Len() != 0 {
		t.Fatal("unexpected pin rows")
	}
}

func TestKernelPolicyRejectsBrokenUnicodeData(t *testing.T) {
	for _, data := range [][]byte{nil, make([]byte, 47), make([]byte, 20001*48)} {
		if err := WriteKernelPolicies(io.Discard, []Policy{{}}, data); err == nil {
			t.Fatal("accepted malformed table")
		}
	}
}

func TestGeneratedUnicodeDataIsDeterministic(t *testing.T) {
	data, err := UnicodeData()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, testUnicodeData(t)) {
		t.Fatal("Unicode table generation is nondeterministic")
	}
	table, err := UnicodeTable()
	if err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(data)
	var previous uint32
	for r.Len() > 0 {
		var key uint32
		var value RuneMapping
		if err := binary.Read(r, binary.LittleEndian, &key); err != nil {
			t.Fatal(err)
		}
		if err := binary.Read(r, binary.LittleEndian, &value); err != nil {
			t.Fatal(err)
		}
		if key <= previous || table[key] != value {
			t.Fatalf("incorrect Unicode row U+%04X", key)
		}
		previous = key
		delete(table, key)
	}
	if len(table) != 0 {
		t.Fatalf("missing %d Unicode mappings", len(table))
	}
}

// A reserved path is denied by its path alone: it reaches the paths table, its folders are pinned,
// and the path itself is never handed to the loader, which would fail to open what does not exist.
func TestKernelPolicyReservesPathsWithoutPinningThem(t *testing.T) {
	policy := Policy{
		Entries:  []Entry{{".git/config", ReadOnly}, {".git/hooks", Frozen}},
		Reserved: []Entry{{".git/commondir", ReadOnly}, {".git/info", Frozen}},
	}
	compiled, err := policy.Compile(1)
	if err != nil {
		t.Fatal(err)
	}
	key := func(names ...string) PathKey {
		k := PathKey{A: nameSeedA, B: nameSeedB, Root: 1}
		for _, name := range names {
			k = appendName(k, NameFingerprint(name, Profile{}))
		}
		return k
	}
	for names, want := range map[[2]string]uint32{
		{".git", "config"}: ReadOnly, {".git", "hooks"}: Frozen, {".git", "commondir"}: ReadOnly, {".git", "info"}: Frozen,
	} {
		if got := compiled[key(names[0], names[1])]; got != want {
			t.Errorf("%v = %d, want %d", names, got, want)
		}
	}
	if compiled[key(".git")] != Custody {
		t.Errorf(".git = %d, want custody only", compiled[key(".git")])
	}
	var out bytes.Buffer
	if err := WriteKernelPolicies(&out, []Policy{policy}, testUnicodeData(t)); err != nil {
		t.Fatal(err)
	}
	var counts [5]uint32
	if err := binary.Read(bytes.NewReader(out.Bytes()[8:]), binary.LittleEndian, &counts); err != nil {
		t.Fatal(err)
	}
	if counts[1] != 5 || counts[3] != 3 {
		t.Fatalf("paths, pins = %d, %d; want 5 paths and pins for .git, config and hooks only", counts[1], counts[3])
	}
	for _, name := range []string{".git/commondir", ".git/info"} {
		if bytes.Contains(out.Bytes(), []byte(name)) {
			t.Errorf("reserved path %s is in the pin plan", name)
		}
	}
	for _, bad := range []Policy{
		{Reserved: []Entry{{".git/commondir", Secret}}},
		{Reserved: []Entry{{".git/commondir", Custody}}},
		{Entries: []Entry{{".git/config", ReadOnly}}, Reserved: []Entry{{".git/config", ReadOnly}}},
		{Entries: []Entry{{".git/hooks/pre-commit", ReadOnly}}, Reserved: []Entry{{".git/hooks", Frozen}}},
	} {
		if err := WriteKernelPolicies(io.Discard, []Policy{bad}, testUnicodeData(t)); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// A reserved folder is absent, so nothing under it is pinned: the loader would fail to open it. Its
// name gets the folder rule on top of the custody every ancestor has, and each name between it and a
// reserved path has to be reserved too.
func TestKernelPolicyReservesAnAbsentFolder(t *testing.T) {
	policy := Policy{
		Entries:  []Entry{{"src/hook.sh", ReadOnly}},
		Reserved: []Entry{{".claude", Folder}, {".claude/hooks", Frozen}, {".claude/settings.json", ReadOnly}},
	}
	compiled, err := policy.Compile(1)
	if err != nil {
		t.Fatal(err)
	}
	key := func(names ...string) PathKey {
		k := PathKey{A: nameSeedA, B: nameSeedB, Root: 1}
		for _, name := range names {
			k = appendName(k, NameFingerprint(name, Profile{}))
		}
		return k
	}
	if got := compiled[key(".claude")]; got != Folder|Custody {
		t.Errorf(".claude = %d, want the folder rule and custody", got)
	}
	if got := compiled[key(".claude", "hooks")]; got != Frozen {
		t.Errorf(".claude/hooks = %d, want frozen", got)
	}
	var out bytes.Buffer
	if err := WriteKernelPolicies(&out, []Policy{policy}, testUnicodeData(t)); err != nil {
		t.Fatal(err)
	}
	var counts [5]uint32
	if err := binary.Read(bytes.NewReader(out.Bytes()[8:]), binary.LittleEndian, &counts); err != nil {
		t.Fatal(err)
	}
	if counts[3] != 2 {
		t.Fatalf("pins = %d, want src and src/hook.sh only", counts[3])
	}
	if bytes.Contains(out.Bytes(), []byte(".claude")) {
		t.Error("the absent folder is in the pin plan")
	}
	for _, bad := range []Policy{
		{Entries: []Entry{{".claude", Folder | ReadOnly}}},
		{Reserved: []Entry{{".claude", Folder | ReadOnly}}},
		{Reserved: []Entry{{".claude", Folder}, {".claude/hooks/pre", ReadOnly}}},
		{Entries: []Entry{{".claude/skills", ReadOnly}}, Reserved: []Entry{{".claude", Folder}}},
	} {
		if err := WriteKernelPolicies(io.Discard, []Policy{bad}, testUnicodeData(t)); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestKernelPolicyKeepsFolderNameButPinsOnlyCustody(t *testing.T) {
	p := Policy{Entries: []Entry{{"conf", Folder}}, Reserved: []Entry{{"conf/script", ReadOnly}}}
	present, err := p.Compile(1)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := WriteKernelPolicies(&out, []Policy{p}, testUnicodeData(t)); err != nil {
		t.Fatal(err)
	}
	var pin bytes.Buffer
	if err := binary.Write(&pin, binary.LittleEndian, [3]uint32{1, 4, Custody}); err != nil {
		t.Fatal(err)
	}
	pin.WriteString("conf")
	if !bytes.HasSuffix(out.Bytes(), pin.Bytes()) {
		t.Fatal("present folder was not pinned with custody only")
	}
	p.Reserved = append(p.Reserved, p.Entries...)
	p.Entries = nil
	absent, err := p.Compile(1)
	if err != nil || len(absent) != len(present) {
		t.Fatalf("absent rules: %v %v", absent, err)
	}
	for name, flags := range present {
		if absent[name] != flags {
			t.Fatalf("folder removal changed rule from %d to %d", flags, absent[name])
		}
	}
}
