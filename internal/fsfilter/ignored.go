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
	IgnoreState     uint32 = 1<<20 - 1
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
	for _, step := range p.Ignored {
		k := PathKey{A: uint64(step.From), B: uint64(step.Char), Root: root, Reserved: 1}
		if step.From == 0 || step.From > MaxPaths || step.Char > 65535 || step.To&IgnoreState == 0 || step.To&(1<<23) != 0 || compiled[k] != 0 {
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
	if !defaults[1] {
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
