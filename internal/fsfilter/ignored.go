package fsfilter

import (
	"errors"
)

// IgnoreStep advances the launch's Git ignore matcher by one UTF-8 byte
// at a time. Zero is the default transition. When the destination carries a
// distance, a second key (earlier byte << 8 | byte) can override this step.
// The earlier byte must be in the same component.
type IgnoreStep struct{ From, Char, To uint32 }

// The low bits identify the next state. The high bits describe the complete
// path if it ends here. Keep in sync with filter.c.
const (
	IgnoreState     uint32 = 1<<18 - 1
	IgnoreMatches   uint32 = 3 << 18 // file and directory decisions, including negations
	IgnoreGroups    uint32 = 1 << 23 // header for ordered tables starting at states 2..N+1
	MaxIgnoreGroups        = 192
	IgnoreFile      uint32 = 1 << 20
	IgnoreDir       uint32 = 1 << 21
	IgnoreException uint32 = 1 << 22
	IgnoreDistance         = 24
)

func (p Policy) compileIgnore(root uint32, compiled map[PathKey]uint32) error {
	if len(p.Ignored) == 0 {
		return nil
	}
	if len(p.Ignored)+len(compiled) > MaxPaths {
		return errors.New("too many filesystem rules for Git-ignored paths")
	}
	defaults := map[uint32]bool{}
	groups := uint32(0)
	if header := p.Ignored[0]; header.To&IgnoreGroups != 0 {
		groups = header.To &^ IgnoreGroups
		if header.From != 1 || header.Char != 0 || groups < 1 || groups > MaxIgnoreGroups {
			return errors.New("invalid filesystem ignore groups")
		}
	}
	for i, step := range p.Ignored {
		k := PathKey{A: uint64(step.From), B: uint64(step.Char), Root: root, Reserved: 1}
		if groups != 0 && i == 0 {
			compiled[k] = step.To
			continue
		}
		if groups == 0 && step.To&IgnoreMatches != 0 || groups != 0 && (step.From == 1 || step.To&IgnoreState == 1) {
			return errors.New("invalid filesystem ignore group transition")
		}
		if step.From == 0 || step.From > MaxPaths || step.Char > 65535 || step.To&IgnoreState == 0 || step.To&IgnoreGroups != 0 || compiled[k] != 0 {
			return errors.New("invalid filesystem ignore rule")
		}
		if step.To>>IgnoreDistance != 0 && (step.Char == 0 || step.Char >= 256 || step.Char == '/') {
			return errors.New("invalid filesystem ignore distance")
		}
		compiled[k] = step.To
		if step.Char == 0 {
			defaults[step.From] = true
		}
	}
	for i := uint32(1); i <= groups; i++ {
		if !defaults[i+1] {
			return errors.New("missing filesystem ignore group")
		}
	}
	if groups != 0 {
		p.Ignored = p.Ignored[1:]
	} else if !defaults[1] {
		return errors.New("missing initial filesystem ignore rule")
	}
	for _, step := range p.Ignored {
		if step.Char > 255 {
			base := PathKey{A: uint64(step.From), B: uint64(step.Char & 255), Root: root, Reserved: 1}
			if compiled[base]>>IgnoreDistance == 0 {
				return errors.New("missing filesystem ignore distance")
			}
		}
		if !defaults[step.From] || !defaults[step.To&IgnoreState] {
			return errors.New("incomplete filesystem ignore rules")
		}
	}
	return nil
}
