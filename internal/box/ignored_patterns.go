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
	expr, file             string
	line                   int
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

func ignoreLines(file, base, data string, profile fsfilter.Profile) ([]ignoreRule, error) {
	var rules []ignoreRule
	prefix := ""
	if base != "." {
		prefix = regexp.QuoteMeta(ignoreBytes(fsfilter.NormalizeName(base, profile))) + "/"
	}
	lineNo := 0
	for line := range strings.SplitSeq(strings.TrimPrefix(data, "\ufeff"), "\n") {
		lineNo++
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
			return nil, fmt.Errorf("%s:%d: %w", file, lineNo, err)
		}
		if body != "" {
			rules = append(rules, ignoreRule{expr: start + body, file: file, line: lineNo, negate: negated, dir: dir})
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
	var states [fsfilter.MaxIgnoreGroups]uint32
	n := 1
	states[0] = 1
	if h := m.steps[0].To; h&fsfilter.IgnoreGroups != 0 {
		n = int(h & fsfilter.IgnoreState)
		for i := range n {
			states[i] = uint32(i + 2)
		}
	}
	component := 0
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
		state = 0
		for k, from := range states[:n] {
			next := m.edges[[2]uint32{from, uint32(c)}]
			if next == 0 {
				next = m.edges[[2]uint32{from, 0}]
			} else if back := int(next >> fsfilter.IgnoreDistance); back != 0 && i-component >= back {
				if step := m.edges[[2]uint32{from, uint32(rel[i-back])<<8 | uint32(c)}]; step != 0 {
					next = step
				}
			}
			states[k] = next & fsfilter.IgnoreState
			state = state&^((next&fsfilter.IgnoreMatches)<<2) | next&(fsfilter.IgnoreFile|fsfilter.IgnoreDir|fsfilter.IgnoreException)
		}
		if c == '/' {
			component = i + 1
		}
	}
	flag := fsfilter.IgnoreFile
	if dir {
		flag = fsfilter.IgnoreDir
	}
	return state&fsfilter.IgnoreException == 0 && (parent || state&flag != 0)
}

// Only an unconditional exit to Match makes a wildcard final.
func terminalLoop(prog *syntax.Prog, pc int) bool {
	loop := prog.Inst[prog.Inst[pc].Out]
	return loop.Op == syntax.InstAlt && loop.Out == uint32(pc) && prog.Inst[loop.Arg].Op == syntax.InstMatch
}

var nonSeparator = []rune{0, '/' - 1, '/' + 1, utf8.MaxRune}

// A component like *-????????...?.* would need a state for every subset
// of recent hyphens. At the dot, inspect the one preceding byte that can
// matter. A two-byte symbol is distinct from every ordinary input byte.
// Only a leading star can absorb any prefix up to that earlier byte.
func compactIgnoreGap(expr *syntax.Regexp) uint32 {
	if expr.Op != syntax.OpConcat {
		return 0
	}
	parts := expr.Sub
	n := len(parts)
	star := func(p *syntax.Regexp) bool { return p.Op == syntax.OpStar && slices.Equal(p.Sub[0].Rune, nonSeparator) }
	literal := func(p *syntax.Regexp) bool { return p.Op == syntax.OpLiteral && len(p.Rune) == 1 && p.Rune[0] != '/' }
	if n < 6 || !star(parts[n-1]) || !literal(parts[n-2]) {
		return 0
	}
	i := n - 3
	for i >= 0 && slices.Equal(parts[i].Rune, nonSeparator) {
		i--
	}
	distance := n - 2 - i
	// Small gaps fit in the regular table and may overlap longer gaps
	// that end on the same byte.
	if distance < 16 || distance > 255 || i < 1 || !literal(parts[i]) || !star(parts[i-1]) {
		return 0
	}
	if i > 1 {
		prev := parts[i-2]
		// The only optional prefix in a translated glob is (?:.*/)?.
		if prev.Op != syntax.OpQuest && !(prev.Op == syntax.OpLiteral && prev.Rune[len(prev.Rune)-1] == '/') {
			return 0
		}
	}
	parts[i].Rune = []rune{parts[i].Rune[0]<<8 | parts[n-2].Rune[0]}
	expr.Sub = append(parts[:i+1], parts[n-1])
	return uint32(distance)
}

// The original pass and the single compact retry are both bounded. The
// retry shares one allowance across all files, including the instruction cap.
type ignoreBudget struct{ work, instructions int }

// Build a sparse deterministic table. Each state only needs entries for
// bytes that change its answer, plus a default for all other bytes.
// Bound both the compiled policy and the work spent on repository input.
func compileIgnore(rules []ignoreRule) (ignoreMachine, error) {
	// Existing draft identities include the table. Keep its byte encoding for
	// every ruleset the single automaton can already represent.
	budget := ignoreBudget{20_000_000, 200000}
	m, err := compileIgnoreTable(rules, &budget, false)
	if err == nil || len(rules) < 2 || len(rules) > 10000 {
		return m, err
	}
	if split, ok := compileIgnoreGroups(rules); ok {
		return split, nil
	}
	return ignoreMachine{}, err
}

