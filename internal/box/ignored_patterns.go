package box

import (
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/fsfilter"
)

// Git matches each path component in order. The last matching line wins
// within a directory, but a negation cannot reopen an excluded parent.
// Compile at admission so the same rules apply to names created later.
type ignoreRule struct {
	expr                   string
	negate, dir, exception bool
}

// Git wildmatch works on bytes. Give each byte a separate rune when
// constructing the regexp program, including inside bracket expressions.
func ignoreBytes(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		b.WriteRune(rune(s[i]))
	}
	return b.String()
}

func ignoreLines(base, data string, profile fsfilter.Profile) ([]ignoreRule, error) {
	var rules []ignoreRule
	prefix := ""
	if base != "." {
		prefix = regexp.QuoteMeta(ignoreBytes(fsfilter.NormalizeName(base, profile))) + "/"
	}
	for line := range strings.SplitSeq(strings.TrimPrefix(data, "\ufeff"), "\n") {
		line = strings.TrimSuffix(line, "\r")
		for strings.HasSuffix(line, " ") {
			trimmed := strings.TrimSuffix(line, " ")
			if (len(trimmed)-len(strings.TrimRight(trimmed, "\\")))%2 != 0 {
				break
			}
			line = trimmed
		}
		if line == "" || line[0] == '#' {
			continue
		}
		pat, negated := strings.CutPrefix(line, "!")
		pat, dir := strings.CutSuffix(pat, "/")
		if pat == "" {
			continue
		}
		start := prefix
		if !strings.Contains(pat, "/") {
			start += "(?:.*/)?"
		}
		body, err := ignoreGlob(fsfilter.NormalizeName(strings.TrimPrefix(pat, "/"), profile))
		if err != nil {
			return nil, err
		}
		if body != "" {
			rules = append(rules, ignoreRule{expr: start + body, negate: negated, dir: dir})
		}
	}
	return rules, nil
}

// Translate Git's wildmatch operators. A leading or interior **/ also matches
// zero directories. A trailing /** starts below the named directory.
func ignoreGlob(glob string) (string, error) {
	if !utf8.ValidString(glob) || strings.ContainsRune(glob, 0) {
		return "", errors.New("invalid Git ignore pattern")
	}
	glob = ignoreBytes(glob)
	var out strings.Builder
	for i := 0; i < len(glob); {
		switch glob[i] {
		case '*':
			j := i + 1
			for j < len(glob) && glob[j] == '*' {
				j++
			}
			switch {
			case j-i >= 2 && (i == 0 || glob[i-1] == '/') && j < len(glob) && glob[j] == '/':
				out.WriteString("(?:.*/)?")
				j++
			case j-i >= 2 && i > 0 && glob[i-1] == '/' && j == len(glob):
				out.WriteString(".*")
			default:
				out.WriteString("[^/]*")
			}
			i = j
		case '?':
			out.WriteString("[^/]")
			i++
		case '[':
			end := i + 1
			if end < len(glob) && (glob[end] == '!' || glob[end] == '^') {
				end++
			}
			if end < len(glob) && glob[end] == ']' {
				end++
			}
			for end < len(glob) && glob[end] != ']' {
				if glob[end] == '\\' {
					end++
				} else if strings.HasPrefix(glob[end:], "[:") {
					if j := strings.Index(glob[end:], ":]"); j >= 0 {
						end += j + 1
					}
				}
				end++
			}
			if end >= len(glob) {
				return "", nil
			}
			class := glob[i : end+1]
			if strings.HasPrefix(class, "[!") {
				class = "[^" + class[2:]
			}
			// In a Git class, an escape quotes the next character literally.
			// No class (including a negated one) can consume a separator.
			var clean strings.Builder
			for j := 0; j < len(class); j++ {
				if class[j] == '\\' && j+1 < len(class) {
					j++
					fmt.Fprintf(&clean, "\\x%02x", class[j])
				} else {
					clean.WriteByte(class[j])
				}
			}
			parsed, err := syntax.Parse(clean.String(), syntax.Perl)
			if err != nil {
				return "", err
			}
			expr, err := syntax.Compile(parsed)
			if err != nil {
				return "", err
			}
			inst := expr.Inst[expr.Start]
			var members, excluded strings.Builder
			for ch := 1; ch <= 255; ch++ {
				target := &excluded
				if ch != '/' && inst.MatchRune(rune(ch)) {
					target = &members
				}
				fmt.Fprintf(target, "\\x%02x", ch)
			}
			if members.Len() == 0 {
				return "", nil
			}
			if excluded.Len() < members.Len() {
				out.WriteString("[^" + excluded.String() + "]")
			} else {
				out.WriteString("[" + members.String() + "]")
			}
			i = end + 1
		default:
			if glob[i] == '\\' {
				i++
				if i == len(glob) {
					return "", nil
				}
			}
			_, n := utf8.DecodeRuneInString(glob[i:])
			out.WriteString(regexp.QuoteMeta(glob[i : i+n]))
			i += n
		}
	}
	return out.String(), nil
}