// Overlapping globs in one large or deeply nested project can multiply
// states. Small consecutive tables add instead. Both evaluators fold the last
// matching file and directory decisions independently, in file order.
func compileIgnoreGroups(rules []ignoreRule) (ignoreMachine, bool) {
	var groups [][]ignoreRule
	for i := 0; i < len(rules); {
		j := i
		for j < len(rules) && j < i+12 && rules[j].file == rules[i].file {
			if len(rules[j].expr) > 8192 {
				return ignoreMachine{}, false
			}
			j++
		}
		groups = append(groups, rules[i:j])
		if len(groups) > fsfilter.MaxIgnoreGroups {
			return ignoreMachine{}, false
		}
		i = j
	}
	header := fsfilter.IgnoreStep{From: 1, To: fsfilter.IgnoreGroups | uint32(len(groups))}
	m := ignoreMachine{steps: []fsfilter.IgnoreStep{header}, edges: map[[2]uint32]uint32{}}
	budget := ignoreBudget{20_000_000, 200000}
	last := uint32(len(groups) + 1)
	for i, grp := range groups {
		table, err := compileIgnoreTable(groupIgnoreRules(grp), &budget, true)
		if err != nil || len(m.steps)+len(table.steps) > fsfilter.MaxPaths {
			return ignoreMachine{}, false
		}
		offset := last - 1
		remap := func(id uint32) uint32 {
			if id == 1 {
				return uint32(i + 2)
			}
			return offset + id
		}
		for _, step := range table.steps {
			step.From = remap(step.From)
			last = max(last, step.From)
			step.To = step.To&^fsfilter.IgnoreState | remap(step.To&fsfilter.IgnoreState)
			m.steps = append(m.steps, step)
			m.edges[[2]uint32{step.From, step.Char}] = step.To
		}
	}
	return m, true
}

// Factor shared wildcard prefixes and suffixes inside a run of rules
// that all make the same decision. Never reorder across a negation.
func groupIgnoreRules(rules []ignoreRule) []ignoreRule {
	type class struct {
		prefix, suffix string
		dir            bool
	}
	groups := map[class]int{}
	out := make([]ignoreRule, 0, len(rules))
	var bodies []string
	var keys []class
	for i, r := range rules {
		if i > 0 && (rules[i-1].negate != r.negate || rules[i-1].exception || r.exception) {
			clear(groups)
		}
		base, body, ok := strings.Cut(r.expr, "(?:.*/)?")
		if !ok || r.exception || len(r.expr) > 8192 || strings.Contains(body, "[^/][^/]") {
			out = append(out, r)
			bodies = append(bodies, "")
			keys = append(keys, class{})
			continue
		}
		key := class{prefix: base + "(?:.*/)?", dir: r.dir}
		if rest, star := strings.CutPrefix(body, "[^/]*"); star {
			key.prefix += "[^/]*"
			body = rest
			if j := strings.LastIndex(body, "[^/]*"); j >= 0 {
				key.suffix = body[j:]
				body = body[:j]
			}
		}
		if j, ok := groups[key]; ok && len(bodies[j])+len(r.expr)+5 <= 8192 {
			bodies[j] += "|" + body
			continue
		}
		groups[key] = len(out)
		out = append(out, r)
		bodies = append(bodies, body)
		keys = append(keys, key)
	}
	for i, k := range keys {
		if k.prefix != "" {
			out[i].expr = k.prefix + "(?:" + bodies[i] + ")" + k.suffix
		}
	}
	return out
}