type ignoreMachine struct {
	steps []fsfilter.IgnoreStep
	edges map[[2]uint32]uint32
}

func (m ignoreMachine) private(rel string, dir bool, profile fsfilter.Profile) bool {
	if len(m.steps) == 0 || !(strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.")) {
		return false
	}
	rel = fsfilter.NormalizeName(rel, profile)
	state := uint32(1)
	parent := false
	hidden := false
	for i := 0; i < len(rel); i++ {
		c := rel[i]
		if c == '.' && (i == 0 || rel[i-1] == '/') {
			hidden = true
		}
		if c == '/' && state&fsfilter.IgnoreDir != 0 {
			// An ignored ordinary tree (node_modules/.bin, for example)
			// belongs to the build. Only a hidden ignore boundary is private.
			if !hidden {
				return false
			}
			parent = true
		}
		from := state & fsfilter.IgnoreState
		state = m.edges[[2]uint32{from, uint32(c)}]
		if state == 0 {
			state = m.edges[[2]uint32{from, 0}]
		}
	}
	flag := fsfilter.IgnoreFile
	if dir {
		flag = fsfilter.IgnoreDir
	}
	return state&fsfilter.IgnoreException == 0 && (parent || state&flag != 0)
}

// An exception ending in /.* covers every suffix once the slash
// matches. Require the actual loop over every byte with an unconditional
// exit to Match. A wildcard waiting for a literal is not sufficient.
func matchesEverySuffix(prog *syntax.Prog, pc int) bool {
	inst := prog.Inst[pc]
	if inst.Op != syntax.InstRuneAny {
		return false
	}
	loop := prog.Inst[inst.Out]
	return loop.Op == syntax.InstAlt && loop.Out == uint32(pc) && prog.Inst[loop.Arg].Op == syntax.InstMatch
}

// Build a sparse deterministic table. Each state only needs entries for
// bytes that change its answer, plus a default for all other bytes.
// Bound both the compiled policy and the work spent on repository input.
func compileIgnore(rules []ignoreRule) (ignoreMachine, error) {
	m := ignoreMachine{edges: map[[2]uint32]uint32{}}
	if len(rules) == 0 {
		return m, nil
	}
	type position struct{ rule, pc int }
	programs := make([]*syntax.Prog, len(rules))
	var start []position
	size := 0
	budget := 20_000_000
	tooLarge := errors.New("the Git ignore rules exceed the filesystem policy budget")
	for i, rule := range rules {
		if len(rule.expr) > 8192 || len(rules) > 10000 {
			return m, tooLarge
		}
		expr, err := syntax.Parse(rule.expr, syntax.Perl|syntax.DotNL)
		if err != nil {
			return m, fmt.Errorf("invalid Git ignore pattern: %w", err)
		}
		program, err := syntax.Compile(expr)
		if err != nil {
			return m, err
		}
		programs[i] = program
		size += len(program.Inst)
		if size > 200000 {
			return m, tooLarge
		}
		start = append(start, position{i, program.Start})
	}
	states := [][]position{}
	ids := map[string]uint32{}
	// Each transition gets a fresh visit number. The work budget bounds
	// the number of transitions well below uint32 overflow.
	seen := make([][]uint32, len(programs))
	for i, program := range programs {
		seen[i] = make([]uint32, len(program.Inst))
	}
	var generation uint32
	var active, next []position
	var key []byte
	// The epsilon closure contains only consuming instructions and matches.
	// Visit rules in source order so directory and file precedence stay independent.
	intern := func(input []position) uint32 {
		generation++
		active = active[:0]
		var flags uint32
		var visit func(position)
		visit = func(p position) {
			if seen[p.rule][p.pc] == generation {
				return
			}
			seen[p.rule][p.pc] = generation
			budget--
			inst := programs[p.rule].Inst[p.pc]
			switch inst.Op {
			case syntax.InstAlt, syntax.InstAltMatch:
				visit(position{p.rule, int(inst.Out)})
				visit(position{p.rule, int(inst.Arg)})
			case syntax.InstNop:
				visit(position{p.rule, int(inst.Out)})
			case syntax.InstMatch:
				rule := rules[p.rule]
				bits := uint32(fsfilter.IgnoreDir)
				if !rule.dir {
					bits |= fsfilter.IgnoreFile
				}
				switch {
				case rule.exception:
					flags |= fsfilter.IgnoreException
				case rule.negate:
					flags &^= bits
				default:
					flags |= bits
				}
			default:
				active = append(active, p)
			}
		}
		for _, p := range input {
			visit(p)
		}
		// Keep the flags for this name. Once a whole subtree is exempt,
		// every continuation has the same answer. Carrying all the other
		// rules through it multiplies the state count on ordinary projects.
		if flags&fsfilter.IgnoreException != 0 {
			for _, p := range active {
				if rules[p.rule].exception && matchesEverySuffix(programs[p.rule], p.pc) {
					active = append(active[:0], p)
					break
				}
			}
		}
		key = key[:0]
		for _, p := range active {
			key = binary.LittleEndian.AppendUint32(key, uint32(p.rule))
			key = binary.LittleEndian.AppendUint32(key, uint32(p.pc))
		}
		id := ids[string(key)]
		if id == 0 {
			states = append(states, slices.Clone(active))
			id = uint32(len(states))
			ids[string(key)] = id
		}
		return id | flags
	}
	intern(start)
	for i := 0; i < len(states); i++ {
		current := states[i]
		chars := map[uint32]bool{'/': true}
		for _, p := range current {
			r := programs[p.rule].Inst[p.pc].Rune
			if len(r) == 1 {
				chars[uint32(r[0])] = true
				continue
			}
			// Expand small positive ranges or the gaps in a negated class.
			neg := len(r) > 0 && r[0] == 0 && r[len(r)-1] == utf8.MaxRune
			for j := 0; j+1 < len(r); j += 2 {
				lo, hi := r[j], r[j+1]
				if neg {
					if j+2 >= len(r) {
						break
					}
					lo, hi = hi+1, r[j+2]-1
				}
				if hi-lo > 1024 {
					return m, tooLarge
				}
				for ch := lo; ch <= hi; ch++ {
					chars[uint32(ch)] = true
				}
			}
		}
		delete(chars, 0)
		symbols := make([]uint32, 0, len(chars)+1)
		symbols = append(symbols, 0)
		for ch := range chars {
			symbols = append(symbols, ch)
		}
		slices.Sort(symbols)
		var fallback uint32
		for _, ch := range symbols {
			budget -= len(current)
			if budget < 0 {
				return m, tooLarge
			}
			next = next[:0]
			for _, p := range current {
				inst := programs[p.rule].Inst[p.pc]
				if inst.MatchRune(rune(ch)) {
					next = append(next, position{p.rule, int(inst.Out)})
				}
			}
			to := intern(next)
			if ch == 0 {
				fallback = to
			} else if to == fallback {
				continue
			}
			from := uint32(i + 1)
			m.edges[[2]uint32{from, ch}] = to
			m.steps = append(m.steps, fsfilter.IgnoreStep{From: from, Char: ch, To: to})
			if len(m.steps) > fsfilter.MaxPaths {
				return m, tooLarge
			}
		}
	}
	return m, nil
}