func compileIgnoreTable(rules []ignoreRule, remaining *ignoreBudget, grouped bool) (ignoreMachine, error) {
	m := ignoreMachine{edges: map[[2]uint32]uint32{}}
	if len(rules) == 0 {
		return m, nil
	}
	type position struct{ rule, pc int }
	type pattern struct {
		*syntax.Prog
		distance        uint32
		lastSlash, tail int
	}
	programs := make([]pattern, len(rules))
	var saved int64
	var start, restart []position
	budget := remaining.work
	defer func() { remaining.work = budget }()
	limit := func(rule ignoreRule) error {
		err := errors.New("the Git ignore rules exceed the filesystem policy budget")
		if rule.file != "" {
			return fmt.Errorf("%s:%d: %w", rule.file, rule.line, err)
		}
		return err
	}
	for i, rule := range rules {
		if len(rule.expr) > 8192 || len(rules) > 10000 {
			return m, limit(rule)
		}
		// Unanchored rules start over at every component. Share that
		// restart instead of carrying two instructions per rule on every byte.
		body, repeat := strings.CutPrefix(rule.expr, "(?:.*/)?")
		expr, err := syntax.Parse(body, syntax.Perl|syntax.DotNL)
		if err != nil {
			return m, fmt.Errorf("invalid Git ignore pattern: %w", err)
		}
		pat := &programs[i]
		if !rule.exception {
			pat.distance = compactIgnoreGap(expr)
		}
		program, err := syntax.Compile(expr)
		if err != nil {
			return m, err
		}
		pat.Prog = program
		for pc, inst := range program.Inst {
			if inst.MatchRune('/') {
				pat.lastSlash = pc
			}
			if !rule.exception && !rule.dir && slices.Equal(inst.Rune, nonSeparator) && terminalLoop(program, pc) {
				pat.tail = pc
			}
		}
		remaining.instructions -= len(program.Inst)
		if remaining.instructions < 0 {
			return m, limit(rule)
		}
		start = append(start, position{i, program.Start})
		if repeat {
			restart = append(restart, position{i, program.Start})
		}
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
	wholeSubtree := func(p position) bool {
		prog := programs[p.rule].Prog
		return rules[p.rule].exception && prog.Inst[p.pc].Op == syntax.InstRuneAny && terminalLoop(prog, p.pc)
	}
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
					if grouped {
						flags |= bits >> 2
					}
					flags &^= bits
				default:
					if grouped {
						flags |= bits >> 2
					}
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
				if wholeSubtree(p) {
					active = append(active[:0], p)
					break
				}
			}
		}
		// Multiple patterns like *.tfstate.* multiply each other's states.
		// Keep the original table (part of checkout identity) for simpler
		// sets. A final * supersedes earlier matches through this component
		// only. Keep exceptions and anything that can cross a slash.
		for i := len(active) - 1; (grouped || saved > int64(budget)) && i >= 0; i-- {
			win := active[i]
			if win.pc != programs[win.rule].tail {
				continue
			}
			n := 0
			for _, p := range active[:i] {
				if rules[p.rule].exception || p.pc <= programs[p.rule].lastSlash {
					active[n] = p
					n++
				}
			}
			active = append(active[:n], active[i:]...)
			break
		}
		if grouped {
			slices.SortFunc(active, func(a, b position) int {
				if a.rule != b.rule {
					return a.rule - b.rule
				}
				return a.pc - b.pc
			})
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
		reseed := restart
		if len(current) == 1 && wholeSubtree(current[0]) {
			reseed = nil
		}
		full := func() error {
			for k := len(current) - 1; k >= 0; k-- {
				if rule := rules[current[k].rule]; rule.file != "" {
					return limit(rule)
				}
			}
			for i := len(rules) - 1; i >= 0; i-- {
				if rules[i].file != "" {
					return limit(rules[i])
				}
			}
			return limit(ignoreRule{})
		}
		chars := map[uint32]bool{'/': true}
		var distancesByChar [256]uint32
		for _, p := range current {
			r := programs[p.rule].Inst[p.pc].Rune
			if len(r) == 1 {
				symbol := uint32(r[0])
				if symbol > 255 {
					ch := symbol & 255
					if d := distancesByChar[ch]; d != 0 && d != programs[p.rule].distance {
						return m, limit(rules[p.rule])
					}
					distancesByChar[ch] = programs[p.rule].distance
					chars[ch] = true
				}
				chars[symbol] = true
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
					return m, full()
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
			// Preserve draft identities until the old compiler would have
			// exceeded its budget. Each shared .*/ saved two active
			// instructions and three closure visits (Alt, Any, slash)
			// on every byte outside a terminal subtree exception.
			saved += 5 * int64(len(reseed))
			budget -= len(current)
			if budget < 0 {
				return m, full()
			}
			next = next[:0]
			if ch == '/' {
				next = append(next, reseed...)
			}
			for _, p := range current {
				inst := programs[p.rule].Inst[p.pc]
				if inst.MatchRune(rune(ch&255)) || ch > 255 && len(inst.Rune) == 1 && uint32(inst.Rune[0]) == ch {
					next = append(next, position{p.rule, int(inst.Out)})
				}
			}
			if ch == '/' && len(reseed) > 0 {
				slices.SortStableFunc(next, func(a, b position) int { return a.rule - b.rule })
			}
			to := intern(next)
			if budget < 0 {
				return m, full()
			}
			if ch <= 255 {
				to |= distancesByChar[ch] << fsfilter.IgnoreDistance
			}
			if ch == 0 {
				fallback = to
			} else if ch <= 255 && to == fallback {
				continue
			}
			from := uint32(i + 1)
			m.edges[[2]uint32{from, ch}] = to
			m.steps = append(m.steps, fsfilter.IgnoreStep{From: from, Char: ch, To: to})
			if len(m.steps) > fsfilter.MaxPaths {
				return m, full()
			}
		}
	}
	return m, nil
}
